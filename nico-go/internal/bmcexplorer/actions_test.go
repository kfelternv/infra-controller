package bmcexplorer

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
)

// The request-shape tests run the Actions client against a Redfish service
// from net/http/httptest, reached through the pool's bmc_proxy override. The
// tests at the end of the file run against the real bmc-mock and are skipped
// unless BMCX_MOCK_ADDR and BMCX_ENDPOINTS name it (see mock_target_test.go).

const (
	actUser     = "root"
	actPassword = "Actions-Test-Passw0rd!"
)

type actRequest struct {
	method, path, body string
	ifMatch            string
	authorized         bool
	forwarded          string
	contentType        string
}

type actReply struct {
	status int
	body   string
}

// actFake is a Redfish service with one manager, one system and one chassis.
type actFake struct {
	srv       *httptest.Server
	vendor    string
	product   string
	systemID  string
	managerID string

	mu sync.Mutex
	// system and manager are merged into the system and manager resources.
	system  map[string]any
	manager map[string]any
	// routes answers "METHOD path" (path below /redfish/v1, no trailing slash).
	routes map[string]actReply
	log    []actRequest
}

func newActFake(t *testing.T, vendor, product string) *actFake {
	t.Helper()
	f := &actFake{vendor: vendor, product: product, systemID: "1", managerID: "bmc",
		system: map[string]any{"PowerState": "On"}, manager: map[string]any{}, routes: map[string]actReply{}}
	if vendor == "Nvidia" {
		f.systemID, f.managerID = "Bluefield", "Bluefield_BMC"
	}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func actMembers(prefix string, ids ...string) map[string]any {
	list := make([]any, 0, len(ids))
	for _, id := range ids {
		list = append(list, map[string]any{"@odata.id": prefix + "/" + id})
	}
	return map[string]any{"Members": list}
}

func (f *actFake) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	path := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/redfish/v1"), "/")
	key := r.Method + " " + path
	user, pass, hasAuth := r.BasicAuth()

	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = append(f.log, actRequest{method: r.Method, path: path, body: string(body), ifMatch: r.Header.Get("If-Match"),
		authorized: hasAuth && user == actUser && pass == actPassword, forwarded: r.Header.Get("Forwarded"),
		contentType: r.Header.Get("Content-Type")})

	reply := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if v != nil {
			_ = json.NewEncoder(w).Encode(v)
		}
	}
	if route, ok := f.routes[key]; ok {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(route.status)
		_, _ = io.WriteString(w, route.body)
		return
	}
	merged := func(base, extra map[string]any) map[string]any {
		for k, v := range extra {
			base[k] = v
		}
		return base
	}
	switch key {
	case "GET ":
		reply(200, map[string]any{"Id": "RootService", "Name": "Root Service", "RedfishVersion": "1.17.0", "Vendor": f.vendor, "Product": f.product})
	case "GET /Managers":
		reply(200, actMembers("/redfish/v1/Managers", f.managerID))
	case "GET /Chassis":
		reply(200, actMembers("/redfish/v1/Chassis", "1"))
	case "GET /Systems":
		reply(200, actMembers("/redfish/v1/Systems", f.systemID))
	case "GET /Systems/" + f.systemID:
		reply(200, merged(map[string]any{"Id": f.systemID, "Bios": map[string]any{"@odata.id": "/redfish/v1/Systems/" + f.systemID + "/Bios"},
			"Links": map[string]any{"ManagedBy": []any{map[string]any{"@odata.id": "/redfish/v1/Managers/" + f.managerID}}}}, f.system))
	case "GET /Managers/" + f.managerID:
		reply(200, merged(map[string]any{"Id": f.managerID}, f.manager))
	default:
		if r.Method == http.MethodGet {
			reply(404, map[string]any{"error": map[string]any{"message": "no such resource"}})
			return
		}
		reply(204, nil)
	}
}

func (f *actFake) route(key string, status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.routes[key] = actReply{status, body}
}

// writes returns the non-GET requests since the last call as
// "METHOD path body", with " [If-Match: v]" appended when the header was sent.
func (f *actFake) writes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, r := range f.log {
		if r.method == http.MethodGet {
			continue
		}
		line := strings.TrimSpace(r.method + " " + r.path + " " + r.body)
		if r.ifMatch != "" {
			line += " [If-Match: " + r.ifMatch + "]"
		}
		out = append(out, line)
	}
	f.log = nil
	return out
}

func (f *actFake) requests() []actRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.log
	f.log = nil
	return out
}

var (
	actBmc = netip.MustParseAddrPort("10.93.0.1:443")
	actMac = nettype.MAC{0x02, 0x93, 0, 0, 0, 1}
)

func (f *actFake) pool(t *testing.T, withCredentials bool) *ActionsPool {
	t.Helper()
	store := secrets.NewMemoryStore()
	if withCredentials {
		key := secrets.BmcCredentials{CredentialType: secrets.BmcRoot{BmcMacAddress: actMac}}
		if err := store.SetCredentials(context.Background(), key, secrets.NewCredentials(actUser, actPassword)); err != nil {
			t.Fatal(err)
		}
	}
	addr := f.srv.Listener.Addr().(*net.TCPAddr)
	return NewActionsPool(store, HostAndPort(addr.IP.String(), uint16(addr.Port)))
}

func (f *actFake) client(t *testing.T) *Actions {
	t.Helper()
	client, err := f.pool(t, true).ClientByMAC(context.Background(), actBmc, actMac)
	if err != nil {
		t.Fatalf("ClientByMAC: %v", err)
	}
	f.requests()
	return client
}

func TestActionsClientCreation(t *testing.T) {
	f := newActFake(t, "Acme", "Test BMC")
	client, err := f.pool(t, true).ClientByMAC(context.Background(), actBmc, actMac)
	if err != nil {
		t.Fatal(err)
	}
	if client.SystemID() != "1" || client.ManagerID() != "bmc" || client.Vendor() != VendorUnknown {
		t.Fatalf("system %q manager %q vendor %v", client.SystemID(), client.ManagerID(), client.Vendor())
	}
	for _, r := range f.requests() {
		// Core's bmc_proxy HostAndPort override names the BMC in `Forwarded`.
		if r.forwarded != "host=10.93.0.1" {
			t.Errorf("%s %s: Forwarded %q", r.method, r.path, r.forwarded)
		}
		if !r.authorized {
			t.Errorf("%s %s: sent without the stored root credentials", r.method, r.path)
		}
	}

	// No stored credentials: no client, and no request.
	_, err = f.pool(t, false).ClientByMAC(context.Background(), actBmc, actMac)
	var actionErr *ActionError
	if !errors.As(err, &actionErr) || actionErr.Kind != ActionErrMissingCredentials {
		t.Fatalf("without credentials: %v", err)
	}
	if got := f.requests(); len(got) != 0 {
		t.Fatalf("%d requests without credentials", len(got))
	}

	// The probe is anonymous.
	if err := f.pool(t, false).ProbeRedfishEndpoint(context.Background(), actBmc); err != nil {
		t.Fatalf("probe: %v", err)
	}
	probe := f.requests()
	if len(probe) != 1 || probe[0].method != http.MethodGet || probe[0].path != "" || probe[0].authorized {
		t.Fatalf("probe requests: %+v", probe)
	}
	f.route("GET ", http.StatusServiceUnavailable, `{}`)
	if err := f.pool(t, false).ProbeRedfishEndpoint(context.Background(), actBmc); err == nil {
		t.Fatal("probe of a failing service root succeeded")
	}
}

func TestActionsRequestShapes(t *testing.T) {
	ctx := context.Background()
	const task = `{"@odata.id":"/redfish/v1/TaskService/Tasks/42","Id":"42","TaskState":"Running"}`
	cases := []struct {
		name            string
		vendor, product string
		setup           func(*actFake)
		call            func(*Actions) error
		want            []string
	}{
		{name: "standard power", vendor: "Acme",
			call: func(a *Actions) error { return a.Power(ctx, PowerForceOff) },
			want: []string{`POST /Systems/1/Actions/ComputerSystem.Reset {"ResetType":"ForceOff"}`}},
		{name: "standard bmc reset", vendor: "Acme",
			call: func(a *Actions) error { return a.BmcReset(ctx) },
			want: []string{`POST /Managers/bmc/Actions/Manager.Reset {"ResetType":"GracefulRestart"}`}},
		{name: "chassis reset", vendor: "Acme",
			call: func(a *Actions) error { return a.ChassisReset(ctx, "Bluefield_ERoT", PowerGracefulRestart) },
			want: []string{`POST /Chassis/Bluefield_ERoT/Actions/Chassis.Reset {"ResetType":"GracefulRestart"}`}},
		{name: "standard ntp servers", vendor: "Acme",
			call: func(a *Actions) error { return a.SetNtpServers(ctx, []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}) },
			want: []string{`PATCH /Managers/bmc/NetworkProtocol {"NTP":{"NTPServers":["10.0.0.1","10.0.0.2","10.0.0.3"],"ProtocolEnabled":true}}`}},
		{name: "no ntp servers sends nothing", vendor: "Acme",
			call: func(a *Actions) error { return a.SetNtpServers(ctx, nil) }},
		{name: "standard utc timezone is a no-op", vendor: "Acme",
			call: func(a *Actions) error { return a.SetUtcTimezone(ctx) }},
		{name: "simple update", vendor: "Acme",
			setup: func(f *actFake) { f.route("POST /UpdateService/Actions/UpdateService.SimpleUpdate", 202, task) },
			call: func(a *Actions) error {
				got, err := a.UpdateFirmwareSimpleUpdate(ctx, "http://pxe/fw/bf.bfb", []string{"redfish/v1/UpdateService/FirmwareInventory/DPU_OS"}, "HTTP")
				if err == nil && got.ID != "42" {
					return errors.New("task id " + got.ID)
				}
				return err
			},
			want: []string{`POST /UpdateService/Actions/UpdateService.SimpleUpdate {"ImageURI":"http://pxe/fw/bf.bfb","Targets":["redfish/v1/UpdateService/FirmwareInventory/DPU_OS"],"TransferProtocol":"HTTP"}`}},
		{name: "dell ntp servers", vendor: "Dell",
			call: func(a *Actions) error { return a.SetNtpServers(ctx, []string{"10.0.0.1", "10.0.0.2"}) },
			want: []string{`PATCH /Managers/bmc/Attributes {"Attributes":{"NTPConfigGroup.1.NTP1":"10.0.0.1","NTPConfigGroup.1.NTP2":"10.0.0.2","NTPConfigGroup.1.NTP3":"","NTPConfigGroup.1.NTPEnable":"Enabled"}}`}},
		{name: "dell ntp servers fall back to DellAttributes on 404", vendor: "Dell",
			setup: func(f *actFake) { f.route("PATCH /Managers/bmc/Attributes", 404, `{}`) },
			call:  func(a *Actions) error { return a.SetNtpServers(ctx, []string{"10.0.0.1"}) },
			want: []string{
				`PATCH /Managers/bmc/Attributes {"Attributes":{"NTPConfigGroup.1.NTP1":"10.0.0.1","NTPConfigGroup.1.NTP2":"","NTPConfigGroup.1.NTP3":"","NTPConfigGroup.1.NTPEnable":"Enabled"}}`,
				`PATCH /Managers/bmc/Oem/Dell/DellAttributes/bmc {"Attributes":{"NTPConfigGroup.1.NTP1":"10.0.0.1","NTPConfigGroup.1.NTP2":"","NTPConfigGroup.1.NTP3":"","NTPConfigGroup.1.NTPEnable":"Enabled"}}`}},
		{name: "dell utc timezone", vendor: "Dell",
			call: func(a *Actions) error { return a.SetUtcTimezone(ctx) },
			want: []string{`PATCH /Managers/bmc/Oem/Dell/DellAttributes/bmc {"Attributes":{"Time.1.Timezone":"UTC"}}`}},
		{name: "hpe force restart is a graceful restart", vendor: "HPE",
			call: func(a *Actions) error { return a.Power(ctx, PowerForceRestart) },
			want: []string{`POST /Systems/1/Actions/ComputerSystem.Reset {"ResetType":"GracefulRestart"}`}},
		{name: "hpe ac powercycle forces off first", vendor: "HPE",
			call: func(a *Actions) error { return a.Power(ctx, PowerACPowercycle) },
			want: []string{
				`POST /Systems/1/Actions/ComputerSystem.Reset {"ResetType":"ForceOff"}`,
				`POST /Systems/1/Actions/Oem/Hpe/HpeComputerSystemExt.SystemReset {"ResetType":"AuxCycle"}`}},
		{name: "hpe ac powercycle of a host that is off", vendor: "HPE",
			setup: func(f *actFake) { f.system["PowerState"] = "Off" },
			call:  func(a *Actions) error { return a.Power(ctx, PowerACPowercycle) },
			want:  []string{`POST /Systems/1/Actions/Oem/Hpe/HpeComputerSystemExt.SystemReset {"ResetType":"AuxCycle"}`}},
		{name: "hpe ntp servers", vendor: "HPE",
			call: func(a *Actions) error { return a.SetNtpServers(ctx, []string{"10.0.0.1"}) },
			want: []string{`PATCH /Managers/bmc/DateTime {"StaticNTPServers":["10.0.0.1",""]}`}},
		{name: "lenovo ac powercycle", vendor: "Lenovo",
			call: func(a *Actions) error { return a.Power(ctx, PowerACPowercycle) },
			want: []string{`POST /Systems/1/Actions/Oem/LenovoComputerSystem.SystemReset {"ResetType":"ACPowerCycle"}`}},
		{name: "lenovo force restart without the SR675 workaround", vendor: "Lenovo",
			setup: func(f *actFake) { f.system["SKU"] = "7D9ACTO1WW" },
			call:  func(a *Actions) error { return a.Power(ctx, PowerForceRestart) },
			want:  []string{`POST /Systems/1/Actions/ComputerSystem.Reset {"ResetType":"ForceRestart"}`}},
		{name: "dpu power on", vendor: "Nvidia", product: "BlueField-3 DPU",
			call: func(a *Actions) error { return a.Power(ctx, PowerOn) },
			want: []string{`POST /Systems/Bluefield/Actions/ComputerSystem.Reset {"ResetType":"On"}`}},
		{name: "dpu enable rshim", vendor: "Nvidia", product: "BlueField-3 DPU",
			call: func(a *Actions) error { return a.EnableRshimBmc(ctx) },
			want: []string{`PATCH /Managers/Bluefield_BMC/Oem/Nvidia {"BmcRShim":{"BmcRShimEnabled":true}}`}},
		{name: "gb200 ac powercycle", vendor: "Nvidia", product: "GB200 NVL",
			call: func(a *Actions) error { return a.Power(ctx, PowerACPowercycle) },
			want: []string{`POST /Chassis/BMC_0/Actions/Oem/NvidiaChassis.AuxPowerReset {"ResetType":"AuxPowerCycle"}`}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newActFake(t, c.vendor, c.product)
			if c.product == "GB200 NVL" {
				f.systemID, f.managerID = "1", "bmc"
			}
			if c.setup != nil {
				c.setup(f)
			}
			client := f.client(t)
			if err := c.call(client); err != nil {
				t.Fatalf("call: %v", err)
			}
			if got := f.writes(); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("requests:\n got %q\nwant %q", got, c.want)
			}
		})
	}
}

func TestActionsErrors(t *testing.T) {
	ctx := context.Background()
	const reset = "POST /Systems/1/Actions/ComputerSystem.Reset"
	type want struct {
		kind        ActionErrorKind
		unsupported bool
		// bmcStatus is the PlatformError::Bmc status; 0 means the error is not one.
		bmcStatus uint16
		// httpStatus is the libredfish HTTPErrorCode status; 0 means not one.
		httpStatus int
		text       string
		// requests is whether the BMC was asked anything.
		requests bool
	}
	cases := []struct {
		name   string
		vendor string
		setup  func(*actFake)
		call   func(*Actions) error
		want   want
	}{
		{name: "standard ac powercycle is not supported", vendor: "Acme",
			call: func(a *Actions) error { return a.Power(ctx, PowerACPowercycle) },
			want: want{kind: ActionErrNotSupported, unsupported: true,
				text: "BMC vendor does not support this operation: AC power cycle not supported on this platform"}},
		{name: "http 409 is an unnecessary operation with BMC status 409", vendor: "Acme",
			setup: func(f *actFake) { f.route(reset, 409, `{}`) },
			call:  func(a *Actions) error { return a.Power(ctx, PowerOn) },
			want:  want{kind: ActionErrUnnecessaryOperation, bmcStatus: 409, requests: true}},
		{name: "http 500 keeps its status", vendor: "Acme",
			setup: func(f *actFake) { f.route(reset, 500, `{"error":"boom"}`) },
			call:  func(a *Actions) error { return a.Power(ctx, PowerOn) },
			want:  want{kind: ActionErrHTTP, bmcStatus: 500, httpStatus: 500, requests: true}},
		{name: "get task 404", vendor: "Acme",
			call: func(a *Actions) error { _, err := a.GetTask(ctx, "missing"); return err },
			want: want{kind: ActionErrHTTP, bmcStatus: 404, httpStatus: 404, requests: true}},
		{name: "standard multipart update is not supported", vendor: "Acme",
			call: func(a *Actions) error {
				_, err := a.UpdateFirmwareMultipart(ctx, "/fw/a.bin", true, time.Second, "Unknown")
				return err
			},
			want: want{kind: ActionErrNotSupported, unsupported: true,
				text: "BMC vendor does not support this operation: Multipart firmware updates not currently supported on this platform"}},
		{name: "standard enable rshim is not supported", vendor: "Acme",
			call: func(a *Actions) error { return a.EnableRshimBmc(ctx) },
			want: want{kind: ActionErrNotSupported, unsupported: true, text: "BMC vendor does not support this operation: enable_rshim_bmc"}},
		{name: "update firmware with a missing file", vendor: "Acme",
			call: func(a *Actions) error { _, err := a.UpdateFirmware(ctx, "/nonexistent/fw.bin"); return err },
			want: want{kind: ActionErrFile}},
		// Vendor paths this port does not implement say so; they are not
		// reported as a BMC answer or as "unsupported by the vendor".
		{name: "dell ac powercycle is not ported", vendor: "Dell",
			call: func(a *Actions) error { return a.Power(ctx, PowerACPowercycle) },
			want: want{kind: ActionErrUnported,
				text: "not ported to nico-go: libredfish dell::Bmc::power(ACPowercycle) (is_lockdown, bios_attributes, perform_ac_power_cycle)"}},
		{name: "supermicro ac powercycle is not ported", vendor: "Supermicro",
			call: func(a *Actions) error { return a.Power(ctx, PowerACPowercycle) },
			want: want{kind: ActionErrUnported, text: "not ported to nico-go: libredfish supermicro::Bmc::power(ACPowercycle) (ac_power_cycle_request)"}},
		{name: "dell multipart update is not ported", vendor: "Dell",
			call: func(a *Actions) error {
				_, err := a.UpdateFirmwareMultipart(ctx, "/fw/a.bin", true, time.Second, "Unknown")
				return err
			},
			want: want{kind: ActionErrUnported, text: "not ported to nico-go: libredfish dell::Bmc::update_firmware_multipart"}},
		{name: "lenovo lockdown is not ported", vendor: "Lenovo",
			call: func(a *Actions) error { return a.LockdownBmc(ctx, false) },
			want: want{kind: ActionErrUnported, text: "not ported to nico-go: libredfish lenovo::Bmc::lockdown_bmc(Disabled)"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newActFake(t, c.vendor, "")
			if c.setup != nil {
				c.setup(f)
			}
			client := f.client(t)
			err := c.call(client)
			var actionErr *ActionError
			if !errors.As(err, &actionErr) {
				t.Fatalf("error %v (%T) is not an *ActionError", err, err)
			}
			status, isBmc := actionErr.BmcStatus()
			httpStatus, isHTTP := actionErr.HTTPStatus()
			if !isHTTP {
				httpStatus = 0
			}
			got := want{kind: actionErr.Kind, unsupported: actionErr.IsUnsupported(), httpStatus: httpStatus, requests: len(f.requests()) > 0}
			if isBmc {
				got.bmcStatus = status
			}
			if c.want.text != "" {
				got.text = actionErr.Error()
			}
			if got != c.want {
				t.Fatalf("\n got %+v\nwant %+v\nerror: %v", got, c.want, err)
			}
			if actionErr.PlatformError() == "" {
				t.Error("empty PlatformError text")
			}
		})
	}
}

func TestActionsReads(t *testing.T) {
	ctx := context.Background()
	f := newActFake(t, "Acme", "")
	client := f.client(t)

	for _, state := range []PowerState{PowerStateOn, PowerStateOff, PowerStatePoweringOn, PowerStatePoweringOff, PowerStatePaused, PowerStateReset, PowerStateUnknown} {
		f.mu.Lock()
		f.system["PowerState"] = string(state)
		f.mu.Unlock()
		if got, err := client.GetPowerState(ctx); err != nil || got != state {
			t.Errorf("power state %q: got %q, %v", state, got, err)
		}
	}
	f.mu.Lock()
	f.system["PowerState"] = "Sideways"
	f.mu.Unlock()
	if got, err := client.GetPowerState(ctx); err == nil {
		t.Errorf("an unknown PowerState was accepted as %q", got)
	}

	// The BMC clock, in whatever offset it reports.
	if got, err := client.ManagerDateTime(ctx); err != nil || got != nil {
		t.Errorf("a manager without DateTime: %v, %v", got, err)
	}
	f.mu.Lock()
	f.manager["DateTime"] = "2026-12-06T10:15:30+02:00"
	f.mu.Unlock()
	got, err := client.ManagerDateTime(ctx)
	if want := time.Date(2026, 12, 6, 8, 15, 30, 0, time.UTC); err != nil || got == nil || !got.Equal(want) || got.Location() != time.UTC {
		t.Errorf("manager DateTime: %v, %v; want %v", got, err, want)
	}
	f.mu.Lock()
	f.manager["DateTime"] = "yesterday"
	f.mu.Unlock()
	if got, err := client.ManagerDateTime(ctx); err == nil {
		t.Errorf("an unparsable DateTime was accepted as %v", got)
	}

	if err := client.GetServiceRoot(ctx); err != nil {
		t.Errorf("service root: %v", err)
	}

	f.route("GET /TaskService/Tasks", 200, `{"Members":[{"@odata.id":"/redfish/v1/TaskService/Tasks/1"},{"@odata.id":"/redfish/v1/TaskService/Tasks/JID_2"}]}`)
	if ids, err := client.GetTasks(ctx); err != nil || !reflect.DeepEqual(ids, []string{"1", "JID_2"}) {
		t.Errorf("tasks: %q, %v", ids, err)
	}

	f.route("GET /TaskService/Tasks/1", 200, `{"Id":"1","Name":"Update","TaskState":"Exception","TaskStatus":"Critical","PercentComplete":40,
		"Messages":[{"MessageId":"Update.1.0.Started","Message":"started"},{"MessageId":"Update.1.0.Failed","Message":"image rejected","MessageArgs":["a"]}]}`)
	task, err := client.GetTask(ctx, "1")
	if err != nil || task.ID != "1" || task.TaskState == nil || *task.TaskState != TaskException || len(task.Messages) != 2 ||
		task.Messages[1].Message != "image rejected" || task.PercentComplete == nil || *task.PercentComplete != 40 {
		t.Errorf("task: %+v, %v", task, err)
	}

	// A task that moved to a job is read from the job.
	f.route("GET /TaskService/Tasks/2", 200, `{"Id":"2","TaskState":"Running",
		"Messages":[{"MessageId":"Update.1.0.OperationTransitionedToJob","Message":"moved","MessageArgs":["/redfish/v1/JobService/Jobs/JID_9"]}]}`)
	f.route("GET /JobService/Jobs/JID_9", 200, `{"Id":"JID_9","Name":"Firmware Update","JobState":"Completed","PercentComplete":100}`)
	task, err = client.GetTask(ctx, "2")
	if err != nil || task.ID != "JID_9" || task.TaskState == nil || *task.TaskState != TaskCompleted {
		t.Errorf("task read from its job: %+v, %v", task, err)
	}
}

func TestActionsUpdateFirmwareUpload(t *testing.T) {
	f := newActFake(t, "Acme", "")
	f.route("POST /UpdateService", 202, `{"Id":"77","TaskState":"New"}`)
	client := f.client(t)
	file := filepath.Join(t.TempDir(), "fw.bin")
	if err := os.WriteFile(file, []byte("\x00firmware\xff"), 0o600); err != nil {
		t.Fatal(err)
	}
	task, err := client.UpdateFirmware(context.Background(), file)
	if err != nil || task.ID != "77" || task.TaskState == nil || *task.TaskState != TaskNew {
		t.Fatalf("upload: %+v, %v", task, err)
	}
	got := f.requests()
	if len(got) != 1 || got[0].method != http.MethodPost || got[0].path != "/UpdateService" || got[0].body != "\x00firmware\xff" ||
		got[0].contentType != "application/octet-stream" || !got[0].authorized || got[0].forwarded != "host=10.93.0.1" {
		t.Fatalf("upload request: %+v", got)
	}
}

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		cmp  int
		ok   bool
	}{
		{"1.2.3", "1.2.3", 0, true},
		{"1.2", "1.2.0", 0, true},
		{"1.10", "1.9", 1, true},
		{"6.00.00.00", "7.00.00.00", -1, true},
		{"7.10.30.00", "7.00.00.00", 1, true},
		{"2.1", "2.1.1", -1, true},
		{"1.2-b", "1.2-a", 1, true},
		// A version with no numeric part cannot be compared.
		{"N/A", "1.0", 0, false},
		{"1.0", "unknown", 0, false},
	}
	for _, c := range cases {
		cmp, ok := CompareVersions(c.a, c.b)
		if cmp != c.cmp || ok != c.ok {
			t.Errorf("CompareVersions(%q, %q) = %d, %v; want %d, %v", c.a, c.b, cmp, ok, c.cmp, c.ok)
		}
	}
}

// mockActions builds an Actions client for one bmc-mock endpoint. The mock's
// root password is the site-wide one once an exploration has rotated it and
// the factory one before that.
func mockActions(t *testing.T, proxy *HostPortPair, ep mockEndpoint) *Actions {
	t.Helper()
	pool := NewActionsPool(secrets.NewMemoryStore(), proxy)
	var last error
	for _, password := range []string{mockSitePassword, mockFactoryPassword} {
		client, err := pool.ClientWithCredentials(context.Background(), ep.addr, Credentials{Username: mockFactoryUsername, Password: password})
		if err == nil {
			return client
		}
		last = err
	}
	var actionErr *ActionError
	if errors.As(last, &actionErr) && bmcStatusOf(actionErr) == http.StatusUnauthorized {
		// A BlueField-4's root account is not `root` with either password;
		// the end-to-end test reaches it with the stored credentials.
		t.Skipf("%s: neither the site nor the factory root password authenticates as %s: %v", ep.addr, mockFactoryUsername, last)
	}
	t.Fatalf("%s: no client with the site or factory root password: %v", ep.addr, last)
	return nil
}

func bmcStatusOf(err *ActionError) int {
	status, _ := err.BmcStatus()
	return int(status)
}

// TestMockActionsReads runs the read-only actions against every bmc-mock
// endpoint.
func TestMockActionsReads(t *testing.T) {
	proxy, endpoints := mockEnv(t)
	ctx := context.Background()
	for _, ep := range endpoints {
		t.Run(ep.addr.Addr().String(), func(t *testing.T) {
			if err := NewActionsPool(secrets.NewMemoryStore(), proxy).ProbeRedfishEndpoint(ctx, ep.addr); err != nil {
				t.Fatalf("probe: %v", err)
			}
			client := mockActions(t, proxy, ep)
			t.Logf("vendor %v implementation %s system %q manager %q", client.Vendor(), implNames[client.impl], client.SystemID(), client.ManagerID())
			if err := client.GetServiceRoot(ctx); err != nil {
				t.Errorf("service root: %v", err)
			}
			if client.impl != implDelta {
				state, err := client.GetPowerState(ctx)
				if err != nil {
					t.Errorf("power state: %v", err)
				}
				t.Logf("power state %q", state)
			}
			// The preingestion clock check needs the manager's DateTime.
			bmcTime, err := client.ManagerDateTime(ctx)
			switch {
			case err != nil:
				t.Errorf("manager DateTime: %v", err)
			case bmcTime == nil:
				t.Log("the manager reports no DateTime")
			default:
				t.Logf("manager DateTime %s (%s from now)", bmcTime.Format(time.RFC3339), time.Until(*bmcTime).Round(time.Second))
			}
			// execute_wait_bmc_and_power_on uses the task list as its liveness check.
			// bmc-mock serves TaskService/Tasks/{id} but not the collection.
			var actionErr *ActionError
			if ids, err := client.GetTasks(ctx); errors.As(err, &actionErr) && bmcStatusOf(actionErr) == http.StatusNotFound {
				t.Logf("tasks: mock gap (no TaskService/Tasks collection): %v", err)
			} else if err != nil {
				t.Errorf("tasks: %v", err)
			} else {
				t.Logf("%d tasks", len(ids))
			}
		})
	}
}

// TestMockActionsWrites runs the state-changing actions preingestion uses
// against every bmc-mock endpoint: NTP servers, a host power cycle and a BMC
// reset. It changes the mock, so it also needs BMCX_ACTIONS_WRITE=1.
func TestMockActionsWrites(t *testing.T) {
	proxy, endpoints := mockEnv(t)
	if os.Getenv("BMCX_ACTIONS_WRITE") != "1" {
		t.Skip("BMCX_ACTIONS_WRITE is not 1; skipping the state-changing bmc-mock actions")
	}
	ctx := context.Background()
	for _, ep := range endpoints {
		t.Run(ep.addr.Addr().String(), func(t *testing.T) {
			client := mockActions(t, proxy, ep)
			t.Logf("vendor %v implementation %s", client.Vendor(), implNames[client.impl])
			report := func(what string, err error) {
				var actionErr *ActionError
				switch {
				case err == nil:
					t.Logf("%s: ok", what)
				case errors.As(err, &actionErr) && (actionErr.Kind == ActionErrUnported || actionErr.Kind == ActionErrNotSupported):
					t.Logf("%s: %v", what, err)
				default:
					t.Errorf("%s: %v", what, err)
				}
			}
			report("set NTP servers", client.SetNtpServers(ctx, []string{"192.0.2.1", "192.0.2.2"}))
			report("set UTC timezone", client.SetUtcTimezone(ctx))

			if client.impl != implDelta {
				if err := client.Power(ctx, PowerForceOff); err != nil {
					// A host that is already off answers 409, which is fine.
					var actionErr *ActionError
					var status uint16
					if errors.As(err, &actionErr) {
						status, _ = actionErr.BmcStatus()
					}
					if status != http.StatusConflict {
						t.Errorf("force off: %v", err)
					}
				}
				// The mock changes power state asynchronously.
				deadline := time.Now().Add(30 * time.Second)
				var state PowerState
				var err error
				for time.Now().Before(deadline) {
					if state, err = client.GetPowerState(ctx); err == nil && state == PowerStateOff {
						break
					}
					time.Sleep(time.Second)
				}
				if err != nil || state != PowerStateOff {
					t.Errorf("after force off: power state %q, %v", state, err)
				}
				report("power on", client.Power(ctx, PowerOn))
				deadline = time.Now().Add(30 * time.Second)
				for time.Now().Before(deadline) {
					if state, err = client.GetPowerState(ctx); err == nil && state == PowerStateOn {
						break
					}
					time.Sleep(time.Second)
				}
				if err != nil || state != PowerStateOn {
					t.Errorf("after power on: power state %q, %v", state, err)
				}
			}

			report("BMC reset", client.BmcReset(ctx))
			// The mock BMC restarts; wait for it to answer again.
			pool := NewActionsPool(secrets.NewMemoryStore(), proxy)
			deadline := time.Now().Add(60 * time.Second)
			var err error
			for time.Now().Before(deadline) {
				if err = pool.ProbeRedfishEndpoint(ctx, ep.addr); err == nil {
					break
				}
				time.Sleep(time.Second)
			}
			if err != nil {
				t.Errorf("the BMC did not answer within 60s of its reset: %v", err)
			}
		})
	}
}
