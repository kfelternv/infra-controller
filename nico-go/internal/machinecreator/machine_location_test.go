package machinecreator

import (
	"context"
	"errors"
	"net/netip"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// fakeRMS stands in for the external RMS service only; the identities it is
// asked about and the rows written from its answers are real.
type fakeRMS struct {
	profileErr error
	calls      [][]MachineLocationTarget
	respond    func(targets []MachineLocationTarget) ([]MachineLocationObservation, error)
	block      bool
}

func (f *fakeRMS) ValidateProfile(string) error { return f.profileErr }

func (f *fakeRMS) GetMachineLocations(ctx context.Context, targets []MachineLocationTarget) ([]MachineLocationObservation, error) {
	f.calls = append(f.calls, targets)
	if f.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return f.respond(targets)
}

type fakeCredentials struct {
	known map[nettype.MAC]*BmcCredentials
	fail  nettype.MAC
}

func (f fakeCredentials) BmcRootCredentials(_ context.Context, mac nettype.MAC) (*BmcCredentials, error) {
	if mac == f.fail {
		return nil, errors.New("vault is down")
	}
	return f.known[mac], nil
}

// Step 7: slot and tray are filled from RMS for created hosts.
func TestReconcileMachineLocations(t *testing.T) {
	ce := newCreatorEnv(t)
	ctx := context.Background()
	ce.seedExpectedRack(t, "rack-a", "profile-a")
	if len(ce.hosts) < 4 {
		t.Fatalf("identified %d hosts, want at least 4", len(ce.hosts))
	}
	hostIPs := make([]netip.Addr, len(ce.hosts))
	for i := range ce.hosts {
		hostIPs[i] = ce.hosts[i].ExploredHost.HostBmcIP
	}
	sort.Slice(hostIPs, func(i, j int) bool { return hostIPs[i].Less(hostIPs[j]) })
	// The third host is created with no rack: never a target. The fourth is
	// not created.
	ipA, ipB, ipNoRack := hostIPs[0], hostIPs[1], hostIPs[2]
	ce.index.machines[ipNoRack].Data.RackID = nil
	ids := map[netip.Addr]string{}
	for _, ip := range []netip.Addr{ipA, ipB, ipNoRack} {
		h := ce.host(t, ip.String())
		if created, err := ce.creator.CreateManagedHost(ctx, &h.ExploredHost, h.Report, ce.index.machines[ip]); err != nil || !created {
			t.Fatalf("create %s = %v, %v", ip, created, err)
		}
		ids[ip] = ce.queryString(t, `SELECT m.id FROM machines m JOIN machine_interfaces mi ON mi.machine_id = m.id
			WHERE mi.mac_address = $1 AND m.id LIKE 'fm100p%'`, ce.site.bmcMacs[ip].HW())
	}
	bmcIPs := []netip.Addr{ipA, ipB, ipNoRack, hostIPs[3]}
	location := func(ip netip.Addr) string {
		return ce.queryString(t, `SELECT coalesce(slot_number::text, 'null') || '/' || coalesce(tray_index::text, 'null')
			FROM machines WHERE id = $1`, ids[ip])
	}
	wantLocations := func(a, b string) {
		t.Helper()
		if got := []string{location(ipA), location(ipB), location(ipNoRack)}; !reflect.DeepEqual(got, []string{a, b, "null/null"}) {
			t.Fatalf("slot/tray = %v, want [%s %s null/null]", got, a, b)
		}
	}

	rms := &fakeRMS{}
	var events []string
	r := &MachineLocationReconciler{
		Pool:         ce.pool,
		RackProfiles: map[string]struct{}{"profile-a": {}},
		Credentials: fakeCredentials{
			known: map[nettype.MAC]*BmcCredentials{ce.site.bmcMacs[ipA]: {Username: "root", Password: "pw"}},
			fail:  ce.site.bmcMacs[ipB],
		},
	}
	r.Events.FetchFailed = func(err string) { events = append(events, "fetch: "+err) }
	r.Events.ResponseMissing = func() { events = append(events, "missing") }
	r.Events.ValueInvalid = func(field string, v uint32) { events = append(events, "invalid "+field) }
	r.Events.PersistenceFailed = func(err, id string) { events = append(events, "persist: "+err) }
	run := func(want ...string) {
		t.Helper()
		events = nil
		if err := r.ReconcileMachineLocations(ctx, bmcIPs); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(events, want) {
			t.Fatalf("events = %q, want %q", events, want)
		}
	}

	// No provider: nothing is read or written.
	run()
	wantLocations("null/null", "null/null")

	// A profile that is not configured, then one the provider rejects: no RMS call.
	r.MachineInfo = rms
	r.RackProfiles = nil
	run()
	r.RackProfiles = map[string]struct{}{"profile-a": {}}
	rms.profileErr = errors.New("profile-a has no compute slots")
	run()
	rms.profileErr = nil
	if len(rms.calls) != 0 {
		t.Fatalf("RMS was called %d times before any target was valid", len(rms.calls))
	}

	// The RMS call fails: an Event, no rows change.
	rms.respond = func([]MachineLocationTarget) ([]MachineLocationObservation, error) {
		return nil, errors.New("rms unavailable")
	}
	run("fetch: rms unavailable")
	wantLocations("null/null", "null/null")

	// The targets are the two racked hosts, with Core's identity columns.
	targets := append([]MachineLocationTarget(nil), rms.calls[0]...)
	sort.Slice(targets, func(i, j int) bool { return targets[i].BmcIP.Less(targets[j].BmcIP) })
	wantTargets := []MachineLocationTarget{
		{NodeID: ids[ipA], RackID: "rack-a", RackProfileID: "profile-a", BmcIP: ipA, BmcMac: ce.site.bmcMacs[ipA],
			Credentials: &BmcCredentials{Username: "root", Password: "pw"}},
		// The credential lookup failed: no credentials, still a target.
		{NodeID: ids[ipB], RackID: "rack-a", RackProfileID: "profile-a", BmcIP: ipB, BmcMac: ce.site.bmcMacs[ipB]},
	}
	if !reflect.DeepEqual(targets, wantTargets) {
		t.Fatalf("targets = %+v, want %+v", targets, wantTargets)
	}

	// The RMS call outlives the deadline.
	rms.block = true
	r.timeout = 50 * time.Millisecond
	run("fetch: RMS slot and tray lookup timed out after 50ms")
	rms.block = false
	r.timeout = 0
	wantLocations("null/null", "null/null")

	// A answers in full, B is absent, and an unrequested node is ignored.
	rms.respond = func([]MachineLocationTarget) ([]MachineLocationObservation, error) {
		return []MachineLocationObservation{
			{NodeID: ids[ipA], SlotNumber: ptr(uint32(7)), TrayIndex: ptr(uint32(2))},
			{NodeID: ids[ipNoRack], SlotNumber: ptr(uint32(9)), TrayIndex: ptr(uint32(9))},
		}, nil
	}
	run("missing")
	wantLocations("7/2", "null/null")

	// A is complete and no longer asked about. B's slot is out of range for
	// an i32: the tray is stored, the slot stays unset.
	rms.calls = nil
	rms.respond = func([]MachineLocationTarget) ([]MachineLocationObservation, error) {
		return []MachineLocationObservation{{NodeID: ids[ipB], SlotNumber: ptr(uint32(1 << 31)), TrayIndex: ptr(uint32(4))}}, nil
	}
	run("invalid slot_number")
	if len(rms.calls) != 1 || len(rms.calls[0]) != 1 || rms.calls[0][0].NodeID != ids[ipB] {
		t.Fatalf("second batch = %+v, want only %s", rms.calls, ids[ipB])
	}
	wantLocations("7/2", "null/4")

	// B is still incomplete; an absent tray keeps the stored one (COALESCE).
	rms.respond = func([]MachineLocationTarget) ([]MachineLocationObservation, error) {
		return []MachineLocationObservation{{NodeID: ids[ipB], SlotNumber: ptr(uint32(8))}}, nil
	}
	run()
	wantLocations("7/2", "8/4")

	// Everything is filled: RMS is not called again.
	rms.calls = nil
	run()
	if len(rms.calls) != 0 {
		t.Fatalf("RMS called for complete machines: %+v", rms.calls)
	}
}
