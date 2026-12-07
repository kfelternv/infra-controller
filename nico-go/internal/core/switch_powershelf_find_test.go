package core

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"reflect"
	"sort"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// FindSwitchIds, FindPowerShelfIds, AdminForceDeleteSwitch and
// AdminForceDeletePowerShelf tests. They share the migrated database of
// core_test.go: every test has its own rack id, serials, MACs under 02:6A
// (switches) and 02:6B (power shelves) and segments inside 10.213.0.0/16
// named swps-*.

func swpsTestTag() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func swpsTestMAC(prefix string) string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s:%02X:%02X:%02X:%02X", prefix, b[0], b[1], b[2], b[3])
}

func swpsTestExec(t *testing.T, s *Server, query string, args ...any) {
	t.Helper()
	if _, err := s.db.ExecContext(context.Background(), query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// swpsTestSwitch inserts a switch as switch::create does, with the expected
// switch (and its NVOS MACs) when it has a BMC MAC.
func swpsTestSwitch(t *testing.T, s *Server, serial string, bmcMAC, rackID any, nvos ...string) string {
	t.Helper()
	id, err := explorermodel.SwitchIDFromHardwareInfo(serial, "NVIDIA", "swps-test")
	if err != nil {
		t.Fatal(err)
	}
	// switches.bmc_mac_address references the expected switch.
	if m, ok := bmcMAC.(string); ok {
		req := &pb.ExpectedSwitch{BmcMacAddress: m, BmcUsername: "admin", BmcPassword: "pw", SwitchSerialNumber: serial}
		// An expected switch declares at least one NVOS port.
		if len(nvos) == 0 {
			nvos = []string{swpsTestMAC("02:6D")}
		}
		for _, n := range nvos {
			req.NvosInterfaces = append(req.NvosInterfaces, &pb.ExpectedNvosInterface{MacAddress: n})
		}
		if _, err := s.AddExpectedSwitch(context.Background(), req); err != nil {
			t.Fatal(err)
		}
	}
	swpsTestExec(t, s, `INSERT INTO switches (id, name, config, controller_state, bmc_mac_address, rack_id)
		VALUES ($1, $2, $3::jsonb, '{"state":"created"}'::jsonb, $4::macaddr, $5)`,
		id.String(), serial, `{"name":"`+serial+`","enable_nmxc":false,"fabric_manager_config":null}`, bmcMAC, rackID)
	return id.String()
}

// swpsTestPowerShelf inserts a power shelf as power_shelf::create does.
func swpsTestPowerShelf(t *testing.T, s *Server, serial string, bmcMAC, rackID any) string {
	t.Helper()
	id := explorermodel.PowerShelfIDFromHardwareInfo(serial, "NVIDIA", "swps-test").String()
	// power_shelves.bmc_mac_address references the expected power shelf.
	if m, ok := bmcMAC.(string); ok {
		if _, err := s.AddExpectedPowerShelf(context.Background(), &pb.ExpectedPowerShelf{
			BmcMacAddress: m, BmcUsername: "admin", BmcPassword: "pw", ShelfSerialNumber: serial}); err != nil {
			t.Fatal(err)
		}
	}
	swpsTestExec(t, s, `INSERT INTO power_shelves (id, name, config, controller_state, bmc_mac_address, rack_id)
		VALUES ($1, $2, $3::jsonb, '{"state":"initializing"}'::jsonb, $4::macaddr, $5)`,
		id, serial, `{"name":"`+serial+`","capacity":100,"voltage":240}`, bmcMAC, rackID)
	return id
}

// swpsTestInterface inserts an interface with one address. owner is
// "switch", "power_shelf" or "" for an unassociated row.
func swpsTestInterface(t *testing.T, s *Server, seg dhcpTestSegment, owner, ownerID, macAddr, address, interfaceType string) string {
	t.Helper()
	ctx := context.Background()
	var switchID, powerShelfID any
	association := "None"
	switch owner {
	case "switch":
		switchID, association = ownerID, "Switch"
	case "power_shelf":
		powerShelfID, association = ownerID, "PowerShelf"
	}
	var id string
	if err := s.db.QueryRowContext(ctx,
		`INSERT INTO machine_interfaces (segment_id, mac_address, hostname, domain_id, primary_interface, switch_id, power_shelf_id,
		                                 association_type, interface_type)
		 VALUES ($1, $2::macaddr, $3, $4, true, $5, $6, $7::association_type, $8::interface_type) RETURNING id`,
		seg.ID, macAddr, "swps-"+swpsTestTag(), seg.DomainID, switchID, powerShelfID, association, interfaceType).Scan(&id); err != nil {
		t.Fatal(err)
	}
	swpsTestExec(t, s, `INSERT INTO machine_interface_addresses (interface_id, address) VALUES ($1, $2::inet)`, id, address)
	return id
}

func swpsTestEndpoint(t *testing.T, s *Server, address string) {
	t.Helper()
	swpsTestExec(t, s, `INSERT INTO explored_endpoints (address, exploration_report, version) VALUES ($1::inet, '{}'::jsonb, 'V1-T1666644937952268')`, address)
}

func swpsTestSuppress(t *testing.T, s *Server, macAddr, subsystem string) {
	t.Helper()
	swpsTestExec(t, s, `INSERT INTO bmc_suppressions (bmc_mac_address, subsystem, reason, source) VALUES ($1::macaddr, $2, 'test', 'decommissioning')`,
		macAddr, subsystem)
}

func swpsTestWantIDs(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	sort.Strings(got)
	sort.Strings(want)
	if len(got) == 0 && len(want) == 0 {
		return
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: got %v, want %v", what, got, want)
	}
}

func TestFindSwitchIds(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	tag := swpsTestTag()
	rack := &pb.RackId{Id: "swps-rack-" + tag}
	seg := newDhcpTestSegment(t, s, "swps-find-sw-"+tag, "underlay", "10.213.1.0/24", "", "dynamic")

	bmcA, bmcB, nvosA := swpsTestMAC("02:6A"), swpsTestMAC("02:6A"), swpsTestMAC("02:6A")
	a := swpsTestSwitch(t, s, "find-a-"+tag, bmcA, rack.Id, nvosA)
	b := swpsTestSwitch(t, s, "find-b-"+tag, bmcB, rack.Id)
	gone := swpsTestSwitch(t, s, "find-gone-"+tag, nil, rack.Id)
	other := swpsTestSwitch(t, s, "find-other-"+tag, nil, "swps-other-rack-"+tag)
	swpsTestExec(t, s, `UPDATE switches SET deleted = now() WHERE id = $1`, gone)
	swpsTestExec(t, s, `UPDATE switches SET controller_state = '{"state":"ready"}'::jsonb WHERE id = $1`, b)
	swpsTestExec(t, s, `UPDATE switches SET health_reports = $2::jsonb WHERE id = $1`, a,
		`{"merges":{"hardware-health":{"alerts":[{"id":"Fan"}]},"quiet":{"alerts":[]}}}`)
	swpsTestInterface(t, s, seg, "switch", a, bmcA, "10.213.1.10", "Bmc")

	find := func(f *pb.SwitchSearchFilter) []string {
		t.Helper()
		resp, err := s.FindSwitchIds(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, id := range resp.Ids {
			ids = append(ids, id.Id)
		}
		return ids
	}

	swpsTestWantIDs(t, "rack", find(&pb.SwitchSearchFilter{RackId: rack}), a, b)
	swpsTestWantIDs(t, "deleted only", find(&pb.SwitchSearchFilter{RackId: rack, Deleted: pb.DeletedFilter(1)}), gone)
	swpsTestWantIDs(t, "deleted included", find(&pb.SwitchSearchFilter{RackId: rack, Deleted: pb.DeletedFilter(2)}), a, b, gone)
	swpsTestWantIDs(t, "controller state", find(&pb.SwitchSearchFilter{RackId: rack, ControllerState: ptr("ready")}), b)
	swpsTestWantIDs(t, "bmc mac", find(&pb.SwitchSearchFilter{BmcMac: ptr(bmcA)}), a)
	swpsTestWantIDs(t, "bmc mac of no interface", find(&pb.SwitchSearchFilter{BmcMac: ptr(bmcB)}))
	swpsTestWantIDs(t, "nvos mac", find(&pb.SwitchSearchFilter{NvosMac: ptr(nvosA)}), a)
	swpsTestWantIDs(t, "bmc and nvos mac", find(&pb.SwitchSearchFilter{RackId: rack, BmcMac: ptr(bmcA), NvosMac: ptr(nvosA)}), a)
	// A MAC that does not parse is no filter.
	swpsTestWantIDs(t, "unparsable mac", find(&pb.SwitchSearchFilter{RackId: rack, BmcMac: ptr("not-a-mac")}), a, b)
	swpsTestWantIDs(t, "health alert", find(&pb.SwitchSearchFilter{RackId: rack, OnlyWithHealthAlert: ptr("hardware-health")}), a)
	swpsTestWantIDs(t, "health source without alerts", find(&pb.SwitchSearchFilter{RackId: rack, OnlyWithHealthAlert: ptr("quiet")}))
	swpsTestWantIDs(t, "unknown health source", find(&pb.SwitchSearchFilter{RackId: rack, OnlyWithHealthAlert: ptr("absent")}))

	// No filter: every switch that is not deleted.
	all := find(&pb.SwitchSearchFilter{})
	has := map[string]bool{}
	for _, id := range all {
		has[id] = true
	}
	if !has[a] || !has[b] || !has[other] || has[gone] {
		t.Fatalf("unfiltered ids %v: want %s, %s and %s without %s", all, a, b, other, gone)
	}
}

func TestFindPowerShelfIds(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	tag := swpsTestTag()
	rack := &pb.RackId{Id: "swps-ps-rack-" + tag}
	seg := newDhcpTestSegment(t, s, "swps-find-ps-"+tag, "underlay", "10.213.2.0/24", "", "dynamic")

	bmcA := swpsTestMAC("02:6B")
	a := swpsTestPowerShelf(t, s, "psfind-a-"+tag, bmcA, rack.Id)
	b := swpsTestPowerShelf(t, s, "psfind-b-"+tag, nil, rack.Id)
	gone := swpsTestPowerShelf(t, s, "psfind-gone-"+tag, nil, rack.Id)
	swpsTestExec(t, s, `UPDATE power_shelves SET deleted = now() WHERE id = $1`, gone)
	swpsTestExec(t, s, `UPDATE power_shelves SET controller_state = '{"state":"ready"}'::jsonb WHERE id = $1`, b)
	swpsTestInterface(t, s, seg, "power_shelf", a, bmcA, "10.213.2.10", "Bmc")

	find := func(f *pb.PowerShelfSearchFilter) []string {
		t.Helper()
		resp, err := s.FindPowerShelfIds(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, id := range resp.Ids {
			ids = append(ids, id.Id)
		}
		return ids
	}
	swpsTestWantIDs(t, "rack", find(&pb.PowerShelfSearchFilter{RackId: rack}), a, b)
	swpsTestWantIDs(t, "deleted only", find(&pb.PowerShelfSearchFilter{RackId: rack, Deleted: pb.DeletedFilter(1)}), gone)
	swpsTestWantIDs(t, "deleted included", find(&pb.PowerShelfSearchFilter{RackId: rack, Deleted: pb.DeletedFilter(2)}), a, b, gone)
	swpsTestWantIDs(t, "controller state", find(&pb.PowerShelfSearchFilter{RackId: rack, ControllerState: ptr("ready")}), b)
	swpsTestWantIDs(t, "bmc mac", find(&pb.PowerShelfSearchFilter{BmcMac: ptr(bmcA)}), a)
	swpsTestWantIDs(t, "unparsable mac", find(&pb.PowerShelfSearchFilter{RackId: rack, BmcMac: ptr("zz")}), a, b)
}

func TestAdminForceDeleteSwitch(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	tag := swpsTestTag()
	seg := newDhcpTestSegment(t, s, "swps-del-sw-"+tag, "underlay", "10.213.3.0/24", "", "dynamic")
	count := func(query string, args ...any) int { t.Helper(); return dhcpTestCount(t, s, query, args...) }

	_, err := s.AdminForceDeleteSwitch(ctx, &pb.AdminForceDeleteSwitchRequest{})
	wantStatus(t, err, codes.InvalidArgument, "switch_id is required")
	_, err = s.AdminForceDeleteSwitch(ctx, &pb.AdminForceDeleteSwitchRequest{SwitchId: &pb.SwitchId{Id: "not-a-switch-id"}})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("unparsable id: %v", err)
	}
	missing, err := explorermodel.SwitchIDFromHardwareInfo("del-missing-"+tag, "NVIDIA", "swps-test")
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.AdminForceDeleteSwitch(ctx, &pb.AdminForceDeleteSwitchRequest{SwitchId: &pb.SwitchId{Id: missing.String()}})
	wantStatus(t, err, codes.NotFound, "switch not found: "+missing.String())

	// Without flags: the switch and its explored endpoint go, the interface
	// and the suppressions stay.
	keepBmc := swpsTestMAC("02:6A")
	keep := swpsTestSwitch(t, s, "del-keep-"+tag, keepBmc, nil)
	keepIface := swpsTestInterface(t, s, seg, "switch", keep, keepBmc, "10.213.3.10", "Bmc")
	swpsTestEndpoint(t, s, "10.213.3.10")
	swpsTestSuppress(t, s, keepBmc, "dhcp")
	resp, err := s.AdminForceDeleteSwitch(ctx, &pb.AdminForceDeleteSwitchRequest{SwitchId: &pb.SwitchId{Id: keep}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.SwitchId != keep || resp.InterfacesDeleted != 0 {
		t.Fatalf("response = %v", resp)
	}
	if n := count(`SELECT count(*) FROM switches WHERE id = $1`, keep); n != 0 {
		t.Fatalf("switch rows left: %d", n)
	}
	if n := count(`SELECT count(*) FROM explored_endpoints WHERE address = '10.213.3.10'`); n != 0 {
		t.Fatalf("explored endpoints left: %d", n)
	}
	if n := count(`SELECT count(*) FROM machine_interfaces WHERE id = $1 AND switch_id IS NULL`, keepIface); n != 1 {
		t.Fatalf("interface kept and unlinked: %d", n)
	}
	if n := count(`SELECT count(*) FROM bmc_suppressions WHERE bmc_mac_address = $1::macaddr`, keepBmc); n != 1 {
		t.Fatalf("suppressions kept: %d", n)
	}

	// With both flags: the switch's interfaces, the interfaces carrying the
	// expected switch's NVOS MACs and the suppressions of all of them go.
	bmc, nvos, bystander := swpsTestMAC("02:6A"), swpsTestMAC("02:6A"), swpsTestMAC("02:6A")
	full := swpsTestSwitch(t, s, "del-full-"+tag, bmc, nil, nvos)
	bmcIface := swpsTestInterface(t, s, seg, "switch", full, bmc, "10.213.3.20", "Bmc")
	nvosIface := swpsTestInterface(t, s, seg, "", "", nvos, "10.213.3.21", "Data")
	bystanderIface := swpsTestInterface(t, s, seg, "", "", bystander, "10.213.3.22", "Data")
	swpsTestEndpoint(t, s, "10.213.3.20")
	swpsTestEndpoint(t, s, "10.213.3.21") // not a Bmc interface of the switch: stays
	for _, m := range []string{bmc, nvos, bystander} {
		swpsTestSuppress(t, s, m, "dhcp")
		swpsTestSuppress(t, s, m, "site_explorer")
	}
	deletionsBefore := scoutTestScalar[string](t, s, `SELECT last_deletion::text FROM machine_interfaces_deletion WHERE id = 1`)

	resp, err = s.AdminForceDeleteSwitch(ctx, &pb.AdminForceDeleteSwitchRequest{
		SwitchId: &pb.SwitchId{Id: full}, DeleteInterfaces: true, DeleteBmcSuppressions: true})
	if err != nil {
		t.Fatal(err)
	}
	if resp.SwitchId != full || resp.InterfacesDeleted != 2 {
		t.Fatalf("response = %v", resp)
	}
	if n := count(`SELECT count(*) FROM switches WHERE id = $1`, full); n != 0 {
		t.Fatalf("switch rows left: %d", n)
	}
	if n := count(`SELECT count(*) FROM machine_interfaces WHERE id IN ($1::uuid, $2::uuid)`, bmcIface, nvosIface); n != 0 {
		t.Fatalf("interfaces left: %d", n)
	}
	if n := count(`SELECT count(*) FROM machine_interface_addresses WHERE address IN ('10.213.3.20', '10.213.3.21')`); n != 0 {
		t.Fatalf("addresses left: %d", n)
	}
	if n := count(`SELECT count(*) FROM machine_interfaces WHERE id = $1`, bystanderIface); n != 1 {
		t.Fatalf("bystander interface: %d", n)
	}
	if n := count(`SELECT count(*) FROM explored_endpoints WHERE address = '10.213.3.20'`); n != 0 {
		t.Fatalf("BMC explored endpoint left: %d", n)
	}
	if n := count(`SELECT count(*) FROM explored_endpoints WHERE address = '10.213.3.21'`); n != 1 {
		t.Fatalf("NVOS explored endpoint: %d", n)
	}
	if n := count(`SELECT count(*) FROM bmc_suppressions WHERE bmc_mac_address IN ($1::macaddr, $2::macaddr)`, bmc, nvos); n != 0 {
		t.Fatalf("suppressions left: %d", n)
	}
	if n := count(`SELECT count(*) FROM bmc_suppressions WHERE bmc_mac_address = $1::macaddr`, bystander); n != 2 {
		t.Fatalf("bystander suppressions: %d", n)
	}
	if after := scoutTestScalar[string](t, s, `SELECT last_deletion::text FROM machine_interfaces_deletion WHERE id = 1`); after == deletionsBefore {
		t.Fatalf("machine_interfaces_deletion.last_deletion was not advanced from %s", deletionsBefore)
	}

	_, err = s.AdminForceDeleteSwitch(ctx, &pb.AdminForceDeleteSwitchRequest{SwitchId: &pb.SwitchId{Id: full}})
	wantStatus(t, err, codes.NotFound, "switch not found: "+full)
}

func TestAdminForceDeletePowerShelf(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	tag := swpsTestTag()
	seg := newDhcpTestSegment(t, s, "swps-del-ps-"+tag, "underlay", "10.213.4.0/24", "", "dynamic")
	count := func(query string, args ...any) int { t.Helper(); return dhcpTestCount(t, s, query, args...) }

	_, err := s.AdminForceDeletePowerShelf(ctx, &pb.AdminForceDeletePowerShelfRequest{})
	wantStatus(t, err, codes.InvalidArgument, "power_shelf_id is required")
	_, err = s.AdminForceDeletePowerShelf(ctx, &pb.AdminForceDeletePowerShelfRequest{PowerShelfId: &pb.PowerShelfId{Id: "nope"}})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("unparsable id: %v", err)
	}
	missing := explorermodel.PowerShelfIDFromHardwareInfo("psdel-missing-"+tag, "NVIDIA", "swps-test").String()
	_, err = s.AdminForceDeletePowerShelf(ctx, &pb.AdminForceDeletePowerShelfRequest{PowerShelfId: &pb.PowerShelfId{Id: missing}})
	wantStatus(t, err, codes.NotFound, "power_shelf not found: "+missing)

	// No BMC MAC anywhere: delete_bmc_suppressions cannot be honoured, and
	// the failed call leaves the shelf.
	bare := swpsTestPowerShelf(t, s, "psdel-bare-"+tag, nil, nil)
	_, err = s.AdminForceDeletePowerShelf(ctx, &pb.AdminForceDeletePowerShelfRequest{PowerShelfId: &pb.PowerShelfId{Id: bare}, DeleteBmcSuppressions: true})
	wantStatus(t, err, codes.FailedPrecondition, "power shelf "+bare+" has no BMC MAC address; cannot delete BMC suppressions")
	if n := count(`SELECT count(*) FROM power_shelves WHERE id = $1`, bare); n != 1 {
		t.Fatalf("shelf after the refused call: %d", n)
	}

	// Without flags the interface stays.
	keepBmc := swpsTestMAC("02:6B")
	keep := swpsTestPowerShelf(t, s, "psdel-keep-"+tag, keepBmc, nil)
	keepIface := swpsTestInterface(t, s, seg, "power_shelf", keep, keepBmc, "10.213.4.10", "Bmc")
	swpsTestEndpoint(t, s, "10.213.4.10")
	swpsTestSuppress(t, s, keepBmc, "dhcp")
	resp, err := s.AdminForceDeletePowerShelf(ctx, &pb.AdminForceDeletePowerShelfRequest{PowerShelfId: &pb.PowerShelfId{Id: keep}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.PowerShelfId != keep || resp.InterfacesDeleted != 0 {
		t.Fatalf("response = %v", resp)
	}
	if n := count(`SELECT count(*) FROM power_shelves WHERE id = $1`, keep); n != 0 {
		t.Fatalf("shelf rows left: %d", n)
	}
	if n := count(`SELECT count(*) FROM explored_endpoints WHERE address = '10.213.4.10'`); n != 0 {
		t.Fatalf("explored endpoints left: %d", n)
	}
	if n := count(`SELECT count(*) FROM machine_interfaces WHERE id = $1 AND power_shelf_id IS NULL`, keepIface); n != 1 {
		t.Fatalf("interface kept and unlinked: %d", n)
	}
	if n := count(`SELECT count(*) FROM bmc_suppressions WHERE bmc_mac_address = $1::macaddr`, keepBmc); n != 1 {
		t.Fatalf("suppressions kept: %d", n)
	}

	// With both flags. The shelf row carries no bmc_mac_address: the MAC
	// comes from the BMC interface (bmc_info.mac).
	bmc := swpsTestMAC("02:6B")
	full := swpsTestPowerShelf(t, s, "psdel-full-"+tag, nil, nil)
	bmcIface := swpsTestInterface(t, s, seg, "power_shelf", full, bmc, "10.213.4.20", "Bmc")
	swpsTestEndpoint(t, s, "10.213.4.20")
	swpsTestSuppress(t, s, bmc, "dhcp")
	swpsTestSuppress(t, s, bmc, "site_explorer")
	resp, err = s.AdminForceDeletePowerShelf(ctx, &pb.AdminForceDeletePowerShelfRequest{
		PowerShelfId: &pb.PowerShelfId{Id: full}, DeleteInterfaces: true, DeleteBmcSuppressions: true})
	if err != nil {
		t.Fatal(err)
	}
	if resp.PowerShelfId != full || resp.InterfacesDeleted != 1 {
		t.Fatalf("response = %v", resp)
	}
	if n := count(`SELECT count(*) FROM power_shelves WHERE id = $1`, full); n != 0 {
		t.Fatalf("shelf rows left: %d", n)
	}
	if n := count(`SELECT count(*) FROM machine_interfaces WHERE id = $1`, bmcIface); n != 0 {
		t.Fatalf("interfaces left: %d", n)
	}
	if n := count(`SELECT count(*) FROM explored_endpoints WHERE address = '10.213.4.20'`); n != 0 {
		t.Fatalf("explored endpoints left: %d", n)
	}
	if n := count(`SELECT count(*) FROM bmc_suppressions WHERE bmc_mac_address = $1::macaddr`, bmc); n != 0 {
		t.Fatalf("suppressions left: %d", n)
	}
}

// deleteMachineInterface's handling of a reserved address and a boot
// interface id (machine_interface::delete).
func TestDeleteMachineInterfaceParksAndRetains(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	tag := swpsTestTag()
	seg := newDhcpTestSegment(t, s, "swps-del-if-"+tag, "underlay", "10.213.5.0/24", "", "dynamic")
	count := func(query string, args ...any) int { t.Helper(); return dhcpTestCount(t, s, query, args...) }

	for i, release := range []bool{false, true} {
		macAddr := swpsTestMAC("02:6A")
		// One address per family on an interface: the reservation is IPv6.
		reserved := fmt.Sprintf("fd00:88:5::%d", 10+i)
		leased := fmt.Sprintf("10.213.5.%d", 10+i)
		id := swpsTestInterface(t, s, seg, "", "", macAddr, leased, "Data")
		swpsTestExec(t, s, `INSERT INTO machine_interface_addresses (interface_id, address, allocation_type, reserved_by_mac)
			VALUES ($1, $2::inet, 'static', $3::macaddr)`, id, reserved, macAddr)
		swpsTestExec(t, s, `UPDATE machine_interfaces SET boot_interface_id = 'NIC.Slot.7-1' WHERE id = $1`, id)

		if err := s.inTx(ctx, func(tx *sql.Tx) error { return deleteMachineInterface(ctx, tx, id, release) }); err != nil {
			t.Fatal(err)
		}
		if n := count(`SELECT count(*) FROM machine_interfaces WHERE id = $1`, id); n != 0 {
			t.Fatalf("release=%v: interface rows left: %d", release, n)
		}
		if n := count(`SELECT count(*) FROM machine_interface_addresses WHERE address = $1::inet`, leased); n != 0 {
			t.Fatalf("release=%v: leased address rows left: %d", release, n)
		}
		wantParked := 1
		if release {
			wantParked = 0
		}
		if n := count(`SELECT count(*) FROM machine_interface_addresses WHERE address = $1::inet AND interface_id IS NULL`, reserved); n != wantParked {
			t.Fatalf("release=%v: parked reserved address rows = %d, want %d", release, n, wantParked)
		}
		if got := scoutTestScalar[string](t, s, `SELECT boot_interface_id FROM retained_boot_interfaces WHERE mac_address = $1::macaddr`, macAddr); got != "NIC.Slot.7-1" {
			t.Fatalf("release=%v: retained boot interface = %q", release, got)
		}
	}
}
