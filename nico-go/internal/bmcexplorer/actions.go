package bmcexplorer

// Redfish actions used by the preingestion manager: the libredfish `Redfish`
// trait calls that carbide-bmc-backend's BackendBmc wraps (power control, BMC
// reset, NTP, clock, tasks, firmware upload), ported per vendor
// implementation. The ported behavior is libredfish at local checkout
// 6145110. A vendor path that is not ported returns an ActionError of kind
// ActionErrUnported naming the libredfish function; it never falls back to
// another vendor's behavior.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
)

// SystemPowerControl is libredfish's SystemPowerControl; the value is its
// Display text, which is also the Redfish ResetType sent.
type SystemPowerControl string

const (
	PowerOn               SystemPowerControl = "On"
	PowerGracefulShutdown SystemPowerControl = "GracefulShutdown"
	PowerForceOff         SystemPowerControl = "ForceOff"
	PowerGracefulRestart  SystemPowerControl = "GracefulRestart"
	PowerForceRestart     SystemPowerControl = "ForceRestart"
	PowerACPowercycle     SystemPowerControl = "ACPowercycle"
	PowerPowerCycle       SystemPowerControl = "PowerCycle"
)

// PowerState is libredfish's PowerState.
type PowerState string

const (
	PowerStateOff         PowerState = "Off"
	PowerStateOn          PowerState = "On"
	PowerStatePoweringOff PowerState = "PoweringOff"
	PowerStatePoweringOn  PowerState = "PoweringOn"
	PowerStatePaused      PowerState = "Paused"
	PowerStateReset       PowerState = "Reset"
	PowerStateUnknown     PowerState = "Unknown"
)

// TaskState is libredfish's TaskState.
type TaskState string

const (
	TaskNew         TaskState = "New"
	TaskStarting    TaskState = "Starting"
	TaskRunning     TaskState = "Running"
	TaskSuspended   TaskState = "Suspended"
	TaskInterrupted TaskState = "Interrupted"
	TaskPending     TaskState = "Pending"
	TaskStopping    TaskState = "Stopping"
	TaskCompleted   TaskState = "Completed"
	TaskKilled      TaskState = "Killed"
	TaskException   TaskState = "Exception"
	TaskService     TaskState = "Service"
	TaskCancelling  TaskState = "Cancelling"
	TaskCancelled   TaskState = "Cancelled"
)

var taskStates = map[TaskState]bool{
	TaskNew: true, TaskStarting: true, TaskRunning: true, TaskSuspended: true, TaskInterrupted: true,
	TaskPending: true, TaskStopping: true, TaskCompleted: true, TaskKilled: true, TaskException: true,
	TaskService: true, TaskCancelling: true, TaskCancelled: true,
}

// TaskMessage is libredfish's model::Message.
type TaskMessage struct {
	MessageID   string
	Message     string
	MessageArgs []string
}

// Task is libredfish's model::task::Task.
type Task struct {
	ID              string
	Messages        []TaskMessage
	Name            *string
	TaskState       *TaskState
	TaskStatus      *string
	TaskMonitor     *string
	PercentComplete *uint32
}

// ActionErrorKind classifies an ActionError.
type ActionErrorKind int

const (
	// ActionErrRedfish is any libredfish RedfishError without a kind of its own below.
	ActionErrRedfish ActionErrorKind = iota
	// ActionErrNetwork is RedfishError::NetworkError.
	ActionErrNetwork
	// ActionErrHTTP is RedfishError::HTTPErrorCode; Status is set.
	ActionErrHTTP
	// ActionErrUnnecessaryOperation is RedfishError::UnnecessaryOperation (HTTP 409).
	ActionErrUnnecessaryOperation
	// ActionErrNotSupported is RedfishError::NotSupported.
	ActionErrNotSupported
	// ActionErrFile is RedfishError::FileError.
	ActionErrFile
	// ActionErrMissingCredentials is RedfishClientCreationError::MissingCredentials.
	ActionErrMissingCredentials
	// ActionErrCredentialLookup is RedfishClientCreationError::MissingCredential
	// (the credential store failed).
	ActionErrCredentialLookup
	// ActionErrUnported marks a libredfish vendor path this Go port does not
	// implement. It is not a BMC answer.
	ActionErrUnported
)

// ActionError is the failure of one Redfish action. Error() is the
// libredfish RedfishError Display (or the RedfishClientCreationError Display
// for the two credential kinds); PlatformError() is the Display of the
// carbide-bmc-backend PlatformError the same failure converts to.
type ActionError struct {
	Kind ActionErrorKind
	// Status is the HTTP status for ActionErrHTTP.
	Status int
	// Body is the response body for ActionErrHTTP.
	Body string

	text     string
	platform *platformError
}

func (e *ActionError) Error() string { return e.text }

// PlatformError is the Display of the PlatformError this converts to.
func (e *ActionError) PlatformError() string {
	if e.Kind == ActionErrUnported {
		return e.text
	}
	return e.platform.Error()
}

// IsUnsupported is `matches!(err, PlatformError::Unsupported)`.
func (e *ActionError) IsUnsupported() bool {
	return e.Kind != ActionErrUnported && e.platform.kind == platUnsupported
}

// BmcStatus is the status of a `PlatformError::Bmc { status, .. }`; ok is
// false for every other PlatformError variant.
func (e *ActionError) BmcStatus() (status uint16, ok bool) {
	if e.Kind == ActionErrUnported || e.platform.kind != platBmc {
		return 0, false
	}
	return e.platform.status, true
}

// HTTPStatus is the status of a libredfish `HTTPErrorCode`.
func (e *ActionError) HTTPStatus() (int, bool) { return e.Status, e.Kind == ActionErrHTTP }

func actionFromLrf(err *lrfError) *ActionError {
	if err == nil {
		return nil
	}
	out := &ActionError{Kind: ActionErrRedfish, text: err.Error(), platform: platformFromLrf(err)}
	switch err.kind {
	case lrfNetworkError:
		out.Kind = ActionErrNetwork
	case lrfHTTPErrorCode:
		out.Kind, out.Status, out.Body = ActionErrHTTP, err.status, err.body
	case lrfUnnecessaryOperation:
		out.Kind = ActionErrUnnecessaryOperation
	}
	return out
}

func actionNotSupported(msg string) *ActionError {
	return &ActionError{
		Kind:     ActionErrNotSupported,
		text:     "BMC vendor does not support this operation: " + msg,
		platform: &platformError{kind: platUnsupported},
	}
}

func actionFileError(msg string) *ActionError {
	text := "Issue with file: " + msg
	return &ActionError{Kind: ActionErrFile, text: text, platform: &platformError{kind: platInvalidResponse, message: text}}
}

func actionGeneric(msg string) *ActionError { return actionFromLrf(lrfGeneric(msg)) }

func actionUnported(path string) *ActionError {
	return &ActionError{Kind: ActionErrUnported, text: "not ported to nico-go: libredfish " + path}
}

// actionImpl is the libredfish `Redfish` implementation RedfishStandard::
// set_vendor picks.
type actionImpl int

const (
	implStandard actionImpl = iota
	implAmi
	implViking
	implGiga
	implDell
	implHpe
	implLenovo
	implNvidiaDpu
	implNvidiaGBx00
	implVeraRubin
	implNvidiaGBSwitch
	implNvidiaGH200
	implSupermicro
	implLiteOn
	implDelta
	implSushy
)

var implNames = map[actionImpl]string{
	implStandard: "standard", implAmi: "ami", implViking: "nvidia_viking", implGiga: "giga_computing_ami",
	implDell: "dell", implHpe: "hpe", implLenovo: "lenovo", implNvidiaDpu: "nvidia_dpu",
	implNvidiaGBx00: "nvidia_gbx00", implVeraRubin: "nvidia_vera_rubin", implNvidiaGBSwitch: "nvidia_gbswitch",
	implNvidiaGH200: "nvidia_gh200", implSupermicro: "supermicro", implLiteOn: "liteon_powershelf",
	implDelta: "delta_powershelf", implSushy: "sushy",
}

// ActionsPool is the part of Core's RedfishClientPool the preingestion
// manager uses: authenticated clients by stored BMC root credentials and the
// anonymous service-root probe.
type ActionsPool struct {
	ops         *redfishOps
	credentials secrets.CredentialReader
}

// NewActionsPool builds a pool. proxy is Core's `bmc_proxy` override (nil for
// none).
func NewActionsPool(credentials secrets.CredentialReader, proxy *HostPortPair) *ActionsPool {
	return newActionsPool(credentials, proxy, nil)
}

// NewActionsPoolWithProxySetting builds a pool whose `bmc_proxy` override
// follows a setting that can change at run time (Core's
// `dynamic_settings.bmc_proxy`).
func NewActionsPoolWithProxySetting(credentials secrets.CredentialReader, proxy *ProxySetting) *ActionsPool {
	return newActionsPool(credentials, nil, proxy)
}

func newActionsPool(credentials secrets.CredentialReader, proxy *HostPortPair, dynamic *ProxySetting) *ActionsPool {
	return &ActionsPool{
		ops:         &redfishOps{http: newHTTPClient(lrfConnectTimeout, lrfTimeout, false), proxy: proxy, dynamic: dynamic},
		credentials: credentials,
	}
}

// ClientByMAC is RedfishClientPool::client_by_info: the BMC's root
// credentials (`BmcCredentials { BmcRoot { bmc_mac_address } }`) and an
// auto-detected vendor.
func (p *ActionsPool) ClientByMAC(ctx context.Context, bmc netip.AddrPort, mac nettype.MAC) (*Actions, error) {
	key := secrets.BmcCredentials{CredentialType: secrets.BmcRoot{BmcMacAddress: mac}}
	creds, err := p.credentials.GetCredentials(ctx, key)
	if err != nil {
		return nil, &ActionError{Kind: ActionErrCredentialLookup, text: fmt.Sprintf("missing credential: %s", err),
			platform: &platformError{kind: platAuth, auth: authCredentialsUnavailable}}
	}
	if creds == nil {
		return nil, &ActionError{Kind: ActionErrMissingCredentials, text: fmt.Sprintf("missing credential %s", key.ToKeyStr()),
			platform: &platformError{kind: platAuth, auth: authCredentialsUnavailable}}
	}
	return p.ClientWithCredentials(ctx, bmc, Credentials{Username: creds.Username, Password: creds.Password})
}

// ClientWithCredentials is RedfishClientPool::create_client with explicit
// credentials, `initialize = true` and an auto-detected vendor.
func (p *ActionsPool) ClientWithCredentials(ctx context.Context, bmc netip.AddrPort, creds Credentials) (*Actions, error) {
	c := p.ops.client(bmc, &creds)
	if err := c.initVendor(ctx, nil); err != nil {
		return nil, actionFromLrf(err)
	}
	a := &Actions{c: c}
	a.impl = a.pickImpl(ctx)
	return a, nil
}

// ProbeRedfishEndpoint is RedfishClientPool::probe_redfish_endpoint: an
// anonymous GET of the service root.
func (p *ActionsPool) ProbeRedfishEndpoint(ctx context.Context, bmc netip.AddrPort) error {
	if _, err := p.ops.anonServiceRoot(ctx, bmc); err != nil {
		return actionFromLrf(err)
	}
	return nil
}

// Actions is one initialized libredfish client.
type Actions struct {
	c    *lrfClient
	impl actionImpl
}

func (a *Actions) pickImpl(ctx context.Context) actionImpl {
	switch *a.c.vendor {
	case VendorAMI:
		switch a.c.amiFlavor(ctx) {
		case amiViking:
			return implViking
		case amiGiga:
			return implGiga
		}
		return implAmi
	case VendorLenovoAMI, VendorLenovoGB300:
		return implAmi
	case VendorGigaComputingAMI:
		return implGiga
	case VendorDell:
		return implDell
	case VendorHpe:
		return implHpe
	case VendorLenovo:
		return implLenovo
	case VendorNvidiaDpu:
		return implNvidiaDpu
	case VendorNvidiaGBx00:
		return implNvidiaGBx00
	case VendorVeraRubin:
		return implVeraRubin
	case VendorNvidiaGBSwitch:
		return implNvidiaGBSwitch
	case VendorNvidiaGH200:
		return implNvidiaGH200
	case VendorSupermicro:
		return implSupermicro
	case VendorLiteOnPowerShelf:
		return implLiteOn
	case VendorDeltaPowerShelf:
		return implDelta
	case VendorSushy:
		return implSushy
	}
	return implStandard
}

// Vendor is the vendor the client resolved.
func (a *Actions) Vendor() RedfishVendor { return *a.c.vendor }

// SystemID and ManagerID are the ids create_client resolved.
func (a *Actions) SystemID() string  { return a.c.systemID }
func (a *Actions) ManagerID() string { return a.c.managerID }

// post is RedfishHttpClient::post / post_with_headers.
func (a *Actions) post(ctx context.Context, api string, body any, ifMatch bool) *lrfError {
	_, text, err := a.c.req(ctx, http.MethodPost, api, body, 0, ifMatch, false)
	if err != nil {
		return err
	}
	if len(text) > 0 {
		if _, err := a.c.decodeObject(api, text); err != nil {
			return err
		}
	}
	return nil
}

func resetBody(resetType string) map[string]string { return map[string]string{"ResetType": resetType} }

// standardPower is RedfishStandard::power.
func (a *Actions) standardPower(ctx context.Context, action SystemPowerControl) *ActionError {
	if action == PowerACPowercycle {
		return actionNotSupported("AC power cycle not supported on this platform")
	}
	return actionFromLrf(a.post(ctx, "Systems/"+a.c.systemID+"/Actions/ComputerSystem.Reset", resetBody(string(action)), false))
}

// standardPowerState is RedfishStandard::get_power_state.
func (a *Actions) standardPowerState(ctx context.Context) (PowerState, *ActionError) {
	api := "Systems/" + a.c.systemID + "/"
	system, err := a.c.get(ctx, api)
	if err != nil {
		return "", actionFromLrf(err)
	}
	raw, ok := system["PowerState"]
	if !ok || raw == nil {
		return "", actionFromLrf(&lrfError{kind: lrfMissingKey, text: "PowerState", url: api})
	}
	s, _ := raw.(string)
	switch state := PowerState(s); state {
	case PowerStateOff, PowerStateOn, PowerStatePoweringOff, PowerStatePoweringOn, PowerStatePaused, PowerStateReset, PowerStateUnknown:
		return state, nil
	}
	return "", actionFromLrf(&lrfError{kind: lrfJSONDeserialize, url: a.c.url(api), body: fmt.Sprint(raw),
		source: fmt.Errorf("unknown variant `%v` for PowerState", raw)})
}

// Power is Redfish::power for the client's vendor.
func (a *Actions) Power(ctx context.Context, action SystemPowerControl) error {
	if err := a.power(ctx, action); err != nil {
		return err
	}
	return nil
}

func (a *Actions) power(ctx context.Context, action SystemPowerControl) *ActionError {
	switch a.impl {
	case implDell:
		if action == PowerACPowercycle {
			return actionUnported("dell::Bmc::power(ACPowercycle) (is_lockdown, bios_attributes, perform_ac_power_cycle)")
		}
	case implLenovo:
		if action == PowerACPowercycle {
			return actionFromLrf(a.post(ctx, "Systems/"+a.c.systemID+"/Actions/Oem/LenovoComputerSystem.SystemReset",
				resetBody("ACPowerCycle"), false))
		}
		if action == PowerForceRestart {
			workaround, err := a.lenovoUseWorkaroundForForceRestart(ctx)
			if err != nil {
				return err
			}
			if workaround {
				if err := a.standardPower(ctx, PowerForceOff); err != nil {
					return err
				}
				select {
				case <-time.After(10 * time.Second):
				case <-ctx.Done():
					return actionGeneric(ctx.Err().Error())
				}
				state, err := a.standardPowerState(ctx)
				if err != nil {
					return err
				}
				if state != PowerStateOff {
					return actionGeneric("Server did not turn off within 10 seconds after issuing a ForceOff")
				}
				return a.standardPower(ctx, PowerOn)
			}
		}
	case implHpe:
		if action == PowerForceRestart {
			return a.standardPower(ctx, PowerGracefulRestart)
		}
		if action == PowerACPowercycle {
			state, err := a.standardPowerState(ctx)
			if err != nil {
				return err
			}
			if state != PowerStateOff {
				if err := a.standardPower(ctx, PowerForceOff); err != nil {
					return err
				}
			}
			return actionFromLrf(a.post(ctx, "Systems/"+a.c.systemID+"/Actions/Oem/Hpe/HpeComputerSystemExt.SystemReset",
				resetBody("AuxCycle"), false))
		}
	case implNvidiaDpu:
		if a.c.systemID == "BlueField_0" && (action == PowerForceRestart || action == PowerGracefulRestart) {
			return actionFromLrf(a.post(ctx, "Chassis/BlueField_0/Actions/Oem/NvidiaChassis.Reset", resetBody("ArmReset"), false))
		}
	case implNvidiaGBx00, implVeraRubin, implNvidiaGH200:
		if action == PowerACPowercycle {
			return actionFromLrf(a.post(ctx, "Chassis/BMC_0/Actions/Oem/NvidiaChassis.AuxPowerReset", resetBody("AuxPowerCycle"), false))
		}
	case implSupermicro:
		if action == PowerACPowercycle {
			return actionUnported("supermicro::Bmc::power(ACPowercycle) (ac_power_cycle_request)")
		}
	case implDelta:
		switch action {
		case PowerOn, PowerForceOff, PowerGracefulShutdown:
			return actionUnported("delta_powershelf::Bmc::set_psu_power")
		}
		return actionNotSupported("Delta powershelf supports only PSU on/off, not restart/power-cycle")
	}
	return a.standardPower(ctx, action)
}

// lenovoUseWorkaroundForForceRestart is lenovo::Bmc::
// use_workaround_for_force_restart.
func (a *Actions) lenovoUseWorkaroundForForceRestart(ctx context.Context) (bool, *ActionError) {
	system, err := a.c.get(ctx, "Systems/"+a.c.systemID+"/")
	if err != nil {
		return false, actionFromLrf(err)
	}
	sku, ok := jStr(system, "SKU")
	if !ok {
		return false, actionFromLrf(&lrfError{kind: lrfMissingKey, text: "sku", url: "Systems"})
	}
	if sku != "7D9RCTOLWW" {
		return false, nil
	}
	uefi, aerr := a.lenovoFirmwareVersion(ctx, "UEFI")
	if aerr != nil {
		return false, aerr
	}
	bmc, aerr := a.lenovoFirmwareVersion(ctx, "BMC-Primary")
	if aerr != nil {
		return false, aerr
	}
	uefiCmp, uefiOK := CompareVersions(uefi, "7.10")
	bmcCmp, bmcOK := CompareVersions(bmc, "9.10")
	return uefiOK && uefiCmp == 0 && bmcOK && bmcCmp == 0, nil
}

// lenovoFirmwareVersion is lenovo::Bmc::get_firmware(id).version: Lenovo
// prefixes a build id and a dash, which is trimmed.
func (a *Actions) lenovoFirmwareVersion(ctx context.Context, id string) (string, *ActionError) {
	inv, err := a.c.get(ctx, "UpdateService/FirmwareInventory/"+id)
	if err != nil {
		return "", actionFromLrf(err)
	}
	version, ok := jStr(inv, "Version")
	if !ok {
		return "", nil
	}
	return version[strings.LastIndexByte(version, '-')+1:], nil
}

// GetPowerState is Redfish::get_power_state.
func (a *Actions) GetPowerState(ctx context.Context) (PowerState, error) {
	if a.impl == implDelta {
		return "", actionUnported("delta_powershelf::Bmc::derive_power_state")
	}
	state, err := a.standardPowerState(ctx)
	if err != nil {
		return "", err
	}
	return state, nil
}

// ACPowercycleSupportedByPower is Redfish::ac_powercycle_supported_by_power.
func (a *Actions) ACPowercycleSupportedByPower() bool {
	switch a.impl {
	case implDell, implLenovo, implHpe, implSupermicro, implNvidiaGBx00, implVeraRubin:
		return true
	}
	return false
}

// BmcReset is Redfish::bmc_reset(None).
func (a *Actions) BmcReset(ctx context.Context) error {
	resetType, ifMatch := "GracefulRestart", false
	switch a.impl {
	case implAmi, implGiga:
		resetType = "ForceRestart"
	case implViking:
		resetType, ifMatch = "ForceRestart", true
	}
	if err := a.post(ctx, "Managers/"+a.c.managerID+"/Actions/Manager.Reset", resetBody(resetType), ifMatch); err != nil {
		return actionFromLrf(err)
	}
	return nil
}

// ChassisReset is Redfish::chassis_reset.
func (a *Actions) ChassisReset(ctx context.Context, chassisID string, resetType SystemPowerControl) error {
	if err := a.post(ctx, "Chassis/"+chassisID+"/Actions/Chassis.Reset", resetBody(string(resetType)), false); err != nil {
		return actionFromLrf(err)
	}
	return nil
}

// setManagerNtpServers is RedfishStandard::set_manager_ntp_servers.
func (a *Actions) setManagerNtpServers(ctx context.Context, servers []string) *lrfError {
	if len(servers) == 0 {
		return nil
	}
	api := "Managers/" + a.c.managerID + "/NetworkProtocol"
	body := map[string]any{"NTP": map[string]any{"NTPServers": servers, "ProtocolEnabled": true}}
	switch *a.c.vendor {
	case VendorAMI, VendorLenovoAMI, VendorLenovoGB300, VendorGigaComputingAMI:
		err := a.c.patchWithIfMatch(ctx, api, body)
		if err != nil && err.kind == lrfHTTPErrorCode && err.status == http.StatusAccepted {
			return nil
		}
		return err
	}
	return a.c.patch(ctx, api, body)
}

// SetNtpServers is Redfish::set_ntp_servers.
func (a *Actions) SetNtpServers(ctx context.Context, servers []string) error {
	var err *lrfError
	switch a.impl {
	case implAmi:
		err = a.setManagerNtpServers(ctx, servers[:min(len(servers), 2)])
	case implDell:
		if len(servers) == 0 {
			return nil
		}
		attrs := map[string]string{"NTPConfigGroup.1.NTPEnable": "Enabled"}
		for i, key := range []string{"NTPConfigGroup.1.NTP1", "NTPConfigGroup.1.NTP2", "NTPConfigGroup.1.NTP3"} {
			// Blank unused slots so the set is authoritative.
			attrs[key] = ""
			if i < len(servers) {
				attrs[key] = servers[i]
			}
		}
		body := map[string]any{"Attributes": attrs}
		id := a.c.managerID
		err = a.c.patch(ctx, "Managers/"+id+"/Attributes", body)
		if err != nil && err.kind == lrfHTTPErrorCode && err.status == http.StatusNotFound {
			err = a.c.patch(ctx, "Managers/"+id+"/Oem/Dell/DellAttributes/"+id, body)
		}
	case implHpe:
		if len(servers) == 0 {
			return nil
		}
		// iLO supports at most 2 static NTP servers; extra entries are ignored.
		static := []string{"", ""}
		copy(static, servers)
		err = a.c.patch(ctx, "Managers/"+a.c.managerID+"/DateTime", map[string]any{"StaticNTPServers": static})
	default:
		err = a.setManagerNtpServers(ctx, servers)
	}
	if err != nil {
		return actionFromLrf(err)
	}
	return nil
}

// SetUtcTimezone is Redfish::set_utc_timezone: a no-op except on Dell.
func (a *Actions) SetUtcTimezone(ctx context.Context) error {
	if a.impl != implDell {
		return nil
	}
	id := a.c.managerID
	body := map[string]any{"Attributes": map[string]string{"Time.1.Timezone": "UTC"}}
	if err := a.c.patch(ctx, "Managers/"+id+"/Oem/Dell/DellAttributes/"+id, body); err != nil {
		return actionFromLrf(err)
	}
	return nil
}

// ManagerDateTime is Redfish::get_manager().date_time: the BMC clock, nil
// when the manager does not report one.
func (a *Actions) ManagerDateTime(ctx context.Context) (*time.Time, error) {
	api := "Managers/" + a.c.managerID
	manager, err := a.c.get(ctx, api)
	if err != nil {
		return nil, actionFromLrf(err)
	}
	raw, ok := manager["DateTime"]
	if !ok || raw == nil {
		return nil, nil
	}
	s, _ := raw.(string)
	t, perr := time.Parse(time.RFC3339Nano, s)
	if perr != nil {
		return nil, actionFromLrf(&lrfError{kind: lrfJSONDeserialize, url: a.c.url(api), body: fmt.Sprint(raw), source: perr})
	}
	t = t.UTC()
	return &t, nil
}

// GetServiceRoot is Redfish::get_service_root, for its reachability only.
func (a *Actions) GetServiceRoot(ctx context.Context) error {
	if _, err := a.c.getServiceRoot(ctx); err != nil {
		return actionFromLrf(err)
	}
	return nil
}

// GetTasks is Redfish::get_tasks: the task ids.
func (a *Actions) GetTasks(ctx context.Context) ([]string, error) {
	ids, err := a.c.getMembers(ctx, "TaskService/Tasks/")
	if err != nil {
		return nil, actionFromLrf(err)
	}
	return ids, nil
}

func optString(m jmap, key string) *string {
	if s, ok := jStr(m, key); ok {
		return &s
	}
	return nil
}

func optTaskState(m jmap, key string) (*TaskState, error) {
	raw, ok := m[key]
	if !ok || raw == nil {
		return nil, nil
	}
	s, _ := raw.(string)
	state := TaskState(s)
	if !taskStates[state] {
		return nil, fmt.Errorf("unknown variant `%v` for %s", raw, key)
	}
	return &state, nil
}

func optPercent(m jmap, key string) *uint32 {
	if n, ok := jInt(m, key); ok && n >= 0 {
		v := uint32(n)
		return &v
	}
	return nil
}

func (a *Actions) decodeTask(api string, m jmap) (*Task, *lrfError) {
	fail := func(cause error) (*Task, *lrfError) {
		return nil, &lrfError{kind: lrfJSONDeserialize, url: a.c.url(api), body: rustDebugJSONMap(m), source: cause}
	}
	id, ok := jStr(m, "Id")
	if !ok {
		return fail(errors.New("missing field `Id`"))
	}
	state, err := optTaskState(m, "TaskState")
	if err != nil {
		return fail(err)
	}
	task := &Task{
		ID: id, Name: optString(m, "Name"), TaskState: state, TaskStatus: optString(m, "TaskStatus"),
		TaskMonitor: optString(m, "TaskMonitor"), PercentComplete: optPercent(m, "PercentComplete"),
	}
	if messages, ok := jArr(m, "Messages"); ok {
		for _, raw := range messages {
			mm := asMap(raw)
			msg := TaskMessage{}
			msg.MessageID, _ = jStr(mm, "MessageId")
			msg.Message, _ = jStr(mm, "Message")
			if args, ok := jArr(mm, "MessageArgs"); ok {
				for _, arg := range args {
					if s, ok := arg.(string); ok {
						msg.MessageArgs = append(msg.MessageArgs, s)
					}
				}
			}
			task.Messages = append(task.Messages, msg)
		}
	}
	return task, nil
}

// GetTask is Redfish::get_task: a task that transitioned to a job
// (`Update.1.0.OperationTransitionedToJob`) is read from the job instead.
func (a *Actions) GetTask(ctx context.Context, id string) (*Task, error) {
	api := "TaskService/Tasks/" + id
	body, err := a.c.get(ctx, api)
	if err != nil {
		return nil, actionFromLrf(err)
	}
	task, err := a.decodeTask(api, body)
	if err != nil {
		return nil, actionFromLrf(err)
	}
	for _, msg := range task.Messages {
		if msg.MessageID != "Update.1.0.OperationTransitionedToJob" {
			continue
		}
		if len(msg.MessageArgs) == 0 {
			break
		}
		jobAPI, ok := strings.CutPrefix(msg.MessageArgs[0], "/redfish/v1/")
		if !ok {
			jobAPI = "wrong_prefix"
		}
		job, err := a.c.get(ctx, jobAPI)
		if err != nil {
			return nil, actionFromLrf(err)
		}
		state, serr := optTaskState(job, "JobState")
		if serr != nil {
			return nil, actionFromLrf(&lrfError{kind: lrfJSONDeserialize, url: a.c.url(jobAPI), body: rustDebugJSONMap(job), source: serr})
		}
		jobID, _ := jStr(job, "Id")
		return &Task{ID: jobID, Name: optString(job, "Name"), TaskState: state, PercentComplete: optPercent(job, "PercentComplete")}, nil
	}
	return task, nil
}

// UpdateFirmwareSimpleUpdate is Redfish::update_firmware_simple_update (the
// standard implementation; no vendor changes it).
func (a *Actions) UpdateFirmwareSimpleUpdate(ctx context.Context, imageURI string, targets []string, transferProtocol string) (*Task, error) {
	api := "UpdateService/Actions/UpdateService.SimpleUpdate"
	if targets == nil {
		targets = []string{}
	}
	body := map[string]any{"ImageURI": imageURI, "TransferProtocol": transferProtocol, "Targets": targets}
	_, text, err := a.c.req(ctx, http.MethodPost, api, body, 0, false, false)
	if err != nil {
		return nil, actionFromLrf(err)
	}
	if len(text) == 0 {
		return nil, actionFromLrf(&lrfError{kind: lrfNoContent})
	}
	m, err := a.c.decodeObject(api, text)
	if err != nil {
		return nil, actionFromLrf(err)
	}
	task, err := a.decodeTask(api, m)
	if err != nil {
		return nil, actionFromLrf(err)
	}
	return task, nil
}

// minUploadBandwidth is libredfish's MIN_UPLOAD_BANDWIDTH (bytes per second).
const minUploadBandwidth = 10_000

// UpdateFirmware is Redfish::update_firmware (RedfishHttpClient::post_file to
// `UpdateService`): the file as an octet-stream body. giga_computing_ami
// overrides it and is not ported.
func (a *Actions) UpdateFirmware(ctx context.Context, filename string) (*Task, error) {
	if a.impl == implGiga {
		return nil, actionUnported("giga_computing_ami::Bmc::update_firmware")
	}
	file, oerr := os.Open(filename)
	if oerr != nil {
		return nil, actionFileError(fmt.Sprintf("Could not open file: %s", oerr))
	}
	defer file.Close()
	timeout := 2 * lrfTimeout
	var size int64 = -1
	if info, serr := file.Stat(); serr == nil {
		size = info.Size()
		timeout = lrfTimeout + time.Duration(size/minUploadBandwidth)*time.Second
	}
	api := "UpdateService"
	url := a.c.url(api)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, rerr := http.NewRequestWithContext(ctx, http.MethodPost, url, file)
	if rerr != nil {
		return nil, actionFromLrf(&lrfError{kind: lrfNetworkError, url: url, source: rerr})
	}
	if size >= 0 {
		req.ContentLength = size
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/octet-stream")
	if a.c.ep.forwarded != "" {
		req.Header.Set("Forwarded", a.c.ep.forwarded)
	}
	if a.c.creds != nil {
		req.SetBasicAuth(a.c.creds.Username, a.c.creds.Password)
	}
	resp, derr := a.c.http.Do(req)
	if derr != nil {
		return nil, actionFromLrf(&lrfError{kind: lrfNetworkError, url: url, source: derr})
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusConflict {
		return nil, actionFromLrf(&lrfError{kind: lrfUnnecessaryOperation})
	}
	text, derr := io.ReadAll(resp.Body)
	if derr != nil {
		return nil, actionFromLrf(&lrfError{kind: lrfNetworkError, url: url, source: derr})
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, actionFromLrf(&lrfError{kind: lrfHTTPErrorCode, url: url, status: resp.StatusCode, body: string(text)})
	}
	if len(text) == 0 {
		return nil, actionFromLrf(&lrfError{kind: lrfNoContent})
	}
	m, err := a.c.decodeObject(api, text)
	if err != nil {
		return nil, actionFromLrf(err)
	}
	task, err := a.decodeTask(api, m)
	if err != nil {
		return nil, actionFromLrf(err)
	}
	return task, nil
}

// UpdateFirmwareMultipart is Redfish::update_firmware_multipart and returns
// the task id. The standard implementation answers NotSupported, as
// libredfish does. Every vendor implementation builds its own multipart form
// and UpdateParameters; none of those is ported.
func (a *Actions) UpdateFirmwareMultipart(_ context.Context, _ string, _ bool, _ time.Duration, _ string) (string, error) {
	switch a.impl {
	case implStandard, implHpe, implDelta:
		return "", actionNotSupported("Multipart firmware updates not currently supported on this platform")
	}
	return "", actionUnported(implNames[a.impl] + "::Bmc::update_firmware_multipart")
}

// LockdownBmc is Redfish::lockdown_bmc. No implementation is ported.
func (a *Actions) LockdownBmc(_ context.Context, enable bool) error {
	target := "Disabled"
	if enable {
		target = "Enabled"
	}
	return actionUnported(implNames[a.impl] + "::Bmc::lockdown_bmc(" + target + ")")
}

// EnableRshimBmc is Redfish::enable_rshim_bmc: NotSupported except on a DPU
// (and giga_computing_ami, which is not ported).
func (a *Actions) EnableRshimBmc(ctx context.Context) error {
	switch a.impl {
	case implNvidiaDpu:
		body := map[string]any{"BmcRShim": map[string]bool{"BmcRShimEnabled": true}}
		if err := a.c.patch(ctx, "Managers/Bluefield_BMC/Oem/Nvidia", body); err != nil {
			return actionFromLrf(err)
		}
		return nil
	case implGiga:
		return actionUnported("giga_computing_ami::Bmc::enable_rshim_bmc")
	}
	return actionNotSupported("enable_rshim_bmc")
}

// CompareVersions is version_compare::compare (crate version-compare 0.2.1):
// -1, 0 or 1 for a < b, a == b, a > b. ok is false where the crate returns
// Err: a version with parts but no numeric part.
func CompareVersions(a, b string) (cmp int, ok bool) {
	pa, okA := splitVersion(a)
	pb, okB := splitVersion(b)
	if !okA || !okB {
		return 0, false
	}
	return compareVersionParts(pa, pb), true
}

type versionPart struct {
	number bool
	n      int32
	text   string
}

// splitVersion is version_compare's `split_version_str` with the default
// manifest: parts are separated by any non-alphanumeric character.
func splitVersion(version string) ([]versionPart, bool) {
	var parts []versionPart
	used := false
	for _, part := range strings.FieldsFunc(version, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) }) {
		if part == "" {
			continue
		}
		if n, err := strconv.ParseInt(part, 10, 32); err == nil {
			parts = append(parts, versionPart{number: true, n: int32(n)})
			used = true
			continue
		}
		// A number directly followed by text ("1a") is a number and a text part.
		digits := 0
		for digits < len(part) && part[digits] >= '0' && part[digits] <= '9' {
			digits++
		}
		if digits > 0 && digits < len(part) {
			rest := []rune(part[digits:])
			if unicode.IsLetter(rest[0]) {
				if n, err := strconv.ParseInt(part[:digits], 10, 32); err == nil {
					parts = append(parts, versionPart{number: true, n: int32(n)}, versionPart{text: part[digits:]})
					used = true
					continue
				}
			}
		}
		parts = append(parts, versionPart{text: part})
	}
	if len(parts) > 0 && !used {
		return nil, false
	}
	return parts, true
}

// compareVersionParts is version_compare's `compare_iter`.
func compareVersionParts(a, b []versionPart) int {
	i := 0
	for ; i < len(a); i++ {
		if i >= len(b) {
			// (lhs, None)
			switch {
			case a[i].number && a[i].n == 0:
				continue
			case !a[i].number:
				return -1
			}
			return 1
		}
		l, r := a[i], b[i]
		switch {
		case l.number && r.number:
			if l.n != r.n {
				if l.n < r.n {
					return -1
				}
				return 1
			}
		case !l.number && !r.number:
			lt, rt := strings.ToLower(l.text), strings.ToLower(r.text)
			if lt != rt {
				if lt < rt {
					return -1
				}
				return 1
			}
		}
		// A number against text is ignored.
	}
	if i < len(b) {
		return -compareVersionParts(b[i:], nil)
	}
	return 0
}

// ExplorationError is site-explorer's `map_platform_error` applied to the
// PlatformError this failure converts to: the endpoint exploration error the
// site explorer's authenticated BMC actions report. An unported libredfish
// path stays recognizable as such in the details.
func (e *ActionError) ExplorationError() *explorermodel.EndpointExplorationError {
	if e.Kind == ActionErrUnported {
		return explorermodel.ErrRedfish(e.text, nil, nil)
	}
	details := e.platform.Error()
	switch e.platform.kind {
	case platUnreachable:
		return explorermodel.ErrUnreachable(&details)
	case platAuth:
		return explorermodel.ErrUnauthorized(details, nil, nil)
	case platBmc:
		status := e.platform.status
		return explorermodel.ErrRedfish(details, nil, &status)
	}
	return explorermodel.ErrRedfish(details, nil, nil)
}

// RootCredentials is site-explorer's `get_bmc_root_credentials`: the stored
// `BmcCredentials { BmcRoot { bmc_mac_address } }` of a BMC, with the
// exploration errors `CredentialClient::get_credentials` reports.
func (p *ActionsPool) RootCredentials(ctx context.Context, mac nettype.MAC) (Credentials, *explorermodel.EndpointExplorationError) {
	key := bmcRootKey(mac)
	creds, err := p.credentials.GetCredentials(ctx, key)
	switch {
	case err != nil:
		return Credentials{}, explorermodel.ErrSecretsEngine(err.Error())
	case creds == nil:
		return Credentials{}, explorermodel.ErrMissingCredentials(key.ToKeyStr(), "No credentials exists")
	case creds.Password == "":
		return Credentials{}, explorermodel.ErrOther("vault does not have a valid password entry at " + key.ToKeyStr())
	}
	return Credentials{Username: creds.Username, Password: creds.Password}, nil
}
