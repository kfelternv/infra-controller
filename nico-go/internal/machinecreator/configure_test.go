package machinecreator

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"reflect"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// fakeBmc records the Redfish actions configure_host_dpus issues. The BMC
// is the one thing outside the database on this path.
type fakeBmc struct {
	calls                             []string
	setNicErr, cycleErr, fullCycleErr error
}

func (f *fakeBmc) SetNicMode(_ context.Context, target netip.AddrPort, mac nettype.MAC, _ *explorermodel.EndpointExplorationReport, mode explorermodel.BlueFieldOperatingMode) error {
	f.calls = append(f.calls, fmt.Sprintf("set_nic_mode %s %s %s", target, mac, mode))
	return f.setNicErr
}
func (f *fakeBmc) PowerCycle(_ context.Context, target netip.AddrPort, mac nettype.MAC, _ *explorermodel.EndpointExplorationReport) error {
	f.calls = append(f.calls, fmt.Sprintf("power_cycle %s %s", target, mac))
	return f.cycleErr
}
func (f *fakeBmc) FullPowerCycle(_ context.Context, target netip.AddrPort, mac nettype.MAC, _ *explorermodel.EndpointExplorationReport) error {
	f.calls = append(f.calls, fmt.Sprintf("full_power_cycle %s %s", target, mac))
	return f.fullCycleErr
}

// Step 2: configure_host_dpus against real interface and endpoint rows.
func TestConfigureHostDpus(t *testing.T) {
	env := newIsolatedEnv(t)
	ctx := context.Background()
	site := loadSite(t)
	env.seedSite(t, site)
	rules, _ := NewHostBlueFieldRules(nil)
	index := DpuSerialIndex(site.dpus)
	host := site.hosts[addr("10.0.0.28")] // BMC MAC ..:04, DPU 10.0.0.24 (BMC MAC ..:01)
	stamp := func(a string) string {
		return env.queryString(t, "SELECT last_redfish_powercycle::text FROM explored_endpoints WHERE address = $1", addr(a))
	}
	run := func(bmc *fakeBmc, ep *Endpoint, policy HostDpuPolicy, limit time.Duration) ([]explorermodel.ExploredDpu, bool, *Metrics) {
		c := &Configurator{Pool: env.pool, Bmc: bmc, ResetRateLimit: limit}
		metrics := NewMetrics()
		dpus, ok := c.ConfigureHostDpus(ctx, ep, NewHostDpuMatches(ep, index, nil, policy, rules), policy, metrics)
		return dpus, ok, metrics
	}

	// DPU already in its target mode: ready, no Redfish action.
	bmc := &fakeBmc{}
	dpus, ok, metrics := run(bmc, host, PolicyManage, time.Hour)
	if !ok || len(dpus) != 1 || dpus[0].BmcIP != addr("10.0.0.24") || dpus[0].HostPfMacAddress == nil ||
		*dpus[0].HostPfMacAddress != mustMAC(t, "02:00:00:00:00:02") || dpus[0].Report != site.dpus[addr("10.0.0.24")].Report || len(bmc.calls) != 0 {
		t.Fatalf("ready DPU: dpus %+v ok %v calls %v", dpus, ok, bmc.calls)
	}
	if len(metrics.DpuMigrationSignals) != 0 || len(metrics.HostDpuPairingBlockers) != 0 {
		t.Errorf("ready DPU: metrics %+v", metrics)
	}

	// Nic policy with the DPU in DPU mode: set_nic_mode on the DPU BMC using
	// the MAC of the interface holding its address, then a host power cycle
	// and the stamp on the host's endpoint row.
	bmc = &fakeBmc{}
	dpus, ok, metrics = run(bmc, host, PolicyNic, time.Hour)
	wantCalls := []string{
		"set_nic_mode 10.0.0.24:443 02:00:00:00:00:01 Nic",
		"power_cycle 10.0.0.28:443 02:00:00:00:00:04",
	}
	if ok || dpus != nil || !reflect.DeepEqual(bmc.calls, wantCalls) {
		t.Fatalf("mode change: ok %v dpus %v calls %v", ok, dpus, bmc.calls)
	}
	wantSignals := map[string]int{SignalModeMismatchFound: 1, SignalSetNicModeIssued: 1, SignalResetRequested: 1}
	if !reflect.DeepEqual(metrics.DpuMigrationSignals, wantSignals) || len(metrics.HostDpuPairingBlockers) != 0 {
		t.Errorf("mode change: signals %v blockers %v", metrics.DpuMigrationSignals, metrics.HostDpuPairingBlockers)
	}
	if stamp("10.0.0.28") == "" || stamp("10.0.0.24") != "" {
		t.Errorf("mode change: last_redfish_powercycle host=%q dpu=%q", stamp("10.0.0.28"), stamp("10.0.0.24"))
	}

	// Inside the rate limit: the request is repeated, the host is not reset,
	// the manual power cycle blocker stands.
	limited := *host
	limited.LastRedfishPowercycle = ptr(time.Now().Add(-time.Minute))
	bmc = &fakeBmc{}
	_, ok, metrics = run(bmc, &limited, PolicyNic, time.Hour)
	if ok || !reflect.DeepEqual(bmc.calls, wantCalls[:1]) || metrics.HostDpuPairingBlockers[BlockerManualPowerCycleRequired] != 1 ||
		metrics.DpuMigrationSignals[SignalResetRequested] != 0 {
		t.Errorf("rate limited: ok %v calls %v metrics %+v", ok, bmc.calls, metrics)
	}
	// Past the rate limit: reset again.
	limited.LastRedfishPowercycle = ptr(time.Now().Add(-2 * time.Hour))
	bmc = &fakeBmc{}
	if _, ok, _ = run(bmc, &limited, PolicyNic, time.Hour); ok || !reflect.DeepEqual(bmc.calls, wantCalls) {
		t.Errorf("past rate limit: ok %v calls %v", ok, bmc.calls)
	}

	// PowerCycle refused: the cold power cycle is tried; when both fail the
	// blocker is raised and nothing is stamped.
	if _, err := env.pool.ExecContext(ctx, "UPDATE explored_endpoints SET last_redfish_powercycle = NULL"); err != nil {
		t.Fatal(err)
	}
	bmc = &fakeBmc{cycleErr: errors.New("unsupported")}
	_, ok, metrics = run(bmc, host, PolicyNic, time.Hour)
	if ok || !reflect.DeepEqual(bmc.calls, append(wantCalls[:2:2], "full_power_cycle 10.0.0.28:443 02:00:00:00:00:04")) ||
		len(metrics.HostDpuPairingBlockers) != 0 || stamp("10.0.0.28") == "" {
		t.Errorf("fallback power cycle: ok %v calls %v blockers %v stamp %q", ok, bmc.calls, metrics.HostDpuPairingBlockers, stamp("10.0.0.28"))
	}
	if _, err := env.pool.ExecContext(ctx, "UPDATE explored_endpoints SET last_redfish_powercycle = NULL"); err != nil {
		t.Fatal(err)
	}
	bmc = &fakeBmc{cycleErr: errors.New("unsupported"), fullCycleErr: errors.New("unsupported")}
	_, ok, metrics = run(bmc, host, PolicyNic, time.Hour)
	if ok || metrics.HostDpuPairingBlockers[BlockerManualPowerCycleRequired] != 1 || stamp("10.0.0.28") != "" {
		t.Errorf("failed power cycle: ok %v blockers %v stamp %q", ok, metrics.HostDpuPairingBlockers, stamp("10.0.0.28"))
	}

	// set_nic_mode refused: the DPU is skipped this pass, no reset, and the
	// count rule keeps the host out.
	bmc = &fakeBmc{setNicErr: errors.New("refused")}
	_, ok, metrics = run(bmc, host, PolicyNic, time.Hour)
	if ok || len(bmc.calls) != 1 || metrics.DpuMigrationSignals[SignalSetNicModeIssued] != 0 || metrics.DpuMigrationSignals[SignalResetRequested] != 0 {
		t.Errorf("set_nic_mode refused: ok %v calls %v signals %v", ok, bmc.calls, metrics.DpuMigrationSignals)
	}

	// No machine interface holds the DPU BMC address: the mode check fails,
	// nothing is sent.
	if _, err := env.pool.ExecContext(ctx, "UPDATE machine_interface_addresses SET address = '10.0.0.250' WHERE address = '10.0.0.24'"); err != nil {
		t.Fatal(err)
	}
	bmc = &fakeBmc{}
	if _, ok, _ = run(bmc, host, PolicyNic, time.Hour); ok || len(bmc.calls) != 0 {
		t.Errorf("no interface for DPU BMC: ok %v calls %v", ok, bmc.calls)
	}

	// The count rule: one of the host's two DPUs is not explored.
	twoDpuHost := site.hosts[addr("10.0.0.20")]
	dpus, ok, _ = run(&fakeBmc{}, twoDpuHost, PolicyManage, time.Hour)
	if !ok || len(dpus) != 2 {
		t.Errorf("two DPUs explored: ok %v dpus %d", ok, len(dpus))
	}
	delete(index, "MT020000000033")
	if dpus, ok, _ = run(&fakeBmc{}, twoDpuHost, PolicyManage, time.Hour); ok || dpus != nil {
		t.Errorf("one of two DPUs explored: ok %v dpus %v", ok, dpus)
	}

	// A host with no DPU: blocked under Manage, ready and empty under
	// Nic/Ignore.
	zero := site.hosts[addr("10.0.0.15")]
	_, ok, metrics = run(&fakeBmc{}, zero, PolicyManage, time.Hour)
	if ok || metrics.HostDpuPairingBlockers[BlockerNoDpuReportedByHost] != 1 {
		t.Errorf("zero-DPU Manage: ok %v blockers %v", ok, metrics.HostDpuPairingBlockers)
	}
	for _, policy := range []HostDpuPolicy{PolicyNic, PolicyIgnore} {
		dpus, ok, metrics = run(&fakeBmc{}, zero, policy, time.Hour)
		if !ok || dpus == nil || len(dpus) != 0 || len(metrics.HostDpuPairingBlockers) != 0 {
			t.Errorf("zero-DPU %s: ok %v dpus %v blockers %v", policy, ok, dpus, metrics.HostDpuPairingBlockers)
		}
	}
}

// Step 3: the persistence explore_site does after identify_managed_hosts.
func TestPersistExploredManagedHostsAndBootInterfaces(t *testing.T) {
	env := newIsolatedEnv(t)
	ctx := context.Background()
	site := loadSite(t)
	env.seedSite(t, site)

	rules, _ := NewHostBlueFieldRules(nil)
	index := DpuSerialIndex(site.dpus)
	pf := mustMAC(t, "02:00:00:00:00:02")
	var candidates []ConfiguredIngestionCandidate
	for _, a := range sortedAddrs(site.hosts) {
		ep := site.hosts[a]
		m := NewHostDpuMatches(ep, index, nil, PolicyManage, rules)
		if len(m.MatchedDpus) == 0 {
			continue
		}
		var dpus []explorermodel.ExploredDpu
		for i := range m.MatchedDpus {
			d := m.MatchedDpus[i].Endpoint
			dpus = append(dpus, explorermodel.ExploredDpu{BmcIP: d.Address, HostPfMacAddress: d.HostPfMacAddress, Report: d.Report})
		}
		c := ConfiguredIngestionCandidate{Endpoint: ep, Dpus: dpus, HostDpuPolicy: PolicyManage}
		if a == addr("10.0.0.28") {
			c.DeclaredPrimary = &pf
		}
		candidates = append(candidates, c)
	}
	hosts, bootInterfaces, _ := IdentifyManagedHosts(candidates, NewMetrics(), nil)

	// The host NIC ..:02 already has a machine interface (it DHCPed on the
	// admin network); the embedded NIC ..:01:01 has none.
	if _, err := env.core.DiscoverDhcp(ctx, dhcpDiscovery(pf, "10.1.0.1")); err != nil {
		t.Fatal(err)
	}

	persist := func(hosts []IdentifiedManagedHost) {
		t.Helper()
		tx, err := env.pool.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback() //nolint:errcheck
		var explored []*explorermodel.ExploredManagedHost
		for i := range hosts {
			explored = append(explored, &hosts[i].ExploredHost)
		}
		if err := UpdateExploredManagedHosts(ctx, tx, explored); err != nil {
			t.Fatal(err)
		}
		if err := bootInterfaces.Persist(ctx, tx); err != nil {
			t.Fatal(err)
		}
		if err := NewNicBootInterfaces(site.hosts).Persist(ctx, tx); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	persist(hosts)

	stored, err := FindAllExploredManagedHosts(ctx, env.pool)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 9 {
		t.Fatalf("stored %d explored managed hosts, want 9", len(stored))
	}
	got := map[string][]string{}
	for _, h := range stored {
		for _, d := range h.Dpus {
			chassis := ""
			if d.HostChassisID != nil {
				chassis = *d.HostChassisID
			}
			got[h.HostBmcIP.String()] = append(got[h.HostBmcIP.String()], fmt.Sprintf("%s %s %s", d.BmcIP, d.HostPfMacAddress, chassis))
		}
	}
	want20 := []string{
		"10.0.0.22 02:00:00:00:00:2F Riser_Slot1_BlueField_3_Card",
		"10.0.0.17 02:00:00:00:00:32 Riser_Slot2_BlueField_3_Card",
	}
	if !reflect.DeepEqual(got["10.0.0.20"], want20) {
		t.Errorf("stored DPUs of 10.0.0.20 = %v", got["10.0.0.20"])
	}
	if len(got["10.0.0.28"]) != 1 || len(got["10.0.0.31"]) != 2 {
		t.Errorf("stored DPUs: %v", got)
	}
	// The raw column is the JSON Core writes: PascalCase keys, no report.
	raw := env.queryString(t, "SELECT explored_dpus::text FROM explored_managed_hosts WHERE host_bmc_ip = '10.0.0.28'")
	if raw != `[{"BmcIp": "10.0.0.24", "HostChassisId": "System.Embedded.1", "HostPfMacAddress": "02:00:00:00:00:02"}]` {
		t.Errorf("explored_dpus of 10.0.0.28 = %s", raw)
	}

	byIPs, err := FindExploredManagedHostsByIPs(ctx, env.pool, []netip.Addr{addr("10.0.0.28"), addr("10.0.0.99")})
	if err != nil || len(byIPs) != 1 || byIPs[0].HostBmcIP != addr("10.0.0.28") {
		t.Errorf("find_by_ips = %v, %v", byIPs, err)
	}
	ips, err := FindExploredManagedHostIPs(ctx, env.pool)
	if err != nil || len(ips) != 9 {
		t.Errorf("find_ips = %v, %v", ips, err)
	}

	// Boot interface of the declared primary on the host's endpoint row.
	if mac, id := env.queryString(t, "SELECT boot_interface_mac::text FROM explored_endpoints WHERE address = '10.0.0.28'"),
		env.queryString(t, "SELECT boot_interface_id FROM explored_endpoints WHERE address = '10.0.0.28'"); mac != "02:00:00:00:00:02" || id != "NIC.Slot.1-1" {
		t.Errorf("endpoint boot interface = %q %q", mac, id)
	}
	if n := env.queryInt(t, "SELECT count(*) FROM explored_endpoints WHERE boot_interface_mac IS NOT NULL"); n != 1 {
		t.Errorf("%d endpoints have a boot interface, want 1", n)
	}
	// Host NIC Redfish id on its machine_interfaces row.
	if id := env.queryString(t, "SELECT boot_interface_id FROM machine_interfaces WHERE mac_address = '02:00:00:00:00:02'"); id != "NIC.Slot.1-1" {
		t.Errorf("machine_interfaces.boot_interface_id = %q", id)
	}
	if n := env.queryInt(t, "SELECT count(*) FROM machine_interfaces WHERE boot_interface_id IS NOT NULL"); n != 1 {
		t.Errorf("%d machine interfaces have a boot interface id, want 1", n)
	}

	// The next run replaces the table.
	persist(hosts[:2])
	if n := env.queryInt(t, "SELECT count(*) FROM explored_managed_hosts"); n != 2 {
		t.Errorf("after second update: %d rows, want 2", n)
	}

	// lock_by_host_bmc_addr and delete_by_host_bmc_addr.
	tx, err := env.pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback() //nolint:errcheck
	first := hosts[0].ExploredHost.HostBmcIP
	if locked, err := LockExploredManagedHostByBmcAddr(ctx, tx, first); err != nil || !locked {
		t.Errorf("lock existing = %v, %v", locked, err)
	}
	if locked, err := LockExploredManagedHostByBmcAddr(ctx, tx, addr("10.0.0.99")); err != nil || locked {
		t.Errorf("lock missing = %v, %v", locked, err)
	}
	if err := DeleteExploredManagedHostByBmcAddr(ctx, tx, first); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if n := env.queryInt(t, "SELECT count(*) FROM explored_managed_hosts"); n != 1 {
		t.Errorf("after delete: %d rows, want 1", n)
	}
}
