package machinecontroller

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"unicode"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/preingestion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// ---------------------------------------------------------------------------
// Site defaults (crates/firmware/src/defaults.rs, api-core cfg/file.rs:4826)
// ---------------------------------------------------------------------------

// Firmware versions of carbide_firmware::defaults (defaults.rs:19-40).
const (
	dpuBf2NicVersion  = "24.47.3576"
	dpuBf2BmcVersion  = "BF-25.10-24"
	dpuBf2CecVersion  = "4-15"
	dpuBf2UefiVersion = "4.13.2-12-g943a91640d"
	dpuBf3NicVersion  = "32.47.3576"
	dpuBf3BmcVersion  = "BF-25.10-24"
	dpuBf3CecVersion  = "00.02.0195.0000_n02"
	dpuBf3UefiVersion = "4.13.2-12-g943a91640d"
)

// dpuStandardFirmwareEntry is FirmwareEntry::standard (firmware.rs:653).
func dpuStandardFirmwareEntry(version string) preingestion.FirmwareEntry {
	filename, url := "/dev/null", "file://dev/null"
	return preingestion.FirmwareEntry{Version: version, Default: true, Filename: &filename, URL: &url}
}

// dpuDefaultModels is the `dpu_models` of `impl Default for DpuConfig`
// (api-core cfg/file.rs:4836).
func dpuDefaultModels() []*preingestion.Firmware {
	component := func(reportedAs, version string) *preingestion.FirmwareComponent {
		return &preingestion.FirmwareComponent{
			CurrentVersionReportedAs: regexp.MustCompile(reportedAs),
			KnownFirmware:            []preingestion.FirmwareEntry{dpuStandardFirmwareEntry(version)},
		}
	}
	model := func(name, bmc, cec, nic, uefi string) *preingestion.Firmware {
		return &preingestion.Firmware{
			Vendor:   explorermodel.BMCVendorNvidia,
			Model:    name,
			Ordering: []explorermodel.FirmwareComponentType{explorermodel.FirmwareBmc, explorermodel.FirmwareCec},
			Components: map[explorermodel.FirmwareComponentType]*preingestion.FirmwareComponent{
				explorermodel.FirmwareBmc:  component("BMC_Firmware", bmc),
				explorermodel.FirmwareCec:  component("Bluefield_FW_ERoT", cec),
				explorermodel.FirmwareNic:  component("DPU_NIC", nic),
				explorermodel.FirmwareUefi: component("DPU_UEFI", uefi),
			},
		}
	}
	return []*preingestion.Firmware{
		model("Bluefield 2 SmartNIC Main Card", dpuBf2BmcVersion, dpuBf2CecVersion, dpuBf2NicVersion, dpuBf2UefiVersion),
		model("Bluefield 3 SmartNIC Main Card", dpuBf3BmcVersion, dpuBf3CecVersion, dpuBf3NicVersion, dpuBf3UefiVersion),
	}
}

// ---------------------------------------------------------------------------
// Rust formatting
// ---------------------------------------------------------------------------

// dpuRustStr is `<str as Debug>::fmt`.
func dpuRustStr(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, c := range s {
		switch c {
		case '\t':
			b.WriteString(`\t`)
		case '\r':
			b.WriteString(`\r`)
		case '\n':
			b.WriteString(`\n`)
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case 0:
			b.WriteString(`\0`)
		default:
			if !unicode.IsPrint(c) {
				fmt.Fprintf(&b, `\u{%x}`, c)
			} else {
				b.WriteRune(c)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// dpuRebootStatusPretty is `{:#?}` of RebootStatus (handler.rs:6724).
func dpuRebootStatusPretty(s RebootStatus) string {
	return fmt.Sprintf("RebootStatus {\n    increase_retry_count: %t,\n    status: %s,\n}", s.IncreaseRetryCount, dpuRustStr(s.Status))
}

// dpuPrettySome is `{:#?}` of `Some(inner)`, where inner is the `{:#?}`
// text of the value.
func dpuPrettySome(inner string) string {
	return "Some(\n    " + strings.ReplaceAll(inner, "\n", "\n    ") + ",\n)"
}

// dpuOptRebootStatusPretty is `{:#?}` of Option<RebootStatus>.
func dpuOptRebootStatusPretty(s *RebootStatus) string {
	if s == nil {
		return "None"
	}
	return dpuPrettySome(dpuRebootStatusPretty(*s))
}

// dpuStringsPretty is `{:#?}` of Vec<String>.
func dpuStringsPretty(items []string) string {
	if len(items) == 0 {
		return "[]"
	}
	var b strings.Builder
	b.WriteString("[\n")
	for _, item := range items {
		b.WriteString("    " + dpuRustStr(item) + ",\n")
	}
	b.WriteString("]")
	return b.String()
}

// dpuBmcAddrPretty is `{:#?}` of `dpu_snapshot.bmc_addr()`
// (Option<SocketAddr>).
func dpuBmcAddrPretty(dpu *machinemodel.Machine) string {
	addr, ok := dpu.BmcAddr()
	if !ok {
		return "None"
	}
	return dpuPrettySome(addr.String())
}

// dpuStateHandlerErrorDebug is `{:?}` of a StateHandlerError, as far as this
// port can reproduce it: MissingData is exact; an ExternalServiceError is
// exact except for the Debug of its source error, for which the error's
// Display text is printed; every other variant prints its variant name
// around the Display text of what it wraps.
func dpuStateHandlerErrorDebug(err error) string {
	var she *statecontroller.StateHandlerError
	if !errors.As(err, &she) {
		return fmt.Sprintf("GenericError(%s)", err)
	}
	switch she.Kind {
	case statecontroller.ErrMissingData:
		return fmt.Sprintf("MissingData { object_id: %s, missing: %s }", dpuRustStr(she.ObjectID), dpuRustStr(she.Missing))
	case statecontroller.ErrExternalService:
		ext := she.External
		source := "None"
		if src := ext.Unwrap(); src != nil {
			source = "Some(" + src.Error() + ")"
		}
		details := strings.TrimSuffix(strings.TrimPrefix(ext.Error(), fmt.Sprintf("Failed %s operation: %s. Details: ", ext.Service(), ext.Operation())), ".")
		return fmt.Sprintf("ExternalServiceError(ExternalServiceError { service: %s, operation: %s, details: %s, metric_label: %s, source: %s })",
			dpuRustStr(ext.Service()), dpuRustStr(ext.Operation()), dpuRustStr(details), dpuRustStr(ext.MetricLabel()), source)
	case statecontroller.ErrDB:
		return fmt.Sprintf("DBError(%s)", she.Err)
	case statecontroller.ErrTransaction:
		return fmt.Sprintf("TransactionError(%s)", she.Err)
	case statecontroller.ErrGeneric:
		return fmt.Sprintf("GenericError(%s)", she.Err)
	case statecontroller.ErrInvalidState:
		return fmt.Sprintf("InvalidState(%s)", dpuRustStr(she.Message))
	case statecontroller.ErrManualInterventionRequired:
		return fmt.Sprintf("ManualInterventionRequired(%s)", dpuRustStr(she.Message))
	}
	return she.Error()
}

// dpuRustIoError is the Display of the std::io::Error for a failed file
// operation: "No such file or directory (os error 2)".
func dpuRustIoError(err error) string {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		err = pathErr.Err
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		text := errno.Error()
		if text != "" {
			text = strings.ToUpper(text[:1]) + text[1:]
		}
		return fmt.Sprintf("%s (os error %d)", text, int(errno))
	}
	return err.Error()
}

// ---------------------------------------------------------------------------
// Errors
// ---------------------------------------------------------------------------

// dpuPlatformErrText is the Display of the PlatformError a BMC action
// failure converts to.
func dpuPlatformErrText(err error) string {
	var ae *bmcexplorer.ActionError
	if errors.As(err, &ae) {
		return ae.ControllerPlatformError()
	}
	return err.Error()
}

// dpuPlatformError is platform_error (state_handler_platform_error,
// crates/redfish/src/state_handler.rs:27): the details are the
// PlatformError's Display.
func dpuPlatformError(operation string, err error) *statecontroller.StateHandlerError {
	return statecontroller.ExternalService(statecontroller.NewExternalServiceErrorWithSource(
		"redfish", operation, dpuPlatformErrText(err), redfishOperationMetricLabel(operation), err))
}

// dpuRedfishError is redfish_error (state_handler_redfish_error,
// crates/redfish/src/libredfish/error.rs:60): the details are the libredfish
// RedfishError's Display.
func dpuRedfishError(operation string, err error) *statecontroller.StateHandlerError {
	return statecontroller.ExternalService(statecontroller.NewExternalServiceErrorWithSource(
		"redfish", operation, err.Error(), redfishOperationMetricLabel(operation), err))
}

// dpuPlatformMessage is a PlatformError the handler builds itself.
type dpuPlatformMessage string

func (e dpuPlatformMessage) Error() string { return string(e) }

// dpuInvalidResponse is PlatformError::InvalidResponse { message }.
func dpuInvalidResponse(message string) error {
	return dpuPlatformMessage("BMC returned an invalid response: " + message)
}

// dpuIsNotReady is `matches!(err, PlatformError::NotReady { .. })`.
func dpuIsNotReady(err error) bool {
	var ae *bmcexplorer.ActionError
	return errors.As(err, &ae) && ae.IsNotReady()
}

// ---------------------------------------------------------------------------
// Next-state helpers (handler/helpers.rs)
// ---------------------------------------------------------------------------

// dpuDiscoveringNextState is DpuDiscoveringStateHelper::next_state
// (helpers.rs:178).
func dpuDiscoveringNextState(next machinemodel.DpuDiscoveringState, current State, dpuID machinemodel.DpuMachineID) (State, error) {
	cur, ok := current.(machinemodel.ManagedHostStateDpuDiscoveringState)
	if !ok {
		return nil, statecontroller.InvalidState("Invalid State passed to DpuDiscoveringState::next_state.")
	}
	states := maps.Clone(cur.DpuStates.States)
	if states == nil {
		states = map[machinemodel.DpuMachineID]machinemodel.DpuDiscoveringState{}
	}
	states[dpuID] = next
	return machinemodel.ManagedHostStateDpuDiscoveringState{DpuStates: machinemodel.DpuDiscoveringStates{States: states}}, nil
}

// dpuInitNextState is DpuInitStateHelper::next_state (helpers.rs:213).
func dpuInitNextState(next machinemodel.DpuInitState, current State, dpuID machinemodel.DpuMachineID) (State, error) {
	switch cur := current.(type) {
	case machinemodel.ManagedHostStateDPUInit:
		states := maps.Clone(cur.DpuStates.States)
		if states == nil {
			states = map[machinemodel.DpuMachineID]machinemodel.DpuInitState{}
		}
		states[dpuID] = next
		return machinemodel.ManagedHostStateDPUInit{DpuStates: machinemodel.DpuInitStates{States: states}}, nil
	case machinemodel.ManagedHostStateDpuDiscoveringState:
		// All DPUs must be moved to same DPUInit state.
		states := make(map[machinemodel.DpuMachineID]machinemodel.DpuInitState, len(cur.DpuStates.States))
		for id := range cur.DpuStates.States {
			states[id] = next
		}
		return machinemodel.ManagedHostStateDPUInit{DpuStates: machinemodel.DpuInitStates{States: states}}, nil
	}
	debug, err := machinemodel.DebugString(current)
	if err != nil {
		debug = machinemodel.Display(current)
	}
	return nil, statecontroller.InvalidState(fmt.Sprintf("Invalid State passed to DpuNotReady::next_state. Current state: %s.", debug))
}

// dpuInitNextStateAllDpus is
// DpuInitStateHelper::next_state_with_all_dpus_updated (helpers.rs:246).
func dpuInitNextStateAllDpus(next machinemodel.DpuInitState, current State) (State, error) {
	states := map[machinemodel.DpuMachineID]machinemodel.DpuInitState{}
	switch cur := current.(type) {
	case machinemodel.ManagedHostStateDPUInit:
		for id := range cur.DpuStates.States {
			states[id] = next
		}
	case machinemodel.ManagedHostStateDpuDiscoveringState:
		// All DPUs must be moved to same DPUInit state.
		for id := range cur.DpuStates.States {
			states[id] = next
		}
	default:
		return nil, statecontroller.InvalidState("Invalid State passed to DpuNotReady::next_state_all_dpu.")
	}
	return machinemodel.ManagedHostStateDPUInit{DpuStates: machinemodel.DpuInitStates{States: states}}, nil
}

// dpuAllEqual is all_equal (helpers.rs:620).
func dpuAllEqual[T any](states []T) (bool, error) {
	if len(states) == 0 {
		return false, statecontroller.MissingData("NA", "DPU states.")
	}
	for _, s := range states[1:] {
		if !reflect.DeepEqual(s, states[0]) {
			return false, nil
		}
	}
	return true, nil
}

// dpuAllStatesInSync is ManagedHostStateHelper::all_dpu_states_in_sync
// (helpers.rs:583) for the two states of this area. The DPUReprovision arms
// belong to the reprovision states, which are not ported.
func dpuAllStatesInSync(current State) (bool, error) {
	switch cur := current.(type) {
	case machinemodel.ManagedHostStateDpuDiscoveringState:
		states := make([]machinemodel.DpuDiscoveringState, 0, len(cur.DpuStates.States))
		for _, s := range cur.DpuStates.States {
			states = append(states, s)
		}
		return dpuAllEqual(states)
	case machinemodel.ManagedHostStateDPUInit:
		states := make([]machinemodel.DpuInitState, 0, len(cur.DpuStates.States))
		for _, s := range cur.DpuStates.States {
			states = append(states, s)
		}
		return dpuAllEqual(states)
	}
	return true, nil
}

// dpuInitialDiscoveringState is the state both ConfigureAstra exits build:
// every associated DPU in DpuDiscoveringState::Initializing.
func dpuInitialDiscoveringState(snap *Snapshot) State {
	states := map[machinemodel.DpuMachineID]machinemodel.DpuDiscoveringState{}
	for _, id := range snap.HostSnapshot.AssociatedDpuMachineIDs() {
		states[id] = machinemodel.DpuDiscoveringStateInitializing{}
	}
	return machinemodel.ManagedHostStateDpuDiscoveringState{DpuStates: machinemodel.DpuDiscoveringStates{States: states}}
}

// dpuBfbInstallSupport is bfb_install_support (api-model machine/mod.rs:2304).
func dpuBfbInstallSupport(dpus []*machinemodel.Machine) (bool, error) {
	if len(dpus) == 0 {
		return false, nil
	}
	for _, dpu := range dpus {
		if !dpuSupportsBfbInstall(dpu.Row.BmcInfo) {
			return false, nil
		}
	}
	return true, nil
}

// dpuNextSubstateBasedOnBfbSupport is
// `DpuDiscoveringState::next_substate_based_on_bfb_support`
// (api-model machine/mod.rs:2255).
func dpuNextSubstateBasedOnBfbSupport(enableSecureBoot bool, snap *Snapshot) (machinemodel.DpuDiscoveringState, error) {
	if snap.HostSnapshot.Row.Dpf.UsedForIngestion {
		return machinemodel.DpuDiscoveringStateRebootAllDPUS{}, nil
	}
	if enableSecureBoot {
		supported, err := dpuBfbInstallSupport(snap.DpuSnapshots)
		if err != nil {
			return nil, err
		}
		if supported {
			// Move with a redfish install path
			return machinemodel.DpuDiscoveringStateEnableSecureBoot{
				Count:                 0,
				EnableSecureBootState: machinemodel.SetSecureBootStateCheckSecureBootStatus{},
			}, nil
		}
	}
	return machinemodel.DpuDiscoveringStateDisableSecureBoot{
		Count:                  0,
		DisableSecureBootState: machinemodel.SetSecureBootStateCheckSecureBootStatus{},
	}, nil
}

// dpuBfbNextState is DpuInitNextStateResolver::next_bfb_install_state
// (helpers.rs:465).
func dpuBfbNextState(current State, substate machinemodel.InstallDpuOsState, dpuID machinemodel.DpuMachineID) (State, error) {
	if _, completed := substate.(machinemodel.InstallDpuOsStateCompleted); completed {
		// Move to DpuInit state
		return dpuInitNextState(machinemodel.DpuInitStateInit{}, current, dpuID)
	}
	return dpuInitNextState(machinemodel.DpuInitStateInstallDpuOs{Substate: substate}, current, dpuID)
}

// ---------------------------------------------------------------------------
// Hardware info
// ---------------------------------------------------------------------------

// dpuHardwareInfo is the part of a DPU's HardwareInfo this area reads.
type dpuHardwareInfo struct {
	DpuInfo *struct {
		PartDescription string `json:"part_description"`
	} `json:"dpu_info"`
	DmiData *struct {
		ProductName string `json:"product_name"`
		BiosVersion string `json:"bios_version"`
	} `json:"dmi_data"`
}

// dpuDecodeHardwareInfo returns nil for a DPU without hardware info.
func dpuDecodeHardwareInfo(dpu *machinemodel.Machine) (*dpuHardwareInfo, error) {
	if len(dpu.HardwareInfo) == 0 || string(dpu.HardwareInfo) == "null" {
		return nil, nil
	}
	var info dpuHardwareInfo
	if err := json.Unmarshal(dpu.HardwareInfo, &info); err != nil {
		return nil, statecontroller.GenericError(fmt.Errorf("hardware info of %s: %w", dpu.ID, err))
	}
	return &info, nil
}

// dpuIdentify is identify_dpu (handler.rs:4560).
func dpuIdentify(dpu *machinemodel.Machine) (explorermodel.DpuModel, error) {
	info, err := dpuDecodeHardwareInfo(dpu)
	if err != nil {
		return explorermodel.DpuModelUnknown, err
	}
	model := ""
	if info != nil && info.DpuInfo != nil {
		model = info.DpuInfo.PartDescription
	}
	return explorermodel.DpuModelFromString(model), nil
}

// dpuIsBf4DmiProduct is is_bf4_dmi_product (handler.rs:5617).
func dpuIsBf4DmiProduct(product string) bool {
	product = strings.ToUpper(product)
	return strings.Contains(product, "B4") || strings.Contains(product, "BLUEFIELD-4")
}

// dpuIsDpfManagedBf4 is is_dpf_managed_bf4 (handler.rs:5626).
func dpuIsDpfManagedBf4(snap *Snapshot, dpu *machinemodel.Machine) (bool, error) {
	if !snap.HostSnapshot.Row.Dpf.UsedForIngestion {
		return false, nil
	}
	info, err := dpuDecodeHardwareInfo(dpu)
	if err != nil {
		return false, err
	}
	product := ""
	if info != nil && info.DmiData != nil {
		product = strings.TrimSpace(info.DmiData.ProductName)
	}
	if product == "" {
		return false, statecontroller.MissingData(dpu.ID.String(), "product_name in topology")
	}
	return dpuIsBf4DmiProduct(product), nil
}

// ---------------------------------------------------------------------------
// BMC connections
// ---------------------------------------------------------------------------

// dpuConnectBmc is connect_dpu_bmc (handler.rs:5661) and dpu_redfish_client
// (handler.rs:5650): the DPU's BMC, or the reason to wait for it. Both Core
// functions resolve the same access info and differ only in the client type
// they return; this port has one client type.
func dpuConnectBmc(ctx context.Context, hctx *HandlerContext, dpu *machinemodel.Machine) (*bmcexplorer.Actions, string) {
	bmc, err := hctx.Services.ConnectBMC(ctx, dpu)
	if err != nil {
		return nil, fmt.Sprintf("Waiting for RedFish to become available: %s", dpuStateHandlerErrorDebug(err))
	}
	return bmc, ""
}

// ---------------------------------------------------------------------------
// check_fw_component_version
// ---------------------------------------------------------------------------

// dpuFwComponent is one row of the component table of
// check_fw_component_version: the firmware component, its Rust Debug name
// and the Redfish inventory name that reports it.
type dpuFwComponent struct {
	component   explorermodel.FirmwareComponentType
	debug       string
	redfishName string
}

// The components check_fw_component_version walks, in its order.
var dpuFwComponents = []dpuFwComponent{
	{explorermodel.FirmwareBmc, "Bmc", "BMC_Firmware"},
	{explorermodel.FirmwareCec, "Cec", "Bluefield_FW_ERoT"},
	{explorermodel.FirmwareNic, "Nic", "DPU_NIC"},
}

// dpuCheckFwComponentVersion is check_fw_component_version
// (handler.rs:5399). A nil outcome means every component is at the expected
// version (or a host power cycle is needed to update the CEC).
func (h *Handler) dpuCheckFwComponentVersion(ctx context.Context, hctx *HandlerContext, dpu *machinemodel.Machine, hardwareModels *preingestion.FirmwareConfigSnapshot) (*Outcome, error) {
	client, err := hctx.Services.ConnectBMC(ctx, dpu)
	if err != nil {
		return nil, err
	}
	inventories, err := client.GetSoftwareInventories(ctx)
	if err != nil {
		return nil, dpuRedfishError("get_software_inventories", err)
	}

	for _, c := range dpuFwComponents {
		inventoryID, found := "", false
		for _, id := range inventories {
			if strings.Contains(id, c.redfishName) {
				inventoryID, found = id, true
				break
			}
		}
		if !found {
			return nil, statecontroller.FirmwareUpdateError(fmt.Errorf(
				"no inventory found that matches redfish component name: %s; inventory list: %s",
				c.redfishName, dpuStringsPretty(inventories)))
		}

		inventory, err := client.GetFirmware(ctx, inventoryID)
		if err != nil {
			return nil, dpuRedfishError("get_firmware", err)
		}
		if inventory.Version == nil {
			return nil, statecontroller.FirmwareUpdateError(fmt.Errorf("Unknown %s version", dpuRustStr(c.redfishName)))
		}
		curVersion := *inventory.Version

		model, err := dpuIdentify(dpu)
		if err != nil {
			return nil, err
		}
		expectedVersion := "Unknown current configured BMC FW version"
		if fw := hardwareModels.Find(explorermodel.BMCVendorNvidia, model.String()); fw != nil {
			if component := fw.Components[c.component]; component != nil {
				for i := len(component.KnownFirmware) - 1; i >= 0; i-- {
					if !component.KnownFirmware[i].PreingestionExclusiveConfig {
						expectedVersion = component.KnownFirmware[i].Version
						break
					}
				}
			}
		}

		if curVersion != expectedVersion {
			// CEC_MIN_RESET_VERSION="00.02.0180.0000"
			if c.component == explorermodel.FirmwareCec {
				if cmp, ok := bmcexplorer.CompareVersions(curVersion, "00.02.0180.0000"); ok && cmp < 0 {
					// For this case need to run host power cycle
					return nil, nil
				}
			}
			// Don't return Error. In case of the error, reboot time won't
			// be updated in db. This will cause continuous reboot of
			// machine after first failure_retry_time is passed.
			o := statecontroller.Wait[State](fmt.Sprintf("%s FW not yet at the expected version. Expected: %s, Current: %s",
				c.debug, expectedVersion, curVersion))
			return &o, nil
		}

		// BMC FW version need to update in machine_topology->bmc_info
		if c.component == explorermodel.FirmwareBmc {
			if recorded := dpu.Row.BmcInfo.FirmwareVersion; recorded != nil && *recorded != curVersion {
				biosVersion, haveBios := "", false
				if uefi, err := client.GetFirmware(ctx, "DPU_UEFI"); err == nil && uefi.Version != nil {
					biosVersion, haveBios = *uefi.Version, true
				}
				if !haveBios {
					info, err := dpuDecodeHardwareInfo(dpu)
					if err != nil {
						return nil, err
					}
					if info != nil && info.DmiData != nil {
						biosVersion = info.DmiData.BiosVersion
					}
				}
				// This is safe to defer to pending_db_writes because the
				// DPU snapshot already has the machine ID needed for the
				// topology update.
				machineID, bmcVersion := dpu.ID, curVersion
				hctx.PendingDBWrites.Push(func(ctx context.Context, tx *sql.Tx) error {
					return machinedb.UpdateFirmwareVersionByMachineID(ctx, tx, machineID, bmcVersion, biosVersion)
				})
			}
		}
	}

	// All good.
	return nil, nil
}

// ---------------------------------------------------------------------------
// Site UEFI credentials (handler.rs:8959-9017, uefi_password.rs)
// ---------------------------------------------------------------------------

// dpuCurrentSiteUefiTarget is current_site_uefi_target (handler.rs:8959) for
// CredentialRotationType::DpuUefi.
func dpuCurrentSiteUefiTarget(ctx context.Context, pool *sql.DB) (uint32, error) {
	version, found, err := exploredb.CurrentTargetVersion(ctx, pool, exploredb.RotationTypeDpuUefi)
	if err != nil {
		return 0, statecontroller.GenericError(fmt.Errorf("read uefi rotation target: %s", err))
	}
	if !found {
		return 0, statecontroller.GenericError(errors.New(
			"no site-wide DpuUefi rotation target row exists; the backfill " +
				"migration seeds one for every active credential type, so a missing row " +
				"indicates a broken or unmigrated database"))
	}
	// The column is constrained non-negative, so a failed conversion means
	// a corrupt value, not "no rotation".
	if version < 0 {
		return 0, statecontroller.GenericError(fmt.Errorf(
			"uefi rotation target_version %d is out of range for u32: out of range integral type conversion attempted", version))
	}
	return uint32(version), nil
}

// dpuReadSiteUefiCredentials is read_site_uefi_credentials (handler.rs:8984)
// for CredentialRotationType::DpuUefi.
func dpuReadSiteUefiCredentials(ctx context.Context, reader secrets.CredentialReader, version uint32) (secrets.Credentials, error) {
	key := secrets.DpuUefiSiteDefault(version)
	creds, err := reader.GetCredentials(ctx, key)
	if err != nil {
		return secrets.Credentials{}, statecontroller.GenericError(fmt.Errorf("read site UEFI credential %s: %s", key.ToKeyStr(), err))
	}
	if creds == nil {
		return secrets.Credentials{}, statecontroller.GenericError(fmt.Errorf("site UEFI credential %s is not set", key.ToKeyStr()))
	}
	return *creds, nil
}

// dpuReadFactoryDefault is read_dpu_factory_default (uefi_password.rs:98):
// the DPU hardware's factory UEFI password, or the well-known `bluefield`
// default when the store has none.
func dpuReadFactoryDefault(ctx context.Context, reader secrets.CredentialReader) (string, error) {
	key := secrets.DpuUefi{CredentialType: secrets.DpuHardwareDefault(secrets.DpuModelUnknown)}
	creds, err := reader.GetCredentials(ctx, key)
	if err != nil {
		return "", err
	}
	if creds == nil {
		return "bluefield", nil
	}
	return creds.Password, nil
}

// dpuSetUefiPassword is set_dpu_uefi_password (uefi_password.rs:68). The
// returned error text is the Display of the eyre report Core builds.
func dpuSetUefiPassword(ctx context.Context, bmc *bmcexplorer.Actions, reader secrets.CredentialReader, sitePassword string) (bool, error) {
	exposed, err := bmc.DpuExposesUefiPassword(ctx)
	if err != nil {
		return false, errors.New(dpuPlatformErrText(err))
	}
	if !exposed {
		return false, nil
	}
	factoryPassword, err := dpuReadFactoryDefault(ctx, reader)
	if err != nil {
		return false, fmt.Errorf("read DPU UEFI factory default: %s", err)
	}
	if _, err := bmc.ChangeUefiPassword(ctx, factoryPassword, sitePassword); err != nil {
		var ae *bmcexplorer.ActionError
		if errors.As(err, &ae) && ae.IsUnsupported() {
			return false, nil
		}
		return false, errors.New(dpuPlatformErrText(err))
	}
	return true, nil
}

// dpuRecordUefiEnrolled is db::credential_rotation::record_device_enrolled
// for CredentialRotationType::DpuUefi in a new transaction, which the
// caller hands to the outcome.
func dpuRecordUefiEnrolled(ctx context.Context, hctx *HandlerContext, bmcMac machinemodel.MAC, version uint32) (*sql.Tx, error) {
	tx, err := beginTxn(ctx, hctx)
	if err != nil {
		return nil, err
	}
	applied := int32(version)
	if err := exploredb.RecordDeviceEnrolled(ctx, tx, nettype.MAC(bmcMac), exploredb.RotationTypeDpuUefi, &applied); err != nil {
		_ = tx.Rollback()
		return nil, statecontroller.GenericError(fmt.Errorf("record dpu_uefi credential rotation convergence failed: %s", err))
	}
	return tx, nil
}

// ---------------------------------------------------------------------------
// DPU network readiness (handler.rs:7251-7300)
// ---------------------------------------------------------------------------

// dpuNetworkNotReadyReason is dpu_network_not_ready_reason
// (handler.rs:7251): why the DPU does not yet count as network-ready, or ""
// if it is.
func dpuNetworkNotReadyReason(dpu *machinemodel.Machine, hostVersion configversion.ConfigVersion) string {
	if !dpu.ManagedHostNetworkConfigVersionSynced(hostVersion) {
		return "DPU agent has not reported the current network config version"
	}
	health, ok := dpu.DpuAgentHealthReport()
	if !ok {
		return "DPU agent has not reported a health report"
	}
	// Note that DPU alerts may be surpressed (classifications removed) in
	// the aggregate health report so the individual DPU's report is used.
	if health.HasClassification(machinemodel.HealthAlertClassificationPreventHostStateChanges) {
		return "check the DPU health alerts"
	}
	return ""
}

// dpuNetworkNotReadyWaitMessage is dpu_network_not_ready_wait_message
// (handler.rs:7272).
func dpuNetworkNotReadyWaitMessage(dpuID machinemodel.MachineID, notReadyReason string, rebootStatus *RebootStatus) string {
	return fmt.Sprintf("Waiting for DPU agent to apply network config and report healthy network for DPU %s: %s\nreboot status: %s",
		dpuID, notReadyReason, dpuOptRebootStatusPretty(rebootStatus))
}

// dpuNetworkNotReadyError is dpu_network_not_ready_error (handler.rs:7284).
func dpuNetworkNotReadyError(err error, dpuID machinemodel.MachineID, notReadyReason string) error {
	var she *statecontroller.StateHandlerError
	if errors.As(err, &she) && she.Kind == statecontroller.ErrManualInterventionRequired {
		return statecontroller.ManualInterventionRequired(fmt.Sprintf("DPU %s is not network ready: %s; %s", dpuID, notReadyReason, she.Message))
	}
	return err
}

// ---------------------------------------------------------------------------
// Secure boot certificate
// ---------------------------------------------------------------------------

// dpuSecureBootPkPath is the platform key Core uploads when a DPU has none
// (handler.rs:6436). A variable so a test can point it at a file.
var dpuSecureBootPkPath = "/forge-boot-artifacts/blobs/internal/aarch64/secure-boot-pk.pem"

// dpuReadSecureBootPk reads the platform key certificate.
func dpuReadSecureBootPk() (string, error) {
	file, err := os.Open(dpuSecureBootPkPath)
	if err != nil {
		return "", statecontroller.GenericError(fmt.Errorf("error opening secure boot certificate file: %s", dpuRustIoError(err)))
	}
	defer file.Close()
	text, err := io.ReadAll(file)
	if err != nil {
		return "", statecontroller.GenericError(fmt.Errorf("error reading secure boot certificate file: %s", dpuRustIoError(err)))
	}
	return string(text), nil
}

// dpuTaskProgress is task_progress (handler.rs:14169).
func dpuTaskProgress(percentComplete *uint32) string {
	if percentComplete == nil {
		return ""
	}
	return ": " + strconv.FormatUint(uint64(*percentComplete), 10) + "%"
}

// dpuOperationStatusDebug is `{:?}` of a bmc_platform::OperationStatus.
func dpuOperationStatusDebug(status bmcexplorer.OperationStatus) string {
	switch status.Kind {
	case bmcexplorer.OperationRunning:
		percent := "None"
		if status.PercentComplete != nil {
			percent = fmt.Sprintf("Some(%d)", *status.PercentComplete)
		}
		return fmt.Sprintf("Running { percent_complete: %s }", percent)
	case bmcexplorer.OperationAwaitingReset:
		return "AwaitingReset"
	case bmcexplorer.OperationCompleted:
		return "Completed"
	}
	message := "None"
	if status.Message != nil {
		message = "Some(" + dpuRustStr(*status.Message) + ")"
	}
	return fmt.Sprintf("Failed { state: %s, message: %s }", dpuRustStr(status.State), message)
}

// dpuSupportsBfbInstall is BmcInfo::supports_bfb_install
// (crates/api-model/src/bmc_info.rs:41).
func dpuSupportsBfbInstall(b machinemodel.BmcInfo) bool {
	return b.ReadySupportsBfbInstall()
}
