package machinemodel

import (
	"encoding/json"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

const (
	testDPU  = "fm100ds7blqjsadm2uuh3qqbf1h7k8pmf47um6v9uckrg7l03po8mhqgvng"
	testUUID = "6f2c9b1e-0c7a-4a53-9a39-0d2b8f6a1c11"
)

var testHost = NewMachineID(MachineIDSourceTpm, [32]byte{1, 2, 3}, MachineTypeHost).String()

func subst(s string) string {
	s = strings.ReplaceAll(s, "$DPU", testDPU)
	s = strings.ReplaceAll(s, "$HOST", testHost)
	return strings.ReplaceAll(s, "$UUID", testUUID)
}

// decoders maps a Rust type name to a decoder returning the Go value.
var decoders = map[string]func([]byte) (any, error){
	"ManagedHostState":                func(b []byte) (any, error) { return DecodeManagedHostState(b) },
	"HostPlatformConfigurationState":  func(b []byte) (any, error) { return DecodeHostPlatformConfigurationState(b) },
	"ReadyBootConfigState":            func(b []byte) (any, error) { return DecodeReadyBootConfigState(b) },
	"DpfState":                        func(b []byte) (any, error) { return DecodeDpfState(b) },
	"HostReprovisionState":            func(b []byte) (any, error) { return DecodeHostReprovisionState(b) },
	"DpuDiscoveringState":             func(b []byte) (any, error) { return DecodeDpuDiscoveringState(b) },
	"HostProfile":                     decodeInto[HostProfile],
	"FailureDetails":                  decodeInto[FailureDetails],
	"UefiSetupInfo":                   decodeInto[UefiSetupInfo],
	"MachineMaintenanceRequest":       decodeInto[MachineMaintenanceRequest],
	"Dpf":                             decodeInto[Dpf],
	"MachineLastRebootRequested":      decodeInto[MachineLastRebootRequested],
	"ManagedHostNetworkConfig":        decodeInto[ManagedHostNetworkConfig],
	"ReprovisionRequest":              decodeInto[ReprovisionRequest],
	"HostReprovisionRequest":          decodeInto[HostReprovisionRequest],
	"ResetRequest":                    decodeInto[ResetRequest],
	"StateHistoryRecord":              decodeInto[StateHistoryRecord],
	"PowerOptions":                    decodeInto[PowerOptions],
	"BmcInfo":                         decodeInto[BmcInfo],
	"DpfBmcRotation":                  decodeInto[DpfBmcRotation],
	"MachineNetworkStatusObservation": decodeInto[MachineNetworkStatusObservation],
	"PersistentStateHandlerOutcome": func(b []byte) (any, error) {
		var o statecontroller.PersistentStateHandlerOutcome
		err := json.Unmarshal(b, &o)
		return o, err
	},
}

func decodeInto[T any](b []byte) (any, error) {
	var x T
	err := Unmarshal(b, &x)
	return x, err
}

func encodeAny(t *testing.T, v any) []byte {
	t.Helper()
	if o, ok := v.(statecontroller.PersistentStateHandlerOutcome); ok {
		b, err := json.Marshal(o)
		if err != nil {
			t.Fatalf("marshal outcome: %v", err)
		}
		return b
	}
	b, err := Marshal(v)
	if err != nil {
		t.Fatalf("Marshal(%T): %v", v, err)
	}
	return b
}

func jsonValue(t *testing.T, b []byte) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("invalid JSON %s: %v", b, err)
	}
	return v
}

// contains reports whether every key and value of want is present in got
// (objects may have extra keys in got: fields serde writes with defaults).
func contains(got, want any) bool {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			return false
		}
		for k, wv := range w {
			gv, ok := g[k]
			if !ok && wv == nil {
				continue // an Option written as null and skipped on output
			}
			if !ok || !contains(gv, wv) {
				return false
			}
		}
		return true
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(w) {
			return false
		}
		for i := range w {
			if !contains(g[i], w[i]) {
				return false
			}
		}
		return true
	}
	if ws, ok := want.(string); ok {
		if gs, ok := got.(string); ok && gs != ws {
			// chrono writes +00:00 in some Rust literals and Z in serde.
			wt, err1 := time.Parse(time.RFC3339Nano, ws)
			gt, err2 := time.Parse(time.RFC3339Nano, gs)
			return err1 == nil && err2 == nil && wt.Equal(gt)
		}
	}
	return reflect.DeepEqual(got, want)
}

// seenVariants records every enum variant type and unit enum value reached
// in a decoded value.
type seenVariants map[string]bool

func (s seenVariants) walk(rv reflect.Value) {
	if !rv.IsValid() {
		return
	}
	t := rv.Type()
	if spec, ok := enumsByVariant[t]; ok {
		s[spec.name+"::"+spec.variants[spec.byType[t]].rust] = true
	}
	if spec, ok := unitEnums[t]; ok {
		s[spec.name+"::"+rv.String()] = true
		return
	}
	switch t.Kind() {
	case reflect.Interface, reflect.Pointer:
		if !rv.IsNil() {
			s.walk(rv.Elem())
		}
	case reflect.Struct:
		if t == timeType || t == configVersionType || t.Implements(customType) {
			if nf, ok := rv.Interface().(NicFirmwareOperation); ok {
				s.walk(reflect.ValueOf(nf.Phase))
			}
			return
		}
		for i := 0; i < rv.NumField(); i++ {
			if t.Field(i).IsExported() {
				s.walk(rv.Field(i))
			}
		}
	case reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 {
			return
		}
		for i := 0; i < rv.Len(); i++ {
			s.walk(rv.Index(i))
		}
	case reflect.Map:
		for it := rv.MapRange(); it.Next(); {
			s.walk(it.Value())
		}
	}
}

type fixture struct {
	Type         string          `json:"type"`
	Source       string          `json:"source"`
	JSON         json.RawMessage `json:"json"`
	Display      *string         `json:"display"`
	JSONDerived  bool            `json:"json_derived"`
	ExpectError  bool            `json:"expect_error"`
	Reserialized json.RawMessage `json:"reserialized_json"`
	Note         string          `json:"note"`
}

func loadFixtures(t *testing.T) []fixture {
	t.Helper()
	data, err := os.ReadFile("testdata/rust_fixtures.json")
	if err != nil {
		t.Fatal(err)
	}
	var fx []fixture
	if err := json.Unmarshal(data, &fx); err != nil {
		t.Fatal(err)
	}
	return fx
}

// nonDecodable are fixture types holding JSON that is not a current value of
// a ported type; Core does not decode them into ManagedHostState either.
var nonDecodable = map[string]bool{
	"UnparsedStateJson":                  true,
	"ManagedHostStateLegacyPreMigration": true,
	"MachineStateHistoryRaw":             true,
}

// TestRustFixtures decodes JSON taken from Core's Rust tests, fixtures,
// migrations and docs, checks the Display text Rust asserts, and checks
// that re-encoding keeps every field of the input.
func TestRustFixtures(t *testing.T) {
	seen := seenVariants{}
	for _, f := range loadFixtures(t) {
		f := f
		t.Run(f.Type+"@"+f.Source, func(t *testing.T) {
			if nonDecodable[f.Type] {
				if _, err := DecodeManagedHostState(f.JSON); err == nil {
					t.Fatalf("decoded as ManagedHostState, want an error: %s", f.JSON)
				}
				return
			}
			dec, ok := decoders[f.Type]
			if !ok {
				t.Fatalf("no decoder for fixture type %s", f.Type)
			}
			v, err := dec(f.JSON)
			if f.ExpectError {
				if err == nil {
					t.Fatalf("decoded %s, want an error (%s)", f.JSON, f.Note)
				}
				return
			}
			if err != nil {
				t.Fatalf("decode %s: %v", f.JSON, err)
			}
			seen.walk(reflect.ValueOf(v))

			out := encodeAny(t, v)
			want := f.JSON
			if len(f.Reserialized) > 0 {
				want = f.Reserialized
			}
			if !fixtureLossy(f) && !contains(jsonValue(t, out), jsonValue(t, want)) {
				t.Errorf("re-encoded JSON lost data\n in: %s\nout: %s", want, out)
			}
			if len(f.Reserialized) > 0 && !reflect.DeepEqual(jsonValue(t, out), jsonValue(t, want)) {
				t.Errorf("re-encoded JSON = %s, Rust asserts %s", out, want)
			}
			// Encoding is a fixed point.
			v2, err := dec(out)
			if err != nil {
				t.Fatalf("decode of own output %s: %v", out, err)
			}
			if out2 := encodeAny(t, v2); string(out2) != string(out) {
				t.Errorf("second encode differs:\n%s\n%s", out, out2)
			}

			if f.Display != nil {
				s, ok := v.(ManagedHostState)
				if !ok {
					t.Fatalf("display on non-state fixture %s", f.Type)
				}
				if got := Display(s); got != *f.Display {
					t.Errorf("Display = %q, Rust says %q", got, *f.Display)
				}
			}
		})
	}
	t.Logf("variants reached by Rust fixtures: %d", len(seen))
}

// fixtureLossy marks inputs serde itself does not round-trip: unknown DPF
// tags become "unknown", ignored legacy keys are dropped.
func fixtureLossy(f fixture) bool {
	s := string(f.JSON)
	return strings.Contains(s, "secondary_overlay_vtep_ip") ||
		(strings.Contains(s, `"dpfstate"`) && strings.Contains(f.Note, "nknown")) ||
		strings.Contains(f.Note, "stale")
}

// variantCase is hand-built JSON for one value, written from the serde
// attributes in mod.rs. canonical is true when the text is exactly what
// serde_json::to_string would write (declaration order, defaults written),
// so the encoder must reproduce it byte for byte.
type variantCase struct {
	typ     string
	json    string
	display string // ManagedHostState only; "" = not checked
}

var bios = `{"bios_config_state":{"state":"reboothost"},"retry_count":0}`
var sbo = `{"set_boot_order_state":{"state":"setbootorder"},"retry_count":0}`
var failure = `{"cause":{"nvmecleanfailed":{"err":"boom"}},"failed_at":"2024-01-02T03:04:05Z","source":"scout"}`
var bomCtx = `{"machine_validation_context":"Discovery","reboot_retry_count":null}`
var nicOp = func(phase string) string {
	return `{"state":"nicfirmwareupdating","operation":{"operation_id":"$UUID","purpose":"x","targets":[],"options":{},"phase":` + phase + `,"lockdown":null}}`
}

func mh(inner string) string { return `{"state":` + inner + `}` }

var variantCases = []variantCase{
	// ManagedHostState: every top-level variant.
	{"ManagedHostState", `{"state":"dpudiscoveringstate","dpu_states":{"states":{"$DPU":{"dpudiscoverystate":"initializing"}}}}`, "DPUDiscovering/Initializing"},
	{"ManagedHostState", `{"state":"dpudiscoveringstate","dpu_states":{"states":{"$DPU":{"dpudiscoverystate":"configuring"}}}}`, "DPUDiscovering/Configuring"},
	{"ManagedHostState", `{"state":"dpudiscoveringstate","dpu_states":{"states":{"$DPU":{"dpudiscoverystate":"rebootalldpus"}}}}`, "DPUDiscovering/RebootAllDPUS"},
	{"ManagedHostState", `{"state":"dpudiscoveringstate","dpu_states":{"states":{"$DPU":{"dpudiscoverystate":"enablesecureboot","count":2,"enable_secure_boot_state":{"disablesecurebootstate":"checksecurebootstatus"}}}}}`, "DPUDiscovering/EnableSecureBoot { count: 2, enable_secure_boot_state: CheckSecureBootStatus }"},
	{"ManagedHostState", `{"state":"dpudiscoveringstate","dpu_states":{"states":{"$DPU":{"dpudiscoverystate":"disablesecureboot","disable_secure_boot_state":{"disablesecurebootstate":"rebootdpu","reboot_count":1},"count":0}}}}`, "DPUDiscovering/DisableSecureBoot { disable_secure_boot_state: Some(RebootDPU { reboot_count: 1 }), count: 0 }"},
	{"ManagedHostState", `{"state":"dpudiscoveringstate","dpu_states":{"states":{"$DPU":{"dpudiscoverystate":"disablesecureboot","disable_secure_boot_state":null,"count":0}}}}`, "DPUDiscovering/DisableSecureBoot { disable_secure_boot_state: None, count: 0 }"},
	{"ManagedHostState", `{"state":"dpudiscoveringstate","dpu_states":{"states":{"$DPU":{"dpudiscoverystate":"enablesecureboot","count":0,"enable_secure_boot_state":{"disablesecurebootstate":"disablesecureboot"}}}}}`, ""},
	{"ManagedHostState", `{"state":"dpudiscoveringstate","dpu_states":{"states":{"$DPU":{"dpudiscoverystate":"enablesecureboot","count":0,"enable_secure_boot_state":{"disablesecurebootstate":"setsecureboot"}}}}}`, ""},
	{"ManagedHostState", `{"state":"dpudiscoveringstate","dpu_states":{"states":{"$DPU":{"dpudiscoverystate":"enablesecureboot","count":0,"enable_secure_boot_state":{"disablesecurebootstate":"waitcertificateupload","task_id":"t"}}}}}`, ""},
	{"ManagedHostState", `{"state":"dpudiscoveringstate","dpu_states":{"states":{"$DPU":{"dpudiscoverystate":"setuefihttpboot"}}}}`, "DPUDiscovering/SetUefiHttpBoot"},
	{"ManagedHostState", `{"state":"dpudiscoveringstate","dpu_states":{"states":{"$DPU":{"dpudiscoverystate":"enablershim"}}}}`, "DPUDiscovering/EnableRshim"},
	{"ManagedHostState", `{"state":"dpuinit","dpu_states":{"states":{"$DPU":{"dpustate":"installdpuos","substate":{"installdpuosstate":"installingbfb"}}}}}`, "DPUInitializing/InstallDpuOs { substate: InstallingBFB }"},
	{"ManagedHostState", `{"state":"dpuinit","dpu_states":{"states":{"$DPU":{"dpustate":"installdpuos","substate":{"installdpuosstate":"waitforinstallcomplete","task_id":"t1","progress":"50"}}}}}`, `DPUInitializing/InstallDpuOs { substate: WaitForInstallComplete { task_id: "t1", progress: "50" } }`},
	{"ManagedHostState", `{"state":"dpuinit","dpu_states":{"states":{"$DPU":{"dpustate":"installdpuos","substate":{"installdpuosstate":"completed"}}}}}`, ""},
	{"ManagedHostState", `{"state":"dpuinit","dpu_states":{"states":{"$DPU":{"dpustate":"installdpuos","substate":{"installdpuosstate":"installationerror","msg":"bad"}}}}}`, ""},
	{"ManagedHostState", `{"state":"dpuinit","dpu_states":{"states":{"$DPU":{"dpustate":"dpfstates","state":{"dpfstate":"provisioning"}}}}}`, "DPUInitializing/DpfStates { state: Provisioning }"},
	{"ManagedHostState", `{"state":"dpuinit","dpu_states":{"states":{"$DPU":{"dpustate":"dpfstates","state":{"dpfstate":"waitingforready","phase_detail":"p"}}}}}`, `DPUInitializing/DpfStates { state: WaitingForReady { phase_detail: Some("p") } }`},
	{"ManagedHostState", `{"state":"dpuinit","dpu_states":{"states":{"$DPU":{"dpustate":"dpfstates","state":{"dpfstate":"handlereboot","op":{"state":"off"},"retry_count":0}}}}}`, "DPUInitializing/DpfStates { state: HandleReboot { op: Off, retry_count: 0 } }"},
	{"ManagedHostState", `{"state":"dpuinit","dpu_states":{"states":{"$DPU":{"dpustate":"dpfstates","state":{"dpfstate":"deviceready"}}}}}`, ""},
	{"ManagedHostState", `{"state":"dpuinit","dpu_states":{"states":{"$DPU":{"dpustate":"dpfstates","state":{"dpfstate":"reprovisioning"}}}}}`, ""},
	{"ManagedHostState", `{"state":"dpuinit","dpu_states":{"states":{"$DPU":{"dpustate":"dpfstates","state":{"dpfstate":"unknown"}}}}}`, ""},
	{"ManagedHostState", `{"state":"dpuinit","dpu_states":{"states":{"$DPU":{"dpustate":"init"}}}}`, "DPUInitializing/Init"},
	{"ManagedHostState", `{"state":"dpuinit","dpu_states":{"states":{"$DPU":{"dpustate":"waitingforplatformpowercycle","substate":{"state":"on"}}}}}`, "DPUInitializing/WaitingForPlatformPowercycle { substate: On }"},
	{"ManagedHostState", `{"state":"dpuinit","dpu_states":{"states":{"$DPU":{"dpustate":"waitingforplatformpoweroff"}}}}`, ""},
	{"ManagedHostState", `{"state":"dpuinit","dpu_states":{"states":{"$DPU":{"dpustate":"waitingforplatformconfiguration"}}}}`, ""},
	{"ManagedHostState", `{"state":"dpuinit","dpu_states":{"states":{"$DPU":{"dpustate":"waitingforuefirestart"}}}}`, ""},
	{"ManagedHostState", `{"state":"dpuinit","dpu_states":{"states":{"$DPU":{"dpustate":"pollingbiossetup"}}}}`, ""},
	{"ManagedHostState", `{"state":"dpuinit","dpu_states":{"states":{"$DPU":{"dpustate":"waitingfornetworkconfig"}}}}`, ""},
	{"ManagedHostState", `{"state":"dpuinit","dpu_states":{"states":{"$DPU":{"dpustate":"waitingfornetworkinstall"}}}}`, ""},

	{"ManagedHostState", `{"state":"hostinit","machine_state":{"state":"init"}}`, "HostInitializing/Init"},
	{"ManagedHostState", `{"state":"hostinit","machine_state":{"state":"enableipmioverlan"}}`, "HostInitializing/EnableIpmiOverLan"},
	{"ManagedHostState", `{"state":"hostinit","machine_state":{"state":"disableonboardnics","disable_onboard_nics_state":{"state":"configureonboardnics","enable":true}}}`, "HostInitializing/DisableOnboardNics { disable_onboard_nics_state: ConfigureOnboardNics { enable: true } }"},
	{"ManagedHostState", `{"state":"hostinit","machine_state":{"state":"disableonboardnics","disable_onboard_nics_state":{"state":"waitforconfigtobeapplied","onboard_nics_disabled":false}}}`, ""},
	{"ManagedHostState", `{"state":"hostinit","machine_state":{"state":"waitingforplatformconfiguration","retry_count":3}}`, "HostInitializing/WaitingForPlatformConfiguration { retry_count: 3 }"},
	{"ManagedHostState", `{"state":"hostinit","machine_state":{"state":"waitingforbiosjob","bios_config_info":{"bios_job_id":"JID_1","bios_config_state":{"state":"waitforbiosjobscheduled"},"retry_count":0}}}`, `HostInitializing/WaitingForBiosJob { bios_config_info: BiosConfigInfo { bios_job_id: Some("JID_1"), bios_config_state: WaitForBiosJobScheduled, retry_count: 0 } }`},
	{"ManagedHostState", `{"state":"hostinit","machine_state":{"state":"waitingforbiosjob","bios_config_info":{"bios_config_state":{"state":"waitforbiosjobcompletion"},"retry_count":0}}}`, ""},
	{"ManagedHostState", `{"state":"hostinit","machine_state":{"state":"waitingforbiosjob","bios_config_info":{"bios_config_state":{"state":"handlebiosjobfailure","failure":"f","power_state":"PoweringOn"},"retry_count":1}}}`, ""},
	{"ManagedHostState", `{"state":"hostinit","machine_state":{"state":"pollingbiossetup","retry_count":0}}`, ""},
	{"ManagedHostState", `{"state":"hostinit","machine_state":{"state":"setbootorder","set_boot_order_info":null}}`, "HostInitializing/SetBootOrder { set_boot_order_info: None }"},
	{"ManagedHostState", `{"state":"hostinit","machine_state":{"state":"setbootorder","set_boot_order_info":{"set_boot_order_jid":"J","set_boot_order_state":{"state":"waitforhttpbootdeviceapplied"},"retry_count":0}}}`, ""},
	{"ManagedHostState", `{"state":"hostinit","machine_state":{"state":"setbootorder","set_boot_order_info":{"set_boot_order_state":{"state":"waitforsetbootorderjobscheduled"},"retry_count":0}}}`, ""},
	{"ManagedHostState", `{"state":"hostinit","machine_state":{"state":"setbootorder","set_boot_order_info":{"set_boot_order_state":{"state":"reboothost"},"retry_count":0}}}`, ""},
	{"ManagedHostState", `{"state":"hostinit","machine_state":{"state":"setbootorder","set_boot_order_info":{"set_boot_order_state":{"state":"waitforsetbootorderjobcompletion"},"retry_count":0}}}`, ""},
	{"ManagedHostState", `{"state":"hostinit","machine_state":{"state":"setbootorder","set_boot_order_info":{"set_boot_order_state":{"state":"handlejobfailure","failure":"f","power_state":"Off"},"retry_count":0}}}`, ""},
	{"ManagedHostState", `{"state":"hostinit","machine_state":{"state":"setbootorder","set_boot_order_info":{"set_boot_order_state":{"state":"checkbootorder"},"retry_count":0}}}`, ""},
	{"ManagedHostState", `{"state":"hostinit","machine_state":{"state":"uefisetup","uefi_setup_info":{"uefi_password_jid":"J","credential_version":2,"uefi_setup_state":{"state":"unlockhost"}}}}`, `HostInitializing/UefiSetup { uefi_setup_info: UefiSetupInfo { uefi_password_jid: Some("J"), credential_version: Some(2), uefi_setup_state: UnlockHost } }`},
	{"ManagedHostState", `{"state":"hostinit","machine_state":{"state":"measuring","measuring_state":"pendingbundle"}}`, "HostInitializing/Measuring { measuring_state: PendingBundle }"},
	{"ManagedHostState", `{"state":"hostinit","machine_state":{"state":"spdmmeasuring","spdm_measuring_state":"triggermeasurements"}}`, "HostInitializing/SpdmMeasuring { spdm_measuring_state: TriggerMeasurements }"},
	{"ManagedHostState", `{"state":"hostinit","machine_state":{"state":"waitingfordiscovery"}}`, "HostInitializing/WaitingForDiscovery"},
	{"ManagedHostState", `{"state":"hostinit","machine_state":{"state":"discovered","skip_reboot_wait":true}}`, "HostInitializing/Discovered { skip_reboot_wait: true }"},
	{"ManagedHostState", `{"state":"hostinit","machine_state":{"state":"waitingforlockdown","lockdown_info":{"state":"timewaitfordpudown","mode":"disable"}}}`, "HostInitializing/WaitingForLockdown { lockdown_info: LockdownInfo { state: TimeWaitForDPUDown, mode: Disable } }"},
	{"ManagedHostState", `{"state":"hostinit","machine_state":{"state":"waitingforlockdown","lockdown_info":{"state":"waitfordpuup","mode":"enable"}}}`, ""},
	{"ManagedHostState", `{"state":"hostinit","machine_state":{"state":"waitingforlockdown","lockdown_info":{"state":"pollinglockdownstatus","mode":"enable"}}}`, ""},
	{"ManagedHostState", `{"state":"hostinit","machine_state":{"state":"waitingforlockdown","lockdown_info":{"state":"setlockdown","mode":"enable"}}}`, ""},

	{"ManagedHostState", `{"state":"validation","validation_state":{"validation_type":"machinevalidation","machine_validation":{"reboothost":{"validation_id":"$UUID"}}}}`, "MachineValidation { machine_validation: RebootHost { validation_id: MachineValidationId { uuid: $UUID } } }"},
	{"ManagedHostState", `{"state":"validation","validation_state":{"validation_type":"machinevalidation","machine_validation":{"machinevalidating":{"context":"Discovery","id":"$UUID","completed":1,"total":4,"is_enabled":true}}}}`, `MachineValidation { machine_validation: MachineValidating { context: "Discovery", id: MachineValidationId { uuid: $UUID }, completed: 1, total: 4, is_enabled: true } }`},
	{"ManagedHostState", `{"state":"validation","validation_state":{"validation_type":"machinevalidation","machine_validation":{"preparebootrepair":{"validation_id":"$UUID"}}}}`, ""},
	{"ManagedHostState", `{"state":"validation","validation_state":{"validation_type":"machinevalidation","machine_validation":{"unlockforbootrepair":{"validation_id":"$UUID","unlock_host_state":{"state":"waitforuefiboot"}}}}}`, ""},
	{"ManagedHostState", `{"state":"validation","validation_state":{"validation_type":"machinevalidation","machine_validation":{"checkbootconfigforrepair":{"validation_id":"$UUID"}}}}`, ""},
	{"ManagedHostState", `{"state":"validation","validation_state":{"validation_type":"machinevalidation","machine_validation":{"configurebootbios":{"validation_id":"$UUID","retry_count":0}}}}`, ""},
	{"ManagedHostState", `{"state":"validation","validation_state":{"validation_type":"machinevalidation","machine_validation":{"waitingforbootbiosjob":{"validation_id":"$UUID","bios_config_info":` + bios + `}}}}`, ""},
	{"ManagedHostState", `{"state":"validation","validation_state":{"validation_type":"machinevalidation","machine_validation":{"pollingbootbiossetup":{"validation_id":"$UUID","retry_count":0}}}}`, ""},
	{"ManagedHostState", `{"state":"validation","validation_state":{"validation_type":"machinevalidation","machine_validation":{"repairbootconfig":{"validation_id":"$UUID","set_boot_order_info":` + sbo + `}}}}`, ""},
	{"ManagedHostState", `{"state":"validation","validation_state":{"validation_type":"machinevalidation","machine_validation":{"lockafterbootrepair":{"validation_id":"$UUID"}}}}`, ""},

	{"ManagedHostState", `{"state":"ready"}`, "Ready"},

	{"ManagedHostState", `{"state":"decommissioning","decommissioning_state":{"state":"suppressingsiteexplorer"}}`, "Decommissioning/SuppressingSiteExplorer"},
	{"ManagedHostState", `{"state":"decommissioning","decommissioning_state":{"state":"deconfiguringhost","deconfiguring_state":{"state":"disablelockdown"}}}`, "Decommissioning/DeconfiguringHost/DisableLockdown"},
	{"ManagedHostState", `{"state":"decommissioning","decommissioning_state":{"state":"deconfiguringhost","deconfiguring_state":{"state":"rebootafterlockdown"}}}`, ""},
	{"ManagedHostState", `{"state":"decommissioning","decommissioning_state":{"state":"deconfiguringhost","deconfiguring_state":{"state":"clearsuperniclockdown"}}}`, ""},
	{"ManagedHostState", `{"state":"decommissioning","decommissioning_state":{"state":"deconfiguringhost","deconfiguring_state":{"state":"waitforsuperniclockdown"}}}`, ""},
	{"ManagedHostState", `{"state":"decommissioning","decommissioning_state":{"state":"deconfiguringhost","deconfiguring_state":{"state":"clearuefipassword"}}}`, ""},
	{"ManagedHostState", `{"state":"decommissioning","decommissioning_state":{"state":"deconfiguringhost","deconfiguring_state":{"state":"waitforuefipasswordjobscheduled","job_id":"J1"}}}`, `Decommissioning/DeconfiguringHost/WaitForUefiPasswordJobScheduled { job_id: "J1" }`},
	{"ManagedHostState", `{"state":"decommissioning","decommissioning_state":{"state":"deconfiguringhost","deconfiguring_state":{"state":"rebootafteruefipassword","job_id":"J1"}}}`, ""},
	{"ManagedHostState", `{"state":"decommissioning","decommissioning_state":{"state":"deconfiguringhost","deconfiguring_state":{"state":"waitforuefipasswordjobcompletion","job_id":"J1"}}}`, ""},
	{"ManagedHostState", `{"state":"decommissioning","decommissioning_state":{"state":"deconfiguringhost","deconfiguring_state":{"state":"resetuefisettings"}}}`, ""},
	{"ManagedHostState", `{"state":"decommissioning","decommissioning_state":{"state":"deconfiguringdpus","dpu_states":{"$DPU":{"state":"deletingfromdpf"}}}}`, "Decommissioning/DeconfiguringDpus"},
	{"ManagedHostState", `{"state":"decommissioning","decommissioning_state":{"state":"deconfiguringdpus","dpu_states":{"$DPU":{"state":"installingbfb"}}}}`, ""},
	{"ManagedHostState", `{"state":"decommissioning","decommissioning_state":{"state":"deconfiguringdpus","dpu_states":{"$DPU":{"state":"waitforinstallcomplete","task_id":"t"}}}}`, ""},
	{"ManagedHostState", `{"state":"decommissioning","decommissioning_state":{"state":"deconfiguringdpus","dpu_states":{"$DPU":{"state":"waitingforbootafterbfbinstall"}}}}`, ""},
	{"ManagedHostState", `{"state":"decommissioning","decommissioning_state":{"state":"deconfiguringdpus","dpu_states":{"$DPU":{"state":"complete"}}}}`, ""},
	{"ManagedHostState", `{"state":"decommissioning","decommissioning_state":{"state":"suppressingoobdhcp"}}`, "Decommissioning/SuppressingOobDhcp"},
	{"ManagedHostState", `{"state":"decommissioning","decommissioning_state":{"state":"powercyclinghost"}}`, "Decommissioning/PowerCyclingHost"},
	{"ManagedHostState", `{"state":"decommissioning","decommissioning_state":{"state":"poweringonhost"}}`, "Decommissioning/PoweringOnHost"},
	{"ManagedHostState", `{"state":"decommissioning","decommissioning_state":{"state":"waitingforoobdhcpacknowledgement"}}`, "Decommissioning/WaitingForOobDhcpAcknowledgement"},
	{"ManagedHostState", `{"state":"decommissioning","decommissioning_state":{"state":"suppressingbmcdhcp"}}`, "Decommissioning/SuppressingBmcDhcp"},
	{"ManagedHostState", `{"state":"decommissioning","decommissioning_state":{"state":"factoryresettingbmcs","completed":["$HOST","$DPU"]}}`, "Decommissioning/FactoryResettingBmcs"},
	{"ManagedHostState", `{"state":"decommissioning","decommissioning_state":{"state":"waitingforbmcdhcpacknowledgement"}}`, "Decommissioning/WaitingForBmcDhcpAcknowledgement"},
	{"ManagedHostState", `{"state":"decommissioning","decommissioning_state":{"state":"deletingmanagedcredentials"}}`, "Decommissioning/DeletingManagedCredentials"},
	{"ManagedHostState", `{"state":"decommissioning","decommissioning_state":{"state":"decommissioned"}}`, "Decommissioning/Decommissioned"},

	{"ManagedHostState", `{"state":"reset","reset_state":"deletinginstance"}`, "Reset/DeletingInstance"},
	{"ManagedHostState", `{"state":"reset","reset_state":"deletingcrs"}`, "Reset/DeletingCrs"},
	{"ManagedHostState", `{"state":"reset","reset_state":"deletingbmccredentialsecrets"}`, "Reset/DeletingBmcCredentialSecrets"},

	{"ManagedHostState", `{"state":"bootconfiguring","desired_version":"V1-T1700000000000000","desired_boot_interface":{"MacOnly":"02:00:00:00:00:01"},"post_lock_verification_retry_count":0,"boot_config_state":{"state":"prepare"}}`, "BootConfiguring/Prepare"},
	{"ManagedHostState", `{"state":"bootconfiguring","desired_version":"V1-T1700000000000000","desired_boot_interface":{"Pair":{"MacAddress":"02:00:00:00:00:01","InterfaceId":"NIC.Slot.1-1"}},"post_lock_verification_retry_count":1,"boot_config_state":{"state":"unlockhost","unlock_host_state":{"state":"reboothost"}}}`, "BootConfiguring/UnlockHost"},
	{"ManagedHostState", `{"state":"bootconfiguring","desired_version":"V1-T1700000000000000","desired_boot_interface":{"MacOnly":"02:00:00:00:00:01"},"post_lock_verification_retry_count":0,"boot_config_state":{"state":"checkhostconfig"}}`, "BootConfiguring/CheckHostConfig"},
	{"ManagedHostState", `{"state":"bootconfiguring","desired_version":"V1-T1700000000000000","desired_boot_interface":{"MacOnly":"02:00:00:00:00:01"},"post_lock_verification_retry_count":0,"boot_config_state":{"state":"configurebios","retry_count":0}}`, "BootConfiguring/ConfigureBios"},
	{"ManagedHostState", `{"state":"bootconfiguring","desired_version":"V1-T1700000000000000","desired_boot_interface":{"MacOnly":"02:00:00:00:00:01"},"post_lock_verification_retry_count":0,"boot_config_state":{"state":"waitingforbiosjob","bios_config_info":` + bios + `}}`, "BootConfiguring/WaitingForBiosJob"},
	{"ManagedHostState", `{"state":"bootconfiguring","desired_version":"V1-T1700000000000000","desired_boot_interface":{"MacOnly":"02:00:00:00:00:01"},"post_lock_verification_retry_count":0,"boot_config_state":{"state":"pollingbiossetup","retry_count":0}}`, "BootConfiguring/PollingBiosSetup"},
	{"ManagedHostState", `{"state":"bootconfiguring","desired_version":"V1-T1700000000000000","desired_boot_interface":{"MacOnly":"02:00:00:00:00:01"},"post_lock_verification_retry_count":0,"boot_config_state":{"state":"setbootorder","set_boot_order_info":` + sbo + `}}`, "BootConfiguring/SetBootOrder"},
	{"ManagedHostState", `{"state":"bootconfiguring","desired_version":"V1-T1700000000000000","desired_boot_interface":{"MacOnly":"02:00:00:00:00:01"},"post_lock_verification_retry_count":0,"boot_config_state":{"state":"lockhost","terminal_failure":{"kind":"machine","machine_id":"$HOST","details":` + failure + `},"recovery":{"started_at":"2024-01-02T03:04:05Z","full_policy_required":true}}}`, "BootConfiguring/LockHost"},
	{"ManagedHostState", `{"state":"bootconfiguring","desired_version":"V1-T1700000000000000","desired_boot_interface":{"MacOnly":"02:00:00:00:00:01"},"post_lock_verification_retry_count":0,"boot_config_state":{"state":"restorefulllockdown","post_lock_action":{"kind":"convergence","failure":"x"},"stage":"wait_for_uefi_boot"}}`, "BootConfiguring/RestoreFullLockdown"},
	{"ManagedHostState", `{"state":"bootconfiguring","desired_version":"V1-T1700000000000000","desired_boot_interface":{"MacOnly":"02:00:00:00:00:01"},"post_lock_verification_retry_count":0,"boot_config_state":{"state":"restorefulllockdown","post_lock_action":null,"stage":"set_policy"}}`, ""},
	{"ManagedHostState", `{"state":"bootconfiguring","desired_version":"V1-T1700000000000000","desired_boot_interface":{"MacOnly":"02:00:00:00:00:01"},"post_lock_verification_retry_count":0,"boot_config_state":{"state":"restorefulllockdown","post_lock_action":{"kind":"return_to_prepare"},"stage":"reboot"}}`, ""},
	{"ManagedHostState", `{"state":"bootconfiguring","desired_version":"V1-T1700000000000000","desired_boot_interface":{"MacOnly":"02:00:00:00:00:01"},"post_lock_verification_retry_count":0,"boot_config_state":{"state":"restorefulllockdown","post_lock_action":null,"stage":"poll_status"}}`, ""},
	{"ManagedHostState", `{"state":"bootconfiguring","desired_version":"V1-T1700000000000000","desired_boot_interface":{"MacOnly":"02:00:00:00:00:01"},"post_lock_verification_retry_count":0,"boot_config_state":{"state":"failed","failure":"exhausted"}}`, "BootConfiguring/Failed"},

	{"ManagedHostState", `{"state":"maintenance","operation":{"operation":"poweron"}}`, "Maintenance(PowerOn)"},
	{"ManagedHostState", `{"state":"maintenance","operation":{"operation":"poweroff","graceful":true}}`, "Maintenance(PowerOff { graceful: true })"},
	{"ManagedHostState", `{"state":"maintenance","operation":{"operation":"reset","graceful":true}}`, "Maintenance(Reset { graceful: true })"},
	{"ManagedHostState", `{"state":"maintenance","operation":{"operation":"reset"}}`, "Maintenance(Reset { graceful: false })"},
	{"ManagedHostState", `{"state":"maintenance","operation":{"operation":"reboot"}}`, "Maintenance(Reboot)"},
	{"ManagedHostState", `{"state":"maintenance","operation":{"operation":"acpowercycle","state":{"phase":"powercycle"}}}`, "Maintenance(AcPowercycle { state: PowerCycle })"},
	{"ManagedHostState", `{"state":"maintenance","operation":{"operation":"acpowercycle","state":{"phase":"disableonboardnics","state":{"state":"configureonboardnics","enable":false}}}}`, "Maintenance(AcPowercycle { state: DisableOnboardNics { state: ConfigureOnboardNics { enable: false } } })"},
	{"ManagedHostState", `{"state":"maintenance","operation":{"operation":"chassisreset","chassis_id":"Chassis_0"},"request":{"action_id":"$UUID","requested_at":"2024-01-02T03:04:05Z","initiator":"op","operation":{"operation":"chassisreset","chassis_id":"Chassis_0"}}}`, `Maintenance(ChassisReset { chassis_id: "Chassis_0" })`},

	{"ManagedHostState", nicOp(`{"ObservingSupervisor":{"target_index":0}}`), "NicFirmwareUpdating/ObservingSupervisor"},
	{"ManagedHostState", nicOp(`{"Unlocking":{"target_index":0}}`), "NicFirmwareUpdating/Unlocking"},
	{"ManagedHostState", nicOp(`{"UpdatingFirmware":{"target_index":1}}`), "NicFirmwareUpdating/UpdatingFirmware"},
	{"ManagedHostState", nicOp(`{"Rebooting":{"started_at":"2024-01-02T03:04:05Z","last_attempt_at":null}}`), "NicFirmwareUpdating/Rebooting"},
	{"ManagedHostState", nicOp(`{"Reobserving":{"not_before":"2024-01-02T03:04:05Z"}}`), "NicFirmwareUpdating/Reobserving"},
	{"ManagedHostState", nicOp(`{"RestoringLockdown":{"target_index":0,"failure":null}}`), "NicFirmwareUpdating/RestoringLockdown"},
	{"ManagedHostState", nicOp(`{"Failed":{"reason":"r"}}`), "NicFirmwareUpdating/Failed"},

	{"ManagedHostState", mh(`"assigned","instance_state":{"state":"init"}`), "Assigned/Init"},
	{"ManagedHostState", mh(`"assigned","instance_state":{"state":"waitingfornetworksegmenttobeready"}`), "Assigned/WaitingForNetworkSegmentToBeReady"},
	{"ManagedHostState", mh(`"assigned","instance_state":{"state":"waitingfornetworkconfig"}`), "Assigned/WaitingForNetworkConfig"},
	{"ManagedHostState", mh(`"assigned","instance_state":{"state":"waitingforstorageconfig"}`), "Assigned/WaitingForStorageConfig"},
	{"ManagedHostState", mh(`"assigned","instance_state":{"state":"dpaprovisioning"}`), "Assigned/DpaProvisioning"},
	{"ManagedHostState", mh(`"assigned","instance_state":{"state":"waitingfordpatobeready"}`), "Assigned/WaitingForDpaToBeReady"},
	{"ManagedHostState", mh(`"assigned","instance_state":{"state":"waitingforextensionservicesconfig"}`), "Assigned/WaitingForExtensionServicesConfig"},
	{"ManagedHostState", mh(`"assigned","instance_state":{"state":"waitingforreboottoready"}`), "Assigned/WaitingForRebootToReady"},
	{"ManagedHostState", mh(`"assigned","instance_state":{"state":"ready"}`), "Assigned/Ready"},
	{"ManagedHostState", mh(`"assigned","instance_state":{"state":"hostplatformconfiguration","platform_config_state":{"state":"powercycle","power_on":true,"power_on_retry_count":0}}`), "Assigned/HostPlatformConfiguration { platform_config_state: PowerCycle { power_on: true, power_on_retry_count: 0 } }"},
	{"ManagedHostState", mh(`"assigned","instance_state":{"state":"hostplatformconfiguration","platform_config_state":{"state":"unlockhost","unlock_host_state":{"state":"disablelockdown"}}}`), ""},
	{"ManagedHostState", mh(`"assigned","instance_state":{"state":"hostplatformconfiguration","platform_config_state":{"state":"checkhostconfig"}}`), ""},
	{"ManagedHostState", mh(`"assigned","instance_state":{"state":"hostplatformconfiguration","platform_config_state":{"state":"configurebios","bios_config_info":` + bios + `,"retry_count":0}}`), ""},
	{"ManagedHostState", mh(`"assigned","instance_state":{"state":"hostplatformconfiguration","platform_config_state":{"state":"configurebios","retry_count":2}}`), "Assigned/HostPlatformConfiguration { platform_config_state: ConfigureBios { bios_config_info: None, retry_count: 2 } }"},
	{"ManagedHostState", mh(`"assigned","instance_state":{"state":"hostplatformconfiguration","platform_config_state":{"state":"waitingforbiosjob","bios_config_info":` + bios + `}}`), ""},
	{"ManagedHostState", mh(`"assigned","instance_state":{"state":"hostplatformconfiguration","platform_config_state":{"state":"pollingbiossetup","retry_count":0}}`), ""},
	{"ManagedHostState", mh(`"assigned","instance_state":{"state":"hostplatformconfiguration","platform_config_state":{"state":"setbootorder","set_boot_order_info":` + sbo + `}}`), ""},
	{"ManagedHostState", mh(`"assigned","instance_state":{"state":"hostplatformconfiguration","platform_config_state":{"state":"lockhost"}}`), ""},
	{"ManagedHostState", mh(`"assigned","instance_state":{"state":"hostplatformconfiguration","platform_config_state":{"state":"factoryresetbmc","reset_state":{"state":"checkpreconditions"}}}`), ""},
	{"ManagedHostState", mh(`"assigned","instance_state":{"state":"hostplatformconfiguration","platform_config_state":{"state":"factoryresetbmc","reset_state":{"state":"suppressexploration"}}}`), ""},
	{"ManagedHostState", mh(`"assigned","instance_state":{"state":"hostplatformconfiguration","platform_config_state":{"state":"factoryresetbmc","reset_state":{"state":"resettodefaults"}}}`), ""},
	{"ManagedHostState", mh(`"assigned","instance_state":{"state":"hostplatformconfiguration","platform_config_state":{"state":"factoryresetbmc","reset_state":{"state":"waitforbmc"}}}`), ""},
	{"ManagedHostState", mh(`"assigned","instance_state":{"state":"hostplatformconfiguration","platform_config_state":{"state":"factoryresetbmc","reset_state":{"state":"restorecredentials","retry_count":1}}}`), ""},
	{"ManagedHostState", mh(`"assigned","instance_state":{"state":"hostplatformconfiguration","platform_config_state":{"state":"factoryresetbmc","reset_state":{"state":"removesuppression"}}}`), ""},
	{"ManagedHostState", mh(`"assigned","instance_state":{"state":"waitingfordpustoup"}`), "Assigned/WaitingForDpusToUp"},
	{"ManagedHostState", mh(`"assigned","instance_state":{"state":"bootingwithdiscoveryimage","retry":{"count":0}}`), "Assigned/BootingWithDiscoveryImage { retry: RetryInfo { count: 0 } }"},
	{"ManagedHostState", mh(`"assigned","instance_state":{"state":"switchtoadminnetwork"}`), "Assigned/SwitchToAdminNetwork"},
	{"ManagedHostState", mh(`"assigned","instance_state":{"state":"waitingfornetworkreconfig"}`), "Assigned/WaitingForNetworkReconfig"},
	{"ManagedHostState", mh(`"assigned","instance_state":{"state":"dpureprovision","dpu_states":{"states":{"$DPU":"waitingfornetworkinstall"}}}`), "Assigned/Reprovision/WaitingForNetworkInstall"},
	{"ManagedHostState", mh(`"assigned","instance_state":{"state":"failed","details":` + failure + `,"machine_id":"$HOST"}`), `Assigned/Failed { details: FailureDetails { cause: NVMECleanFailed { err: "boom" }, failed_at: 2024-01-02T03:04:05Z, source: Scout }, machine_id: $HOST }`},
	{"ManagedHostState", mh(`"assigned","instance_state":{"state":"hostreprovision","reprovision_state":"checkingfirmware"}`), "Assigned/HostReprovision { reprovision_state: CheckingFirmware }"},
	{"ManagedHostState", mh(`"assigned","instance_state":{"state":"networkconfigupdate","network_config_update_state":"waitingfornetworksegmenttobeready"}`), "Assigned/NetworkConfigUpdate { network_config_update_state: WaitingForNetworkSegmentToBeReady }"},
	{"ManagedHostState", mh(`"assigned","instance_state":{"state":"networkconfigupdate","network_config_update_state":"waitingforconfigsynced"}`), ""},
	{"ManagedHostState", mh(`"assigned","instance_state":{"state":"networkconfigupdate","network_config_update_state":"releaseoldresources"}`), ""},

	{"ManagedHostState", mh(`"waitingforcleanup","cleanup_state":{"state":"init"},"cleanup_context":"deprovision"`), "WaitingForCleanup/Init"},
	{"ManagedHostState", mh(`"waitingforcleanup","cleanup_state":{"state":"secureeraseboss","secure_erase_boss_context":{"boss_controller_id":"B","secure_erase_jid":"J","iteration":1,"secure_erase_boss_state":{"state":"unlockhost"}}},"cleanup_context":"initialdiscovery"`), `WaitingForCleanup/SecureEraseBoss { secure_erase_boss_context: SecureEraseBossContext { boss_controller_id: "B", secure_erase_jid: Some("J"), iteration: Some(1), secure_erase_boss_state: UnlockHost } }`},
	{"ManagedHostState", mh(`"waitingforcleanup","cleanup_state":{"state":"secureeraseboss","secure_erase_boss_context":{"boss_controller_id":"B","secure_erase_boss_state":{"state":"secureeraseboss"}}},"cleanup_context":"reset"`), ""},
	{"ManagedHostState", mh(`"waitingforcleanup","cleanup_state":{"state":"secureeraseboss","secure_erase_boss_context":{"boss_controller_id":"B","secure_erase_boss_state":{"state":"waitforjobcompletion"}}},"cleanup_context":"deprovision"`), ""},
	{"ManagedHostState", mh(`"waitingforcleanup","cleanup_state":{"state":"secureeraseboss","secure_erase_boss_context":{"boss_controller_id":"B","secure_erase_boss_state":{"state":"handlejobfailure","failure":"f","power_state":"On"}}},"cleanup_context":"deprovision"`), ""},
	{"ManagedHostState", mh(`"waitingforcleanup","cleanup_state":{"state":"hostcleanup","boss_controller_id":"B"},"cleanup_context":"deprovision"`), `WaitingForCleanup/HostCleanup { boss_controller_id: Some("B") }`},
	{"ManagedHostState", mh(`"waitingforcleanup","cleanup_state":{"state":"createbossvolume","create_boss_volume_context":{"boss_controller_id":"B","create_boss_volume_state":{"state":"createbossvolume"}}},"cleanup_context":"deprovision"`), ""},
	{"ManagedHostState", mh(`"waitingforcleanup","cleanup_state":{"state":"createbossvolume","create_boss_volume_context":{"boss_controller_id":"B","create_boss_volume_state":{"state":"waitforjobscheduled"}}},"cleanup_context":"deprovision"`), ""},
	{"ManagedHostState", mh(`"waitingforcleanup","cleanup_state":{"state":"createbossvolume","create_boss_volume_context":{"boss_controller_id":"B","create_boss_volume_state":{"state":"reboothost"}}},"cleanup_context":"deprovision"`), ""},
	{"ManagedHostState", mh(`"waitingforcleanup","cleanup_state":{"state":"createbossvolume","create_boss_volume_context":{"boss_controller_id":"B","create_boss_volume_state":{"state":"waitforjobcompletion"}}},"cleanup_context":"deprovision"`), ""},
	{"ManagedHostState", mh(`"waitingforcleanup","cleanup_state":{"state":"createbossvolume","create_boss_volume_context":{"boss_controller_id":"B","create_boss_volume_state":{"state":"handlejobfailure","failure":"f","power_state":"Paused"}}},"cleanup_context":"deprovision"`), ""},
	{"ManagedHostState", mh(`"waitingforcleanup","cleanup_state":{"state":"createbossvolume","create_boss_volume_context":{"boss_controller_id":"B","create_boss_volume_state":{"state":"lockhost"}}},"cleanup_context":"deprovision"`), ""},
	{"ManagedHostState", mh(`"waitingforcleanup","cleanup_state":{"state":"disablebiosbmclockdown"},"cleanup_context":"deprovision"`), "WaitingForCleanup/DisableBIOSBMCLockdown"},

	{"ManagedHostState", `{"state":"forcedeletion"}`, "ForceDeletion"},
	{"ManagedHostState", `{"state":"created"}`, "Created"},
	{"ManagedHostState", `{"state":"configureastra","configure_astra_state":{"state":"enablenics"}}`, "ConfigureAstra/EnableNics"},
	{"ManagedHostState", `{"state":"configureastra","configure_astra_state":{"state":"waitingforpowercycle"}}`, "ConfigureAstra/WaitingForPowercycle"},

	{"ManagedHostState", mh(`"failed","details":{"cause":"noerror","failed_at":"2024-01-02T03:04:05.123456Z","source":"noerror"},"machine_id":"$HOST","retry_count":0`), "Failed/NoError"},
	{"ManagedHostState", mh(`"failed","details":{"cause":{"discovery":{"err":"e"}},"failed_at":"2024-01-02T03:04:05Z","source":"statemachine"},"machine_id":"$HOST","retry_count":0`), "Failed/Discovery"},
	{"ManagedHostState", mh(`"failed","details":{"cause":{"reprovisioning":{"err":"e"}},"failed_at":"2024-01-02T03:04:05Z","source":{"statemachinearea":"default"}},"machine_id":"$HOST","retry_count":0`), "Failed/Reprovisioning"},
	{"ManagedHostState", mh(`"failed","details":{"cause":{"machinevalidation":{"err":"e"}},"failed_at":"2024-01-02T03:04:05Z","source":{"statemachinearea":"hostinit"}},"machine_id":"$HOST","retry_count":0`), "Failed/MachineValidation"},
	{"ManagedHostState", mh(`"failed","details":{"cause":{"unhandledstate":{"err":"e"}},"failed_at":"2024-01-02T03:04:05Z","source":{"statemachinearea":"mainflow"}},"machine_id":"$HOST","retry_count":0`), "Failed/UnknownState"},
	{"ManagedHostState", mh(`"failed","details":{"cause":{"measurementsfailedsignaturecheck":{"err":"e"}},"failed_at":"2024-01-02T03:04:05Z","source":{"statemachinearea":"assignedinstance"}},"machine_id":"$HOST","retry_count":0`), "Failed/MeasurementsFailedSignatureCheck"},
	{"ManagedHostState", mh(`"failed","details":{"cause":{"measurementsretired":{"err":"e"}},"failed_at":"2024-01-02T03:04:05Z","source":"scout"},"machine_id":"$HOST","retry_count":0`), "Failed/MeasurementsRetired"},
	{"ManagedHostState", mh(`"failed","details":{"cause":{"measurementsrevoked":{"err":"e"}},"failed_at":"2024-01-02T03:04:05Z","source":"scout"},"machine_id":"$HOST","retry_count":0`), "Failed/MeasurementsRevoked"},
	{"ManagedHostState", mh(`"failed","details":{"cause":{"measurementscavalidationfailed":{"err":"e"}},"failed_at":"2024-01-02T03:04:05Z","source":"scout"},"machine_id":"$HOST","retry_count":0`), "Failed/MeasurementsCAValidationFailed"},
	{"ManagedHostState", mh(`"failed","details":{"cause":{"measurementsnotreceived":{"err":"e"}},"failed_at":"2024-01-02T03:04:05Z","source":"scout"},"machine_id":"$HOST","retry_count":0`), "Failed/MeasurementsNotReceived"},
	{"ManagedHostState", mh(`"failed","details":{"cause":{"dpfprovisioning":{"err":"This should be in display"}},"failed_at":"2024-01-02T03:04:05Z","source":"scout"},"machine_id":"$HOST","retry_count":0`), "Failed/DpfProvisioning This should be in display"},
	{"ManagedHostState", mh(`"failed","details":{"cause":{"spdmattestationfailed":{"err":"e"}},"failed_at":"2024-01-02T03:04:05Z","source":"scout"},"machine_id":"$HOST","retry_count":0`), "Failed/SpdmAttestationFailed"},
	{"ManagedHostState", mh(`"failed","details":{"cause":{"biossetupfailed":{"err":"e"}},"failed_at":"2024-01-02T03:04:05Z","source":"scout"},"machine_id":"$HOST","retry_count":2`), "Failed/BiosSetupFailed"},

	{"ManagedHostState", mh(`"dpureprovision","dpu_states":{"states":{"$DPU":{"bmcfirmwareupgrade":{"substate":{"bmcfirmwareupdatesubstate":"checkfwversion"}}}}}`), "Reprovisioning/BmcFirmwareUpgrade { substate: CheckFwVersion }"},
	{"ManagedHostState", mh(`"dpureprovision","dpu_states":{"states":{"$DPU":{"bmcfirmwareupgrade":{"substate":{"bmcfirmwareupdatesubstate":"waitforupdatecompletion","firmware_type":"bmc","task_id":"t"}}}}}`), `Reprovisioning/BmcFirmwareUpgrade { substate: WaitForUpdateCompletion { firmware_type: Bmc, task_id: "t" } }`},
	{"ManagedHostState", mh(`"dpureprovision","dpu_states":{"states":{"$DPU":{"bmcfirmwareupgrade":{"substate":{"bmcfirmwareupdatesubstate":"reboot","count":1}}}}}`), ""},
	{"ManagedHostState", mh(`"dpureprovision","dpu_states":{"states":{"$DPU":{"bmcfirmwareupgrade":{"substate":{"bmcfirmwareupdatesubstate":"waitforerotbackgroundcopytocomplete"}}}}}`), ""},
	{"ManagedHostState", mh(`"dpureprovision","dpu_states":{"states":{"$DPU":{"bmcfirmwareupgrade":{"substate":{"bmcfirmwareupdatesubstate":"hostpowercycle"}}}}}`), ""},
	{"ManagedHostState", mh(`"dpureprovision","dpu_states":{"states":{"$DPU":{"bmcfirmwareupgrade":{"substate":{"bmcfirmwareupdatesubstate":"failed","failure_details":"d"}}}}}`), ""},
	{"ManagedHostState", mh(`"dpureprovision","dpu_states":{"states":{"$DPU":{"bmcfirmwareupgrade":{"substate":{"bmcfirmwareupdatesubstate":"fwupdatecompleted"}}}}}`), ""},
	{"ManagedHostState", mh(`"dpureprovision","dpu_states":{"states":{"$DPU":"firmwareupgrade"}}`), "Reprovisioning/FirmwareUpgrade"},
	{"ManagedHostState", mh(`"dpureprovision","dpu_states":{"states":{"$DPU":{"dpfstates":{"substate":{"dpfstate":"reprovisioning"}}}}}`), "Reprovisioning/DpfStates { substate: Reprovisioning }"},
	{"ManagedHostState", mh(`"dpureprovision","dpu_states":{"states":{"$DPU":{"installdpuos":{"substate":{"installdpuosstate":"installingbfb"}}}}}`), "Reprovisioning/InstallDpuOs { substate: InstallingBFB }"},
	{"ManagedHostState", mh(`"dpureprovision","dpu_states":{"states":{"$DPU":"waitingfornetworkinstall"}}`), ""},
	{"ManagedHostState", mh(`"dpureprovision","dpu_states":{"states":{"$DPU":"poweringoffhost"}}`), ""},
	{"ManagedHostState", mh(`"dpureprovision","dpu_states":{"states":{"$DPU":"powerdown"}}`), ""},
	{"ManagedHostState", mh(`"dpureprovision","dpu_states":{"states":{"$DPU":"buffertime"}}`), ""},
	{"ManagedHostState", mh(`"dpureprovision","dpu_states":{"states":{"$DPU":"verifyfirmareversions"}}`), "Reprovisioning/VerifyFirmareVersions"},
	{"ManagedHostState", mh(`"dpureprovision","dpu_states":{"states":{"$DPU":"waitingfornetworkconfig"}}`), ""},
	{"ManagedHostState", mh(`"dpureprovision","dpu_states":{"states":{"$DPU":"preparehostbootrepair"}}`), ""},
	{"ManagedHostState", mh(`"dpureprovision","dpu_states":{"states":{"$DPU":{"unlockhostforbootrepair":{"unlock_host_state":{"state":"disablelockdown"}}}}}`), "Reprovisioning/UnlockHostForBootRepair { unlock_host_state: DisableLockdown }"},
	{"ManagedHostState", mh(`"dpureprovision","dpu_states":{"states":{"$DPU":"checkhostbootconfig"}}`), ""},
	{"ManagedHostState", mh(`"dpureprovision","dpu_states":{"states":{"$DPU":"checkhostbootconfigafterhostreboot"}}`), ""},
	{"ManagedHostState", mh(`"dpureprovision","dpu_states":{"states":{"$DPU":{"configurehostboot":{"retry_count":0}}}}`), ""},
	{"ManagedHostState", mh(`"dpureprovision","dpu_states":{"states":{"$DPU":{"waitingforhostbiosjob":{"bios_config_info":` + bios + `}}}}`), ""},
	{"ManagedHostState", mh(`"dpureprovision","dpu_states":{"states":{"$DPU":{"pollinghostbiossetup":{"retry_count":0}}}}`), ""},
	{"ManagedHostState", mh(`"dpureprovision","dpu_states":{"states":{"$DPU":{"sethostbootorder":{"set_boot_order_info":` + sbo + `}}}}`), ""},
	{"ManagedHostState", mh(`"dpureprovision","dpu_states":{"states":{"$DPU":"lockhostafterbootrepair"}}`), ""},
	{"ManagedHostState", mh(`"dpureprovision","dpu_states":{"states":{"$DPU":"reboothostbmc"}}`), ""},
	{"ManagedHostState", mh(`"dpureprovision","dpu_states":{"states":{"$DPU":"reboothost"}}`), ""},
	{"ManagedHostState", mh(`"dpureprovision","dpu_states":{"states":{"$DPU":"notunderreprovision"}}`), "Reprovisioning/NotUnderReprovision"},

	{"ManagedHostState", mh(`"hostreprovision","reprovision_state":"checkingfirmware","retry_count":0`), "HostReprovisioning/CheckingFirmware"},
	{"ManagedHostState", mh(`"hostreprovision","reprovision_state":"checkingfirmwarerepeat","retry_count":0`), "HostReprovisioning/CheckingFirmwareRepeat"},
	{"ManagedHostState", mh(`"hostreprovision","reprovision_state":{"checkingfirmwarev2":{"firmware_type":"uefi","firmware_number":1}},"retry_count":0`), "HostReprovisioning/CheckingFirmwareV2 { firmware_type: Some(Uefi), firmware_number: Some(1) }"},
	{"ManagedHostState", mh(`"hostreprovision","reprovision_state":{"checkingfirmwarerepeatv2":{"firmware_type":null,"firmware_number":null}},"retry_count":0`), "HostReprovisioning/CheckingFirmwareRepeatV2 { firmware_type: None, firmware_number: None }"},
	{"ManagedHostState", mh(`"hostreprovision","reprovision_state":{"initialreset":{"phase":"start","last_time":"2024-01-02T03:04:05Z"}},"retry_count":0`), "HostReprovisioning/InitialReset { phase: Start, last_time: 2024-01-02T03:04:05Z }"},
	{"ManagedHostState", mh(`"hostreprovision","reprovision_state":{"initialreset":{"phase":"poweroffobserved","last_time":"2024-01-02T03:04:05Z"}},"retry_count":0`), ""},
	{"ManagedHostState", mh(`"hostreprovision","reprovision_state":{"initialreset":{"phase":"bmcwasreset","last_time":"2024-01-02T03:04:05Z"}},"retry_count":0`), ""},
	{"ManagedHostState", mh(`"hostreprovision","reprovision_state":{"initialreset":{"phase":"waithostboot","last_time":"2024-01-02T03:04:05Z"}},"retry_count":0`), ""},
	{"ManagedHostState", mh(`"hostreprovision","reprovision_state":{"waitingformanualupgrade":{"manual_upgrade_started":"2024-01-02T03:04:05Z"}},"retry_count":0`), ""},
	{"ManagedHostState", mh(`"hostreprovision","reprovision_state":{"waitingforscript":{}},"retry_count":0`), "HostReprovisioning/WaitingForScript"},
	{"ManagedHostState", mh(`"hostreprovision","reprovision_state":{"waitingforupload":{"final_version":"1.2","firmware_type":"bmc","power_drains_needed":null,"firmware_number":0}},"retry_count":0`), `HostReprovisioning/WaitingForUpload { final_version: "1.2", firmware_type: Bmc, power_drains_needed: None, firmware_number: Some(0) }`},
	{"ManagedHostState", mh(`"hostreprovision","reprovision_state":{"waitingforfirmwareupgrade":{"task_id":"t","final_version":"1.2","firmware_type":"cec","power_drains_needed":1,"firmware_number":null,"started_waiting":"2024-01-02T03:04:05Z"}},"retry_count":0`), ""},
	{"ManagedHostState", mh(`"hostreprovision","reprovision_state":{"resetfornewfirmware":{"final_version":"1.2","firmware_type":"nic","firmware_number":null,"power_drains_needed":null,"delay_until":1700000000,"last_power_drain_operation":"powercycle","reset_retry_count":0}},"retry_count":0`), `HostReprovisioning/ResetForNewFirmware { final_version: "1.2", firmware_type: Nic, firmware_number: None, power_drains_needed: None, delay_until: Some(1700000000), last_power_drain_operation: Some(Powercycle), reset_retry_count: 0 }`},
	{"ManagedHostState", mh(`"hostreprovision","reprovision_state":{"resetfornewfirmware":{"final_version":"1.2","firmware_type":"nic","firmware_number":null,"power_drains_needed":null,"delay_until":null,"last_power_drain_operation":"off","reset_retry_count":0}},"retry_count":0`), ""},
	{"ManagedHostState", mh(`"hostreprovision","reprovision_state":{"resetfornewfirmware":{"final_version":"1.2","firmware_type":"nic","firmware_number":null,"power_drains_needed":null,"delay_until":null,"last_power_drain_operation":"on","reset_retry_count":0}},"retry_count":0`), ""},
	{"ManagedHostState", mh(`"hostreprovision","reprovision_state":{"newfirmwarereportedwait":{"final_version":"1.2","firmware_type":"bmc","firmware_number":null,"previous_reset_time":null,"reset_retry_count":1}},"retry_count":0`), ""},
	{"ManagedHostState", mh(`"hostreprovision","reprovision_state":{"failedfirmwareupgrade":{"firmware_type":"bmc","report_time":null,"reason":null}},"retry_count":5`), "HostReprovisioning/FailedFirmwareUpgrade { firmware_type: Bmc, report_time: None, reason: None }"},
	{"ManagedHostState", mh(`"hostreprovision","reprovision_state":"waitingforrackfirmwareupgrade","retry_count":0`), "HostReprovisioning/WaitingForRackFirmwareUpgrade"},
	{"ManagedHostState", mh(`"hostreprovision","reprovision_state":{"waitingforscoutupgrade":{"upgrade_task_id":"u","firmware_type":"bmc","final_version":"1","power_drains_needed":null,"started_at":"2024-01-02T03:04:05Z","deadline":"2024-01-02T04:04:05Z","delivered_at":null,"task_json":"{}","result":{"success":true,"exit_code":0,"stdout":"o","stderr":"e","error":""}}},"retry_count":0`), ""},

	{"ManagedHostState", mh(`"rotatingbmc","retry_count":0`), "RotatingBmc"},
	{"ManagedHostState", mh(`"rotatingbmc","retry_count":1,"dpf_rotation":{"bmc_macs":["02:00:00:00:00:01"],"phase":{"step":"suppress_exploration"}}`), "RotatingBmc"},
	{"ManagedHostState", mh(`"rotatingbmc","retry_count":1,"dpf_rotation":{"bmc_macs":[],"phase":{"step":"await_exploration_suppression"}}`), ""},
	{"ManagedHostState", mh(`"rotatingbmc","retry_count":1,"dpf_rotation":{"bmc_macs":[],"phase":{"step":"rotate_host"}}`), ""},
	{"ManagedHostState", mh(`"rotatingbmc","retry_count":1,"dpf_rotation":{"bmc_macs":[],"phase":{"step":"rotate_dpus","completed":["$DPU"],"current":null}}`), ""},
	{"ManagedHostState", mh(`"rotatingbmc","retry_count":1,"dpf_rotation":{"bmc_macs":[],"phase":{"step":"resume_exploration"}}`), ""},
	{"ManagedHostState", mh(`"rotatinghostuefi","uefi_setup_info":{"uefi_setup_state":{"state":"setuefipassword"}}`), "RotatingHostUefi/SetUefiPassword"},
	{"ManagedHostState", mh(`"rotatinghostuefi","uefi_setup_info":{"uefi_setup_state":{"state":"waitforpasswordjobscheduled"}}`), "RotatingHostUefi/WaitForPasswordJobScheduled"},
	{"ManagedHostState", mh(`"rotatinghostuefi","uefi_setup_info":{"uefi_setup_state":{"state":"powercyclehost"}}`), "RotatingHostUefi/PowercycleHost"},
	{"ManagedHostState", mh(`"rotatinghostuefi","uefi_setup_info":{"uefi_setup_state":{"state":"waitforpasswordjobcompletion"}}`), "RotatingHostUefi/WaitForPasswordJobCompletion"},
	{"ManagedHostState", mh(`"rotatinghostuefi","uefi_setup_info":{"uefi_setup_state":{"state":"lockdownhost"}}`), "RotatingHostUefi/LockdownHost"},
	{"ManagedHostState", mh(`"rotatingdpuuefi","dpu_machine_id":"$DPU"`), "RotatingDpuUefi/$DPU"},
	{"ManagedHostState", `{"state":"rotatingniclockdown"}`, "RotatingNicLockdown"},
	{"ManagedHostState", mh(`"measuring","measuring_state":"waitingformeasurements"`), "Measuring/WaitingForMeasurements"},
	{"ManagedHostState", mh(`"measuring","measuring_state":"pendingbundle"`), "Measuring/PendingBundle"},
	{"ManagedHostState", mh(`"postassignedmeasuring","attestation_mode":{"measuredboot":{"measuring_state":"waitingformeasurements"}}`), "PostAssignedMeasuring/MeasuredBoot/WaitingForMeasurements"},
	{"ManagedHostState", mh(`"postassignedmeasuring","attestation_mode":{"spdmattestation":{"spdm_measuring_state":{"pollresult":"$UUID"}}}`), "PostAssignedMeasuring/SpdmAttestation/PollResult($UUID)"},
	{"ManagedHostState", mh(`"preassignedmeasuring","spdm_measuring_state":"triggermeasurements"`), "PreAssignedMeasuring/TriggerMeasurements"},
	{"ManagedHostState", `{"state":"startassignmentcycle"}`, "StartAssignmentCycle"},
	{"ManagedHostState", mh(`"bomvalidating","bom_validating_state":{"MatchingSku":` + bomCtx + `}`), "BomValidating/MatchingSku(BomValidatingContext { machine_validation_context: Some(Discovery), reboot_retry_count: None })"},
	{"ManagedHostState", mh(`"bomvalidating","bom_validating_state":{"UpdatingInventory":{"machine_validation_context":"Cleanup","reboot_retry_count":2}}`), "BomValidating/UpdatingInventory(BomValidatingContext { machine_validation_context: Some(Cleanup), reboot_retry_count: Some(2) })"},
	{"ManagedHostState", mh(`"bomvalidating","bom_validating_state":{"VerifyingSku":{"machine_validation_context":"OnDemand","reboot_retry_count":null}}`), ""},
	{"ManagedHostState", mh(`"bomvalidating","bom_validating_state":{"SkuVerificationFailed":{"machine_validation_context":null,"reboot_retry_count":null}}`), "BomValidating/SkuVerificationFailed(BomValidatingContext { machine_validation_context: None, reboot_retry_count: None })"},
	{"ManagedHostState", mh(`"bomvalidating","bom_validating_state":{"WaitingForSkuAssignment":` + bomCtx + `}`), ""},
	{"ManagedHostState", mh(`"bomvalidating","bom_validating_state":{"SkuMissing":` + bomCtx + `}`), ""},

	// Nested types reachable only through Option payloads.
	{"DpfBmcRotation", `{"bmc_macs":["02:00:00:00:00:01"],"phase":{"step":"rotate_dpus","completed":[],"current":{"operation_id":"$UUID","dpu_machine_id":"$DPU","device_mac":"02:00:00:00:00:02","device_uid":"uid","previous_secret":null,"target_secret":"s","previous_version":null,"target_version":2,"forced":false,"step":{"step":"recover","reason":"r","next":"observe_reference","retry_at":"2024-01-02T03:04:05Z"}}}}`, ""},
	{"DpfBmcRotation", `{"bmc_macs":[],"phase":{"step":"rotate_dpus","completed":[],"current":{"operation_id":"$UUID","dpu_machine_id":"$DPU","device_mac":"02:00:00:00:00:02","device_uid":"uid","previous_secret":"p","target_secret":"s","previous_version":1,"target_version":2,"forced":true,"step":{"step":"recover","reason":"r","next":"observe_adoption"}}}}`, ""},
	{"DpfBmcRotation", `{"bmc_macs":[],"phase":{"step":"rotate_dpus","completed":[],"current":{"operation_id":"$UUID","dpu_machine_id":"$DPU","device_mac":"02:00:00:00:00:02","device_uid":"uid","previous_secret":"p","target_secret":"s","previous_version":1,"target_version":2,"forced":true,"step":{"step":"recover","reason":"r","next":"restore_target_secret"}}}}`, ""},
}

func init() {
	for _, step := range []string{"save_recovery_credentials", "ensure_target_secret", "update_reference", "await_adoption", "reconcile_credential", "invalidate_sessions", "record_version", "delete_previous_secret", "forget_recovery_credentials"} {
		variantCases = append(variantCases, variantCase{"DpfBmcRotation", `{"bmc_macs":[],"phase":{"step":"rotate_dpus","completed":[],"current":{"operation_id":"$UUID","dpu_machine_id":"$DPU","device_mac":"02:00:00:00:00:02","device_uid":"uid","previous_secret":null,"target_secret":"s","previous_version":null,"target_version":2,"forced":false,"step":{"step":"` + step + `"}}}}`, ""})
	}
	for _, fw := range []string{"cec", "uefi", "nic", "cpldmb", "cpldpdb", "hgxbmc", "combinedbmcuefi", "gpu", "cx7", "cx8", "drive-ABC", "unknown"} {
		variantCases = append(variantCases, variantCase{"ManagedHostState", mh(`"hostreprovision","reprovision_state":{"checkingfirmwarev2":{"firmware_type":"` + fw + `","firmware_number":null}},"retry_count":0`), ""})
	}
	for _, p := range []string{"Off", "On", "PoweringOff", "PoweringOn", "Paused", "Reset", "Unknown"} {
		variantCases = append(variantCases, variantCase{"ManagedHostState", `{"state":"hostinit","machine_state":{"state":"waitingforbiosjob","bios_config_info":{"bios_config_state":{"state":"handlebiosjobfailure","failure":"f","power_state":"` + p + `"},"retry_count":1}}}`, ""})
	}
}

// TestEveryVariant decodes hand-built JSON for every variant, checks the
// encoder reproduces it byte for byte, and checks Display.
func TestEveryVariant(t *testing.T) {
	seen := seenVariants{}
	for _, f := range loadFixtures(t) {
		if dec, ok := decoders[f.Type]; ok && !f.ExpectError && !nonDecodable[f.Type] {
			if v, err := dec(f.JSON); err == nil {
				seen.walk(reflect.ValueOf(v))
			}
		}
	}
	fromRust := seenVariants{}
	for k := range seen {
		fromRust[k] = true
	}

	for _, c := range variantCases {
		in := subst(c.json)
		v, err := decoders[c.typ]([]byte(in))
		if err != nil {
			t.Errorf("decode %s: %v", in, err)
			continue
		}
		seen.walk(reflect.ValueOf(v))
		out, err := Marshal(v)
		if err != nil {
			t.Errorf("encode %s: %v", in, err)
			continue
		}
		if string(out) != in {
			t.Errorf("encode mismatch\n in: %s\nout: %s", in, out)
		}
		// encoding/json must agree (state history rows are written with it).
		std, err := json.Marshal(v)
		if err != nil || string(std) != in {
			t.Errorf("encoding/json output differs (err %v)\n in: %s\nout: %s", err, in, std)
		}
		if c.display != "" {
			if got := Display(v.(ManagedHostState)); got != subst(c.display) {
				t.Errorf("Display(%s)\n got %q\nwant %q", in, got, subst(c.display))
			}
		}
		if s, ok := v.(ManagedHostState); ok {
			Display(s) // must not panic for any variant
			MetricStateNames(s)
			StateSLA(s, configversion.Initial(), nil, DefaultMachineSlaConfig(), time.Now())
			DpuStateString(s, DpuMachineID{})
		}
	}

	var missing, noRust []string
	for _, spec := range enumsByIface {
		for _, vs := range spec.variants {
			name := spec.name + "::" + vs.rust
			if !seen[name] {
				missing = append(missing, name)
			}
			if !fromRust[name] {
				noRust = append(noRust, name)
			}
		}
	}
	for _, spec := range unitEnums {
		for _, n := range spec.names {
			name := spec.name + "::" + n
			if !seen[name] && !machineRowEnums[spec.name] {
				missing = append(missing, name)
			}
			if !fromRust[name] {
				noRust = append(noRust, name)
			}
		}
	}
	sort.Strings(missing)
	sort.Strings(noRust)
	if len(missing) > 0 {
		t.Errorf("variants never decoded by any test: %v", missing)
	}
	t.Logf("%d variants have no Rust-produced fixture:\n%s", len(noRust), strings.Join(noRust, "\n"))
}

// machineRowEnums are unit enums that belong to the machine row, not to
// the state model; machine_test.go and the database tests cover them.
var machineRowEnums = map[string]bool{
	"ManagedHostQuarantineMode": true, "MachineLastRebootRequestedMode": true,
	"power_manager::PowerState": true, "InterfaceType": true, "NetworkSegmentType": true,
	"InterfaceAssociationType": true, "BootInterfaceSelectionSource": true,
}
