package siteexplorer

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/preingestion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
	"github.com/NVIDIA/infra-controller/nico-go/internal/worklock"
)

// TestMockEndToEnd runs the site explorer loop and the preingestion manager
// alternately against the real bmc-mock inside machine-a-tron, on a fresh
// migrated database. It runs only when the environment names the mock:
//
//	BMCX_MOCK_ADDR   host:port of the bmc-mock listener (used as bmc_proxy)
//	BMCX_ENDPOINTS   comma-separated <bmc ip>=<bmc mac> pairs
//
// The exploration rotates each mock BMC's root password to the site-wide
// password below (the one the bmcexplorer mock tests use).

const (
	e2eSitePassword    = "Bmcx-Site-Passw0rd!"
	e2eFactoryUsername = "root"
	e2eFactoryPassword = "factory_password"
)

type e2eKind int

const (
	e2eHost e2eKind = iota
	e2eSupermicroGap
	e2eDpu
	e2eDpuBf4
	e2eSwitch
	e2ePowerShelf
)

func (k e2eKind) String() string {
	return [...]string{"host", "host(generic_supermicro)", "dpu", "dpu(bf4)", "switch", "power shelf"}[k]
}

type e2eEndpoint struct {
	addr    netip.Addr
	mac     nettype.MAC
	kind    e2eKind
	product string

	// What the run observed.
	trace          []string
	versions       []uint64
	errors         []string
	refreshWaitAt  uint64 // report version when waiting_for_explorer_refresh was seen set
	refreshCleared bool
	lastWaiting    bool
	refreshBumped  bool
}

// e2eClassify reads the anonymous service root the way an operator would
// recognize the hardware (the same rule as bmcexplorer's mock tests).
func e2eClassify(t *testing.T, client *http.Client, proxy string, addr netip.Addr) (e2eKind, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "https://"+proxy+"/redfish/v1", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Forwarded", "host="+addr.String())
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s: anonymous service root: %v", addr, err)
	}
	defer resp.Body.Close()
	var root struct {
		Vendor  *string
		Product *string
	}
	if err := json.NewDecoder(resp.Body).Decode(&root); err != nil {
		t.Fatalf("%s: anonymous service root (HTTP %d): %v", addr, resp.StatusCode, err)
	}
	vendor, product := "", ""
	if root.Vendor != nil {
		vendor = *root.Vendor
	}
	if root.Product != nil {
		product = *root.Product
	}
	lower := strings.ToLower(product)
	name := vendor + "/" + product
	switch {
	case vendor == "Nvidia" && strings.Contains(lower, "bluefield"):
		if strings.Contains(lower, "bluefield 4") || strings.Contains(lower, "bluefield-4") || strings.Contains(lower, "bf4") {
			return e2eDpuBf4, name
		}
		return e2eDpu, name
	case product == "P3809":
		return e2eSwitch, name
	case vendor == "" && product == "":
		return e2ePowerShelf, name
	case vendor == "Supermicro" && product == "Super Server":
		return e2eSupermicroGap, name
	}
	return e2eHost, name
}

func e2eStateLabel(ep *explorermodel.ExploredEndpoint) string {
	s := &ep.PreingestionState
	label := string(s.State)
	switch s.State {
	case explorermodel.PreingestionInitialBMCReset:
		label += fmt.Sprintf("/%s(attempts=%d)", s.InitialBmcResetPhase.Kind, s.InitialBmcResetPhase.Attempts)
	case explorermodel.PreingestionSetNtpServers:
		if s.SetAt != nil {
			label += "/set"
		} else {
			label += "/unset"
		}
		label += fmt.Sprintf("(attempts=%d)", s.Attempts)
	case explorermodel.PreingestionNvosPasswordRotation:
		label += "/" + string(s.RotationState.Kind)
	case explorermodel.PreingestionFailed:
		label += "/" + s.Reason
	}
	if ep.WaitingForExplorerRefresh {
		label += "+waiting_for_explorer_refresh"
	}
	return label
}

// e2eCreator records what the loop hands to the machine-creation hook.
type e2eCreator struct {
	mu     sync.Mutex
	inputs []*MachineCreatorInput
}

func (c *e2eCreator) IdentifyAndCreate(_ context.Context, in *MachineCreatorInput) ([]IdentifiedHost, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.inputs = append(c.inputs, in)
	return nil, nil
}

func TestMockEndToEnd(t *testing.T) {
	mockAddr, list := os.Getenv("BMCX_MOCK_ADDR"), os.Getenv("BMCX_ENDPOINTS")
	if mockAddr == "" || list == "" {
		t.Skip("BMCX_MOCK_ADDR and BMCX_ENDPOINTS are not set; skipping the bmc-mock end-to-end run")
	}
	proxy, err := bmcexplorer.ParseHostPortPair(mockAddr)
	if err != nil {
		t.Fatalf("BMCX_MOCK_ADDR: %v", err)
	}
	pool, dbURL := newDB(t)
	ctx := context.Background()
	locks, err := worklock.Start(ctx, dbURL, worklock.DefaultKeepaliveConfig(), worklock.PoolOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer locks.Shutdown()

	// Seed what DHCP and the operator leave behind: the underlay segment,
	// one anonymous machine interface per BMC, and the expected machines,
	// switches and power shelves with the factory credentials.
	anon := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // the mock's certificate is self-signed.
	}}
	underlay := seedSegment(t, pool, "underlay", "underlay")
	var endpoints []*e2eEndpoint
	byAddr := map[netip.Addr]*e2eEndpoint{}
	for i, pair := range strings.Split(list, ",") {
		ipText, macText, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if !ok {
			t.Fatalf("BMCX_ENDPOINTS entry %q is not <ip>=<mac>", pair)
		}
		ep := &e2eEndpoint{addr: ip(ipText), mac: mac(t, macText)}
		ep.kind, ep.product = e2eClassify(t, anon, mockAddr, ep.addr)
		endpoints = append(endpoints, ep)
		byAddr[ep.addr] = ep
		seedInterface(t, pool, underlay, ep.mac, ep.addr, InterfaceTypeData, nil)
		serial := fmt.Sprintf("E2E-SN-%02d", i)
		switch ep.kind {
		case e2eHost, e2eSupermicroGap:
			exec(t, pool, `INSERT INTO expected_machines
            (id, bmc_mac_address, bmc_username, bmc_password, serial_number, fallback_dpu_serial_numbers, metadata_name, metadata_description, metadata_labels, host_nics, default_pause_ingestion_and_poweron)
            VALUES
            (gen_random_uuid(), $1::macaddr, $2, $3, $4, '{}'::text[], $5, '', '{}'::jsonb, '[]'::jsonb, false)`,
				ep.mac.String(), e2eFactoryUsername, e2eFactoryPassword, serial, "host-"+serial)
		case e2eSwitch:
			exec(t, pool, `INSERT INTO expected_switches
             (expected_switch_id, bmc_mac_address, bmc_username, bmc_password, serial_number, metadata_name, metadata_description, metadata_labels)
             VALUES
             (gen_random_uuid(), $1::macaddr, $2, $3, $4, $5, '', '{}'::jsonb)`,
				ep.mac.String(), e2eFactoryUsername, e2eFactoryPassword, serial, "switch-"+serial)
		case e2ePowerShelf:
			exec(t, pool, `INSERT INTO expected_power_shelves
            (expected_power_shelf_id, bmc_mac_address, bmc_username, bmc_password, serial_number, metadata_name, metadata_description, metadata_labels)
            VALUES
            (gen_random_uuid(), $1::macaddr, $2, $3, $4, $5, '', '{}'::jsonb)`,
				ep.mac.String(), e2eFactoryUsername, e2eFactoryPassword, serial, "shelf-"+serial)
		}
		t.Logf("seeded %s %s as %s (%s)", ep.addr, ep.mac, ep.kind, ep.product)
	}

	store := secrets.NewMemoryStore()
	if err := store.SetCredentials(ctx, secrets.BmcCredentials{CredentialType: secrets.SiteWideRootForVersion(0)},
		secrets.NewCredentials("root", e2eSitePassword)); err != nil {
		t.Fatal(err)
	}
	endpointExplorer, err := bmcexplorer.New(bmcexplorer.Config{
		Credentials: store,
		Rotation:    exploredb.NewRotationStore(pool),
		BMCProxy:    proxy,
	})
	if err != nil {
		t.Fatal(err)
	}
	actions := bmcexplorer.NewActionsPool(store, proxy)
	config := DefaultConfig()
	config.BmcProxy = proxy
	creator := &e2eCreator{}
	explorer, err := New(Options{
		DB:               pool,
		Config:           config,
		EndpointExplorer: endpointExplorer,
		BmcClient:        &ActionsBmcClient{Pool: actions},
		FirmwareConfig:   NoFirmwareConfig{},
		WorkLocks:        locks,
		MachineCreator:   creator,
	})
	if err != nil {
		t.Fatal(err)
	}
	manager := preingestion.New(preingestion.Options{
		DB:          pool,
		Config:      preingestion.DefaultConfig(),
		Connector:   preingestion.PoolConnector{Pool: actions},
		Meter:       statecontroller.NewMeter(),
		WorkLock:    locks,
		NtpServers:  []netip.Addr{ip("10.0.0.1")},
		Credentials: store,
	})

	// observe records every endpoint's state after a step. afterExplorer
	// says which service just ran.
	observe := func(step string, afterExplorer bool) (changed bool) {
		all, err := exploredb.FindAll(ctx, pool)
		if err != nil {
			t.Fatal(err)
		}
		for i := range all {
			row := &all[i]
			ep := byAddr[row.Address]
			if ep == nil {
				t.Fatalf("explored_endpoints has an unexpected address %s", row.Address)
			}
			label := e2eStateLabel(row)
			if len(ep.trace) == 0 || ep.trace[len(ep.trace)-1] != label {
				ep.trace = append(ep.trace, label)
				changed = true
				t.Logf("%-22s %-12s %-24s -> %s", step, row.Address, ep.kind, label)
			}
			nr := row.ReportVersion.VersionNr()
			if len(ep.versions) == 0 || ep.versions[len(ep.versions)-1] != nr {
				if len(ep.versions) > 0 && nr < ep.versions[len(ep.versions)-1] {
					t.Errorf("%s: report version went back from %d to %d", row.Address, ep.versions[len(ep.versions)-1], nr)
				}
				if len(ep.versions) > 0 && !afterExplorer {
					t.Errorf("%s: report version moved to %d in a preingestion step", row.Address, nr)
				}
				ep.versions = append(ep.versions, nr)
			}
			text := ""
			if row.Report.LastExplorationError != nil {
				text = row.Report.LastExplorationError.Error()
			}
			if len(ep.errors) == 0 || ep.errors[len(ep.errors)-1] != text {
				ep.errors = append(ep.errors, text)
				if text != "" {
					t.Logf("%-22s %-12s %-24s exploration error: %s", step, row.Address, ep.kind, text)
				}
			}
			// waiting_for_explorer_refresh. The site explorer sets it only
			// with a failed exploration (try_update_last_exploration_error)
			// and clears it only with a successful one (try_update).
			if afterExplorer && row.WaitingForExplorerRefresh != (row.Report.LastExplorationError != nil) &&
				ep.lastWaiting != row.WaitingForExplorerRefresh {
				t.Errorf("%s: a site explorer step left waiting_for_explorer_refresh=%v with exploration error %v",
					row.Address, row.WaitingForExplorerRefresh, row.Report.LastExplorationError)
			}
			if !afterExplorer && ep.lastWaiting && !row.WaitingForExplorerRefresh {
				t.Errorf("%s: waiting_for_explorer_refresh was cleared in a preingestion step", row.Address)
			}
			ep.lastWaiting = row.WaitingForExplorerRefresh
			// The handshake: preingestion parks the endpoint in
			// InitialBMCReset/WaitForExplorerRefresh with the flag set, and
			// only an exploration that stores a newer report clears it.
			parked := row.PreingestionState.State == explorermodel.PreingestionInitialBMCReset &&
				row.PreingestionState.InitialBmcResetPhase.Kind == explorermodel.InitialBmcResetWaitForExplorerRefresh
			switch {
			case parked && row.WaitingForExplorerRefresh && ep.refreshWaitAt == 0:
				if afterExplorer {
					t.Errorf("%s: parked for an explorer refresh in a site explorer step", row.Address)
				}
				ep.refreshWaitAt = nr
			case !row.WaitingForExplorerRefresh && ep.refreshWaitAt != 0 && !ep.refreshCleared:
				if !afterExplorer {
					t.Errorf("%s: waiting_for_explorer_refresh was cleared in a preingestion step", row.Address)
				}
				ep.refreshCleared = true
				ep.refreshBumped = nr > ep.refreshWaitAt
			}
		}
		return changed
	}

	done := func(ep *e2eEndpoint) bool {
		if len(ep.trace) == 0 {
			return false
		}
		last := ep.trace[len(ep.trace)-1]
		switch ep.kind {
		case e2eSupermicroGap:
			return true // never leaves its first state; checked below
		case e2eSwitch:
			return strings.HasPrefix(last, string(explorermodel.PreingestionNvosPasswordRotation)) || last == string(explorermodel.PreingestionComplete)
		}
		return last == string(explorermodel.PreingestionComplete)
	}

	deadline := time.Now().Add(6 * time.Minute)
	rounds := 0
	for {
		rounds++
		if _, err := explorer.RunSingleIteration(ctx); err != nil {
			t.Fatalf("site explorer iteration %d: %v", rounds, err)
		}
		changed := observe(fmt.Sprintf("explorer #%d", rounds), true)
		if rounds == 1 {
			if len(creator.inputs) != 1 {
				t.Fatalf("machine creator hook calls after the first iteration = %d, want 1", len(creator.inputs))
			}
			first := creator.inputs[0]
			if len(first.ExploredHosts) != 0 || len(first.ExploredDpus) != 0 {
				t.Errorf("first iteration handed hosts %v and DPUs %v to the hook before preingestion ran",
					keys(first.ExploredHosts), keys(first.ExploredDpus))
			}
			if len(first.ExploredThisRun) != len(endpoints) {
				t.Errorf("first iteration explored %d endpoints, want %d", len(first.ExploredThisRun), len(endpoints))
			}
			for _, ep := range endpoints {
				if len(ep.trace) == 0 {
					t.Errorf("%s (%s): no explored_endpoints row after the first iteration", ep.addr, ep.kind)
				}
			}
		}
		if err := manager.RunSingleIteration(ctx); err != nil {
			t.Fatalf("preingestion iteration %d: %v", rounds, err)
		}
		if observe(fmt.Sprintf("preingestion #%d", rounds), false) {
			changed = true
		}

		allDone := true
		for _, ep := range endpoints {
			if !done(ep) {
				allDone = false
			}
		}
		if allDone {
			break
		}
		if time.Now().After(deadline) {
			t.Errorf("not every endpoint reached its final state within the deadline (%d rounds)", rounds)
			break
		}
		if !changed {
			time.Sleep(5 * time.Second)
		}
	}

	// One more explorer iteration: everything that completed preingestion is
	// now in front of identify_machines_to_ingest.
	hosts, err := explorer.RunSingleIteration(ctx)
	if err != nil {
		t.Fatalf("final site explorer iteration: %v", err)
	}
	observe("explorer final", true)
	if len(hosts) != 0 {
		t.Errorf("the recording hook returns no hosts, the iteration returned %d", len(hosts))
	}
	if len(creator.inputs) != rounds+1 {
		t.Errorf("machine creator hook calls = %d, want one per iteration (%d)", len(creator.inputs), rounds+1)
	}
	last := creator.inputs[len(creator.inputs)-1]
	// A host that completed preingestion is handed over only once it is
	// powered on: the explorer powers it on and defers it to a later run.
	wantHostCount := 0
	for _, ep := range endpoints {
		if ep.kind == e2eHost {
			wantHostCount++
		}
	}
	extra := 0
	for powerDeadline := time.Now().Add(3 * time.Minute); len(last.ExploredHosts) < wantHostCount && time.Now().Before(powerDeadline); {
		time.Sleep(5 * time.Second)
		extra++
		if _, err := explorer.RunSingleIteration(ctx); err != nil {
			t.Fatalf("site explorer power-on iteration %d: %v", extra, err)
		}
		observe(fmt.Sprintf("explorer power-on #%d", extra), true)
		last = creator.inputs[len(creator.inputs)-1]
	}
	t.Logf("%d preingestion rounds, %d further explorer iterations until the hosts were on", rounds, extra)

	wantSubsequence := func(ep *e2eEndpoint, want ...string) {
		t.Helper()
		i := 0
		for _, got := range ep.trace {
			if i == len(want) {
				break
			}
			if exact, ok := strings.CutSuffix(want[i], "$"); (ok && got == exact) || (!ok && strings.HasPrefix(got, want[i])) {
				i++
			}
		}
		if i != len(want) {
			t.Errorf("%s (%s): preingestion trace %v lacks %q (in order %v)", ep.addr, ep.kind, ep.trace, want[i], want)
		}
	}

	var wantHosts, wantDpus []string
	final := map[netip.Addr]*explorermodel.ExploredEndpoint{}
	all, err := exploredb.FindAll(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	for i := range all {
		final[all[i].Address] = &all[i]
	}
	for _, ep := range endpoints {
		row := final[ep.addr]
		if row == nil {
			t.Errorf("%s (%s): no explored_endpoints row", ep.addr, ep.kind)
			continue
		}
		t.Logf("RESULT %-12s %-24s %-40s final=%s report_version=%d versions=%v errors=%q trace=%v",
			ep.addr, ep.kind, ep.product, ep.trace[len(ep.trace)-1], row.ReportVersion.VersionNr(), ep.versions, ep.errors, ep.trace)

		// Compare-and-swap: every accepted exploration bumps the version by
		// exactly one.
		for i := 1; i < len(ep.versions); i++ {
			if ep.versions[i] != ep.versions[i-1]+1 {
				t.Errorf("%s (%s): report versions %v are not consecutive", ep.addr, ep.kind, ep.versions)
				break
			}
		}
		if ep.versions[0] != 1 {
			t.Errorf("%s (%s): first report version = %d, want 1", ep.addr, ep.kind, ep.versions[0])
		}

		switch ep.kind {
		case e2eSupermicroGap:
			// The mock manager has no Oem.Supermicro links: Core's explorer
			// fails on the same resource, so the endpoint never gets a
			// report and preingestion never picks it up.
			if row.Report.LastExplorationError == nil ||
				!strings.Contains(row.Report.LastExplorationError.Error(), "BMC has not provided Supermicro lockdown status") {
				t.Errorf("%s (%s): last exploration error = %v, want the Supermicro lockdown status gap", ep.addr, ep.kind, row.Report.LastExplorationError)
			}
			// The failed exploration is recorded on the row the first one
			// inserted, which marks it as waiting for a refresh; preingestion
			// never picks it up.
			if !reflect.DeepEqual(ep.trace, []string{string(explorermodel.PreingestionInitial), string(explorermodel.PreingestionInitial) + "+waiting_for_explorer_refresh"}) {
				t.Errorf("%s (%s): preingestion trace = %v, want it to stay in initial, waiting for a refresh", ep.addr, ep.kind, ep.trace)
			}
			if len(ep.versions) < 2 {
				t.Errorf("%s (%s): report versions %v: a failed exploration is still recorded with a new version", ep.addr, ep.kind, ep.versions)
			}
			continue
		case e2ePowerShelf:
			// Power shelves use manual setup: the insert completes
			// preingestion, and they are not machines to ingest.
			if !reflect.DeepEqual(ep.trace, []string{string(explorermodel.PreingestionComplete)}) {
				t.Errorf("%s (%s): preingestion trace = %v, want complete from the insert", ep.addr, ep.kind, ep.trace)
			}
			if !row.Report.IsPowerShelf() || row.Report.LastExplorationError != nil {
				t.Errorf("%s (%s): stored report: power shelf=%v, error=%v", ep.addr, ep.kind, row.Report.IsPowerShelf(), row.Report.LastExplorationError)
			}
			if len(ep.versions) < 2 {
				t.Errorf("%s (%s): report versions %v: later explorations did not bump the version", ep.addr, ep.kind, ep.versions)
			}
			continue
		case e2eSwitch:
			// NVOS password rotation is not ported: the manager reports
			// Core's "dependencies are unavailable" and the switch stays.
			wantSubsequence(ep,
				string(explorermodel.PreingestionInitial)+"$",
				string(explorermodel.PreingestionInitialBMCReset)+"/"+string(explorermodel.InitialBmcResetStart),
				string(explorermodel.PreingestionInitialBMCReset)+"/"+string(explorermodel.InitialBmcResetWaitForBmc),
				string(explorermodel.PreingestionInitialBMCReset)+"/"+string(explorermodel.InitialBmcResetWaitForExplorerRefresh)+"(attempts=0)+waiting_for_explorer_refresh$",
				string(explorermodel.PreingestionInitialBMCReset)+"/"+string(explorermodel.InitialBmcResetWaitForExplorerRefresh)+"(attempts=0)$",
				string(explorermodel.PreingestionSetNtpServers),
				string(explorermodel.PreingestionNvosPasswordRotation))
			if row.PreingestionState.State != explorermodel.PreingestionNvosPasswordRotation {
				t.Errorf("%s (%s): final preingestion state = %s, want nvospasswordrotation", ep.addr, ep.kind, row.PreingestionState.State)
			}
		default:
			// First ingestion of a BlueField-4: root is rotated and stored,
			// then the `service` account rotation hits the mock's missing
			// account. Every other first exploration succeeds.
			if ep.kind == e2eDpuBf4 {
				if !strings.Contains(ep.errors[0], "resource not found") {
					t.Errorf("%s (%s): first exploration error = %q, want the service account 404", ep.addr, ep.kind, ep.errors[0])
				}
			} else if ep.errors[0] != "" {
				t.Errorf("%s (%s): first exploration error = %q, want none", ep.addr, ep.kind, ep.errors[0])
			}
			// The only later errors are the mock answering 503 while a BMC
			// reset (preingestion's, or the explorer's remediation of the
			// BlueField-4 failure) is in progress.
			for _, text := range ep.errors[1:] {
				if text != "" && !strings.Contains(text, "503") {
					t.Errorf("%s (%s): unexpected exploration error %q", ep.addr, ep.kind, text)
				}
			}
			steps := []string{
				string(explorermodel.PreingestionInitial) + "$",
				string(explorermodel.PreingestionInitialBMCReset) + "/" + string(explorermodel.InitialBmcResetStart),
				string(explorermodel.PreingestionInitialBMCReset) + "/" + string(explorermodel.InitialBmcResetWaitForBmc),
				string(explorermodel.PreingestionInitialBMCReset) + "/" + string(explorermodel.InitialBmcResetWaitForExplorerRefresh) + "(attempts=0)+waiting_for_explorer_refresh$",
				string(explorermodel.PreingestionInitialBMCReset) + "/" + string(explorermodel.InitialBmcResetWaitForExplorerRefresh) + "(attempts=0)$",
				string(explorermodel.PreingestionSetNtpServers) + "/unset(attempts=0)$",
			}
			ntpRetriesExhausted := false
			for _, label := range ep.trace {
				if label == string(explorermodel.PreingestionSetNtpServers)+"/unset(attempts=2)" {
					ntpRetriesExhausted = true
				}
			}
			if ntpRetriesExhausted {
				// The BMC refused the NTP servers three times (the mock's
				// HPE manager has no NetworkProtocol resource to patch):
				// preingestion goes on without them.
				t.Logf("%s (%s): the mock refused SetNtpServers; preingestion went on after %d attempts", ep.addr, ep.kind, 3)
				steps = append(steps,
					string(explorermodel.PreingestionSetNtpServers)+"/unset(attempts=1)$",
					string(explorermodel.PreingestionSetNtpServers)+"/unset(attempts=2)$")
			} else {
				steps = append(steps, string(explorermodel.PreingestionSetNtpServers)+"/set(attempts=0)$")
			}
			wantSubsequence(ep, append(steps, string(explorermodel.PreingestionComplete)+"$")...)
			if row.PreingestionState.State != explorermodel.PreingestionComplete {
				t.Errorf("%s (%s): final preingestion state = %s, want complete", ep.addr, ep.kind, row.PreingestionState.State)
			}
			if ep.kind == e2eDpu || ep.kind == e2eDpuBf4 {
				wantDpus = append(wantDpus, ep.addr.String())
			} else {
				wantHosts = append(wantHosts, ep.addr.String())
			}
		}
		if row.WaitingForExplorerRefresh {
			t.Errorf("%s (%s): still waiting for an explorer refresh at the end", ep.addr, ep.kind)
		}
		if ep.refreshWaitAt == 0 || !ep.refreshCleared || !ep.refreshBumped {
			t.Errorf("%s (%s): waiting_for_explorer_refresh handshake: set at report version %d, cleared=%v, cleared by a newer report=%v",
				ep.addr, ep.kind, ep.refreshWaitAt, ep.refreshCleared, ep.refreshBumped)
		}
		if row.Report.LastExplorationError != nil {
			t.Errorf("%s (%s): final report carries an exploration error: %v", ep.addr, ep.kind, row.Report.LastExplorationError)
		}
		if row.Report.EndpointType != explorermodel.EndpointTypeBmc {
			t.Errorf("%s (%s): stored report endpoint type = %v", ep.addr, ep.kind, row.Report.EndpointType)
		}
		switch ep.kind {
		case e2eDpu, e2eDpuBf4:
			if !row.Report.IsDpu() {
				t.Errorf("%s (%s): stored report is not a DPU", ep.addr, ep.kind)
			}
		case e2eSwitch:
			if !row.Report.IsSwitch() {
				t.Errorf("%s (%s): stored report is not a switch", ep.addr, ep.kind)
			}
		case e2ePowerShelf:
			if !row.Report.IsPowerShelf() {
				t.Errorf("%s (%s): stored report is not a power shelf", ep.addr, ep.kind)
			}
		case e2eHost:
			if row.Report.IsDpu() || row.Report.IsSwitch() {
				t.Errorf("%s (%s): stored report is a DPU or a switch", ep.addr, ep.kind)
			}
		}
	}

	// identify_machines_to_ingest: every host and DPU that completed
	// preingestion, and nothing else (switches and power shelves are not
	// machines; the generic Supermicro never completes).
	sort.Strings(wantHosts)
	sort.Strings(wantDpus)
	t.Logf("hook input at the last iteration: hosts=%v dpus=%v already_ingested=%v explored_this_run=%d refreshed_this_run=%d",
		keys(last.ExploredHosts), keys(last.ExploredDpus), keys(last.AlreadyIngestedBmcIPs), len(last.ExploredThisRun), len(last.RefreshedThisRun))
	gotHosts, wantHostsOnly := keys(last.ExploredHosts), wantHosts
	if wantHostsOnly == nil {
		wantHostsOnly = []string{}
	}
	if wantDpus == nil {
		wantDpus = []string{}
	}
	if !reflect.DeepEqual(gotHosts, wantHostsOnly) {
		t.Errorf("hosts handed to the machine creator hook = %v, want %v", gotHosts, wantHostsOnly)
	}
	if got := keys(last.ExploredDpus); !reflect.DeepEqual(got, wantDpus) {
		t.Errorf("DPUs handed to the machine creator hook = %v, want %v", got, wantDpus)
	}
	if len(last.AlreadyIngestedBmcIPs) != 0 {
		t.Errorf("already ingested BMC IPs = %v, want none (no machine was created)", keys(last.AlreadyIngestedBmcIPs))
	}
	for _, ep := range endpoints {
		if last.Index.UnderlayInterface(ep.addr) == nil {
			t.Errorf("%s: the index handed to the hook has no underlay interface", ep.addr)
		}
	}
	for addr, ep := range last.ExploredHosts {
		if ep.PreingestionState.State != explorermodel.PreingestionComplete || len(ep.Report.Systems) == 0 {
			t.Errorf("%s: host handed to the hook: preingestion %s, %d systems", addr, ep.PreingestionState.State, len(ep.Report.Systems))
		}
	}
}
