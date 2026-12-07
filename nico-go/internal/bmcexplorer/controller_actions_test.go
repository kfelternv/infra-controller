package bmcexplorer

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
)

// The TestController* tests run the machine controller's BMC operations
// against the bmc-mock named by BMCX_MOCK_ADDR / BMCX_ENDPOINTS (see
// mock_target_test.go). The mock is shared, so a test works on a BMC that is
// still at its factory password and on one already rotated to the site
// password, and puts back what it changes.
//
// The BMCs: a WIWYNN GB200 NVL host, its two BlueField-3 DPUs (the host's
// Riser_Slot{1,2}_BlueField_3_Card network adapters carry the serial numbers
// MT020000000030 and MT020000000033 these two report), and a Dell.
const (
	ctlGb200Host = "10.0.0.32"
	ctlGb200Dpu1 = "10.0.0.29"
	ctlGb200Dpu2 = "10.0.0.15"
	ctlDellHost  = "10.0.0.25"
	// The host PF MAC of ctlGb200Dpu1, which the host lists as boot option
	// Boot0000 "UEFI HTTPv4 (MAC:02000000002F)".
	ctlGb200BootMAC = "02:00:00:00:00:2F"
	// The Dell's NIC.Slot.2-1 network device function.
	ctlDellBootMAC       = "02:00:00:00:00:06"
	ctlDellBootInterface = "NIC.Slot.2-1"
)

// ctlMockEndpoint finds one endpoint of BMCX_ENDPOINTS by IP.
func ctlMockEndpoint(t *testing.T, endpoints []mockEndpoint, ip string) mockEndpoint {
	t.Helper()
	for _, ep := range endpoints {
		if ep.addr.Addr().String() == ip {
			return ep
		}
	}
	t.Skipf("BMCX_ENDPOINTS has no %s", ip)
	return mockEndpoint{}
}

// ctlRotate rotates a factory BMC to the site password the way Core does it:
// one endpoint exploration.
func ctlRotate(t *testing.T, proxy *HostPortPair, ep mockEndpoint) {
	t.Helper()
	explorer, err := New(Config{Credentials: newMockStore(t), BMCProxy: proxy})
	if err != nil {
		t.Fatal(err)
	}
	explorer.authRetryDelay = 100 * time.Millisecond
	kind := classifyMock(t, explorer, ep)
	req := Request{BMCAddress: ep.addr, BMCMAC: ep.mac, Expected: kind.expected}
	if _, xerr := explorer.ExploreEndpoint(context.Background(), req); xerr != nil {
		t.Logf("%s: exploration to rotate the password: %v", ep.addr, xerr)
	}
}

// ctlMockActions is an Actions client with the site password, rotating a BMC
// that is still at its factory password first.
func ctlMockActions(t *testing.T, proxy *HostPortPair, endpoints []mockEndpoint, ip string) *Actions {
	t.Helper()
	ep := ctlMockEndpoint(t, endpoints, ip)
	ctx := context.Background()
	site := Credentials{Username: mockFactoryUsername, Password: mockSitePassword}
	pool := NewActionsPool(secrets.NewMemoryStore(), proxy)
	client, err := pool.ClientWithCredentials(ctx, ep.addr, site)
	if err == nil {
		return client
	}
	ctlRotate(t, proxy, ep)
	client, err2 := pool.ClientWithCredentials(ctx, ep.addr, site)
	if err2 != nil {
		t.Fatalf("%s: no client with the site password (before rotation: %v; after: %v)", ep.addr, err, err2)
	}
	return client
}

func ctlMAC(t *testing.T, s string) nettype.MAC {
	t.Helper()
	mac, err := nettype.ParseMAC(s)
	if err != nil {
		t.Fatal(err)
	}
	return mac
}

func ctlActionErr(err error) *ActionError {
	var actionErr *ActionError
	if errors.As(err, &actionErr) {
		return actionErr
	}
	return nil
}

// ctlWantUnsupported asserts PlatformError::Unsupported.
func ctlWantUnsupported(t *testing.T, what string, err error) {
	t.Helper()
	if actionErr := ctlActionErr(err); actionErr == nil || !actionErr.IsUnsupported() {
		t.Errorf("%s: got %v, want an unsupported error", what, err)
	}
}

// ctlWantHTTP asserts the error a request the mock does not serve ends in.
func ctlWantHTTP(t *testing.T, what string, err error, statuses ...int) {
	t.Helper()
	actionErr := ctlActionErr(err)
	if actionErr == nil {
		t.Errorf("%s: got %v, want an HTTP error (the mock does not serve it)", what, err)
		return
	}
	status, _ := actionErr.HTTPStatus()
	for _, want := range statuses {
		if status == want {
			t.Logf("%s: not served by the mock: %v", what, err)
			return
		}
	}
	t.Errorf("%s: got %v, want HTTP %v", what, err, statuses)
}

// ctlGet reads one resource.
func ctlGet(t *testing.T, a *Actions, api string) jmap {
	t.Helper()
	body, err := a.c.get(context.Background(), api)
	if err != nil {
		t.Fatalf("GET %s: %v", api, ctlAction(err))
	}
	return body
}

func ctlBiosAttr(t *testing.T, a *Actions, key string) any {
	t.Helper()
	return jObj(ctlGet(t, a, "Systems/"+a.c.systemID+"/Bios"), "Attributes")[key]
}

// ctlWaitPower waits for the mock's asynchronous power change.
func ctlWaitPower(t *testing.T, a *Actions, want PowerState) {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(30 * time.Second)
	var state *PowerState
	var err error
	for time.Now().Before(deadline) {
		if state, err = a.PowerState(ctx); err == nil && state != nil && *state == want {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("power state: got %v, %v; want %s", ctlDeref(state), err, want)
}

// ctlSetPower is SetPower where "already in that state" (409) is fine.
func ctlSetPower(t *testing.T, a *Actions, reset ResetType) {
	t.Helper()
	err := a.SetPower(context.Background(), reset)
	if actionErr := ctlActionErr(err); actionErr != nil && actionErr.Kind == ActionErrUnnecessaryOperation {
		return
	}
	if err != nil {
		t.Fatalf("SetPower(%s): %v", reset, err)
	}
}

// ctlPowerCycle checks SetPower and PowerState both ways and leaves the
// system in the power state it was found in.
func ctlPowerCycle(t *testing.T, a *Actions) {
	t.Helper()
	ctx := context.Background()
	initial, err := a.PowerState(ctx)
	if err != nil || initial == nil {
		t.Fatalf("PowerState: %v, %v", initial, err)
	}
	t.Logf("initial power state %s", *initial)
	ctlSetPower(t, a, ResetOn)
	ctlWaitPower(t, a, PowerStateOn)
	progress, err := a.BootProgress(ctx)
	if err != nil {
		t.Errorf("BootProgress: %v", err)
	} else if progress == nil {
		t.Logf("BootProgress while On: the system reports none")
	} else {
		t.Logf("BootProgress while On: LastState %v OemLastState %v", ctlDeref(progress.LastState), ctlDeref(progress.OemLastState))
	}
	ctlSetPower(t, a, ResetForceOff)
	ctlWaitPower(t, a, PowerStateOff)
	ctlWantUnsupported(t, "SetPower(Nmi)", a.SetPower(ctx, ResetNmi))
	if *initial == PowerStateOn {
		ctlSetPower(t, a, ResetOn)
		ctlWaitPower(t, a, PowerStateOn)
	}
}

func ctlDeref[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

func TestControllerGB200Host(t *testing.T) {
	proxy, endpoints := mockEnv(t)
	ctx := context.Background()
	a := ctlMockActions(t, proxy, endpoints, ctlGb200Host)
	if a.impl != implNvidiaGBx00 {
		t.Fatalf("implementation %s, want nvidia_gbx00", implNames[a.impl])
	}
	system := "Systems/" + a.c.systemID
	manager := "Managers/" + a.c.managerID

	t.Run("power", func(t *testing.T) {
		if ok, err := a.AcPowerCycleSupported(ctx); err != nil || !ok {
			t.Errorf("AcPowerCycleSupported = %v, %v; want true", ok, err)
		}
		ctlPowerCycle(t, a)
		// FullPowerCycle is the chassis AuxPowerReset on a GB200.
		if err := a.SetPower(ctx, ResetFullPowerCycle); err != nil {
			t.Errorf("SetPower(FullPowerCycle): %v", err)
		}
	})

	t.Run("event log", func(t *testing.T) {
		_, err := a.GetBmcEventLog(ctx, nil)
		ctlWantHTTP(t, "GetBmcEventLog", err, http.StatusNotFound)
	})

	t.Run("inventory", func(t *testing.T) {
		options, err := a.GetBootOptions(ctx)
		if err != nil || len(options) != 3 {
			t.Fatalf("GetBootOptions = %v, %v; want 3 boot options", options, err)
		}
		option, err := a.GetBootOption(ctx, "Boot0000")
		if err != nil {
			t.Fatalf("GetBootOption: %v", err)
		}
		if option.ID != "Boot0000" || option.DisplayName != "UEFI HTTPv4 (MAC:02000000002F)" || option.UefiDevicePath == nil {
			t.Errorf("GetBootOption = %+v", option)
		}
		if _, err := a.PcieDevices(ctx); err != nil {
			t.Errorf("PcieDevices: %v", err)
		}
		ids, err := a.GetSoftwareInventories(ctx)
		if err != nil || len(ids) == 0 {
			t.Fatalf("GetSoftwareInventories = %v, %v", ids, err)
		}
		for _, id := range ids {
			inv, err := a.GetFirmware(ctx, id)
			if err != nil || inv.ID != id {
				t.Errorf("GetFirmware(%s) = %+v, %v", id, inv, err)
				continue
			}
			if inv.Version != nil && strings.HasPrefix(*inv.Version, "GB200Nvl-") {
				t.Errorf("GetFirmware(%s) version %q keeps the GB200Nvl- prefix", id, *inv.Version)
			}
		}
	})

	t.Run("secure boot", func(t *testing.T) {
		status, err := a.SecureBootStatus(ctx)
		if err != nil || status != SecureBootDisabled {
			t.Fatalf("SecureBootStatus = %q, %v; want Disabled", status, err)
		}
		if err := a.SetSecureBoot(ctx, true); err != nil {
			t.Fatalf("SetSecureBoot(true): %v", err)
		}
		if enable, _ := jBool(ctlGet(t, a, system+"/SecureBoot"), "SecureBootEnable"); !enable {
			t.Errorf("SecureBootEnable after SetSecureBoot(true) = false")
		}
		status, err = a.SecureBootStatus(ctx)
		t.Logf("SecureBootStatus after enabling: %q, %v", status, err)
		if err != nil || status == SecureBootDisabled {
			t.Errorf("SecureBootStatus after enabling = %q, %v; want Pending or Enabled", status, err)
		}
		if err := a.SetSecureBoot(ctx, false); err != nil {
			t.Fatalf("SetSecureBoot(false): %v", err)
		}
		if enable, _ := jBool(ctlGet(t, a, system+"/SecureBoot"), "SecureBootEnable"); enable {
			t.Errorf("SecureBootEnable after SetSecureBoot(false) = true")
		}
		_, err = a.HasPlatformKey(ctx)
		ctlWantHTTP(t, "HasPlatformKey", err, http.StatusNotFound)
		_, err = a.AddPlatformKey(ctx, "-----BEGIN CERTIFICATE-----\nAA==\n-----END CERTIFICATE-----\n")
		ctlWantHTTP(t, "AddPlatformKey", err, http.StatusNotFound, http.StatusMethodNotAllowed)
	})

	t.Run("lockdown", func(t *testing.T) {
		if status, err := a.LockdownStatus(ctx); err != nil || status != nil {
			t.Errorf("LockdownStatus = %v, %v; want none", status, err)
		}
		// libredfish's GB200 lockdown is a successful no-op.
		if ok, err := a.SetLockdown(ctx, LockdownScopeAll, LockdownDesiredEnabled); err != nil || !ok {
			t.Errorf("SetLockdown(All) = %v, %v; want true", ok, err)
		}
		if ok, err := a.SetLockdown(ctx, LockdownScopeBmc, LockdownDesiredEnabled); err != nil || !ok {
			t.Errorf("SetLockdown(Bmc) = %v, %v; want true", ok, err)
		}
		for _, scope := range []LockdownScope{LockdownScopeBmcSystemLockdown, LockdownScopeHost} {
			if ok, err := a.SetLockdown(ctx, scope, LockdownDesiredEnabled); err != nil || ok {
				t.Errorf("SetLockdown(%d) = %v, %v; want false", scope, ok, err)
			}
		}
	})

	t.Run("bmc control", func(t *testing.T) {
		initial, err := a.IpmiOverLanEnabled(ctx)
		if err != nil {
			t.Fatalf("IpmiOverLanEnabled: %v", err)
		}
		for _, want := range []bool{!initial, initial} {
			if err := a.SetIpmiOverLan(ctx, want); err != nil {
				t.Fatalf("SetIpmiOverLan(%v): %v", want, err)
			}
			if got, err := a.IpmiOverLanEnabled(ctx); err != nil || got != want {
				t.Errorf("IpmiOverLanEnabled after SetIpmiOverLan(%v) = %v, %v", want, got, err)
			}
		}
		if controls, err := a.ControlsHostManagementNetworkAccess(ctx); err != nil || controls {
			t.Errorf("ControlsHostManagementNetworkAccess = %v, %v; want false", controls, err)
		}
		if err := a.SetHostManagementNetworkAccess(ctx, true); err != nil {
			t.Errorf("SetHostManagementNetworkAccess: %v", err)
		}
		if err := a.SetEastWestControl(ctx, 0, true); err != nil {
			t.Errorf("SetEastWestControl: %v", err)
		}
		if mac, err := a.SuperNicMacAddress(ctx, 0); err != nil || mac != nil {
			t.Errorf("SuperNicMacAddress = %v, %v; want none", mac, err)
		}
		if controller, err := a.BootController(ctx); err != nil || controller != nil {
			t.Errorf("BootController = %v, %v; want none", controller, err)
		}
		_, err = a.DecommissionController(ctx, "x")
		ctlWantUnsupported(t, "DecommissionController", err)
		_, err = a.CreateVolume(ctx, "x", "y")
		ctlWantUnsupported(t, "CreateVolume", err)
		ctlWantUnsupported(t, "SetNicMode", a.SetNicMode(ctx, NicModeDpu))
		ctlWantUnsupported(t, "SetHostRshim", a.SetHostRshim(ctx, false))
		ctlWantUnsupported(t, "SetHostPrivilegeLevel", a.SetHostPrivilegeLevel(ctx, HostPrivilegeRestricted))
	})

	t.Run("host interface", func(t *testing.T) {
		url := manager + "/EthernetInterfaces/hostusb0"
		want := []any{map[string]any{"Address": "10.0.1.1", "SubnetMask": "255.255.255.0", "Gateway": "0.0.0.0"}}
		check := func(when string, missing bool) {
			t.Helper()
			status, err := a.SettingsStatus(ctx)
			if err != nil {
				t.Fatalf("SettingsStatus %s: %v", when, err)
			}
			if status.IsApplied || len(status.Differences) != 1 || status.Differences[0].Key != "hostusb0.IPv4StaticAddresses" ||
				status.Differences[0].HasActual != missing {
				t.Errorf("SettingsStatus %s = %+v; want one hostusb0 difference, address missing %v", when, status, missing)
			}
		}
		check("with the address present", false)
		if err := a.ApplySettings(ctx, nil); err != nil {
			t.Errorf("ApplySettings with the address present: %v", err)
		}
		ctlWantUnsupported(t, "ApplySettings with attributes", a.ApplySettings(ctx, map[string]any{"x": 1}))

		// Take the address away, as a GB200 BMC that lost it would be, so
		// ApplySettings has to PATCH it back.
		if _, _, _, err := a.reqH(ctx, http.MethodPatch, url, map[string]any{"IPv4StaticAddresses": []any{}}, nil); err != nil {
			t.Logf("PATCH %s to remove the address: not served by the mock: %v", url, ctlAction(err))
			return
		}
		defer func() {
			addresses, _ := jArr(ctlGet(t, a, url), "IPv4StaticAddresses")
			if len(addresses) == 1 {
				return
			}
			if _, _, _, err := a.reqH(ctx, http.MethodPatch, url, map[string]any{"IPv4StaticAddresses": want}, nil); err != nil {
				t.Errorf("restore %s: %v", url, ctlAction(err))
			}
		}()
		if addresses, _ := jArr(ctlGet(t, a, url), "IPv4StaticAddresses"); len(addresses) != 0 {
			t.Logf("the mock kept the hostusb0 address after the PATCH: %v", addresses)
			return
		}
		check("with the address removed", true)
		_, hdr, lerr := a.gb200HostInterfaceForRepair(ctx)
		if lerr != nil {
			t.Fatalf("hostusb0: %v", ctlAction(lerr))
		}
		err := a.ApplySettings(ctx, nil)
		if hdr.Get("ETag") == "" {
			// carbide-redfish refuses to PATCH without an ETag.
			if err == nil || !strings.Contains(err.Error(), "response is missing a usable ETag") {
				t.Errorf("ApplySettings without an ETag: got %v, want the missing-ETag error", err)
			}
			t.Logf("ApplySettings repair: the mock answers hostusb0 without an ETag: %v", err)
			return
		}
		if err != nil {
			t.Fatalf("ApplySettings with the address removed: %v", err)
		}
		check("after the repair", false)
	})

	t.Run("uefi password", func(t *testing.T) {
		const password = "Ctl-Uefi-Passw0rd!"
		outcome, err := a.RotateUefiPasswordCandidates(ctx, []string{"", password}, password)
		if err != nil || !outcome.IsComplete() {
			t.Fatalf("RotateUefiPasswordCandidates = %+v, %v; want complete", outcome, err)
		}
		job, err := a.SetHostUefiPassword(ctx, password)
		if err != nil || job != nil {
			t.Errorf("SetHostUefiPassword = %v, %v; want no job", ctlDeref(job), err)
		}
		if outcome, err := a.ClearUefiPassword(ctx, password); err != nil || !outcome.IsComplete() {
			t.Errorf("ClearUefiPassword = %+v, %v; want complete", outcome, err)
		}
		if exposed, err := a.DpuExposesUefiPassword(ctx); err != nil || exposed {
			t.Errorf("DpuExposesUefiPassword on a host = %v, %v; want false", exposed, err)
		}
	})

	t.Run("operations", func(t *testing.T) {
		_, err := a.PollIdracJob(ctx, "JID_1")
		ctlWantUnsupported(t, "PollIdracJob", err)
		_, err = a.OperationStatus(ctx, RedfishTask("0"))
		ctlWantHTTP(t, "OperationStatus(task 0)", err, http.StatusNotFound)
		_, err = a.OperationStatus(ctx, OperationReference{Kind: OperationRedfishTask, URI: "/redfish/v1/Nothing/0"})
		ctlWantUnsupported(t, "OperationStatus without a task id", err)
		_, err = a.CancelOperation(ctx, IdracJob("JID_1"))
		ctlWantUnsupported(t, "CancelOperation of a vendor job", err)
		// libredfish reads 404 on the DELETE as "already gone" and 405 as
		// unsupported.
		cancellation, err := a.CancelOperation(ctx, RedfishTask("0"))
		t.Logf("CancelOperation(task 0) = %v, %v", cancellation, err)
		if actionErr := ctlActionErr(err); err != nil && (actionErr == nil || !actionErr.IsUnsupported()) {
			t.Errorf("CancelOperation(task 0): %v", err)
		} else if err == nil && cancellation != CancellationStopped {
			t.Errorf("CancelOperation(task 0) = %v; want Stopped", cancellation)
		}
	})

	t.Run("boot order", func(t *testing.T) {
		boot := explorermodel.MachineBootInterfaceTarget{MacAddress: ctlMAC(t, ctlGb200BootMAC)}
		before := systemBootOrder(ctlGet(t, a, system+"/"))
		t.Logf("boot order before: %v", before)
		defer func() {
			if err := a.c.patch(ctx, system+"/Settings", map[string]any{"Boot": map[string]any{"BootOrder": before}}); err != nil {
				t.Errorf("restore the boot order: %v", ctlAction(err))
			}
		}()
		// Start from an order that does not lead with the DPU.
		if len(before) > 0 && before[0] == "Boot0000" {
			other := []string{"Boot0020", "Boot0000", "Boot0001"}
			if err := a.c.patch(ctx, system+"/Settings", map[string]any{"Boot": map[string]any{"BootOrder": other}}); err != nil {
				t.Fatalf("reorder: %v", ctlAction(err))
			}
		}
		if ok, err := a.BootOrderInEffect(ctx, boot); err != nil || ok {
			t.Errorf("BootOrderInEffect before = %v, %v; want false", ok, err)
		}
		outcome, err := a.ConfigureBootOrder(ctx, boot, 2)
		if err != nil || !outcome.IsComplete() {
			t.Fatalf("ConfigureBootOrder = %+v, %v; want complete", outcome, err)
		}
		after := systemBootOrder(ctlGet(t, a, system+"/"))
		if len(after) != 3 || after[0] != "Boot0000" {
			t.Errorf("boot order after ConfigureBootOrder = %v; want Boot0000 first", after)
		}
		if ok, err := a.BootOrderInEffect(ctx, boot); err != nil || !ok {
			t.Errorf("BootOrderInEffect after = %v, %v; want true", ok, err)
		}
		unknown := explorermodel.MachineBootInterfaceTarget{MacAddress: ctlMAC(t, "02:00:00:00:00:FE")}
		if _, err := a.ConfigureBootOrder(ctx, unknown, 2); err == nil ||
			!strings.Contains(err.Error(), "Could not find boot option matching 02:00:00:00:00:FE on HttpIpv4Mac") {
			t.Errorf("ConfigureBootOrder for an unknown MAC: %v", err)
		}
		if ok, err := a.BootOrderInEffect(ctx, unknown); err != nil || ok {
			t.Errorf("BootOrderInEffect for an unknown MAC = %v, %v; want false", ok, err)
		}
	})

	t.Run("boot once", func(t *testing.T) {
		if err := a.BootHTTPOnce(ctx); err != nil {
			t.Fatalf("BootHTTPOnce: %v", err)
		}
		boot := jObj(ctlGet(t, a, system+"/"), "Boot")
		target, _ := jStr(boot, "BootSourceOverrideTarget")
		enabled, _ := jStr(boot, "BootSourceOverrideEnabled")
		if target != "UefiHttp" || enabled != "Once" {
			t.Errorf("boot override after BootHTTPOnce = %q / %q; want UefiHttp / Once", target, enabled)
		}
		restore := map[string]any{"Boot": map[string]string{"BootSourceOverrideTarget": "None", "BootSourceOverrideEnabled": "Disabled"}}
		if err := a.c.patch(ctx, system+"/Settings", restore); err != nil {
			t.Logf("clear the boot override: %v", ctlAction(err))
		}
	})

	t.Run("platform config", func(t *testing.T) {
		cfg := PlatformSiteConfig{SelectedProfile: BiosProfilePerformance}
		boot := &explorermodel.MachineBootInterfaceTarget{MacAddress: ctlMAC(t, ctlGb200BootMAC)}
		// Start from a BIOS machine_setup has not touched.
		if err := a.BiosReset(ctx); err != nil {
			t.Fatalf("BiosReset: %v", err)
		}
		t.Logf("BIOS after BiosReset: %v", jObj(ctlGet(t, a, system+"/Bios"), "Attributes"))
		if ok, err := a.InEffect(ctx, boot); err != nil || ok {
			t.Errorf("InEffect before Apply = %v, %v; want false", ok, err)
		}
		outcome, err := a.Apply(ctx, cfg, boot, 2)
		if err != nil || !outcome.IsComplete() {
			t.Fatalf("Apply = %+v, %v; want complete", outcome, err)
		}
		t.Logf("BIOS after Apply: %v", jObj(ctlGet(t, a, system+"/Bios"), "Attributes"))
		if tpm, shell := ctlBiosAttr(t, a, "TPM"), ctlBiosAttr(t, a, "EmbeddedUefiShell"); tpm != "Enabled" || shell != "Disabled" {
			t.Errorf("BIOS after Apply: TPM %v EmbeddedUefiShell %v; want Enabled, Disabled", tpm, shell)
		}
		if ok, err := a.InEffect(ctx, boot); err != nil || !ok {
			t.Errorf("InEffect after Apply = %v, %v; want true", ok, err)
		}
		// Secure boot on is a difference too.
		if err := a.SetSecureBoot(ctx, true); err != nil {
			t.Fatal(err)
		}
		if ok, err := a.InEffect(ctx, boot); err != nil || ok {
			t.Errorf("InEffect with secure boot enabled = %v, %v; want false", ok, err)
		}
		// machine_setup turns it off again.
		if _, err := a.Apply(ctx, cfg, boot, 2); err != nil {
			t.Fatalf("second Apply: %v", err)
		}
		if enable, _ := jBool(ctlGet(t, a, system+"/SecureBoot"), "SecureBootEnable"); enable {
			t.Errorf("SecureBootEnable after Apply = true")
		}
		_, err = a.DpuSettings(ctx)
		t.Logf("DpuSettings on a host: %v", err)
		// Back to the BIOS defaults.
		if err := a.BiosReset(ctx); err != nil {
			t.Errorf("BiosReset: %v", err)
		}
		t.Logf("BIOS after the final BiosReset: %v", jObj(ctlGet(t, a, system+"/Bios"), "Attributes"))
	})
}

func TestControllerGB200Dpus(t *testing.T) {
	proxy, endpoints := mockEnv(t)
	ctx := context.Background()
	for _, ip := range []string{ctlGb200Dpu1, ctlGb200Dpu2} {
		t.Run(ip, func(t *testing.T) {
			a := ctlMockActions(t, proxy, endpoints, ip)
			if a.impl != implNvidiaDpu {
				t.Fatalf("implementation %s, want nvidia_dpu", implNames[a.impl])
			}
			system := "Systems/" + a.c.systemID
			oemMode := func() any { return ctlGet(t, a, system+"/Oem/Nvidia")["Mode"] }

			t.Run("power", func(t *testing.T) {
				ctlPowerCycle(t, a)
				// Off: not booted. On: the mock DPU reaches OSRunning, unless
				// it is parked in NIC mode (see "nic mode"), where it never
				// boots.
				if finished, _, err := a.DidDpuFinishBooting(ctx); err != nil || finished {
					t.Errorf("DidDpuFinishBooting while off = %v, %v; want false", finished, err)
				}
				parked := oemMode() == "NicMode"
				ctlSetPower(t, a, ResetOn)
				ctlWaitPower(t, a, PowerStateOn)
				deadline := time.Now().Add(15 * time.Second)
				finished := false
				var progress *BootProgress
				var err error
				for !finished && !parked && time.Now().Before(deadline) {
					if finished, progress, err = a.DidDpuFinishBooting(ctx); err != nil {
						t.Fatalf("DidDpuFinishBooting: %v", err)
					}
					time.Sleep(200 * time.Millisecond)
				}
				switch {
				case parked:
					finished, progress, err = a.DidDpuFinishBooting(ctx)
					t.Logf("the DPU is parked in NIC mode and does not boot: DidDpuFinishBooting = %v, %v", finished, err)
					if err != nil || finished != (progress != nil && progress.LastState != nil && *progress.LastState == BootProgressOsRunning) {
						t.Errorf("DidDpuFinishBooting = %v, %v with boot progress %+v", finished, err, progress)
					}
				case !finished || progress == nil || progress.LastState == nil || *progress.LastState != BootProgressOsRunning:
					t.Errorf("DidDpuFinishBooting while on = %v", finished)
				}
				ctlSetPower(t, a, ResetForceOff)
				ctlWaitPower(t, a, PowerStateOff)
			})

			t.Run("event log", func(t *testing.T) {
				entries, err := a.GetBmcEventLog(ctx, nil)
				if err != nil || len(entries) == 0 {
					t.Fatalf("GetBmcEventLog = %v, %v; want entries", entries, err)
				}
				for _, entry := range entries {
					if entry.ID == "" || entry.Message == "" || entry.Created == "" {
						t.Errorf("log entry %+v lacks an id, message or creation time", entry)
					}
				}
				t.Logf("%d log entries, last %q at %s", len(entries), entries[len(entries)-1].Message, entries[len(entries)-1].Created)
				future := time.Now().Add(24 * time.Hour)
				filtered, err := a.GetBmcEventLog(ctx, &future)
				if err != nil {
					t.Fatalf("GetBmcEventLog since tomorrow: %v", err)
				}
				if len(filtered) != 0 {
					t.Errorf("GetBmcEventLog since tomorrow: %d of %d entries; want none", len(filtered), len(entries))
				}
				past := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
				if all, err := a.GetBmcEventLog(ctx, &past); err != nil || len(all) != len(entries) {
					t.Errorf("GetBmcEventLog since 2020: %d entries, %v; want %d", len(all), err, len(entries))
				}
			})

			t.Run("firmware", func(t *testing.T) {
				ids, err := a.GetSoftwareInventories(ctx)
				if err != nil {
					t.Fatalf("GetSoftwareInventories: %v", err)
				}
				uefi := ""
				for _, id := range ids {
					if strings.Contains(id, "DPU_UEFI") {
						uefi = id
					}
				}
				if uefi == "" {
					t.Fatalf("firmware inventory %v has no DPU_UEFI", ids)
				}
				inv, err := a.GetFirmware(ctx, uefi)
				if err != nil || inv.ID != uefi {
					t.Errorf("GetFirmware(%s) = %+v, %v", uefi, inv, err)
				}
			})

			t.Run("nic mode", func(t *testing.T) {
				// Only the DPU mode is requested. machine-a-tron applies a
				// staged NicMode at the next power on and then parks the DPU
				// as a plain NIC for good: it stops booting, a later
				// Mode.Set is never applied, and its host drops it. That
				// cannot be put back without restarting the mock.
				before := oemMode()
				if err := a.SetNicMode(ctx, NicModeDpu); err != nil {
					t.Fatalf("SetNicMode(Dpu): %v", err)
				}
				if got := oemMode(); got != before {
					t.Errorf("Oem/Nvidia Mode = %v right after SetNicMode(Dpu); the mode is staged until a power on, want %v", got, before)
				}
			})

			t.Run("rshim", func(t *testing.T) {
				// The mock accepts both requests and keeps no state for them,
				// so there is nothing to read back.
				if err := a.SetHostRshim(ctx, true); err != nil {
					t.Errorf("SetHostRshim(true): %v", err)
				}
				if err := a.SetHostRshim(ctx, false); err != nil {
					t.Errorf("SetHostRshim(false): %v", err)
				}
				if err := a.EnableBmcRshim(ctx); err != nil {
					t.Errorf("EnableBmcRshim: %v", err)
				}
			})

			t.Run("platform config", func(t *testing.T) {
				before, err := a.DpuSettings(ctx)
				if err != nil {
					t.Fatalf("DpuSettings: %v", err)
				}
				t.Logf("DpuSettings before: %d (HostPrivilegeLevel %v, InternalCPUModel %v)", before,
					ctlBiosAttr(t, a, "HostPrivilegeLevel"), ctlBiosAttr(t, a, "InternalCPUModel"))
				if err := a.ApplyDpu(ctx, PlatformSiteConfig{SelectedProfile: BiosProfilePerformance}); err != nil {
					t.Fatalf("ApplyDpu: %v", err)
				}
				hpl, icm := ctlBiosAttr(t, a, "HostPrivilegeLevel"), ctlBiosAttr(t, a, "InternalCPUModel")
				t.Logf("BIOS after ApplyDpu: HostPrivilegeLevel %v InternalCPUModel %v", hpl, icm)
				if hpl != "Restricted" || icm != "Embedded" {
					t.Errorf("BIOS after ApplyDpu: HostPrivilegeLevel %v InternalCPUModel %v; want Restricted, Embedded", hpl, icm)
				}
				if got, err := a.DpuSettings(ctx); err != nil || got != DpuSettingsInEffect {
					t.Errorf("DpuSettings after ApplyDpu = %d, %v; want in effect", got, err)
				}
				if ok, err := a.InEffect(ctx, nil); err != nil || !ok {
					t.Errorf("InEffect after ApplyDpu = %v, %v; want true", ok, err)
				}
				// machine_setup ends with the one-time HTTP boot.
				boot := jObj(ctlGet(t, a, system+"/"), "Boot")
				target, _ := jStr(boot, "BootSourceOverrideTarget")
				enabled, _ := jStr(boot, "BootSourceOverrideEnabled")
				if target != "UefiHttp" || enabled != "Once" {
					t.Errorf("boot override after ApplyDpu = %q / %q; want UefiHttp / Once", target, enabled)
				}
				if err := a.SetHostPrivilegeLevel(ctx, HostPrivilegePrivileged); err != nil {
					t.Fatalf("SetHostPrivilegeLevel(Privileged): %v", err)
				}
				if got, err := a.DpuSettings(ctx); err != nil || got != DpuSettingsPending {
					t.Errorf("DpuSettings with a privileged host = %d, %v; want pending", got, err)
				}
				if err := a.SetHostPrivilegeLevel(ctx, HostPrivilegeRestricted); err != nil {
					t.Fatalf("SetHostPrivilegeLevel(Restricted): %v", err)
				}
				if err := a.BootHTTPOnce(ctx); err != nil {
					t.Errorf("BootHTTPOnce: %v", err)
				}
			})

			t.Run("uefi password", func(t *testing.T) {
				const password = "Ctl-Dpu-Uefi-Passw0rd!"
				if exposed, err := a.DpuExposesUefiPassword(ctx); err != nil || !exposed {
					t.Fatalf("DpuExposesUefiPassword = %v, %v; want true", exposed, err)
				}
				staged, err := a.SetDpuUefiPassword(ctx, "bluefield", password)
				if err != nil || !staged {
					t.Fatalf("SetDpuUefiPassword = %v, %v; want true", staged, err)
				}
				t.Logf("BIOS CurrentUefiPassword %v UefiPassword %v after SetDpuUefiPassword",
					ctlBiosAttr(t, a, "CurrentUefiPassword"), ctlBiosAttr(t, a, "UefiPassword"))
				if _, err := a.ChangeUefiPassword(ctx, password, "bluefield"); err != nil {
					t.Errorf("ChangeUefiPassword back: %v", err)
				}
			})

			t.Run("unsupported", func(t *testing.T) {
				boot := explorermodel.MachineBootInterfaceTarget{MacAddress: ctlMAC(t, ctlGb200BootMAC)}
				_, err := a.BootOrderInEffect(ctx, boot)
				ctlWantUnsupported(t, "BootOrderInEffect", err)
				_, err = a.ConfigureBootOrder(ctx, boot, 1)
				ctlWantUnsupported(t, "ConfigureBootOrder", err)
				if status, err := a.LockdownStatus(ctx); err != nil || status != nil {
					t.Errorf("LockdownStatus = %v, %v; want none", status, err)
				}
				if ok, err := a.SetLockdown(ctx, LockdownScopeAll, LockdownDesiredEnabled); err != nil || ok {
					t.Errorf("SetLockdown(All) = %v, %v; want false", ok, err)
				}
			})

			t.Run("bios reset", func(t *testing.T) {
				if err := a.BiosReset(ctx); err != nil {
					t.Errorf("BiosReset: %v", err)
				}
				t.Logf("BIOS attributes after BiosReset: %v", jObj(ctlGet(t, a, system+"/Bios"), "Attributes"))
			})
		})
	}
}

// TestControllerDpuFactoryReset resets one DPU BMC to its factory defaults,
// which takes its root password back to the factory one, and rotates it to
// the site password again.
func TestControllerDpuFactoryReset(t *testing.T) {
	proxy, endpoints := mockEnv(t)
	ctx := context.Background()
	ep := ctlMockEndpoint(t, endpoints, ctlGb200Dpu2)
	a := ctlMockActions(t, proxy, endpoints, ctlGb200Dpu2)
	if err := a.ResetToFactoryDefaults(ctx); err != nil {
		t.Fatalf("ResetToFactoryDefaults: %v", err)
	}
	site := Credentials{Username: mockFactoryUsername, Password: mockSitePassword}
	pool := NewActionsPool(secrets.NewMemoryStore(), proxy)
	deadline := time.Now().Add(30 * time.Second)
	var err error
	for time.Now().Before(deadline) {
		if _, err = pool.ClientWithCredentials(ctx, ep.addr, site); err != nil {
			if actionErr := ctlActionErr(err); actionErr != nil && actionErr.Status == http.StatusUnauthorized {
				break
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	if actionErr := ctlActionErr(err); actionErr == nil || actionErr.Status != http.StatusUnauthorized {
		t.Errorf("site password after ResetToFactoryDefaults: got %v, want 401", err)
	}
	// Rotate it as before; the BMC may still be restarting.
	deadline = time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if err = pool.ProbeRedfishEndpoint(ctx, ep.addr); err == nil {
			break
		}
		time.Sleep(time.Second)
	}
	if err != nil {
		t.Fatalf("BMC did not come back: %v", err)
	}
	ctlMockActions(t, proxy, endpoints, ctlGb200Dpu2)
}

func TestControllerDell(t *testing.T) {
	proxy, endpoints := mockEnv(t)
	ctx := context.Background()
	a := ctlMockActions(t, proxy, endpoints, ctlDellHost)
	if a.impl != implDell {
		t.Fatalf("implementation %s, want dell", implNames[a.impl])
	}
	system := "Systems/" + a.c.systemID
	pair := explorermodel.MachineBootInterfaceTarget{MacAddress: ctlMAC(t, ctlDellBootMAC), InterfaceID: ctlDellBootInterface, HasInterfaceID: true}
	macOnly := explorermodel.MachineBootInterfaceTarget{MacAddress: ctlMAC(t, ctlDellBootMAC)}
	idracAttr := func(key string) any {
		return jObj(ctlGet(t, a, a.dellAttributesURL()), "Attributes")[key]
	}
	jobStatus := func(what string, job *string) {
		t.Helper()
		if job == nil {
			t.Errorf("%s: no vendor job", what)
			return
		}
		state, err := a.GetJobState(ctx, *job)
		if err != nil {
			t.Errorf("%s: GetJobState(%s): %v", what, *job, err)
			return
		}
		status, err := a.PollIdracJob(ctx, *job)
		if err != nil {
			t.Errorf("%s: PollIdracJob(%s): %v", what, *job, err)
			return
		}
		t.Logf("%s: job %s state %s, operation status %+v", what, *job, state, status)
		want := map[JobState]OperationStatusKind{
			JobScheduled: OperationAwaitingReset, JobRunning: OperationRunning, JobUnknown: OperationRunning,
			JobCompleted: OperationCompleted, JobFailed: OperationFailed,
		}
		if kind, ok := want[state]; ok && status.Kind != kind {
			t.Errorf("%s: job state %s gave operation status %+v", what, state, status)
		}
	}

	t.Run("reads", func(t *testing.T) {
		_, err := a.GetBmcEventLog(ctx, nil)
		ctlWantUnsupported(t, "GetBmcEventLog", err)
		ctlWantUnsupported(t, "BootHTTPOnce", a.BootHTTPOnce(ctx))
		devices, err := a.PcieDevices(ctx)
		if err != nil || len(devices) == 0 {
			t.Errorf("PcieDevices = %v, %v; want devices", devices, err)
		}
		for _, device := range devices {
			if device.ID == "" || device.Manufacturer == "" || !strings.Contains(strings.ToLower(device.State), "enabled") {
				t.Errorf("PCIe device %+v", device)
			}
		}
		options, err := a.GetBootOptions(ctx)
		if err != nil || len(options) != 2 {
			t.Errorf("GetBootOptions = %v, %v; want 2", options, err)
		}
		if status, err := a.SecureBootStatus(ctx); err != nil || status != SecureBootDisabled {
			t.Errorf("SecureBootStatus = %q, %v; want Disabled", status, err)
		}
		_, err = a.PollIdracJob(ctx, "JID_999999999999")
		ctlWantHTTP(t, "PollIdracJob of an unknown job", err, http.StatusNotFound)
		// The mock R750 serves an empty Storage collection: no BOSS
		// controller.
		if controller, err := a.BootController(ctx); err != nil || controller != nil {
			t.Errorf("BootController = %v, %v; want none", controller, err)
		}
		if ok, err := a.AcPowerCycleSupported(ctx); err != nil {
			t.Errorf("AcPowerCycleSupported: %v", err)
		} else {
			t.Logf("AcPowerCycleSupported = %v", ok)
		}
	})

	t.Run("power", func(t *testing.T) {
		ctlPowerCycle(t, a)
	})

	t.Run("lockdown", func(t *testing.T) {
		want := func(when string, state LockdownState) {
			t.Helper()
			status, err := a.LockdownStatus(ctx)
			if err != nil || status == nil {
				t.Fatalf("LockdownStatus %s: %v, %v", when, status, err)
			}
			if status.Aggregate != state || status.Host != LockdownStateUnknown || status.Bmc != LockdownStateUnknown {
				t.Errorf("LockdownStatus %s = %+v; want %s", when, status, state)
			}
		}
		defer func() {
			if _, err := a.SetLockdown(ctx, LockdownScopeBmc, LockdownDesiredDisabled); err != nil {
				t.Errorf("disable the lockdown: %v", err)
			}
		}()
		want("at the start", LockdownStateDisabled)
		if ok, err := a.SetLockdown(ctx, LockdownScopeAll, LockdownDesiredEnabled); err != nil || !ok {
			t.Fatalf("SetLockdown(All, Enabled) = %v, %v", ok, err)
		}
		want("after enabling", LockdownStateEnabled)
		if got := idracAttr("ServerBoot.1.FirstBootDevice"); got != "PXE" {
			t.Errorf("ServerBoot.1.FirstBootDevice after enabling = %v; want PXE", got)
		}
		// A locked-down iDRAC refuses the UEFI password change and the AC
		// power cycle before any write.
		_, err := a.ChangeUefiPassword(ctx, "", "x")
		if actionErr := ctlActionErr(err); actionErr == nil || !actionErr.IsLockedDown() {
			t.Errorf("ChangeUefiPassword while locked down: got %v, want the lockdown error", err)
		} else if got := actionErr.ControllerPlatformError(); got != "BMC operation is blocked by lockdown" {
			t.Errorf("lockdown platform error = %q", got)
		}
		if err := a.SetPower(ctx, ResetFullPowerCycle); err == nil || !strings.Contains(err.Error(), "Cannot perform AC power cycle while system is locked down") {
			t.Errorf("SetPower(FullPowerCycle) while locked down: %v", err)
		}
		if ok, err := a.SetLockdown(ctx, LockdownScopeBmcSystemLockdown, LockdownDesiredDisabled); err != nil || !ok {
			t.Fatalf("SetLockdown(BmcSystemLockdown, Disabled) = %v, %v", ok, err)
		}
		// System lockdown off with racadm still disabled.
		want("after the iDRAC switch alone", LockdownStatePartial)
		if ok, err := a.SetLockdown(ctx, LockdownScopeAll, LockdownDesiredDisabled); err != nil || !ok {
			t.Fatalf("SetLockdown(All, Disabled) = %v, %v", ok, err)
		}
		want("after disabling", LockdownStateDisabled)
		if ok, err := a.SetLockdown(ctx, LockdownScopeBmc, LockdownDesiredEnabled); err != nil || !ok {
			t.Fatalf("SetLockdown(Bmc, Enabled) = %v, %v", ok, err)
		}
		want("after enabling the BMC scope", LockdownStateEnabled)
		if ok, err := a.SetLockdown(ctx, LockdownScopeBmc, LockdownDesiredDisabled); err != nil || !ok {
			t.Fatalf("SetLockdown(Bmc, Disabled) = %v, %v", ok, err)
		}
		want("at the end", LockdownStateDisabled)
		if ok, err := a.SetLockdown(ctx, LockdownScopeHost, LockdownDesiredEnabled); err != nil || ok {
			t.Errorf("SetLockdown(Host) = %v, %v; want false", ok, err)
		}
	})

	t.Run("boot order", func(t *testing.T) {
		for name, boot := range map[string]explorermodel.MachineBootInterfaceTarget{"pair": pair, "mac": macOnly} {
			if ok, err := a.BootOrderInEffect(ctx, boot); err != nil || !ok {
				t.Errorf("BootOrderInEffect(%s) = %v, %v; want true", name, ok, err)
			}
			// The DPU's HTTP device already leads: no job.
			if outcome, err := a.ConfigureBootOrder(ctx, boot, 1); err != nil || !outcome.IsComplete() {
				t.Errorf("ConfigureBootOrder(%s) = %+v, %v; want complete", name, outcome, err)
			}
		}
		unknown := explorermodel.MachineBootInterfaceTarget{MacAddress: ctlMAC(t, "02:00:00:00:00:FE")}
		if _, err := a.BootOrderInEffect(ctx, unknown); err == nil || !strings.Contains(err.Error(), "could not find network device function for Mac(MacAddress(\"02:00:00:00:00:FE\"))") {
			t.Errorf("BootOrderInEffect for an unknown MAC: %v", err)
		}

		// Put the other option first. libredfish then PATCHes the boot
		// order to Systems/{id}/Settings, which this mock's Dell refuses: it
		// takes a boot order only on the ComputerSystem resource.
		before := systemBootOrder(ctlGet(t, a, system+"/"))
		if len(before) != 2 {
			t.Fatalf("boot order %v", before)
		}
		setOrder := func(order []string) {
			t.Helper()
			if err := a.c.patch(ctx, system, map[string]any{"Boot": map[string]any{"BootOrder": order}}); err != nil {
				t.Fatalf("set the boot order %v: %v", order, ctlAction(err))
			}
		}
		setOrder([]string{before[1], before[0]})
		defer setOrder(before)
		if now := systemBootOrder(ctlGet(t, a, system+"/")); len(now) == 0 || now[0] != before[1] {
			t.Fatalf("the mock did not take the swapped boot order (now %v)", now)
		}
		if ok, err := a.BootOrderInEffect(ctx, pair); err != nil || ok {
			t.Errorf("BootOrderInEffect with the order swapped = %v, %v; want false", ok, err)
		}
		_, err := a.ConfigureBootOrder(ctx, pair, 1)
		ctlWantHTTP(t, "ConfigureBootOrder with the order swapped", err, http.StatusBadRequest)
	})

	t.Run("platform config", func(t *testing.T) {
		cfg := PlatformSiteConfig{SelectedProfile: BiosProfilePerformance}
		t.Logf("BIOS before: %v", jObj(ctlGet(t, a, system+"/Bios"), "Attributes"))
		// The mock's BIOS has no HttpDev1TlsMode until machine_setup writes
		// it; libredfish reports the missing key.
		ok, err := a.InEffect(ctx, &pair)
		if ok || err == nil || !strings.Contains(err.Error(), "HttpDev1TlsMode") {
			t.Errorf("InEffect before Apply = %v, %v; want the missing HttpDev1TlsMode key", ok, err)
		}
		outcome, err := a.Apply(ctx, cfg, &pair, 1)
		if err != nil {
			t.Fatalf("Apply: %v", err)
		}
		jobStatus("Apply", outcome.VendorJobID())
		t.Logf("BIOS after Apply: %v", jObj(ctlGet(t, a, system+"/Bios"), "Attributes"))
		diffs, lerr := a.dellDiffBiosBmcAttr(ctx, &pair)
		t.Logf("differences after Apply: %v, %v", diffs, ctlErr(lerr))
		ok, err = a.InEffect(ctx, &pair)
		if err != nil || ok != (len(diffs) == 0) {
			t.Errorf("InEffect after Apply = %v, %v with differences %v", ok, err, diffs)
		}
		for key, want := range map[string]string{
			"WebServer.1.HostHeaderCheck": "Disabled", "IPMILan.1.Enable": "Enabled", "SSH.1.Enable": "Enabled",
			"IPMISOL.1.BaudRate": "115200", "IPMISOL.1.MinPrivilege": "Administrator",
		} {
			if got := idracAttr(key); got != want {
				t.Errorf("iDRAC attribute %s after Apply = %v; want %s", key, got, want)
			}
		}
		// The MAC alone resolves the same NIC slot through DellNIC.
		slot, lerr := a.dellNicSlotFor(ctx, &macOnly)
		if lerr != nil || slot != ctlDellBootInterface {
			t.Errorf("NIC slot of %s = %q, %v; want %s", ctlDellBootMAC, slot, ctlErr(lerr), ctlDellBootInterface)
		}
		// No boot interface: everything is written, then NoDpu, which is
		// success only for a host expected to have no DPU.
		_, err = a.Apply(ctx, cfg, nil, 1)
		if actionErr := ctlActionErr(err); actionErr == nil || !actionErr.IsNoDpu() {
			t.Errorf("Apply without a boot interface: got %v, want NoDpu", err)
		}
		if outcome, err := a.Apply(ctx, cfg, nil, 0); err != nil || !outcome.IsComplete() {
			t.Errorf("Apply without a boot interface on a zero-DPU host = %+v, %v; want complete", outcome, err)
		}
		// That wrote an empty HttpDev1Interface; write the real one again.
		if _, err := a.Apply(ctx, cfg, &pair, 1); err != nil {
			t.Errorf("final Apply: %v", err)
		}
	})

	t.Run("uefi password", func(t *testing.T) {
		const password = "Ctl-Dell-Uefi-Passw0rd!"
		job, err := a.SetHostUefiPassword(ctx, password)
		if err != nil {
			t.Fatalf("SetHostUefiPassword: %v", err)
		}
		jobStatus("SetHostUefiPassword", job)
		outcome, err := a.ClearUefiPassword(ctx, password)
		if err != nil {
			t.Fatalf("ClearUefiPassword: %v", err)
		}
		jobStatus("ClearUefiPassword", outcome.VendorJobID())
	})

	t.Run("ac power cycle", func(t *testing.T) {
		initial, err := a.PowerState(ctx)
		if err != nil || initial == nil {
			t.Fatalf("PowerState: %v, %v", initial, err)
		}
		if err := a.SetPower(ctx, ResetFullPowerCycle); err != nil {
			t.Fatalf("SetPower(FullPowerCycle): %v", err)
		}
		t.Logf("PowerCycleRequest after SetPower(FullPowerCycle): %v", ctlBiosAttr(t, a, "PowerCycleRequest"))
		// An off system is powered on by it.
		ctlWaitPower(t, a, PowerStateOn)
		if *initial == PowerStateOff {
			ctlSetPower(t, a, ResetForceOff)
			ctlWaitPower(t, a, PowerStateOff)
		}
	})

	t.Run("bios reset", func(t *testing.T) {
		if err := a.BiosReset(ctx); err != nil {
			t.Errorf("BiosReset: %v", err)
		}
		t.Logf("BIOS after BiosReset: %v", jObj(ctlGet(t, a, system+"/Bios"), "Attributes"))
	})
}

// TestControllerPure covers the decisions that need no BMC.
func TestControllerPure(t *testing.T) {
	if id, ok := RedfishTaskID(RedfishTask("42")); !ok || id != "42" {
		t.Errorf("RedfishTaskID = %q, %v", id, ok)
	}
	if _, ok := RedfishTaskID(IdracJob("JID_1")); ok {
		t.Errorf("RedfishTaskID of a vendor job")
	}
	if got := IdracJob("JID_1").URI; got != "/redfish/v1/Managers/iDRAC.Embedded.1/Oem/Dell/Jobs/JID_1" {
		t.Errorf("IdracJob URI = %q", got)
	}
	blank := "  "
	if !idracOutcome(nil).IsComplete() || !idracOutcome(&blank).IsComplete() {
		t.Errorf("idracOutcome without a job id is not complete")
	}
	job := "JID_7"
	if got := idracOutcome(&job).VendorJobID(); got == nil || *got != job {
		t.Errorf("idracOutcome(JID_7).VendorJobID() = %v", ctlDeref(got))
	}
	if got := rustURLEncode("Created ge '2026-01-02T03:04:05Z'"); got != "Created%20ge%20%272026-01-02T03%3A04%3A05Z%27" {
		t.Errorf("rustURLEncode = %q", got)
	}
	paths := []struct {
		path string
		want bool
	}{
		{"MAC(02000000002F,0x1)/IPv4(0.0.0.0,0x0,DHCP,0.0.0.0,0.0.0.0,0.0.0.0)/Uri()", true},
		{"PciRoot(0x0)/Pci(0x1,0x0)/MAC(02000000002f,0x1)/IPv4(0.0.0.0)/Dns(1.1.1.1)/Uri(http://x/y)", true},
		{"MAC(02000000002F,0x1)/IPv6(0000:0000:0000:0000:0000:0000:0000:0000,0x0,Static)/Uri()", false},
		{"MAC(020000000030,0x1)/IPv4(0.0.0.0)/Uri()", false},
		{"MAC(02000000002F,0x1)/IPv4(0.0.0.0)", false},
	}
	for _, c := range paths {
		opt := &BootOption{UefiDevicePath: &c.path}
		if got := gbx00MatchesHTTPIPv4BootOption(opt, "02:00:00:00:00:2F"); got != c.want {
			t.Errorf("gbx00MatchesHTTPIPv4BootOption(%q) = %v; want %v", c.path, got, c.want)
		}
	}
	named := &BootOption{DisplayName: "UEFI HTTPv4 (MAC:02000000002F)"}
	if !gbx00MatchesHTTPIPv4BootOption(named, "02:00:00:00:00:2f") || gbx00MatchesHTTPIPv4BootOption(named, "not-a-mac") {
		t.Errorf("gbx00MatchesHTTPIPv4BootOption by display name")
	}
	for _, c := range []struct {
		expected, actual string
		want             bool
	}{
		{"HTTP Device 1: NIC in Slot 2 Port 1", "HTTP Device 1: NIC in Slot 2 Port 1", true},
		{"HTTP Device 1: NIC in Slot 2 Port 1", "HTTP Device 1: NIC in Slot 2 Port 1 - IPv4", true},
		{"HTTP Device 1: NIC in Slot 2 Port 1", "HTTP Device 1: NIC in Slot 2 Port 10", false},
	} {
		if got := dellBootOptionNameMatches(c.expected, c.actual); got != c.want {
			t.Errorf("dellBootOptionNameMatches(%q, %q) = %v", c.expected, c.actual, got)
		}
	}
	missing := &lrfError{kind: lrfMissingKey, text: "HostPrivilegeLevel", url: "Systems/{}/Bios"}
	if !isDpuBiosAttributesNotReady(missing) || isDpuBiosAttributesNotReady(&lrfError{kind: lrfMissingKey, text: "Attributes", url: "Systems/x/Bios"}) {
		t.Errorf("isDpuBiosAttributesNotReady")
	}
	for _, c := range []struct {
		err  *lrfError
		want string
	}{
		{&lrfError{kind: lrfxNoDpu}, "DPU is not present"},
		{&lrfError{kind: lrfxMissingBootOption, text: "HTTP Device 1: x"}, "boot option not found: HTTP Device 1: x"},
		{&lrfError{kind: lrfxPlatNotReady, text: "absent"}, "BMC is not ready: absent"},
		{&lrfError{kind: lrfxPlatManualIntervention, text: "gb200-host-interface-ipv4-conflict"}, "operation requires manual intervention: gb200-host-interface-ipv4-conflict"},
	} {
		if got := ctlAction(c.err).ControllerPlatformError(); got != c.want {
			t.Errorf("ControllerPlatformError = %q; want %q", got, c.want)
		}
	}
	if !ctlAction(lrfNotSupported("x")).IsUnsupported() || !ctlAction(lrfPlatUnsupported()).IsUnsupported() {
		t.Errorf("NotSupported is not IsUnsupported")
	}
	if ctlErr(nil) != nil {
		t.Errorf("ctlErr(nil) is not a nil error")
	}
}

// TestDellBootController: dell::Bmc::get_boss_controller against a Storage
// collection without and with a BOSS controller, with the drive counts its
// own resource can report.
func TestDellBootController(t *testing.T) {
	const storage = "/Systems/System.Embedded.1/Storage"
	collection := func(ids ...string) actReply {
		body, err := json.Marshal(actMembers("/redfish/v1"+storage, ids...))
		if err != nil {
			t.Fatal(err)
		}
		return actReply{status: 200, body: string(body)}
	}
	two := 2
	zero := 0
	type want struct {
		controller *BootController
	}
	tests := []struct {
		name   string
		routes map[string]actReply
		want   want
	}{
		{name: "empty storage collection",
			routes: map[string]actReply{"GET " + storage: collection()}},
		{name: "no BOSS controller",
			routes: map[string]actReply{"GET " + storage: collection("RAID.Integrated.1-1", "AHCI.Embedded.1-1")}},
		{name: "BOSS controller with two drives",
			routes: map[string]actReply{
				"GET " + storage:                   collection("AHCI.Embedded.1-1", "BOSS.SL.14-1"),
				"GET " + storage + "/BOSS.SL.14-1": {status: 200, body: `{"Id":"BOSS.SL.14-1","Drives":[{"@odata.id":"/d/0"},{"@odata.id":"/d/1"}]}`},
			},
			want: want{controller: &BootController{ID: "BOSS.SL.14-1", DriveCount: &two}}},
		{name: "BOSS controller with no drives",
			routes: map[string]actReply{
				"GET " + storage:                   collection("BOSS.SL.14-1"),
				"GET " + storage + "/BOSS.SL.14-1": {status: 200, body: `{"Id":"BOSS.SL.14-1","Drives":[]}`},
			},
			want: want{controller: &BootController{ID: "BOSS.SL.14-1", DriveCount: &zero}}},
		{name: "BOSS controller that reports no Drives key",
			routes: map[string]actReply{
				"GET " + storage:                   collection("BOSS.SL.14-1"),
				"GET " + storage + "/BOSS.SL.14-1": {status: 200, body: `{"Id":"BOSS.SL.14-1"}`},
			},
			want: want{controller: &BootController{ID: "BOSS.SL.14-1"}}},
		{name: "BOSS controller whose resource cannot be read keeps its id",
			routes: map[string]actReply{
				"GET " + storage:                   collection("BOSS.SL.14-1"),
				"GET " + storage + "/BOSS.SL.14-1": {status: 500, body: `{"error":{}}`},
			},
			want: want{controller: &BootController{ID: "BOSS.SL.14-1"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newActFake(t, "Dell", "Integrated Dell Remote Access Controller")
			for key, reply := range tt.routes {
				f.routes[key] = reply
			}
			a := f.client(t)
			if a.impl != implDell {
				t.Fatalf("implementation %s, want dell", implNames[a.impl])
			}
			got, err := a.BootController(context.Background())
			if err != nil {
				t.Fatalf("BootController: %v", err)
			}
			switch {
			case (got == nil) != (tt.want.controller == nil):
				t.Fatalf("BootController = %+v, want %+v", got, tt.want.controller)
			case got == nil:
			case got.ID != tt.want.controller.ID, (got.DriveCount == nil) != (tt.want.controller.DriveCount == nil),
				got.DriveCount != nil && *got.DriveCount != *tt.want.controller.DriveCount:
				t.Errorf("BootController = %+v (drives %v), want %+v (drives %v)", got, ctlDeref(got.DriveCount), tt.want.controller, ctlDeref(tt.want.controller.DriveCount))
			}
		})
	}

	t.Run("storage collection cannot be read", func(t *testing.T) {
		f := newActFake(t, "Dell", "Integrated Dell Remote Access Controller")
		a := f.client(t)
		_, err := a.BootController(context.Background())
		ctlWantHTTP(t, "BootController", err, http.StatusNotFound)
	})
}
