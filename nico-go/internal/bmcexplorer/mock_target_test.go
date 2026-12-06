package bmcexplorer

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
)

// These tests crawl the real bmc-mock inside machine-a-tron. They run only
// when the environment names it:
//
//	BMCX_MOCK_ADDR   host:port of the bmc-mock listener (used as bmc_proxy)
//	BMCX_ENDPOINTS   comma-separated <bmc ip>=<bmc mac> pairs from the
//	                 machine-a-tron DHCP log lines
//	BMCX_DUMP_DIR    optional directory for the produced report JSON
//
// The exploration rotates each mock BMC's root password to the site-wide
// password below, as Core does, so point it at a machine-a-tron of its own.

const (
	mockSitePassword    = "Bmcx-Site-Passw0rd!"
	mockFactoryUsername = "root"
	mockFactoryPassword = "factory_password"
)

type mockEndpoint struct {
	addr netip.AddrPort
	mac  nettype.MAC
}

func mockEnv(t *testing.T) (*HostPortPair, []mockEndpoint) {
	t.Helper()
	addr, list := os.Getenv("BMCX_MOCK_ADDR"), os.Getenv("BMCX_ENDPOINTS")
	if addr == "" || list == "" {
		t.Skip("BMCX_MOCK_ADDR and BMCX_ENDPOINTS are not set; skipping the bmc-mock crawl")
	}
	proxy, err := ParseHostPortPair(addr)
	if err != nil {
		t.Fatalf("BMCX_MOCK_ADDR: %v", err)
	}
	var endpoints []mockEndpoint
	for _, pair := range strings.Split(list, ",") {
		ip, mac, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if !ok {
			t.Fatalf("BMCX_ENDPOINTS entry %q is not <ip>=<mac>", pair)
		}
		parsedIP, err := netip.ParseAddr(ip)
		if err != nil {
			t.Fatalf("BMCX_ENDPOINTS ip %q: %v", ip, err)
		}
		parsedMAC, err := nettype.ParseMAC(mac)
		if err != nil {
			t.Fatalf("BMCX_ENDPOINTS mac %q: %v", mac, err)
		}
		endpoints = append(endpoints, mockEndpoint{netip.AddrPortFrom(parsedIP, 443), parsedMAC})
	}
	return proxy, endpoints
}

func newMockStore(t *testing.T) secrets.CredentialManager {
	t.Helper()
	store := secrets.NewMemoryStore()
	key := secrets.BmcCredentials{CredentialType: secrets.SiteWideRootForVersion(0)}
	if err := store.SetCredentials(context.Background(), key, secrets.NewCredentials("root", mockSitePassword)); err != nil {
		t.Fatalf("seed site-wide password: %v", err)
	}
	return store
}

// mockKind is what the test expects of an endpoint, decided from the
// anonymous service root the same way an operator would recognize it.
type mockKind struct {
	name     string
	expected *ExpectedEntity
	vendor   *explorermodel.BMCVendor
	isDpu    bool
	// noVendor: the report carries no vendor (bmc_vendor has none for
	// generic AMI hardware).
	noVendor bool
	// mockGap, when set, is the error the mock's missing resource causes;
	// the Rust explorer fails on the same resource.
	mockGap string
	// bf4: the mock has no `service` account, so the first ingestion ends
	// in its rotation error after the root password is already stored.
	bf4 bool
}

func classifyMock(t *testing.T, e *Explorer, ep mockEndpoint) mockKind {
	t.Helper()
	root, err := e.redfish.anonServiceRoot(context.Background(), ep.addr)
	if err != nil {
		t.Fatalf("%s: anonymous service root: %v", ep.addr, err)
	}
	vendor, product := "", ""
	if root.Vendor != nil {
		vendor = *root.Vendor
	}
	if root.Product != nil {
		product = *root.Product
	}
	factory := func(kind ExpectedEntityKind) *ExpectedEntity {
		return &ExpectedEntity{Kind: kind, BMCUsername: mockFactoryUsername, BMCPassword: mockFactoryPassword}
	}
	v := func(b explorermodel.BMCVendor) *explorermodel.BMCVendor { return &b }
	switch {
	case vendor == "Nvidia" && strings.Contains(strings.ToLower(product), "bluefield"):
		bf4 := strings.Contains(strings.ToLower(product), "bluefield 4") || strings.Contains(strings.ToLower(product), "bluefield-4") || strings.Contains(strings.ToLower(product), "bf4")
		return mockKind{name: "dpu " + product, vendor: v(explorermodel.BMCVendorNvidia), isDpu: true, bf4: bf4}
	case product == "P3809":
		return mockKind{name: "switch", expected: factory(ExpectedSwitch), vendor: v(explorermodel.BMCVendorNvidia)}
	case vendor == "" && product == "":
		return mockKind{name: "power shelf", expected: factory(ExpectedPowerShelf)}
	}
	kind := mockKind{name: "host " + vendor + "/" + product, expected: factory(ExpectedMachine)}
	switch {
	case vendor == "AMI":
		kind.noVendor = true
	case vendor == "Supermicro" && product == "Super Server":
		// generic_supermicro: the mock manager has no Oem.Supermicro links.
		kind.mockGap = "BMC has not provided Supermicro lockdown status"
	}
	return kind
}

func dumpReport(t *testing.T, name string, report *explorermodel.EndpointExplorationReport) {
	dir := os.Getenv("BMCX_DUMP_DIR")
	if dir == "" {
		return
	}
	data, err := explorermodel.Marshal(report)
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, name+".json"), data, 0o644); err != nil {
		t.Fatalf("write report: %v", err)
	}
}

func TestMockCrawl(t *testing.T) {
	proxy, endpoints := mockEnv(t)
	ctx := context.Background()
	store := newMockStore(t)
	explorer, err := New(Config{Credentials: store, BMCProxy: proxy, ExploreDriveFirmware: true})
	if err != nil {
		t.Fatal(err)
	}
	explorer.authRetryDelay = 100 * time.Millisecond

	for _, ep := range endpoints {
		t.Run(ep.addr.Addr().String(), func(t *testing.T) {
			kind := classifyMock(t, explorer, ep)
			req := Request{BMCAddress: ep.addr, BMCMAC: ep.mac, Expected: kind.expected}
			rootKey := bmcRootKey(ep.mac)

			// First sight: no per-BMC entry, so the credentials are ingested
			// and the BMC is rotated to the site-wide password.
			report, xerr := explorer.ExploreEndpoint(ctx, req)
			if kind.mockGap != "" {
				if xerr == nil || !strings.Contains(xerr.Error(), kind.mockGap) {
					t.Fatalf("%s: first exploration: got %v, want error containing %q", kind.name, xerr, kind.mockGap)
				}
				// The credentials were still ingested and rotated.
				if got, _ := store.GetCredentials(ctx, rootKey); got == nil || got.Password != mockSitePassword {
					t.Errorf("per-BMC credential after failed crawl = %v, want the site-wide password", got)
				}
				t.Logf("%s: mock gap: %v", kind.name, xerr)
				return
			}
			if kind.bf4 {
				// Root is rotated and stored, then the `service` account
				// rotation fails because the mock has no such account.
				if xerr == nil || !strings.Contains(xerr.Error(), "resource not found") {
					t.Fatalf("%s: first exploration: got %v, want the service account 404", kind.name, xerr)
				}
				t.Logf("%s: mock gap (no service account): %v", kind.name, xerr)
				if got, _ := store.GetCredentials(ctx, rootKey); got == nil || got.Password != mockSitePassword {
					t.Fatalf("per-BMC credential after failed service rotation = %v, want the site-wide password", got)
				}
				report, xerr = explorer.ExploreEndpoint(ctx, req)
			}
			if xerr != nil {
				t.Fatalf("%s: first exploration: %v", kind.name, xerr)
			}
			dumpReport(t, ep.addr.Addr().String(), report)

			stored, err := store.GetCredentials(ctx, rootKey)
			if err != nil || stored == nil {
				t.Fatalf("no per-BMC credential stored after ingestion: %v", err)
			}
			wantUser := mockFactoryUsername
			if kind.isDpu {
				wantUser = stored.Username // factory user depends on the DPU model
			}
			if stored.Username != wantUser || stored.Password != mockSitePassword {
				t.Fatalf("stored credential = %s/%s, want %s/%s", stored.Username, stored.Password, wantUser, mockSitePassword)
			}

			// Captured before the checks: generating an ID stores it in the
			// report.
			first := mustJSON(t, report)
			checkMockReport(t, kind, ep, report)

			// The factory password no longer works anywhere but the account
			// service; the site-wide one does.
			if xerr := explorer.redfish.validateBmcRootCredentials(ctx, ep.addr, Credentials{stored.Username, mockSitePassword}); xerr != nil {
				t.Fatalf("site-wide password does not authenticate after rotation: %v", xerr)
			}

			// Second pass: established credentials, same report.
			again, xerr := explorer.ExploreEndpoint(ctx, req)
			if xerr != nil {
				t.Fatalf("second exploration: %v", xerr)
			}
			if !reflect.DeepEqual(first, mustJSON(t, again)) {
				t.Errorf("established exploration produced a different report than ingestion: %s",
					strings.Join(jsonDiff("", first, mustJSON(t, again), nil), "; "))
			}

			// A previous Unauthorized stops exploration before any request.
			_, xerr = explorer.ExploreEndpoint(ctx, Request{
				BMCAddress: ep.addr, BMCMAC: ep.mac, Expected: kind.expected,
				LastExplorationError: explorermodel.ErrUnauthorized("x", nil, nil),
			})
			if xerr == nil || xerr.Type != explorermodel.ErrTypeAvoidLockout {
				t.Errorf("after Unauthorized: got %v, want AvoidLockout", xerr)
			}

			// A wrong stored password is an intermittent Unauthorized until
			// the sixth consecutive one.
			wrong := secrets.NewMemoryStore()
			if err := wrong.SetCredentials(ctx, rootKey, secrets.NewCredentials(stored.Username, "not-the-password")); err != nil {
				t.Fatal(err)
			}
			wrongExplorer, _ := New(Config{Credentials: wrong, BMCProxy: proxy})
			_, xerr = wrongExplorer.ExploreEndpoint(ctx, req)
			if kind.name == "power shelf" {
				// The service root names no vendor and the chassis probe needs
				// working credentials, so resolve_redfish_vendor returns the
				// service root's MissingVendor before any credential is judged.
				if xerr == nil || xerr.Type != explorermodel.ErrTypeMissingVendor {
					t.Errorf("power shelf with wrong stored password: got %v, want MissingVendor", xerr)
				}
				freshExplorer, _ := New(Config{Credentials: newMockStore(t), BMCProxy: proxy})
				if _, xerr := freshExplorer.ExploreEndpoint(ctx, req); xerr == nil || xerr.Type != explorermodel.ErrTypeMissingVendor {
					t.Errorf("power shelf reingestion: got %v, want MissingVendor", xerr)
				}
				return
			}
			if xerr == nil || xerr.Type != explorermodel.ErrTypeIntermittentUnauthorized || xerr.ConsecutiveCount != 1 {
				t.Errorf("wrong stored password: got %v, want IntermittentUnauthorized count 1", xerr)
			} else {
				if xerr.ResponseCode == nil || *xerr.ResponseCode != 401 {
					t.Errorf("wrong stored password: response code %v, want 401", xerr.ResponseCode)
				}
				last := explorermodel.ErrIntermittentUnauthorized(xerr.Details, xerr.ResponseBody, xerr.ResponseCode, maxAuthRetries)
				_, escalated := wrongExplorer.ExploreEndpoint(ctx, Request{BMCAddress: ep.addr, BMCMAC: ep.mac, Expected: kind.expected, LastExplorationError: last})
				if escalated == nil || escalated.Type != explorermodel.ErrTypeUnauthorized {
					t.Errorf("sixth wrong password: got %v, want Unauthorized", escalated)
				}
			}

			// Reingested hardware: the per-BMC entry is lost but the BMC is
			// already on the site-wide password. The factory credentials
			// fail, the site-wide fallback validates and restores the entry.
			if !kind.isDpu || stored.Username == "root" {
				fresh := newMockStore(t)
				freshExplorer, _ := New(Config{Credentials: fresh, BMCProxy: proxy})
				freshExplorer.authRetryDelay = 100 * time.Millisecond
				if _, xerr := freshExplorer.ExploreEndpoint(ctx, req); xerr != nil {
					t.Errorf("reingestion with lost per-BMC entry: %v", xerr)
				} else if got, _ := fresh.GetCredentials(ctx, rootKey); got == nil || got.Password != mockSitePassword {
					t.Errorf("reingestion did not restore the per-BMC entry: %v", got)
				}
			}
		})
	}
}

func mustJSON(t *testing.T, report *explorermodel.EndpointExplorationReport) any {
	t.Helper()
	data, err := explorermodel.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// checkMockReport asserts what every report from the mock must hold, and
// what its kind adds.
func checkMockReport(t *testing.T, kind mockKind, ep mockEndpoint, report *explorermodel.EndpointExplorationReport) {
	t.Helper()
	if report.EndpointType != explorermodel.EndpointTypeBmc {
		t.Errorf("EndpointType = %v, want Bmc", report.EndpointType)
	}
	if report.LastExplorationError != nil {
		t.Errorf("LastExplorationError = %v", report.LastExplorationError)
	}
	if report.ServiceRoot == nil {
		t.Fatalf("no ServiceRoot")
	}
	if report.HardwareClass == nil || *report.HardwareClass == "" {
		t.Errorf("no HardwareClass")
	}
	if len(report.Managers) != 1 {
		t.Fatalf("Managers = %d, want 1", len(report.Managers))
	}
	if len(report.Systems) == 0 {
		t.Fatalf("no Systems")
	}
	if len(report.Chassis) == 0 {
		t.Errorf("no Chassis")
	}
	if len(report.Service) != 1 || report.Service[0].ID != "FirmwareInventory" {
		t.Errorf("Service = %+v, want one FirmwareInventory", report.Service)
	}
	if report.MachineSetupStatus == nil {
		t.Errorf("no MachineSetupStatus")
	}

	// The mock BMC's manager interface carries the MAC machine-a-tron used
	// for its DHCP request.
	foundBMCMAC := false
	for _, iface := range report.Managers[0].EthernetInterfaces {
		if iface.MACAddress != nil && *iface.MACAddress == ep.mac {
			foundBMCMAC = true
		}
	}
	if !foundBMCMAC {
		if kind.isDpu {
			t.Errorf("manager interfaces %+v do not include the BMC MAC %s", report.Managers[0].EthernetInterfaces, ep.mac)
		} else {
			t.Logf("mock property: manager interfaces %+v do not carry the DHCP BMC MAC %s", report.Managers[0].EthernetInterfaces, ep.mac)
		}
	}

	if kind.vendor != nil && (report.Vendor == nil || *report.Vendor != *kind.vendor) {
		t.Errorf("Vendor = %v, want %v", report.Vendor, *kind.vendor)
	}
	system := report.Systems[0]
	switch {
	case kind.isDpu:
		if !report.IsDpu() {
			t.Errorf("report.IsDpu() = false for a DPU BMC")
		}
		if system.SerialNumber == nil || *system.SerialNumber == "" {
			t.Errorf("DPU system has no serial number")
		}
		if system.BaseMac == nil {
			t.Errorf("DPU system has no BaseMac")
		}
		if system.Attributes.NicMode == nil {
			if kind.bf4 {
				t.Logf("mock property: BlueField-4 system reports no NIC mode")
			} else {
				t.Errorf("DPU system has no NicMode")
			}
		}
		oob := false
		for _, iface := range system.EthernetInterfaces {
			if iface.ID != nil && strings.Contains(strings.ToLower(*iface.ID), "oob") && iface.MACAddress != nil {
				oob = true
			}
		}
		if !oob {
			t.Errorf("DPU system has no OOB interface with a MAC: %+v", system.EthernetInterfaces)
		}
		if id, err := report.GenerateMachineID(false); err != nil || id == nil {
			t.Errorf("GenerateMachineID: %v, %v", id, err)
		}
	case kind.name == "power shelf":
		if !report.IsPowerShelf() {
			t.Errorf("report.IsPowerShelf() = false")
		}
		if report.Vendor == nil || (*report.Vendor != explorermodel.BMCVendorLiteon && *report.Vendor != explorermodel.BMCVendorDelta) {
			t.Errorf("power shelf Vendor = %v", report.Vendor)
		}
		if report.MachineSetupStatus == nil || !report.MachineSetupStatus.IsDone {
			t.Errorf("power shelf MachineSetupStatus = %+v, want done", report.MachineSetupStatus)
		}
		if id, err := report.GeneratePowerShelfID(); err != nil || id == nil {
			t.Errorf("GeneratePowerShelfID: %v, %v", id, err)
		}
	case kind.name == "switch":
		if !report.IsSwitch() {
			t.Errorf("report.IsSwitch() = false")
		}
		if id, err := report.GenerateSwitchID(); err != nil || id == nil {
			t.Errorf("GenerateSwitchID: %v, %v", id, err)
		}
	default:
		if kind.noVendor {
			// An AMI service root is generic AMI (no vendor), Lenovo AMI or
			// a DGX H100; the report decides.
			if v := report.Vendor; v != nil && *v != explorermodel.BMCVendorNvidia && v.PascalCase() != "LenovoAMI" {
				t.Errorf("AMI host Vendor = %v", v.PascalCase())
			}
		} else if report.Vendor == nil {
			t.Errorf("host Vendor not detected (service root %+v)", report.ServiceRoot)
		}
		if system.SerialNumber == nil || *system.SerialNumber == "" {
			t.Errorf("host system has no serial number")
		}
		if len(report.AllMacAddresses()) == 0 {
			t.Logf("mock property: host report has no MAC addresses (systems expose no ethernet interfaces)")
		}
		if id, err := report.GenerateMachineID(true); err != nil || id == nil {
			t.Errorf("GenerateMachineID: %v, %v", id, err)
		}
	}

	setup := "nil"
	if s := report.MachineSetupStatus; s != nil {
		setup = "done"
		if !s.IsDone {
			keys := make([]string, 0, len(s.Diffs))
			for _, d := range s.Diffs {
				keys = append(keys, d.Key)
			}
			setup = "diffs:" + strings.Join(keys, "|")
		}
	}
	lockdown := "nil"
	if report.LockdownStatus != nil {
		lockdown = report.LockdownStatus.Status.String()
	}
	vendor := "nil"
	if report.Vendor != nil {
		vendor = report.Vendor.PascalCase()
	}
	t.Logf("%s: vendor=%s class=%s systems=%d chassis=%d inventories=%d pcie=%d ifaces=%d integrity=%d/%t secureboot=%v lockdown=%s setup=%s",
		kind.name, vendor, *report.HardwareClass, len(report.Systems), len(report.Chassis), len(report.Service[0].Inventories),
		len(system.PCIeDevices), len(system.EthernetInterfaces), len(report.ComponentIntegrities), report.ComponentIntegrityUnavailable,
		report.SecureBootStatus != nil, lockdown, setup)
}

// jsonDiff lists the paths at which two decoded JSON values differ.
func jsonDiff(path string, a, b any, out []string) []string {
	if len(out) >= 8 {
		return out
	}
	switch av := a.(type) {
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok {
			return append(out, fmt.Sprintf("%s: %v != %v", path, a, b))
		}
		keys := map[string]bool{}
		for k := range av {
			keys[k] = true
		}
		for k := range bv {
			keys[k] = true
		}
		for k := range keys {
			out = jsonDiff(path+"."+k, av[k], bv[k], out)
		}
		return out
	case []any:
		bv, ok := b.([]any)
		if !ok || len(av) != len(bv) {
			return append(out, fmt.Sprintf("%s: %v != %v", path, a, b))
		}
		for i := range av {
			out = jsonDiff(fmt.Sprintf("%s[%d]", path, i), av[i], bv[i], out)
		}
		return out
	}
	if !reflect.DeepEqual(a, b) {
		out = append(out, fmt.Sprintf("%s: %v != %v", path, a, b))
	}
	return out
}
