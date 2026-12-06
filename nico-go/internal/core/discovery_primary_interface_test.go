package core

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc/codes"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

// --- pure functions (the #[cfg(test)] modules of primary_interface.rs,
// scout_pci.rs and pci.rs) -------------------------------------------------------

func primifTestMAC(t *testing.T, s string) machinemodel.MAC {
	t.Helper()
	m, err := explorermodel.ParseInputMAC(s)
	if err != nil {
		t.Fatal(err)
	}
	return machinemodel.MAC(m)
}

func primifTestID(t *testing.T, ty machinemodel.MachineType) machinemodel.MachineID {
	t.Helper()
	var hash [32]byte
	_, _ = rand.Read(hash[:])
	id := machinemodel.NewMachineID(machinemodel.MachineIDSourceTpm, hash, ty)
	if _, err := machinemodel.ParseMachineID(id.String()); err != nil {
		t.Fatal(err)
	}
	return id
}

// scout_replaces_only_chassis_or_serial_sources
func TestPrimIfScoutMayReplaceSource(t *testing.T) {
	want := map[machinemodel.BootInterfaceSelectionSource]bool{
		machinemodel.BootInterfaceSelectionSourceRedfishChassisID:    true,
		machinemodel.BootInterfaceSelectionSourceRedfishSerialNumber: true,
		machinemodel.BootInterfaceSelectionSourceExpectedMachine:     false,
		machinemodel.BootInterfaceSelectionSourceOperator:            false,
		machinemodel.BootInterfaceSelectionSourceRedfishUefiPci:      false,
		machinemodel.BootInterfaceSelectionSourceScoutReportPci:      false,
		machinemodel.BootInterfaceSelectionSourceLegacyUnknown:       false,
	}
	for source, expect := range want {
		if got := primifScoutMayReplaceSource(source); got != expect {
			t.Errorf("%s: got %v, want %v", source, got, expect)
		}
	}
}

// scout_reconciles_only_eligible_machine_states
func TestPrimIfScoutStateIsEligible(t *testing.T) {
	cases := []struct {
		state machinemodel.ManagedHostState
		want  bool
	}{
		{machinemodel.ManagedHostStateReady{}, true},
		{machinemodel.ManagedHostStateHostInit{MachineState: machinemodel.MachineStateDiscovered{}}, true},
		{machinemodel.ManagedHostStateHostInit{MachineState: machinemodel.MachineStateInit{}}, false},
		{machinemodel.ManagedHostStateCreated{}, false},
	}
	for _, c := range cases {
		if got := primifScoutStateIsEligible(c.state); got != c.want {
			t.Errorf("%T: got %v, want %v", c.state, got, c.want)
		}
	}
}

// scout_leaves_conflicting_or_integrated_primaries_unchanged
func TestPrimIfScoutMayReplaceCurrentPrimary(t *testing.T) {
	primary := func(dpu *string) primifInterface { return primifInterface{Primary: true, AttachedDpuID: dpu} }
	cases := []struct {
		name       string
		interfaces []primifInterface
		want       bool
	}{
		{"no interfaces", nil, true},
		{"no primary", []primifInterface{{AttachedDpuID: ptr("dpu0")}}, true},
		{"one DPU primary", []primifInterface{primary(ptr("dpu0"))}, true},
		{"integrated primary", []primifInterface{primary(nil)}, false},
		{"two primaries", []primifInterface{primary(ptr("dpu0")), primary(ptr("dpu1"))}, false},
	}
	for _, c := range cases {
		if got := primifScoutMayReplaceCurrentPrimary(c.interfaces); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

// scout_target_preserves_only_a_matching_stored_pair and
// boot_target_normalizes_interface_ids
func TestPrimIfBootTargets(t *testing.T) {
	desired, other := primifTestMAC(t, "00:00:5e:00:53:02"), primifTestMAC(t, "00:00:5e:00:53:03")
	const interfaceID = "NIC.Slot.7-1-1"
	macOnly := func(m machinemodel.MAC) machinemodel.MachineBootInterfaceTarget {
		return machinemodel.MachineBootInterfaceTargetMacOnly{MacAddress: m}
	}
	pair := func(m machinemodel.MAC, id string) machinemodel.MachineBootInterfaceTarget {
		return machinemodel.MachineBootInterfaceTargetPair{Interface: machinemodel.MachineBootInterface{MacAddress: m, InterfaceID: id}}
	}

	scout := []struct {
		name      string
		candidate machinemodel.MAC
		primary   bool
		stored    *machinemodel.MAC
		want      machinemodel.MachineBootInterfaceTarget
	}{
		{"matching non-primary candidate", desired, false, &desired, macOnly(desired)},
		{"matching primary candidate", desired, true, &desired, macOnly(desired)},
		{"different primary candidate", other, true, &desired, pair(other, interfaceID)},
		{"no stored target", other, false, nil, pair(other, interfaceID)},
	}
	for _, c := range scout {
		iface := &primifInterface{MAC: c.candidate, Primary: c.primary, BootInterfaceID: ptr(interfaceID)}
		if got := primifScoutBootTargetForInterface(iface, c.stored); got != c.want {
			t.Errorf("%s: got %#v, want %#v", c.name, got, c.want)
		}
	}

	normalize := []struct {
		name  string
		input *string
		want  machinemodel.MachineBootInterfaceTarget
	}{
		{"complete", ptr(interfaceID), pair(desired, interfaceID)},
		{"padded", ptr(" \tNIC.Slot.7-1-1\n "), pair(desired, interfaceID)},
		{"blank", ptr("\t\n"), macOnly(desired)},
		{"missing", nil, macOnly(desired)},
	}
	for _, c := range normalize {
		if got := primifBootTargetForInterface(desired, c.input); got != c.want {
			t.Errorf("%s: got %#v, want %#v", c.name, got, c.want)
		}
	}
}

// pci.rs: bdf ordering and parsing
func TestPrimIfBdfOrderingKey(t *testing.T) {
	key := func(bdf string) []uint32 {
		t.Helper()
		k, ok := primifBdfOrderingKey(bdf)
		if !ok {
			t.Fatalf("%q did not parse", bdf)
		}
		return k
	}
	if slices.Compare(key("0006:01:00.0"), key("0016:01:00.0")) >= 0 {
		t.Error("root 6 must sort before root 16")
	}
	if slices.Compare(key("0:2:0.0"), key("0:10:0.0")) >= 0 {
		t.Error("bus 2 must sort before bus 0x10")
	}
	if !slices.Equal(key(" 000A:000B:000C.07 "), key("a:b:c.7")) {
		t.Error("padding, case and surrounding whitespace must not matter")
	}
	if got := key("0000:02:00.0"); !slices.Equal(got, []uint32{0, 2}) {
		t.Errorf("trailing zeros must be removed: %v", got)
	}
	if got := key("0:0:0.0"); !slices.Equal(got, []uint32{0}) {
		t.Errorf("an all-zero BDF keeps one component: %v", got)
	}
	for _, bad := range []string{"", "0:2:0", "0:2:0.0/net", "10000:2:0.0", "0:100:0.0", "0:2:20.0", "0:2:0.8",
		"0:2:0.0.0", "0:0:2:0.0", "0:+2:0.0", "0:0x2:0.0", ":2:0.0", "Riser_Slot1"} {
		if _, ok := primifBdfOrderingKey(bad); ok {
			t.Errorf("%q must not parse", bad)
		}
	}
}

// comparison_requires_complete_unique_scout_bdf_mappings (scout_pci.rs).
func TestPrimIfCompare(t *testing.T) {
	hostID := primifTestID(t, machinemodel.MachineTypeHost)
	dpu := []machinemodel.DpuMachineID{
		{MachineID: primifTestID(t, machinemodel.MachineTypeDpu)},
		{MachineID: primifTestID(t, machinemodel.MachineTypeDpu)},
	}
	mac := func(index byte) machinemodel.MAC { return machinemodel.MAC{0x02, 0, 0, 0, 0, index} }
	admin := machinemodel.NetworkSegmentTypeAdmin
	eligible := func(m machinemodel.MAC, d machinemodel.DpuMachineID) machinemodel.MachineInterfaceSnapshot {
		return machinemodel.MachineInterfaceSnapshot{
			ID:                   machinemodel.UUID(fmt.Sprintf("00000000-0000-0000-0000-0000000000%02x", m[5])),
			MacAddress:           m,
			MachineID:            &hostID,
			AttachedDpuMachineID: &d,
			NetworkSegmentType:   &admin,
		}
	}
	integrated := func() machinemodel.MachineInterfaceSnapshot {
		return machinemodel.MachineInterfaceSnapshot{
			ID: "00000000-0000-0000-0000-000000000009", MacAddress: mac(9), MachineID: &hostID, NetworkSegmentType: &admin,
		}
	}
	report := func(m machinemodel.MAC, slot *string) primifReported { return primifReported{mac: m, slot: slot} }

	type fixture struct {
		interfaces []machinemodel.MachineInterfaceSnapshot
		reports    []primifReported
		desired    *machinemodel.MAC
	}
	cases := []struct {
		name   string
		change func(f *fixture)
		want   string // "" is None
		// wantCandidate is the MAC index of the candidate interface, 0 for none.
		wantCandidate byte
	}{
		{"fewer than two eligible interfaces are ignored", func(f *fixture) { f.interfaces = f.interfaces[:1] }, "", 0},
		{"variable-width numeric BDF 2 sorts before 10 without DEVPATH", func(f *fixture) {}, primifMatchesStored, 1},
		{"stored and report row order do not affect selection", func(f *fixture) {
			slices.Reverse(f.interfaces)
			slices.Reverse(f.reports)
		}, primifMatchesStored, 1},
		{"lower second BDF differs from the stored first interface", func(f *fixture) {
			f.reports = []primifReported{report(mac(1), ptr("0:10:0.0")), report(mac(2), ptr("0:2:0.0"))}
		}, primifDiffersFromStored, 2},
		{"lower domain sorts first", func(f *fixture) {
			f.reports = []primifReported{report(mac(1), ptr("1:0:0.0")), report(mac(2), ptr("0:ff:0.0"))}
			f.desired = ptr(mac(2))
		}, primifMatchesStored, 2},
		{"BDF comparison ignores case, padding, and surrounding whitespace", func(f *fixture) {
			f.reports = []primifReported{report(mac(1), ptr(" 0000:0A:00.0 ")), report(mac(2), ptr("0:b:0.0"))}
		}, primifMatchesStored, 1},
		{"arbitrary PCI slot values are not valid BDFs", func(f *fixture) { f.reports[0].slot = ptr("Riser_Slot1") }, primifMissingData, 0},
		{"report row is missing", func(f *fixture) { f.reports = f.reports[1:] }, primifMissingData, 0},
		{"PCI BDF is missing", func(f *fixture) { f.reports[0].slot = nil }, primifMissingData, 0},
		{"blank PCI BDF is missing data", func(f *fixture) { f.reports[0].slot = ptr(" \t") }, primifMissingData, 0},
		{"duplicate report row causes an identifier collision", func(f *fixture) {
			f.reports = append([]primifReported{f.reports[0]}, f.reports...)
		}, primifIdentifierCollision, 0},
		{"numeric-equivalent BDFs cause an identifier collision", func(f *fixture) { f.reports[1].slot = ptr("0000:0002:00.00") }, primifIdentifierCollision, 0},
		{"duplicate eligible MAC causes an identifier collision", func(f *fixture) { f.interfaces[1] = eligible(mac(1), dpu[1]) }, primifIdentifierCollision, 0},
		{"duplicate eligible DPU identity causes an identifier collision", func(f *fixture) { f.interfaces[1] = eligible(mac(2), dpu[0]) }, primifIdentifierCollision, 0},
		{"stored target is missing", func(f *fixture) { f.desired = nil }, primifMissingData, 0},
		{"unknown stored target is missing data", func(f *fixture) { f.desired = ptr(mac(9)) }, primifMissingData, 0},
		{"integrated interface is excluded from DPU ordering", func(f *fixture) {
			f.interfaces = append(f.interfaces, integrated())
			f.reports = append(f.reports, report(mac(9), ptr("0000:01:00.0")))
		}, primifMatchesStored, 1},
		{"integrated boot interface needs no DPU comparison", func(f *fixture) {
			f.interfaces = append(f.interfaces, integrated())
			f.reports = append(f.reports, report(mac(9), ptr("0000:01:00.0")))
			f.desired = ptr(mac(9))
		}, "", 0},
		{"integrated boot interface is ignored before scout PCI BDFs are checked", func(f *fixture) {
			f.interfaces = append(f.interfaces, integrated())
			f.reports[0].slot = nil
			f.desired = ptr(mac(9))
		}, "", 0},
		{"extra report rows are ignored", func(f *fixture) { f.reports = append(f.reports, report(mac(9), nil)) }, primifMatchesStored, 1},
	}
	for _, c := range cases {
		f := fixture{
			interfaces: []machinemodel.MachineInterfaceSnapshot{eligible(mac(1), dpu[0]), eligible(mac(2), dpu[1])},
			reports:    []primifReported{report(mac(1), ptr("0:2:0.0")), report(mac(2), ptr("0:10:0.0"))},
			desired:    ptr(mac(1)),
		}
		c.change(&f)
		machine := &machinemodel.Machine{ID: hostID}
		machine.Row.Interfaces = f.interfaces
		if f.desired != nil {
			machine.DesiredBootInterface = &configversion.Versioned[machinemodel.MachineBootInterfaceTarget]{
				Value: machinemodel.MachineBootInterfaceTargetMacOnly{MacAddress: *f.desired}, Version: configversion.New(20),
			}
		}
		comparison := primifCompare(f.reports, machine)
		got := ""
		if comparison != nil {
			got = comparison.comparison
		}
		if got != c.want {
			t.Errorf("%s: comparison %q, want %q", c.name, got, c.want)
			continue
		}
		if comparison == nil {
			continue
		}
		id, ok := comparison.candidateInterfaceID()
		wantID := fmt.Sprintf("00000000-0000-0000-0000-0000000000%02x", c.wantCandidate)
		if ok != (c.wantCandidate != 0) || (ok && id != wantID) {
			t.Errorf("%s: candidate %q (%v), want MAC index %d", c.name, id, ok, c.wantCandidate)
		}
	}
}

// The serde shape of model::hardware_info::NetworkInterface.
func TestPrimIfReportedInterfaces(t *testing.T) {
	info := &explorermodel.HardwareInfo{NetworkInterfaces: []json.RawMessage{
		json.RawMessage(`{"mac_address":"02:60:AA:BB:CC:01","pci_properties":{"vendor":"0x15b3","device":"0xa2dc","path":"/devices/pci0000:00/0000:02:00.0/net/dpu0","numa_node":0,"description":null,"slot":"0000:02:00.0","device_id":"0xa2dc"}}`),
		json.RawMessage(`{"mac_address":"02:60:aa:bb:cc:02","pci_properties":{"vendor":"","device":"","path":"","numa_node":0,"description":"x","slot":null}}`),
		json.RawMessage(`{"mac_address":"02:60:AA:BB:CC:03"}`),
	}}
	got, err := primifReportedInterfaces(info)
	if err != nil {
		t.Fatal(err)
	}
	want := []primifReported{
		{mac: primifTestMAC(t, "02:60:AA:BB:CC:01"), slot: ptr("0000:02:00.0")},
		{mac: primifTestMAC(t, "02:60:AA:BB:CC:02")},
		{mac: primifTestMAC(t, "02:60:AA:BB:CC:03")},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if got, err := primifReportedInterfaces(nil); err != nil || len(got) != 0 {
		t.Errorf("nil hardware info: %v, %v", got, err)
	}
	if _, err := primifReportedInterfaces(&explorermodel.HardwareInfo{NetworkInterfaces: []json.RawMessage{json.RawMessage(`{"mac_address":"nope"}`)}}); err == nil {
		t.Error("an unparsable MAC must be an error")
	}
}

// --- database fixtures -----------------------------------------------------------

var (
	primifTestSegmentOnce sync.Once
	primifTestSegment     dhcpTestSegment
	primifTestCounter     atomic.Int32
)

// primifTestAdminSegment is the one admin segment these tests put host
// interfaces on.
func primifTestAdminSegment(t *testing.T, s *Server) dhcpTestSegment {
	t.Helper()
	primifTestSegmentOnce.Do(func() {
		primifTestSegment = newDhcpTestSegment(t, s, "primiftest-admin", "admin", "10.88.1.0/24", "10.88.1.1", "dynamic")
	})
	if primifTestSegment.ID == "" {
		t.Fatal("the primiftest-admin segment was not created")
	}
	return primifTestSegment
}

type primifTestHostOptions struct {
	state machinemodel.ManagedHostState // default Ready
	// source is the stored selection source; "" stores no desired boot interface row.
	source machinemodel.BootInterfaceSelectionSource
	// desiredIndex is the interface whose MAC is the desired boot interface (default 0, the primary).
	desiredIndex int
	// desiredInterfaceID is the stored Redfish id; "" stores a MAC-only target.
	desiredInterfaceID string
	// unverified leaves the desired generation pending (verified_version NULL).
	unverified bool
	// dpuCount is the number of DPU-backed admin interfaces (default 2).
	dpuCount int
	// integratedPrimary adds an admin interface without a DPU and makes it the primary.
	integratedPrimary bool
}

type primifTestHost struct {
	id          machinemodel.HostMachineID
	dpus        []machinemodel.MachineID
	interfaceID []string // DPU-backed admin interfaces; [0] is the primary unless integratedPrimary
	mac         []string
	address     string // the admin address the primary holds
	integrated  string // interface id of the integrated primary, if any
}

func primifTestExec(t *testing.T, s *Server, query string, args ...any) {
	t.Helper()
	if _, err := s.db.ExecContext(context.Background(), query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func primifTestNewHost(t *testing.T, s *Server, o primifTestHostOptions) primifTestHost {
	t.Helper()
	ctx := context.Background()
	seg := primifTestAdminSegment(t, s)
	n := int(primifTestCounter.Add(1))
	if o.state == nil {
		o.state = machinemodel.ManagedHostStateReady{}
	}
	if o.dpuCount == 0 {
		o.dpuCount = 2
	}
	h := primifTestHost{id: machinemodel.HostMachineID{MachineID: primifTestID(t, machinemodel.MachineTypeHost)}}
	if _, err := machinedb.Create(ctx, s.db, nil, h.id.MachineID, o.state, nil, machinemodel.CurrentStateModelVersion); err != nil {
		t.Fatal(err)
	}
	h.address = fmt.Sprintf("10.88.1.%d", 10+n)
	insertInterface := func(mac string, dpu any, primary bool, bootID any, hostname string) string {
		var id string
		if err := s.db.QueryRowContext(ctx,
			`INSERT INTO machine_interfaces (segment_id, mac_address, hostname, domain_id, primary_interface, machine_id, attached_dpu_machine_id, association_type, boot_interface_id)
			 VALUES ($1, $2::macaddr, $3, $4, $5, $6, $7, 'Machine', $8) RETURNING id`,
			seg.ID, mac, hostname, seg.DomainID, primary, h.id.String(), dpu, bootID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	for i := 0; i < o.dpuCount; i++ {
		dpuID := primifTestID(t, machinemodel.MachineTypeDpu)
		if _, err := machinedb.Create(ctx, s.db, nil, dpuID, o.state, nil, machinemodel.CurrentStateModelVersion); err != nil {
			t.Fatal(err)
		}
		h.dpus = append(h.dpus, dpuID)
		mac := fmt.Sprintf("02:60:00:%02X:00:%02X", n, i+1)
		primary := i == 0 && !o.integratedPrimary
		hostname := fmt.Sprintf("primif-%d-%d", n, i)
		if primary {
			hostname = strings.ReplaceAll(h.address, ".", "-")
		}
		id := insertInterface(mac, dpuID.String(), primary, fmt.Sprintf("NIC.Slot.%d-1-1", i+1), hostname)
		if primary {
			primifTestExec(t, s, `INSERT INTO machine_interface_addresses (interface_id, address) VALUES ($1, $2::inet)`, id, h.address)
		}
		h.interfaceID = append(h.interfaceID, id)
		h.mac = append(h.mac, mac)
	}
	if o.integratedPrimary {
		mac := fmt.Sprintf("02:60:00:%02X:00:09", n)
		h.integrated = insertInterface(mac, nil, true, nil, strings.ReplaceAll(h.address, ".", "-"))
		primifTestExec(t, s, `INSERT INTO machine_interface_addresses (interface_id, address) VALUES ($1, $2::inet)`, h.integrated, h.address)
	}
	if o.source != "" {
		var interfaceID, verified any
		if o.desiredInterfaceID != "" {
			interfaceID = o.desiredInterfaceID
		}
		version := configversion.Initial()
		if !o.unverified {
			verified = version
		}
		source := primifTestSnake(string(o.source))
		primifTestExec(t, s, `INSERT INTO machine_boot_interfaces
			(machine_id, desired_mac_address, desired_interface_id, desired_version, verified_version, observed_at, assumed, selection_source, selection_updated_at)
			VALUES ($1, $2::macaddr, $3, $4, $5::varchar, CASE WHEN $5::varchar IS NOT NULL THEN now() END, false,
			        $6::boot_interface_selection_source, TIMESTAMPTZ '2024-07-24 00:00:00+00')`,
			h.id.String(), h.mac[o.desiredIndex], interfaceID, version, verified, source)
	}
	return h
}

// primifTestSnake renders a PascalCase enum name the way sqlx
// rename_all = "snake_case" does.
func primifTestSnake(name string) string {
	var b strings.Builder
	for i, c := range name {
		if c >= 'A' && c <= 'Z' && i > 0 {
			b.WriteByte('_')
		}
		b.WriteRune(c)
	}
	return strings.ToLower(b.String())
}

// primifTestReport is the test's scout_pci_report: every DPU-backed interface
// of the host with a PCI slot, the winner on the lowest bus.
func primifTestReport(h primifTestHost, winner int) *explorermodel.HardwareInfo {
	info := &explorermodel.HardwareInfo{}
	for i, mac := range h.mac {
		bus := 10 + i
		if i == winner {
			bus = 2
		}
		info.NetworkInterfaces = append(info.NetworkInterfaces, json.RawMessage(fmt.Sprintf(
			`{"mac_address":%q,"pci_properties":{"vendor":"0x15b3","device":"0xa2dc","path":"/devices/pci0000:00/0000:%02x:00.0/net/dpu%d","numa_node":0,"description":"DPU-backed host interface","slot":"0000:%02x:00.0"}}`,
			mac, bus, i, bus)))
	}
	return info
}

// primifTestState is what the Rust tests' ScoutPciSelectionState compares,
// plus the versions and the rows of every interface.
type primifTestState struct {
	Interfaces           string // "<mac> primary=<bool> addresses=<list>" per interface, by MAC
	NetworkConfig        string
	NetworkConfigVersion string
	DpuNetworkVersions   string
	MachineVersion       string
	ControllerState      string
	ControllerQueued     bool
	DesiredMAC           sql.NullString
	DesiredInterfaceID   sql.NullString
	DesiredVersion       sql.NullString
	VerifiedVersion      sql.NullString
	SelectionSource      sql.NullString
	SelectionUpdatedAt   sql.NullString
}

func primifTestLoadState(t *testing.T, s *Server, h primifTestHost) primifTestState {
	t.Helper()
	ctx := context.Background()
	var st primifTestState
	if err := s.db.QueryRowContext(ctx, `
		SELECT (SELECT string_agg(i.mac_address::text || ' primary=' || i.primary_interface::text || ' addresses=' ||
		                COALESCE((SELECT string_agg(host(a.address), ',' ORDER BY a.address) FROM machine_interface_addresses a WHERE a.interface_id = i.id), ''),
		                '; ' ORDER BY i.mac_address)
		        FROM machine_interfaces i WHERE i.machine_id = machine.id),
		       machine.network_config::text, machine.network_config_version, machine.version,
		       machine.controller_state::text,
		       EXISTS (SELECT 1 FROM machine_state_controller_queued_objects queued WHERE queued.object_id = machine.id::text),
		       boot_interface.desired_mac_address::text, boot_interface.desired_interface_id, boot_interface.desired_version,
		       boot_interface.verified_version, boot_interface.selection_source::text, boot_interface.selection_updated_at::text
		FROM machines machine
		LEFT JOIN machine_boot_interfaces boot_interface ON boot_interface.machine_id = machine.id
		WHERE machine.id = $1`, h.id.String()).Scan(
		&st.Interfaces, &st.NetworkConfig, &st.NetworkConfigVersion, &st.MachineVersion, &st.ControllerState, &st.ControllerQueued,
		&st.DesiredMAC, &st.DesiredInterfaceID, &st.DesiredVersion, &st.VerifiedVersion, &st.SelectionSource, &st.SelectionUpdatedAt); err != nil {
		t.Fatal(err)
	}
	var versions []string
	for _, dpu := range h.dpus {
		var v string
		if err := s.db.QueryRowContext(ctx, `SELECT network_config_version FROM machines WHERE id = $1`, dpu.String()).Scan(&v); err != nil {
			t.Fatal(err)
		}
		versions = append(versions, v)
	}
	st.DpuNetworkVersions = strings.Join(versions, ",")
	return st
}

func primifTestVersionNr(t *testing.T, version string) uint64 {
	t.Helper()
	v, err := configversion.Parse(version)
	if err != nil {
		t.Fatalf("%q: %v", version, err)
	}
	return v.VersionNr()
}

// primifTestInterfaces renders the expected Interfaces column: the primary
// index holds the host's admin address.
func primifTestInterfaces(h primifTestHost, primary int) string {
	var rows []string
	for i, mac := range h.mac {
		address := ""
		if i == primary {
			address = h.address
		}
		rows = append(rows, fmt.Sprintf("%s primary=%v addresses=%s", strings.ToLower(mac), i == primary, address))
	}
	return strings.Join(rows, "; ")
}

func primifTestRun(t *testing.T, s *Server, h primifTestHost, report *explorermodel.HardwareInfo) bool {
	t.Helper()
	needed, err := s.primifUpdateFromScout(context.Background(), true, h.id, report)
	if err != nil {
		t.Fatal(err)
	}
	return needed
}

// --- update_primary_interface_from_scout on a real database ----------------------

// test_scout_pci_default_off_observes_fallback_selection: with the default
// config the differing report changes nothing, through the entry point.
func TestPrimIfDefaultOffChangesNothing(t *testing.T) {
	s := newTestServer(t)
	h := primifTestNewHost(t, s, primifTestHostOptions{source: machinemodel.BootInterfaceSelectionSourceRedfishChassisID, desiredInterfaceID: "NIC.Slot.1-1-1"})
	if primifCorrectionEnabled(s.cfg) {
		t.Fatal("scout_boot_interface_correction_enabled must default to false")
	}
	before := primifTestLoadState(t, s, h)
	if before.Interfaces != primifTestInterfaces(h, 0) {
		t.Fatalf("fixture interfaces: %s", before.Interfaces)
	}
	needed, err := s.updatePrimaryInterfaceFromScout(context.Background(), h.id, primifTestReport(h, 1))
	if err != nil || needed {
		t.Fatalf("got %v, %v", needed, err)
	}
	if after := primifTestLoadState(t, s, h); after != before {
		t.Errorf("disabled reconciliation changed the host:\n before %+v\n after  %+v", before, after)
	}
}

func TestPrimIfUnknownMachine(t *testing.T) {
	s := newTestServer(t)
	id := machinemodel.HostMachineID{MachineID: primifTestID(t, machinemodel.MachineTypeHost)}
	_, err := s.primifUpdateFromScout(context.Background(), true, id, &explorermodel.HardwareInfo{})
	wantStatus(t, err, codes.NotFound, "Machine not found: "+id.String())
	_, err = s.updatePrimaryInterfaceFromScout(context.Background(), id, nil)
	wantStatus(t, err, codes.NotFound, "Machine not found: "+id.String())
}

// test_scout_pci_same_target_updates_only_source: a matching comparison
// records scout as the source without replacing the stored Redfish pair.
func TestPrimIfSameTargetUpdatesOnlySource(t *testing.T) {
	s := newTestServer(t)
	h := primifTestNewHost(t, s, primifTestHostOptions{source: machinemodel.BootInterfaceSelectionSourceRedfishSerialNumber, desiredInterfaceID: "NIC.Slot.1-1-1"})
	// The interface row carries newer Redfish identity than the stored desired pair.
	primifTestExec(t, s, `UPDATE machine_interfaces SET boot_interface_id = 'NIC.Slot.99-1-1' WHERE id = $1`, h.interfaceID[0])
	before := primifTestLoadState(t, s, h)

	if primifTestRun(t, s, h, primifTestReport(h, 0)) {
		t.Error("a matching comparison must not ask for reconciliation")
	}
	after := primifTestLoadState(t, s, h)
	if after.SelectionSource.String != "scout_report_pci" {
		t.Errorf("selection_source = %q", after.SelectionSource.String)
	}
	if after.SelectionUpdatedAt.String <= before.SelectionUpdatedAt.String || after.SelectionUpdatedAt.String == "" {
		t.Errorf("selection_updated_at %q did not advance from %q", after.SelectionUpdatedAt.String, before.SelectionUpdatedAt.String)
	}
	if got, want := primifTestVersionNr(t, after.MachineVersion), primifTestVersionNr(t, before.MachineVersion)+1; got != want {
		t.Errorf("machines.version nr = %d, want %d", got, want)
	}
	expected := before
	expected.SelectionSource, expected.SelectionUpdatedAt, expected.MachineVersion = after.SelectionSource, after.SelectionUpdatedAt, after.MachineVersion
	if after != expected {
		t.Errorf("a matching comparison must preserve the target, generations and network config:\n before %+v\n after  %+v", before, after)
	}

	// The selection is now scout's own and is no longer replaceable.
	if primifTestRun(t, s, h, primifTestReport(h, 1)) {
		t.Error("a ScoutReportPci selection must not be replaced")
	}
	if again := primifTestLoadState(t, s, h); again != after {
		t.Errorf("a ScoutReportPci selection changed:\n before %+v\n after  %+v", after, again)
	}
}

// test_scout_pci_different_target_updates_ready_host_and_queues_controller,
// less the enqueue, which the caller does: a different complete scout
// candidate moves the primary flag, the admin address, the network config
// version of the whole group and the desired boot interface.
func TestPrimIfDifferentTargetMovesPrimary(t *testing.T) {
	s := newTestServer(t)
	cases := []struct {
		name  string
		state machinemodel.ManagedHostState
		opts  primifTestHostOptions
	}{
		{"ready, chassis id, verified pair", machinemodel.ManagedHostStateReady{},
			primifTestHostOptions{source: machinemodel.BootInterfaceSelectionSourceRedfishChassisID, desiredInterfaceID: "NIC.Slot.1-1-1"}},
		{"host init discovered, serial number, pending mac only", machinemodel.ManagedHostStateHostInit{MachineState: machinemodel.MachineStateDiscovered{}},
			primifTestHostOptions{source: machinemodel.BootInterfaceSelectionSourceRedfishSerialNumber, unverified: true}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.opts.state = c.state
			h := primifTestNewHost(t, s, c.opts)
			before := primifTestLoadState(t, s, h)
			if before.Interfaces != primifTestInterfaces(h, 0) {
				t.Fatalf("fixture interfaces: %s", before.Interfaces)
			}

			if !primifTestRun(t, s, h, primifTestReport(h, 1)) {
				t.Error("moving the primary interface must ask for reconciliation")
			}
			after := primifTestLoadState(t, s, h)
			if after.Interfaces != primifTestInterfaces(h, 1) {
				t.Errorf("interfaces = %s, want %s", after.Interfaces, primifTestInterfaces(h, 1))
			}
			if after.DesiredMAC.String != strings.ToLower(h.mac[1]) || after.DesiredInterfaceID.String != "NIC.Slot.2-1-1" {
				t.Errorf("desired target = %q / %q", after.DesiredMAC.String, after.DesiredInterfaceID.String)
			}
			if got, want := primifTestVersionNr(t, after.DesiredVersion.String), primifTestVersionNr(t, before.DesiredVersion.String)+1; got != want {
				t.Errorf("desired_version nr = %d, want %d", got, want)
			}
			if after.VerifiedVersion != before.VerifiedVersion {
				t.Errorf("verified_version changed from %v to %v", before.VerifiedVersion, after.VerifiedVersion)
			}
			if after.SelectionSource.String != "scout_report_pci" || after.SelectionUpdatedAt.String <= before.SelectionUpdatedAt.String {
				t.Errorf("selection = %q at %q", after.SelectionSource.String, after.SelectionUpdatedAt.String)
			}
			if got, want := primifTestVersionNr(t, after.NetworkConfigVersion), primifTestVersionNr(t, before.NetworkConfigVersion)+1; got != want {
				t.Errorf("network_config_version nr = %d, want %d", got, want)
			}
			if after.NetworkConfig != before.NetworkConfig {
				t.Errorf("network_config changed from %s to %s", before.NetworkConfig, after.NetworkConfig)
			}
			if want := after.NetworkConfigVersion + "," + after.NetworkConfigVersion; after.DpuNetworkVersions != want {
				t.Errorf("DPU network_config_version = %s, want the host's %s on both", after.DpuNetworkVersions, want)
			}
			if got, want := primifTestVersionNr(t, after.MachineVersion), primifTestVersionNr(t, before.MachineVersion)+1; got != want {
				t.Errorf("machines.version nr = %d, want %d", got, want)
			}
			if after.ControllerState != before.ControllerState || after.ControllerQueued {
				t.Errorf("controller state %s queued %v", after.ControllerState, after.ControllerQueued)
			}

			// The machine snapshot agrees with the rows.
			machine, err := machinedb.FindOne(context.Background(), s.db, h.id.MachineID, machinedb.MachineSearchConfig{})
			if err != nil || machine == nil {
				t.Fatal(err)
			}
			if machine.BootInterfaceSelection == nil || machine.BootInterfaceSelection.Source != machinemodel.BootInterfaceSelectionSourceScoutReportPci {
				t.Errorf("snapshot selection = %+v", machine.BootInterfaceSelection)
			}
			if _, pending := machine.PendingBootInterfaceConfigVersion(); !pending {
				t.Error("the new desired generation must be pending")
			}
		})
	}
}

// The primary flag is on the other interface than the stored target and the
// scout candidate is the stored target: only the flag moves. A verified
// generation is reopened (force_set keeps the stored pair); a pending one is
// reused and only its source changes.
func TestPrimIfPrimaryMovesToStoredTarget(t *testing.T) {
	s := newTestServer(t)
	for _, unverified := range []bool{false, true} {
		t.Run(fmt.Sprintf("unverified=%v", unverified), func(t *testing.T) {
			h := primifTestNewHost(t, s, primifTestHostOptions{
				source: machinemodel.BootInterfaceSelectionSourceRedfishChassisID, desiredIndex: 1,
				desiredInterfaceID: "NIC.Slot.77-1-1", unverified: unverified,
			})
			before := primifTestLoadState(t, s, h)
			if !primifTestRun(t, s, h, primifTestReport(h, 1)) {
				t.Error("moving the primary interface must ask for reconciliation")
			}
			after := primifTestLoadState(t, s, h)
			if after.Interfaces != primifTestInterfaces(h, 1) {
				t.Errorf("interfaces = %s, want %s", after.Interfaces, primifTestInterfaces(h, 1))
			}
			if after.DesiredMAC != before.DesiredMAC || after.DesiredInterfaceID.String != "NIC.Slot.77-1-1" {
				t.Errorf("the stored pair must be kept: %q / %q", after.DesiredMAC.String, after.DesiredInterfaceID.String)
			}
			wantDesired := primifTestVersionNr(t, before.DesiredVersion.String)
			if !unverified {
				wantDesired++
			}
			if got := primifTestVersionNr(t, after.DesiredVersion.String); got != wantDesired {
				t.Errorf("desired_version nr = %d, want %d", got, wantDesired)
			}
			if after.VerifiedVersion != before.VerifiedVersion {
				t.Errorf("verified_version changed from %v to %v", before.VerifiedVersion, after.VerifiedVersion)
			}
			if after.SelectionSource.String != "scout_report_pci" || after.SelectionUpdatedAt.String <= before.SelectionUpdatedAt.String {
				t.Errorf("selection = %q at %q", after.SelectionSource.String, after.SelectionUpdatedAt.String)
			}
			if got, want := primifTestVersionNr(t, after.NetworkConfigVersion), primifTestVersionNr(t, before.NetworkConfigVersion)+1; got != want {
				t.Errorf("network_config_version nr = %d, want %d", got, want)
			}
			if got, want := primifTestVersionNr(t, after.MachineVersion), primifTestVersionNr(t, before.MachineVersion)+1; got != want {
				t.Errorf("machines.version nr = %d, want %d", got, want)
			}
		})
	}
}

// Everything scout must leave alone: with reconciliation enabled and a
// report whose PCI order names the other interface, nothing is written.
func TestPrimIfLeavesProtectedHostsUnchanged(t *testing.T) {
	s := newTestServer(t)
	chassis := machinemodel.BootInterfaceSelectionSourceRedfishChassisID
	cases := []struct {
		name   string
		opts   primifTestHostOptions
		setup  func(t *testing.T, h primifTestHost)
		report func(h primifTestHost) *explorermodel.HardwareInfo
	}{
		{name: "ineligible state", opts: primifTestHostOptions{source: chassis,
			state: machinemodel.ManagedHostStateHostInit{MachineState: machinemodel.MachineStateInit{}}}},
		{name: "operator selection", opts: primifTestHostOptions{source: machinemodel.BootInterfaceSelectionSourceOperator}},
		{name: "expected machine selection", opts: primifTestHostOptions{source: machinemodel.BootInterfaceSelectionSourceExpectedMachine}},
		{name: "redfish uefi pci selection", opts: primifTestHostOptions{source: machinemodel.BootInterfaceSelectionSourceRedfishUefiPci}},
		{name: "scout report pci selection", opts: primifTestHostOptions{source: machinemodel.BootInterfaceSelectionSourceScoutReportPci}},
		{name: "legacy unknown selection", opts: primifTestHostOptions{source: machinemodel.BootInterfaceSelectionSourceLegacyUnknown}},
		{name: "no stored selection", opts: primifTestHostOptions{}},
		{name: "integrated primary is not replaceable", opts: primifTestHostOptions{source: chassis, integratedPrimary: true}},
		{name: "host with an instance", opts: primifTestHostOptions{source: chassis}, setup: func(t *testing.T, h primifTestHost) {
			primifTestExec(t, s, `INSERT INTO instances (machine_id) VALUES ($1)`, h.id.String())
		}},
		{name: "primary interface already predicted", opts: primifTestHostOptions{source: chassis}, setup: func(t *testing.T, h primifTestHost) {
			primifTestExec(t, s, `INSERT INTO predicted_machine_interfaces (machine_id, mac_address, expected_network_segment_type, primary_interface)
				VALUES ($1, '02:60:FF:00:00:01'::macaddr, 'admin', true)`, h.id.String())
		}},
		{name: "single DPU host", opts: primifTestHostOptions{source: chassis, dpuCount: 1}, report: func(h primifTestHost) *explorermodel.HardwareInfo {
			return primifTestReport(h, 0)
		}},
		{name: "hardware info without the host's interfaces", opts: primifTestHostOptions{source: chassis}, report: func(h primifTestHost) *explorermodel.HardwareInfo {
			return &explorermodel.HardwareInfo{NetworkInterfaces: []json.RawMessage{
				json.RawMessage(`{"mac_address":"02:60:FE:00:00:01","pci_properties":{"vendor":"","device":"","path":"","numa_node":0,"description":null,"slot":"0000:01:00.0"}}`)}}
		}},
		{name: "hardware info without one interface", opts: primifTestHostOptions{source: chassis}, report: func(h primifTestHost) *explorermodel.HardwareInfo {
			info := primifTestReport(h, 1)
			info.NetworkInterfaces = info.NetworkInterfaces[1:]
			return info
		}},
		{name: "hardware info without pci properties", opts: primifTestHostOptions{source: chassis}, report: func(h primifTestHost) *explorermodel.HardwareInfo {
			info := &explorermodel.HardwareInfo{}
			for _, mac := range h.mac {
				info.NetworkInterfaces = append(info.NetworkInterfaces, json.RawMessage(fmt.Sprintf(`{"mac_address":%q}`, mac)))
			}
			return info
		}},
		{name: "no hardware info", opts: primifTestHostOptions{source: chassis}, report: func(primifTestHost) *explorermodel.HardwareInfo { return nil }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := primifTestNewHost(t, s, c.opts)
			if c.setup != nil {
				c.setup(t, h)
			}
			report := primifTestReport(h, 1)
			if c.report != nil {
				report = c.report(h)
			}
			before := primifTestLoadState(t, s, h)
			if primifTestRun(t, s, h, report) {
				t.Error("reconciliation must not be needed")
			}
			if after := primifTestLoadState(t, s, h); after != before {
				t.Errorf("the host changed:\n before %+v\n after  %+v", before, after)
			}
		})
	}
}

// The checks under the locks: a host that becomes protected between the
// unlocked comparison and the locked one is left alone. Driven through
// select_primary_interface_from_scout in a transaction that holds the locks.
func TestPrimIfSelectFromScoutUnderLocks(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	h := primifTestNewHost(t, s, primifTestHostOptions{source: machinemodel.BootInterfaceSelectionSourceRedfishChassisID, desiredInterfaceID: "NIC.Slot.1-1-1"})
	reported, err := primifReportedInterfaces(primifTestReport(h, 1))
	if err != nil {
		t.Fatal(err)
	}
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		if err := primifLockAllAdminSegments(ctx, tx); err != nil {
			return err
		}
		snapshots, err := primifFindByMachineIDForUpdate(ctx, tx, h.id.String())
		if err != nil {
			return err
		}
		if len(snapshots) != 2 || !slices.IsSortedFunc(snapshots, func(a, b primifInterface) int { return strings.Compare(a.ID, b.ID) }) {
			t.Errorf("locked snapshots = %+v", snapshots)
		}
		desired, err := machinedb.LockDesiredBootInterface(ctx, tx, h.id)
		if err != nil {
			return err
		}
		wantTarget := machinemodel.MachineBootInterfaceTargetPair{Interface: machinemodel.MachineBootInterface{
			MacAddress: primifTestMAC(t, h.mac[0]), InterfaceID: "NIC.Slot.1-1-1"}}
		if desired == nil || desired.Value != machinemodel.MachineBootInterfaceTarget(wantTarget) {
			t.Errorf("locked desired target = %+v", desired)
		}
		machine, err := machinedb.FindOne(ctx, tx, h.id.MachineID, machinedb.MachineSearchConfig{})
		if err != nil {
			return err
		}
		candidate, target, err := primifSelectFromScout(ctx, tx, h.id, reported, machine, snapshots)
		if err != nil {
			return err
		}
		wantNew := machinemodel.MachineBootInterfaceTargetPair{Interface: machinemodel.MachineBootInterface{
			MacAddress: primifTestMAC(t, h.mac[1]), InterfaceID: "NIC.Slot.2-1-1"}}
		if candidate == nil || candidate.ID != h.interfaceID[1] || target != machinemodel.MachineBootInterfaceTarget(wantNew) {
			t.Errorf("selection = %+v, %+v", candidate, target)
		}

		// The locked interface rows no longer allow it: the current primary lost its DPU.
		integrated := slices.Clone(snapshots)
		for i := range integrated {
			if integrated[i].Primary {
				integrated[i].AttachedDpuID = nil
			}
		}
		if candidate, _, err := primifSelectFromScout(ctx, tx, h.id, reported, machine, integrated); err != nil || candidate != nil {
			t.Errorf("integrated locked primary: %+v, %v", candidate, err)
		}
		// The locked interface rows lost the candidate.
		_, _, err = primifSelectFromScout(ctx, tx, h.id, reported, machine, snapshots[:0])
		wantStatus(t, err, codes.Internal, fmt.Sprintf("internal error: scout selected interface %s on host %s, but the locked interface does not exist", h.interfaceID[1], h.id))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// machine_desired_boot_interface.rs: lock, set and force_set on rows.
func TestPrimIfDesiredBootInterfaceWrites(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	h := primifTestNewHost(t, s, primifTestHostOptions{})
	macA, macB := primifTestMAC(t, h.mac[0]), primifTestMAC(t, h.mac[1])
	macOnly := func(m machinemodel.MAC) machinemodel.MachineBootInterfaceTarget {
		return machinemodel.MachineBootInterfaceTargetMacOnly{MacAddress: m}
	}
	pair := func(m machinemodel.MAC, id string) machinemodel.MachineBootInterfaceTarget {
		return machinemodel.MachineBootInterfaceTargetPair{Interface: machinemodel.MachineBootInterface{MacAddress: m, InterfaceID: id}}
	}
	operator, scout := machinemodel.BootInterfaceSelectionSourceOperator, machinemodel.BootInterfaceSelectionSourceScoutReportPci
	write := func(force bool, target machinemodel.MachineBootInterfaceTarget, source machinemodel.BootInterfaceSelectionSource) (machinedb.SetDesiredBootInterfaceOutcome, error) {
		var outcome machinedb.SetDesiredBootInterfaceOutcome
		err := s.inTx(ctx, func(tx *sql.Tx) (err error) {
			if force {
				outcome, err = machinedb.ForceSetDesiredBootInterface(ctx, tx, h.id, target, source)
			} else {
				outcome, err = machinedb.SetDesiredBootInterface(ctx, tx, h.id, target, source)
			}
			return err
		})
		return outcome, err
	}
	type row struct {
		mac, id, source string
		desired         uint64
		machine         uint64
		verified        bool
	}
	load := func() row {
		st := primifTestLoadState(t, s, h)
		r := row{mac: st.DesiredMAC.String, id: st.DesiredInterfaceID.String, source: st.SelectionSource.String,
			machine: primifTestVersionNr(t, st.MachineVersion), verified: st.VerifiedVersion.Valid}
		if st.DesiredVersion.Valid {
			r.desired = primifTestVersionNr(t, st.DesiredVersion.String)
		}
		return r
	}
	a, b := strings.ToLower(h.mac[0]), strings.ToLower(h.mac[1])
	base := load().machine

	// Nothing stored yet.
	if err := s.inTx(ctx, func(tx *sql.Tx) error {
		desired, err := machinedb.LockDesiredBootInterface(ctx, tx, h.id)
		if desired != nil {
			t.Errorf("uninitialized desired target = %+v", desired)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}

	steps := []struct {
		name        string
		force       bool
		target      machinemodel.MachineBootInterfaceTarget
		source      machinemodel.BootInterfaceSelectionSource
		wantChanged bool
		want        row
	}{
		{"first set inserts the row", false, pair(macA, "NIC.Slot.1-1-1"), operator, true, row{a, "NIC.Slot.1-1-1", "operator", 1, base + 1, false}},
		{"repeating the target and source changes nothing", false, pair(macA, "NIC.Slot.1-1-1"), operator, false, row{a, "NIC.Slot.1-1-1", "operator", 1, base + 1, false}},
		{"the same MAC alone keeps the pair", false, macOnly(macA), operator, false, row{a, "NIC.Slot.1-1-1", "operator", 1, base + 1, false}},
		{"a new source for the same target updates only the selection", false, macOnly(macA), scout, false, row{a, "NIC.Slot.1-1-1", "scout_report_pci", 1, base + 2, false}},
		{"force_set opens a generation and keeps the pair", true, macOnly(macA), scout, true, row{a, "NIC.Slot.1-1-1", "scout_report_pci", 2, base + 3, false}},
		{"a different MAC opens a generation", false, macOnly(macB), operator, true, row{b, "", "operator", 3, base + 4, false}},
		{"a new interface id for the MAC opens a generation", false, pair(macB, "NIC.Slot.2-1-1"), operator, true, row{b, "NIC.Slot.2-1-1", "operator", 4, base + 5, false}},
	}
	for _, step := range steps {
		outcome, err := write(step.force, step.target, step.source)
		if err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		got := load()
		if outcome.DesiredChanged != step.wantChanged || got != step.want {
			t.Errorf("%s: changed %v, row %+v; want %v, %+v", step.name, outcome.DesiredChanged, got, step.wantChanged, step.want)
		}
		if outcome.Desired.Version.VersionNr() != got.desired {
			t.Errorf("%s: returned version %d, stored %d", step.name, outcome.Desired.Version.VersionNr(), got.desired)
		}
		gotID, _ := machinemodel.BootInterfaceTargetInterfaceID(outcome.Desired.Value)
		if strings.ToLower(machinemodel.BootInterfaceTargetMacAddress(outcome.Desired.Value).String()) != got.mac || gotID != got.id {
			t.Errorf("%s: returned target %+v, stored %+v", step.name, outcome.Desired.Value, got)
		}
	}

	// A noncanonical interface id is rejected before anything is read.
	_, err := write(false, pair(macA, " NIC.Slot.1-1-1"), operator)
	wantStatus(t, primifStatus(err), codes.InvalidArgument, "desired boot interface id must be nonempty and canonical")
	// A missing machine.
	missing := machinemodel.HostMachineID{MachineID: primifTestID(t, machinemodel.MachineTypeHost)}
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		_, err := machinedb.LockDesiredBootInterface(ctx, tx, missing)
		return err
	})
	wantStatus(t, primifStatus(err), codes.NotFound, "machine not found: "+missing.String())
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		_, err := machinedb.SetDesiredBootInterface(ctx, tx, missing, macOnly(macA), operator)
		return err
	})
	wantStatus(t, primifStatus(err), codes.NotFound, "machine not found: "+missing.String())
}

// machine::try_update_network_config: a stale version is NotApplied and
// writes nothing.
func TestPrimIfTryUpdateNetworkConfig(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	h := primifTestNewHost(t, s, primifTestHostOptions{})
	before := primifTestLoadState(t, s, h)
	current, err := machinedb.GetNetworkConfig(ctx, s.db, h.id.MachineID)
	if err != nil {
		t.Fatal(err)
	}
	applied, err := machinedb.PrimaryInterfaceTryUpdateNetworkConfig(ctx, s.db, h.id.MachineID, current.Version.Increment(), current.Value)
	if err != nil || applied {
		t.Fatalf("stale version: %v, %v", applied, err)
	}
	if after := primifTestLoadState(t, s, h); after != before {
		t.Errorf("a rejected write changed the host:\n before %+v\n after  %+v", before, after)
	}
	applied, err = machinedb.PrimaryInterfaceTryUpdateNetworkConfig(ctx, s.db, h.id.MachineID, current.Version, current.Value)
	if err != nil || !applied {
		t.Fatalf("current version: %v, %v", applied, err)
	}
	after := primifTestLoadState(t, s, h)
	if got, want := primifTestVersionNr(t, after.NetworkConfigVersion), current.Version.VersionNr()+1; got != want {
		t.Errorf("network_config_version nr = %d, want %d", got, want)
	}
	if want := after.NetworkConfigVersion + "," + after.NetworkConfigVersion; after.DpuNetworkVersions != want {
		t.Errorf("DPU network_config_version = %s, want %s", after.DpuNetworkVersions, want)
	}
	expected := before
	expected.NetworkConfigVersion, expected.DpuNetworkVersions = after.NetworkConfigVersion, after.DpuNetworkVersions
	if after != expected {
		t.Errorf("only the network config versions may change:\n before %+v\n after  %+v", before, after)
	}
}
