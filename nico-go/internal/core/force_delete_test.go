package core

import (
	"context"
	"database/sql"
	"reflect"
	"strconv"
	"testing"

	"google.golang.org/grpc/codes"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// AdminForceDeleteMachine tests. Hosts and DPUs come from the scout test
// helpers (random ids, MACs under 02:5C); the BMC interfaces use MACs under
// 02:6C on segments inside 10.89.0.0/16 named fdel-*.

type fdelTestHost struct {
	host, dpu        machinemodel.MachineID
	hostBmc, dpuBmc  string // BMC MACs
	hostBmcIP        string
	dpuBmcIP         string
	hostMAC, dpuMAC  string // the machines' own interface MACs
	hostIfc, dpuIfc  string // their interface ids
	hostBmcIfc       string
	dpuBmcIfc        string
	hostname, hostIP string
}

// newFdelTestHost creates a host with one DPU in Created, each with a BMC
// interface, an explored endpoint and, for the host, an explored managed
// host. subnet is the third octet both BMC segments are built from.
func newFdelTestHost(t *testing.T, s *Server, subnet int) fdelTestHost {
	t.Helper()
	tag := swpsTestTag()
	host, dpu := scoutTestManagedHost(t, s, machinemodel.ManagedHostStateCreated{})
	h := fdelTestHost{host: host, dpu: dpu.MachineID, hostBmc: swpsTestMAC("02:6C"), dpuBmc: swpsTestMAC("02:6C")}
	h.hostBmcIP = "10.89." + itoa(subnet) + ".10"
	h.dpuBmcIP = "10.89." + itoa(subnet+1) + ".10"
	adminrecTestBmc(t, s, h.host.String(), "fdel-host-bmc-"+tag, "10.89."+itoa(subnet)+".0/24", h.hostBmc, h.hostBmcIP)
	adminrecTestBmc(t, s, h.dpu.String(), "fdel-dpu-bmc-"+tag, "10.89."+itoa(subnet+1)+".0/24", h.dpuBmc, h.dpuBmcIP)
	swpsTestExec(t, s, `INSERT INTO explored_managed_hosts (host_bmc_ip, explored_dpus) VALUES ($1::inet, '[]'::jsonb)`, h.hostBmcIP)

	ifc := func(machine machinemodel.MachineID, bmc bool) (id, macAddr string) {
		t.Helper()
		op := "!="
		if bmc {
			op = "="
		}
		if err := s.db.QueryRowContext(context.Background(),
			`SELECT id::text, upper(mac_address::text) FROM machine_interfaces WHERE machine_id = $1 AND interface_type `+op+` 'Bmc'`,
			machine.String()).Scan(&id, &macAddr); err != nil {
			t.Fatal(err)
		}
		return id, macAddr
	}
	h.hostIfc, h.hostMAC = ifc(h.host, false)
	h.dpuIfc, h.dpuMAC = ifc(h.dpu, false)
	h.hostBmcIfc, _ = ifc(h.host, true)
	h.dpuBmcIfc, _ = ifc(h.dpu, true)
	h.hostname = scoutTestScalar[string](t, s, `SELECT hostname FROM machine_interfaces WHERE id = $1`, h.hostIfc)
	h.hostIP = "10.89." + itoa(subnet) + ".77"
	swpsTestExec(t, s, `INSERT INTO machine_interface_addresses (interface_id, address) VALUES ($1, $2::inet)`, h.hostIfc, h.hostIP)
	return h
}

func itoa(n int) string { return strconv.Itoa(n) }

func fdelTestState(t *testing.T, s *Server, id machinemodel.MachineID) string {
	t.Helper()
	return scoutTestScalar[string](t, s, `SELECT controller_state->>'state' FROM machines WHERE id = $1`, id.String())
}

func TestAdminForceDeleteMachineHostAndDpu(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	h := newFdelTestHost(t, s, 10)
	count := func(query string, args ...any) int { t.Helper(); return dhcpTestCount(t, s, query, args...) }

	// A suppression the ForceDeletion transition always clears, and ones
	// only delete_bmc_suppressions clears: a BMC MAC in both subsystems and
	// the host's underlay MAC for DHCP.
	swpsTestExec(t, s, `INSERT INTO bmc_suppressions (bmc_mac_address, subsystem, reason, source) VALUES ($1::macaddr, 'site_explorer', 'test', 'dpf_provisioning')`, h.hostBmc)
	swpsTestSuppress(t, s, h.hostBmc, "dhcp")
	swpsTestSuppress(t, s, h.dpuBmc, "site_explorer")
	swpsTestSuppress(t, s, h.hostMAC, "dhcp")
	// The host interface has a boot interface id: deleting it retains the
	// pair, and delete_retained_boot_interfaces wipes it again.
	swpsTestExec(t, s, `UPDATE machine_interfaces SET boot_interface_id = 'NIC.Slot.3-1' WHERE id = $1`, h.hostIfc)
	swpsTestExec(t, s, `INSERT INTO retained_boot_interfaces (mac_address, boot_interface_id) VALUES ($1::macaddr, 'old')`, h.hostBmc)

	resp, err := s.AdminForceDeleteMachine(ctx, &pb.AdminForceDeleteMachineRequest{
		HostQuery: h.host.String(), DeleteInterfaces: true, DeleteBmcInterfaces: true,
		DeleteBmcSuppressions: true, DeleteRetainedBootInterfaces: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := &pb.AdminForceDeleteMachineResponse{
		AllDone:                       true,
		ManagedHostMachineId:          h.host.String(),
		ManagedHostMachineInterfaceId: h.hostIfc,
		ManagedHostBmcIp:              h.hostBmcIP,
		DpuMachineId:                  h.dpu.String(),
		DpuMachineInterfaceId:         h.dpuIfc,
		DpuBmcIp:                      h.dpuBmcIP,
		DpuMachineIds:                 []string{h.dpu.String()},
		DpuMachineInterfaceIds:        []string{h.dpuIfc},
		HostInterfacesDeleted:         true,
		DpuInterfacesDeleted:          true,
		HostBmcInterfaceAssociated:    true,
		DpuBmcInterfaceAssociated:     true,
		HostBmcInterfaceDeleted:       true,
		DpuBmcInterfaceDeleted:        true,
	}
	if !reflect.DeepEqual(resp.String(), want.String()) {
		t.Fatalf("response:\n got %v\nwant %v", resp, want)
	}

	if n := count(`SELECT count(*) FROM machines WHERE id IN ($1, $2)`, h.host.String(), h.dpu.String()); n != 0 {
		t.Fatalf("machines left: %d", n)
	}
	if n := count(`SELECT count(*) FROM machine_interfaces WHERE id IN ($1::uuid, $2::uuid, $3::uuid, $4::uuid)`,
		h.hostIfc, h.dpuIfc, h.hostBmcIfc, h.dpuBmcIfc); n != 0 {
		t.Fatalf("interfaces left: %d", n)
	}
	if n := count(`SELECT count(*) FROM machine_interface_addresses WHERE address IN ($1::inet, $2::inet, $3::inet)`, h.hostBmcIP, h.dpuBmcIP, h.hostIP); n != 0 {
		t.Fatalf("addresses left: %d", n)
	}
	if n := count(`SELECT count(*) FROM explored_endpoints WHERE address IN ($1::inet, $2::inet)`, h.hostBmcIP, h.dpuBmcIP); n != 0 {
		t.Fatalf("explored endpoints left: %d", n)
	}
	if n := count(`SELECT count(*) FROM explored_managed_hosts WHERE host_bmc_ip = $1::inet`, h.hostBmcIP); n != 0 {
		t.Fatalf("explored managed hosts left: %d", n)
	}
	if n := count(`SELECT count(*) FROM bmc_suppressions WHERE bmc_mac_address IN ($1::macaddr, $2::macaddr, $3::macaddr)`, h.hostBmc, h.dpuBmc, h.hostMAC); n != 0 {
		t.Fatalf("suppressions left: %d", n)
	}
	if n := count(`SELECT count(*) FROM retained_boot_interfaces WHERE mac_address IN ($1::macaddr, $2::macaddr)`, h.hostBmc, h.hostMAC); n != 0 {
		t.Fatalf("retained boot interfaces left: %d", n)
	}

	// Deleting what is already gone is a success with nothing in it.
	resp, err = s.AdminForceDeleteMachine(ctx, &pb.AdminForceDeleteMachineRequest{HostQuery: h.host.String(), DeleteInterfaces: true})
	if err != nil {
		t.Fatal(err)
	}
	if want := (&pb.AdminForceDeleteMachineResponse{AllDone: true}); resp.String() != want.String() {
		t.Fatalf("second delete: got %v, want %v", resp, want)
	}
}

// Without any flag, asked for by the DPU's id: both machines go, their
// interfaces are kept and unlinked, and only the discovery records and the
// DPF provisioning suppression are removed.
func TestAdminForceDeleteMachineByDpuKeepsInterfaces(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	h := newFdelTestHost(t, s, 20)
	count := func(query string, args ...any) int { t.Helper(); return dhcpTestCount(t, s, query, args...) }
	swpsTestExec(t, s, `INSERT INTO bmc_suppressions (bmc_mac_address, subsystem, reason, source) VALUES ($1::macaddr, 'site_explorer', 'test', 'dpf_provisioning')`, h.hostBmc)
	swpsTestSuppress(t, s, h.dpuBmc, "site_explorer")
	swpsTestSuppress(t, s, h.hostBmc, "dhcp")
	swpsTestExec(t, s, `UPDATE machine_interfaces SET boot_interface_id = 'NIC.Slot.3-1' WHERE id = $1`, h.hostIfc)

	resp, err := s.AdminForceDeleteMachine(ctx, &pb.AdminForceDeleteMachineRequest{HostQuery: h.dpu.String()})
	if err != nil {
		t.Fatal(err)
	}
	want := &pb.AdminForceDeleteMachineResponse{
		AllDone:                       true,
		ManagedHostMachineId:          h.host.String(),
		ManagedHostMachineInterfaceId: h.hostIfc,
		ManagedHostBmcIp:              h.hostBmcIP,
		DpuMachineId:                  h.dpu.String(),
		DpuMachineInterfaceId:         h.dpuIfc,
		DpuBmcIp:                      h.dpuBmcIP,
		DpuMachineIds:                 []string{h.dpu.String()},
		DpuMachineInterfaceIds:        []string{h.dpuIfc},
	}
	if resp.String() != want.String() {
		t.Fatalf("response:\n got %v\nwant %v", resp, want)
	}
	if n := count(`SELECT count(*) FROM machines WHERE id IN ($1, $2)`, h.host.String(), h.dpu.String()); n != 0 {
		t.Fatalf("machines left: %d", n)
	}
	if n := count(`SELECT count(*) FROM machine_interfaces WHERE id IN ($1::uuid, $2::uuid, $3::uuid, $4::uuid)
		AND machine_id IS NULL AND attached_dpu_machine_id IS NULL`, h.hostIfc, h.dpuIfc, h.hostBmcIfc, h.dpuBmcIfc); n != 4 {
		t.Fatalf("interfaces kept and unlinked: %d, want 4", n)
	}
	if n := count(`SELECT count(*) FROM machine_interface_addresses WHERE address IN ($1::inet, $2::inet, $3::inet)`, h.hostBmcIP, h.dpuBmcIP, h.hostIP); n != 3 {
		t.Fatalf("addresses kept: %d, want 3", n)
	}
	if n := count(`SELECT count(*) FROM explored_endpoints WHERE address IN ($1::inet, $2::inet)`, h.hostBmcIP, h.dpuBmcIP); n != 0 {
		t.Fatalf("explored endpoints left: %d", n)
	}
	if n := count(`SELECT count(*) FROM explored_managed_hosts WHERE host_bmc_ip = $1::inet`, h.hostBmcIP); n != 0 {
		t.Fatalf("explored managed hosts left: %d", n)
	}
	if n := count(`SELECT count(*) FROM bmc_suppressions WHERE bmc_mac_address = $1::macaddr AND source = 'dpf_provisioning'`, h.hostBmc); n != 0 {
		t.Fatalf("DPF provisioning suppressions left: %d", n)
	}
	if n := count(`SELECT count(*) FROM bmc_suppressions WHERE bmc_mac_address IN ($1::macaddr, $2::macaddr)`, h.hostBmc, h.dpuBmc); n != 2 {
		t.Fatalf("other suppressions kept: %d, want 2", n)
	}
	if n := count(`SELECT count(*) FROM retained_boot_interfaces WHERE mac_address = $1::macaddr`, h.hostMAC); n != 0 {
		t.Fatalf("retained boot interfaces of a kept interface: %d", n)
	}
}

// What the handler refuses, each found through a different host_query form,
// and that a refusal leaves the machines as they were.
func TestAdminForceDeleteMachineRefusals(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	h := newFdelTestHost(t, s, 30)
	id := h.host.String()
	unchanged := func(what string) {
		t.Helper()
		for _, m := range []machinemodel.MachineID{h.host, h.dpu} {
			if got := fdelTestState(t, s, m); got != "created" {
				t.Fatalf("%s: machine %s is in state %q", what, m, got)
			}
		}
		if n := dhcpTestCount(t, s, `SELECT count(*) FROM explored_endpoints WHERE address = $1::inet`, h.hostBmcIP); n != 1 {
			t.Fatalf("%s: explored endpoints = %d", what, n)
		}
	}
	del := func(req *pb.AdminForceDeleteMachineRequest) error {
		_, err := s.AdminForceDeleteMachine(ctx, req)
		return err
	}

	wantStatus(t, del(&pb.AdminForceDeleteMachineRequest{HostQuery: id, ReleasePreservedAddresses: true}), codes.InvalidArgument,
		"force delete with release_preserved_addresses requires either delete_interfaces or delete_bmc_interfaces to be specified")

	wantStatus(t, del(&pb.AdminForceDeleteMachineRequest{HostQuery: id, DeleteBmcCredentials: true}), codes.Unimplemented,
		"AdminForceDeleteMachine: delete_bmc_credentials (handlers::credential::delete_bmc_root_credentials_by_mac) is not ported")
	unchanged("delete_bmc_credentials")

	// A DPF-ingested host, found by MAC, IP address and hostname.
	swpsTestExec(t, s, `UPDATE machines SET dpf = '{"enabled":false,"used_for_ingestion":true}'::jsonb WHERE id = $1`, id)
	dpfText := "failed force-delete host " + id + ": DPF was used for ingestion but DPF is not configured. use " +
		"--allow-delete-with-orphaned-dpf-crds to proceed, though this will require manual cleanup of DPF CRDs"
	for _, query := range []string{id, h.hostMAC, h.hostIP, h.hostname, h.dpu.String()} {
		wantStatus(t, del(&pb.AdminForceDeleteMachineRequest{HostQuery: query}), codes.FailedPrecondition, dpfText)
	}
	wantStatus(t, del(&pb.AdminForceDeleteMachineRequest{HostQuery: id, AllowDeleteWithOrphanedDpfCrds: true}), codes.Unimplemented,
		"AdminForceDeleteMachine: host "+id+" was ingested through DPF; the DPF work lock and dpf_bmc_rotation cleanup of a force deletion are not ported")
	unchanged("dpf")
	swpsTestExec(t, s, `UPDATE machines SET dpf = '{"enabled":false,"used_for_ingestion":false}'::jsonb WHERE id = $1`, id)

	// The BMC interface's address and MAC do not find the machine.
	for _, query := range []string{h.hostBmcIP, h.hostBmc} {
		resp, err := s.AdminForceDeleteMachine(ctx, &pb.AdminForceDeleteMachineRequest{HostQuery: query})
		if err != nil || resp.ManagedHostMachineId != "" || !resp.AllDone {
			t.Fatalf("query %s: %v, %v", query, resp, err)
		}
	}
	unchanged("BMC queries")

	// A recorded Admin-network acknowledgement requirement.
	swpsTestExec(t, s, `UPDATE machines SET force_delete_requires_admin_ack = true WHERE id = $1`, id)
	wantStatus(t, del(&pb.AdminForceDeleteMachineRequest{HostQuery: id}), codes.Unimplemented,
		"AdminForceDeleteMachine: machine "+id+" has a recorded force_delete_requires_admin_ack; waiting for the DPU Admin-network acknowledgement is not ported")
	unchanged("admin ack")
	swpsTestExec(t, s, `UPDATE machines SET force_delete_requires_admin_ack = NULL WHERE id = $1`, id)

	// An instance type association, on the host whichever machine is asked for.
	instanceType := "fdel-it-" + swpsTestTag()
	swpsTestExec(t, s, `INSERT INTO instance_types (id, name) VALUES ($1, $1)`, instanceType)
	swpsTestExec(t, s, `UPDATE machines SET instance_type_id = $2 WHERE id = $1`, id, instanceType)
	for _, query := range []string{id, h.dpu.String()} {
		wantStatus(t, del(&pb.AdminForceDeleteMachineRequest{HostQuery: query}), codes.FailedPrecondition,
			"association with instance type must be removed before deleting machine "+id)
	}
	unchanged("instance type")

	resp, err := s.AdminForceDeleteMachine(ctx, &pb.AdminForceDeleteMachineRequest{HostQuery: id, AllowDeleteWithInstanceType: true})
	if err != nil {
		t.Fatal(err)
	}
	if resp.ManagedHostMachineId != id || !reflect.DeepEqual(resp.DpuMachineIds, []string{h.dpu.String()}) {
		t.Fatalf("response = %v", resp)
	}
	if n := dhcpTestCount(t, s, `SELECT count(*) FROM machines WHERE id IN ($1, $2)`, id, h.dpu.String()); n != 0 {
		t.Fatalf("machines left: %d", n)
	}
	// The acknowledgement requirement was recorded as false before the cleanup.
}

// A DPU without a host gives its loopback IP and ASN back to their pools.
func TestAdminForceDeleteMachineLoneDpuReleasesPools(t *testing.T) {
	s := discTestServer(t, discTestInsecure())
	ctx := context.Background()
	dpu := scoutTestMachine(t, s, machinemodel.MachineTypeDpu, machinemodel.ManagedHostStateCreated{})
	var loopback, asn string
	if err := s.inTx(ctx, func(tx *sql.Tx) (err error) {
		if loopback, err = discPoolAllocate(ctx, tx, discPoolLoopbackIP, discOwnerTypeMachine, dpu.String(), nil); err != nil {
			return err
		}
		asn, err = discPoolAllocate(ctx, tx, discPoolFnnAsn, discOwnerTypeMachine, dpu.String(), nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	owned := func() int {
		t.Helper()
		return dhcpTestCount(t, s, `SELECT count(*) FROM resource_pool WHERE state->>'owner' = $1`, dpu.String())
	}
	if n := owned(); n != 2 {
		t.Fatalf("pool values owned before the delete: %d", n)
	}

	resp, err := s.AdminForceDeleteMachine(ctx, &pb.AdminForceDeleteMachineRequest{HostQuery: dpu.String()})
	if err != nil {
		t.Fatal(err)
	}
	want := &pb.AdminForceDeleteMachineResponse{AllDone: true, DpuMachineId: dpu.String(), DpuMachineIds: []string{dpu.String()}}
	if resp.String() != want.String() {
		t.Fatalf("response:\n got %v\nwant %v", resp, want)
	}
	if n := dhcpTestCount(t, s, `SELECT count(*) FROM machines WHERE id = $1`, dpu.String()); n != 0 {
		t.Fatalf("machines left: %d", n)
	}
	if n := owned(); n != 0 {
		t.Fatalf("pool values still owned: %d", n)
	}
	for pool, value := range map[string]string{discPoolLoopbackIP: loopback, discPoolFnnAsn: asn} {
		if got := scoutTestScalar[string](t, s, `SELECT state->>'state' FROM resource_pool WHERE name = $1 AND value = $2`, pool, value); got != "free" {
			t.Fatalf("pool %s value %s is %q", pool, value, got)
		}
	}
}
