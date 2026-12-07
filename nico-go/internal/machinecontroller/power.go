package machinecontroller

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// ResetType is nv_redfish::resource::ResetType as the handler uses it. The
// string is the Rust Debug name, which Core prints in wait reasons.
type ResetType string

const (
	ResetOn               ResetType = "On"
	ResetForceOn          ResetType = "ForceOn"
	ResetForceOff         ResetType = "ForceOff"
	ResetGracefulShutdown ResetType = "GracefulShutdown"
	ResetGracefulRestart  ResetType = "GracefulRestart"
	ResetForceRestart     ResetType = "ForceRestart"
	ResetPowerCycle       ResetType = "PowerCycle"
	ResetFullPowerCycle   ResetType = "FullPowerCycle"
)

// errUnsupported is PlatformError::Unsupported for a reset type the
// libredfish backend has no power action for.
var errUnsupported = errors.New("the operation is not supported by this BMC")

// isUnsupported reports PlatformError::Unsupported.
func isUnsupported(err error) bool {
	if errors.Is(err, errUnsupported) {
		return true
	}
	var ae *bmcexplorer.ActionError
	return errors.As(err, &ae) && ae.IsUnsupported()
}

// systemPowerControl is bmc_backend::power::system_power_control
// (power.rs:169).
func systemPowerControl(reset ResetType) (bmcexplorer.SystemPowerControl, bool) {
	switch reset {
	case ResetOn:
		return bmcexplorer.PowerOn, true
	case ResetForceOff:
		return bmcexplorer.PowerForceOff, true
	case ResetGracefulShutdown:
		return bmcexplorer.PowerGracefulShutdown, true
	case ResetGracefulRestart:
		return bmcexplorer.PowerGracefulRestart, true
	case ResetForceRestart:
		return bmcexplorer.PowerForceRestart, true
	case ResetPowerCycle:
		return bmcexplorer.PowerPowerCycle, true
	case ResetFullPowerCycle:
		return bmcexplorer.PowerACPowercycle, true
	}
	return "", false
}

// powerState is redfish::power_state (redfish.rs:57) over the libredfish
// backend (bmc_backend power.rs:54, :126): nil is Core's None, reported
// for libredfish's Unknown; libredfish's Reset reads as PoweringOn.
func powerState(ctx context.Context, bmc *bmcexplorer.Actions) (*bmcexplorer.PowerState, error) {
	state, err := bmc.GetPowerState(ctx)
	if err != nil {
		return nil, err
	}
	switch state {
	case bmcexplorer.PowerStateUnknown:
		return nil, nil
	case bmcexplorer.PowerStateReset:
		state = bmcexplorer.PowerStatePoweringOn
	}
	return &state, nil
}

func powerIs(state *bmcexplorer.PowerState, want bmcexplorer.PowerState) bool {
	return state != nil && *state == want
}

// powerStateName is redfish::power_state_name (redfish.rs:76).
func powerStateName(state *bmcexplorer.PowerState) string {
	if state == nil {
		return "Unknown"
	}
	return string(*state)
}

// setPower is redfish::set_power (redfish.rs:61).
func setPower(ctx context.Context, bmc *bmcexplorer.Actions, reset ResetType) error {
	action, ok := systemPowerControl(reset)
	if !ok {
		return errUnsupported
	}
	return bmc.Power(ctx, action)
}

// rebootRequestedMode is redfish::reboot_requested_mode (redfish.rs:80).
func rebootRequestedMode(reset ResetType) machinemodel.MachineLastRebootRequestedMode {
	switch reset {
	case ResetOn, ResetForceOn:
		return machinemodel.MachineLastRebootRequestedModePowerOn
	case ResetForceOff, ResetGracefulShutdown:
		return machinemodel.MachineLastRebootRequestedModePowerOff
	default:
		return machinemodel.MachineLastRebootRequestedModeReboot
	}
}

// pushUpdateRebootRequestedTime queues
// MachineWriteOp::UpdateRebootRequestedTime (write_ops.rs).
func pushUpdateRebootRequestedTime(hctx *HandlerContext, machineID machinemodel.MachineID, mode machinemodel.MachineLastRebootRequestedMode, at time.Time) {
	hctx.PendingDBWrites.Push(func(ctx context.Context, tx *sql.Tx) error {
		return machinedb.UpdateRebootRequestedExplicitTime(ctx, tx, machineID, mode, at)
	})
}

// hostPowerControl is redfish::host_power_control_with_location
// (redfish.rs:136). It returns whether a power action was sent.
func hostPowerControl(ctx context.Context, bmc *bmcexplorer.Actions, machine *machinemodel.Machine, action ResetType, hctx *HandlerContext) (bool, error) {
	if action == ResetFullPowerCycle && !bmc.ACPowercycleSupportedByPower() {
		action = ResetForceOff
	}
	requestedAt := time.Now().UTC()
	recordAfterSuccess := action == ResetForceRestart || action == ResetGracefulRestart || action == ResetOn
	if !recordAfterSuccess {
		pushUpdateRebootRequestedTime(hctx, machine.ID, rebootRequestedMode(action), requestedAt)
	}

	switch action {
	case ResetGracefulRestart, ResetForceRestart:
		state, err := powerState(ctx, bmc)
		if err != nil {
			return false, err
		}
		if powerIs(state, bmcexplorer.PowerStateOff) {
			// Manual intervention required to initiate power-on.
			return false, nil
		}
		if err := setPower(ctx, bmc, action); err != nil {
			return false, err
		}
	case ResetFullPowerCycle:
		state, err := powerState(ctx, bmc)
		if err != nil {
			return false, err
		}
		if !powerIs(state, bmcexplorer.PowerStateOff) {
			// ACPowercycle requires chassis to be Off, forcing off first.
			if err := setPower(ctx, bmc, ResetForceOff); err != nil {
				return false, err
			}
		}
		if err := setPower(ctx, bmc, action); err != nil {
			if !isUnsupported(err) {
				return false, err
			}
			// ACPowercycle is not supported, leaving host powered off.
			pushUpdateRebootRequestedTime(hctx, machine.ID, rebootRequestedMode(ResetForceOff), requestedAt)
		}
	default:
		if err := setPower(ctx, bmc, action); err != nil {
			return false, err
		}
	}

	if recordAfterSuccess {
		pushUpdateRebootRequestedTime(hctx, machine.ID, rebootRequestedMode(action), requestedAt)
	}
	return true, nil
}

// restartHostForLockdown is redfish::restart_host_for_lockdown
// (redfish.rs:107).
func restartHostForLockdown(ctx context.Context, bmc *bmcexplorer.Actions, machine *machinemodel.Machine, hctx *HandlerContext) (bool, error) {
	state, err := powerState(ctx, bmc)
	if err != nil {
		return false, err
	}
	if !powerIs(state, bmcexplorer.PowerStateOn) {
		return false, nil
	}
	action := ResetForceRestart
	requestedAt := time.Now().UTC()
	if err := setPower(ctx, bmc, action); err != nil {
		return false, err
	}
	pushUpdateRebootRequestedTime(hctx, machine.ID, rebootRequestedMode(action), requestedAt)
	return true, nil
}

// handlerHostPowerControl is handler_host_power_control (handler.rs:14778).
func handlerHostPowerControl(ctx context.Context, snap *Snapshot, hctx *HandlerContext, action ResetType) error {
	bmc, err := hctx.Services.ConnectBMC(ctx, snap.HostSnapshot)
	if err != nil {
		return err
	}
	_, err = handlerHostPowerControlWithBMC(ctx, snap, hctx, bmc, action)
	return err
}

// handlerHostPowerControlWithBMC is handler_host_power_control_with_bmc
// (handler.rs:14825). It returns whether a power action was sent.
func handlerHostPowerControlWithBMC(ctx context.Context, snap *Snapshot, hctx *HandlerContext, bmc *bmcexplorer.Actions, action ResetType) (bool, error) {
	state, err := powerState(ctx, bmc)
	if err != nil {
		return false, platformError("get_power_state", err)
	}

	targetReached := (powerIs(state, bmcexplorer.PowerStateOff) && (action == ResetForceOff || action == ResetGracefulShutdown)) ||
		(powerIs(state, bmcexplorer.PowerStateOn) && action == ResetOn)

	sent := false
	if !targetReached {
		if powerIs(state, bmcexplorer.PowerStateOff) && (action == ResetForceRestart || action == ResetGracefulRestart) {
			// Power state is Off and requested action is restart. Trying
			// to power on the host.
			action = ResetOn
		}
		machine := snap.HostSnapshot
		isRestart := action == ResetForceRestart || action == ResetGracefulRestart
		if isRestart {
			ipmi, err := needsIpmiRestart(ctx, machine, hctx)
			if err != nil {
				return false, err
			}
			if ipmi {
				return false, notPorted("IPMI chassis restart (do_ipmi_restart) for a Lenovo SR650 V4 or Nvidia DGX host")
			}
		}
		sent, err = hostPowerControl(ctx, bmc, machine, action, hctx)
		if err != nil {
			return false, statecontroller.GenericError(fmt.Errorf("handler_host_power_control failed: %s", err))
		}
	}

	switch action {
	case ResetForceOff, ResetFullPowerCycle, ResetOn:
		for _, dpu := range snap.DpuSnapshots {
			pushUpdateRebootRequestedTime(hctx, dpu.ID, rebootRequestedMode(action), time.Now().UTC())
		}
	}
	return sent, nil
}

// needsIpmiRestart is needs_ipmi_restart (handler.rs:15008).
func needsIpmiRestart(ctx context.Context, machine *machinemodel.Machine, hctx *HandlerContext) (bool, error) {
	if machine.Row.BmcInfo.IP == nil {
		return false, statecontroller.GenericError(errors.New("BMC IP address is missing"))
	}
	addr, err := netip.ParseAddr(machine.Row.BmcInfo.IP.String())
	if err != nil {
		return false, statecontroller.GenericError(err)
	}
	endpoints, err := exploredb.FindByIPs(ctx, hctx.Services.DB, []netip.Addr{addr})
	if err != nil {
		return false, dbErr(err)
	}
	if len(endpoints) == 0 {
		return false, nil
	}
	report := endpoints[0].Report
	if report.Vendor == nil {
		return false, nil
	}
	switch *report.Vendor {
	case explorermodel.BMCVendorLenovo:
		model := ""
		if report.Model != nil {
			model = *report.Model
		}
		return strings.Contains(model, "SR650 V4"), nil
	case explorermodel.BMCVendorNvidia:
		dgx, bmc := false, false
		for _, s := range report.Systems {
			if s.ID == "DGX" {
				dgx = true
			}
		}
		for _, m := range report.Managers {
			if m.ID == "BMC" {
				bmc = true
			}
		}
		return dgx && bmc, nil
	}
	return false, nil
}

// handlerRestartDpu is handler_restart_dpu (handler.rs:14186).
func handlerRestartDpu(ctx context.Context, machine *machinemodel.Machine, hctx *HandlerContext, dpfUsedForIngestion bool) error {
	if err := restartDpu(ctx, machine, hctx.Services, dpfUsedForIngestion); err != nil {
		return err
	}
	pushUpdateRebootRequestedTime(hctx, machine.ID, machinemodel.MachineLastRebootRequestedModeReboot, time.Now().UTC())
	return nil
}

// restartDpu is restart_dpu (handler.rs:14909).
func restartDpu(ctx context.Context, machine *machinemodel.Machine, services *Services, dpfUsedForIngestion bool) error {
	bmc, err := services.ConnectBMC(ctx, machine)
	if err != nil {
		return err
	}
	supportsBfb := machine.Row.BmcInfo.ReadySupportsBfbInstall()
	redfishInstall := supportsBfb && services.Site.DpuEnableSecureBoot
	if !redfishInstall && !dpfUsedForIngestion {
		// A failure to configure the DPU to boot once is logged and
		// ignored by Core.
		_ = bootHTTPOnce(ctx, bmc)
	}
	state, err := powerState(ctx, bmc)
	if err != nil {
		return platformError("get_power_state", err)
	}
	action, err := dpuRestartPowerAction(state)
	if err != nil {
		return err
	}
	if err := setPower(ctx, bmc, action); err != nil {
		return platformError("reboot dpu", err)
	}
	return nil
}

// dpuRestartPowerAction is dpu_restart_power_action (handler.rs:14953).
func dpuRestartPowerAction(state *bmcexplorer.PowerState) (ResetType, error) {
	if state != nil {
		switch *state {
		case bmcexplorer.PowerStateOff:
			return ResetOn, nil
		case bmcexplorer.PowerStateOn, bmcexplorer.PowerStatePaused:
			return ResetForceRestart, nil
		}
	}
	return "", statecontroller.GenericError(fmt.Errorf("cannot restart DPU while its power state is %s; retrying", powerStateName(state)))
}

// isHostPoweredOff is is_host_powered_off (handler.rs:14226).
func isHostPoweredOff(ctx context.Context, snap *Snapshot, hctx *HandlerContext) (bool, error) {
	bmc, err := hctx.Services.ConnectBMC(ctx, snap.HostSnapshot)
	if err != nil {
		return false, err
	}
	state, err := powerState(ctx, bmc)
	if err != nil {
		return false, platformError("get_power_state", err)
	}
	return powerIs(state, bmcexplorer.PowerStateOff), nil
}
