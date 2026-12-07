package machinecontroller

import (
	"testing"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

// TestMockConnectBMC proves the path every Redfish state takes against the
// bmc-mock: Services.ConnectBMC resolves a machine's BMC through Core's
// tables (bmc_info, machine_interfaces, explored_endpoints) and the stored
// root credentials, and the client reads the power state.
func TestMockConnectBMC(t *testing.T) {
	f, site := newMockFixture(t)
	for _, mh := range site.hosts {
		t.Logf("mock host %s model=%q dpus=%d", mh.host.ip, mh.model, len(mh.dpus))
	}
	t.Logf("explored %d endpoints", len(site.reports))
	for _, e := range site.skipped {
		if len(e) > 400 {
			e = e[:400]
		}
		t.Logf("skipped: %s", e)
	}
	mh := site.mockHostWithDpus(t, "", 2, 0)
	h := f.newMockHost(site, mh, machinemodel.ManagedHostStateCreated{})
	services := &Services{DB: f.pool, BMC: f.bmc, Credentials: f.store, Site: &f.site}
	snap := h.snapshot()
	for _, m := range append([]*machinemodel.Machine{snap.HostSnapshot}, snap.DpuSnapshots...) {
		bmc, err := services.ConnectBMC(bg, m)
		if err != nil {
			t.Fatalf("ConnectBMC(%s): %v", m.ID, err)
		}
		state, err := powerState(bg, bmc)
		if err != nil {
			t.Fatalf("power state of %s: %v", m.ID, err)
		}
		t.Logf("%s power state %s", m.ID, powerStateName(state))
	}
}
