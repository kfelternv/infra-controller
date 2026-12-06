package machinecreator

import (
	"context"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

// Step 5: the host reconciler on a host with DPUs.
func TestHostReconcilerHostWithDpus(t *testing.T) {
	ce := newCreatorEnv(t)
	ctx := context.Background()
	var failures []string
	reconciler := &HostReconciler{Creator: ce.creator}
	reconciler.Events.ExploredHostFailed = func(ip netip.Addr, err string) { failures = append(failures, ip.String()+": "+err) }
	reconciler.Events.DesiredBootInterfaceFailed = func(_ machinemodel.HostMachineID, err string) { failures = append(failures, err) }
	var phases []string
	reconciler.Events.PhaseFinished = func(phase string, _ time.Duration) { phases = append(phases, phase) }
	h := ce.host(t, "10.0.0.20")
	hosts := []*explorermodel.ExploredManagedHost{&h.ExploredHost}
	run := func(ingested, explored map[netip.Addr]struct{}) {
		t.Helper()
		if err := reconciler.RunSingleIteration(ctx, hosts, nil, ce.index, ingested, explored); err != nil {
			t.Fatal(err)
		}
		if len(failures) != 0 {
			t.Fatalf("failures: %v", failures)
		}
	}

	// A host that does not exist yet is left alone.
	before := ce.tableCounts(t)
	run(nil, nil)
	if after := ce.tableCounts(t); !reflect.DeepEqual(before, after) || len(ce.reconciler.hosts) != 0 {
		t.Fatalf("reconcile of a host that is not created changed rows: %v -> %v (%v)", before, after, ce.reconciler.hosts)
	}
	if !reflect.DeepEqual(phases, []string{PhaseExploredHosts, PhaseDesiredBootInterfaces}) {
		t.Errorf("phases %v", phases)
	}

	if created, err := ce.creator.CreateManagedHost(ctx, &h.ExploredHost, h.Report, ce.index.machines[addr("10.0.0.20")]); err != nil || !created {
		t.Fatalf("create = %v, %v", created, err)
	}
	hostID := ce.queryString(t, "SELECT id FROM machines WHERE id LIKE 'fm100p%'")
	dpuID, _ := h.ExploredHost.Dpus[0].MachineIDIfValidReport()
	oob := dpuOobMacAddress(h.ExploredHost.Dpus[0].Report)
	settled := ce.tableCounts(t)
	asn := ce.queryString(t, "SELECT asn::text FROM machines WHERE id = $1", dpuID.String())
	loopback := ce.queryString(t, "SELECT network_config->>'loopback_ip' FROM machines WHERE id = $1", dpuID.String())
	ce.reconciler.hosts = nil

	// A settled host: nothing changes, the admin address repair runs.
	run(nil, nil)
	if after := ce.tableCounts(t); !reflect.DeepEqual(settled, after) {
		t.Errorf("reconcile of a settled host changed rows: %v -> %v", settled, after)
	}
	if !reflect.DeepEqual(ce.reconciler.hosts, []string{hostID}) {
		t.Errorf("after-commit repair ran for %v", ce.reconciler.hosts)
	}

	// Every BMC ingested and none explored this run: the host is not selected.
	ingested := map[netip.Addr]struct{}{}
	for _, ip := range hostBmcIPs(&h.ExploredHost) {
		ingested[ip] = struct{}{}
	}
	ce.reconciler.hosts = nil
	run(ingested, nil)
	if len(ce.reconciler.hosts) != 0 {
		t.Errorf("an ingested host that was not explored was reconciled: %v", ce.reconciler.hosts)
	}

	// Drift: the DPU's OOB prediction, the host's desired boot interface and
	// the DPU's ASN and loopback on the machine row are gone.
	for _, stmt := range []string{
		"DELETE FROM predicted_machine_interfaces WHERE mac_address = '" + oob.String() + "'",
		"DELETE FROM machine_boot_interfaces",
		"UPDATE machines SET asn = NULL, network_config = jsonb_set(network_config::jsonb, '{loopback_ip}', 'null')::json WHERE id = '" + dpuID.String() + "'",
	} {
		if _, err := ce.pool.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	// Explored this run, so selected although ingested.
	run(ingested, map[netip.Addr]struct{}{h.ExploredHost.Dpus[0].BmcIP: {}})
	if got := ce.queryString(t, "SELECT machine_id || ' ' || expected_network_segment_type::text FROM predicted_machine_interfaces WHERE mac_address = $1", oob.HW()); got != dpuID.String()+" underlay" {
		t.Errorf("OOB prediction after reconcile = %q", got)
	}
	primaryMac := h.ExploredHost.Dpus[0].HostPfMacAddress.String()
	if got := ce.queryString(t, "SELECT desired_mac_address::text || ' ' || selection_source::text FROM machine_boot_interfaces WHERE machine_id = $1", hostID); !strings.EqualFold(got, primaryMac+" legacy_unknown") {
		t.Errorf("desired boot interface after reconcile = %q", got)
	}
	// Core does not backfill the ASN of an existing DPU on an Integrated
	// pool (PreparedDpuAsn::prepare: BestEffort, existing, not remote is
	// Unneeded); the pool value stays allocated to the DPU.
	if got := ce.queryString(t, "SELECT coalesce(asn::text, 'none') FROM machines WHERE id = $1", dpuID.String()); got != "none" {
		t.Errorf("ASN after reconcile = %q, want none", got)
	}
	if owner := ce.queryString(t, "SELECT state->>'owner' FROM resource_pool WHERE name = 'fnn-asn' AND value = $1", asn); owner != dpuID.String() {
		t.Errorf("fnn-asn %s owner = %q", asn, owner)
	}
	if got := ce.queryString(t, "SELECT network_config->>'loopback_ip' FROM machines WHERE id = $1", dpuID.String()); got != loopback {
		t.Errorf("loopback after reconcile = %q, want %s", got, loopback)
	}
	if after := ce.tableCounts(t); !reflect.DeepEqual(settled, after) {
		t.Errorf("reconcile after drift: %v -> %v", settled, after)
	}
}

// Step 5: the host reconciler on a zero-DPU host, and the desired boot
// interface sweep.
func TestHostReconcilerZeroDpuHostAndSweep(t *testing.T) {
	const nic = "02:00:00:00:00:0f"
	ce := newCreatorEnv(t)
	ctx := context.Background()
	var failures []string
	reconciler := &HostReconciler{Creator: ce.creator}
	reconciler.Events.ExploredHostFailed = func(ip netip.Addr, err string) { failures = append(failures, ip.String()+": "+err) }
	ep := ce.site.hosts[addr("10.0.0.15")]
	expected := ce.index.machines[addr("10.0.0.15")]
	expected.DpuPolicy = PolicyNic
	reports := []HostReport{{Address: ep.Address, Report: ep.Report}}
	run := func() {
		t.Helper()
		if err := reconciler.RunSingleIteration(ctx, nil, reports, ce.index, nil, nil); err != nil {
			t.Fatal(err)
		}
		if len(failures) != 0 {
			t.Fatalf("failures: %v", failures)
		}
	}

	// Not created yet: the BMC interface has no machine, nothing happens.
	run()
	if n := ce.queryInt(t, "SELECT count(*) FROM machines"); n != 0 {
		t.Fatalf("%d machines", n)
	}

	if created, err := ce.creator.CreateManagedHost(ctx, &explorermodel.ExploredManagedHost{HostBmcIP: ep.Address}, ep.Report, expected); err != nil || !created {
		t.Fatalf("create = %v, %v", created, err)
	}
	hostID := ce.queryString(t, "SELECT id FROM machines")
	settled := ce.tableCounts(t)
	version := ce.queryString(t, "SELECT desired_version FROM machine_boot_interfaces")
	run()
	if after := ce.tableCounts(t); !reflect.DeepEqual(settled, after) {
		t.Errorf("reconcile of a settled host changed rows: %v -> %v", settled, after)
	}
	if got := ce.queryString(t, "SELECT desired_version FROM machine_boot_interfaces"); got != version {
		t.Errorf("desired version changed: %s -> %s", version, got)
	}

	// The expected machine now declares the NIC primary: the pending
	// prediction is promoted.
	mac := mustMAC(t, nic)
	expected.Interfaces = []ExpectedInterface{{MacAddress: &mac, IsHost: true, Primary: ptr(true)}}
	run()
	if got := ce.queryString(t, "SELECT primary_interface::text FROM predicted_machine_interfaces WHERE mac_address = $1", mac.HW()); got != "true" {
		t.Errorf("prediction primary = %s", got)
	}

	// The report's Redfish id for the NIC changes: the prediction follows.
	if _, err := ce.pool.ExecContext(ctx, "UPDATE predicted_machine_interfaces SET boot_interface_id = 'OLD'"); err != nil {
		t.Fatal(err)
	}
	run()
	if got := ce.queryString(t, "SELECT boot_interface_id FROM predicted_machine_interfaces WHERE mac_address = $1", mac.HW()); got != "DA000000" {
		t.Errorf("prediction boot interface id = %s", got)
	}

	// A MAC-only desired target is completed with the Redfish id by the
	// sweep, in a new generation.
	if _, err := ce.pool.ExecContext(ctx, "UPDATE machine_boot_interfaces SET desired_interface_id = NULL"); err != nil {
		t.Fatal(err)
	}
	if err := reconciler.RunSingleIteration(ctx, nil, nil, ce.index, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := ce.queryString(t, "SELECT desired_mac_address::text || ' ' || desired_interface_id || ' ' || selection_source::text FROM machine_boot_interfaces WHERE machine_id = $1", hostID); got != nic+" DA000000 legacy_unknown" {
		t.Errorf("desired boot interface after the sweep = %q", got)
	}
	if got := ce.queryString(t, "SELECT desired_version FROM machine_boot_interfaces"); got == version || !strings.HasPrefix(got, "V2-") {
		t.Errorf("desired version after enrichment = %s (was %s)", got, version)
	}

	// An unset target is initialized by the sweep.
	if _, err := ce.pool.ExecContext(ctx, "DELETE FROM machine_boot_interfaces"); err != nil {
		t.Fatal(err)
	}
	if err := reconciler.RunSingleIteration(ctx, nil, nil, ce.index, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := ce.queryString(t, "SELECT desired_mac_address::text || ' ' || desired_interface_id FROM machine_boot_interfaces WHERE machine_id = $1", hostID); got != nic+" DA000000" {
		t.Errorf("desired boot interface after the second sweep = %q", got)
	}
}
