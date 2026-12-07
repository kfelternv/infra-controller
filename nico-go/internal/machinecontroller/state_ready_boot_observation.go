package machinecontroller

import (
	"context"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// Periodic observation of an already-verified host boot interface
// (handler/boot_interface_observation.rs). This path only reads Redfish and
// records what it found.

// readyPeriodicObservationTarget is periodic_observation_target
// (boot_interface_observation.rs:39): the verified desired target after its
// observation interval elapses.
func readyPeriodicObservationTarget(host *machinemodel.Machine, now time.Time, observationInterval time.Duration) *configversion.Versioned[machinemodel.MachineBootInterfaceTarget] {
	desired := host.DesiredBootInterface
	observation := host.BootInterfaceStatusObservation
	if desired == nil || observation == nil {
		return nil
	}
	if desired.Version == observation.ConfigVersion && now.Sub(observation.ObservedAt) >= observationInterval {
		return desired
	}
	return nil
}

// readyDpuObservationIsCurrent is dpu_observation_is_current
// (boot_interface_observation.rs:55).
func readyDpuObservationIsCurrent(snap *Snapshot, dpu *machinemodel.Machine, now time.Time, dpuUpThreshold time.Duration) bool {
	observation := dpu.Row.NetworkStatusObservation
	return isDpuUp(snap, dpu) && observation != nil && now.Sub(observation.ObservedAt) <= dpuUpThreshold
}

// readyBootInterfaceTarget is `From<MachineBootInterfaceTarget> for
// BootInterfaceTarget` (redfish/src/boot_interface.rs:75).
func readyBootInterfaceTarget(target machinemodel.MachineBootInterfaceTarget) explorermodel.MachineBootInterfaceTarget {
	out := explorermodel.MachineBootInterfaceTarget{MacAddress: nettype.MAC(machinemodel.BootInterfaceTargetMacAddress(target))}
	if id, ok := machinemodel.BootInterfaceTargetInterfaceID(target); ok {
		out.InterfaceID, out.HasInterfaceID = id, true
	}
	return out
}

// readyHostBootConfigInspection is HostBootConfigInspection
// (host_boot_config.rs:118).
type readyHostBootConfigInspection struct {
	isBiosSetup      bool
	isBootOrderSetup *bool
}

// readyInspectHostBootConfig is inspect_host_boot_config
// (host_boot_config.rs:147).
func readyInspectHostBootConfig(ctx context.Context, bmc *bmcexplorer.Actions, snap *Snapshot, bootInterface explorermodel.MachineBootInterfaceTarget) (readyHostBootConfigInspection, error) {
	// platform_settings_in_effect (bios_config.rs:186)
	isBiosSetup, err := bmc.InEffect(ctx, &bootInterface)
	if err != nil {
		return readyHostBootConfigInspection{}, platformError("is_bios_setup", err)
	}
	// should_skip_boot_order_remediation (host_boot_config.rs:409)
	skipBootOrder, err := snap.HostSnapshot.IsDgxH100()
	if err != nil {
		return readyHostBootConfigInspection{}, statecontroller.GenericError(err)
	}
	if !isBiosSetup || skipBootOrder {
		return readyHostBootConfigInspection{isBiosSetup: isBiosSetup}, nil
	}
	isBootOrderSetup, err := bmc.BootOrderInEffect(ctx, bootInterface)
	if err != nil {
		return readyHostBootConfigInspection{}, platformError("is_boot_order_setup", err)
	}
	return readyHostBootConfigInspection{isBiosSetup: isBiosSetup, isBootOrderSetup: &isBootOrderSetup}, nil
}

// readyObserveVerifiedBootInterface is observe_verified_boot_interface
// (boot_interface_observation.rs:77): it observes an eligible verified
// target without mutating Redfish. A BMC failure leaves the last successful
// observed_at unchanged, so every later sweep retries it.
func (h *Handler) readyObserveVerifiedBootInterface(ctx context.Context, snap *Snapshot, hctx *HandlerContext) (Outcome, error) {
	host := snap.HostSnapshot
	controllerConfig := hctx.Services.Site.MachineStateController
	now := time.Now().UTC()
	desired := readyPeriodicObservationTarget(host, now, controllerConfig.BootInterfaceObservationInterval)
	if desired == nil {
		return statecontroller.DoNothing[State](), nil
	}

	// Locked Supermicro reports a stale boot-order view; a periodic observer
	// must remain non-disruptive.
	vendor, err := host.BmcVendor()
	if err != nil {
		return Outcome{}, statecontroller.GenericError(err)
	}
	if vendor.IsSupermicro() && !host.Row.HostProfile.DisableLockdown {
		return statecontroller.DoNothing[State](), nil
	}

	// Do not turn a transient view into drift until every DPU has reported
	// network state since the host entered its current state and the report
	// remains inside its health window.
	for _, dpu := range snap.DpuSnapshots {
		if !readyDpuObservationIsCurrent(snap, dpu, now, controllerConfig.DpuUpThreshold) {
			return statecontroller.DoNothing[State](), nil
		}
	}

	bmc, err := hctx.Services.ConnectBMC(ctx, host)
	if err != nil {
		// Failed to observe verified host boot configuration (connect_bmc).
		return statecontroller.DoNothing[State](), nil
	}
	inspection, err := readyInspectHostBootConfig(ctx, bmc, snap, readyBootInterfaceTarget(desired.Value))
	if err != nil {
		// Failed to observe verified host boot configuration
		// (inspect_host_boot_config).
		return statecontroller.DoNothing[State](), nil
	}

	hostID := machinemodel.HostMachineID{MachineID: host.ID}
	tx, err := beginTxn(ctx, hctx)
	if err != nil {
		return Outcome{}, err
	}
	// decide_host_boot_config (host_boot_config.rs:127)
	if inspection.isBiosSetup && (inspection.isBootOrderSetup == nil || *inspection.isBootOrderSetup) {
		// HostBootConfigDecision::Complete. A NotApplied write is a stale
		// observation and is discarded.
		if _, err := machinedb.ReadyMarkBootInterfaceVerified(ctx, tx, hostID, desired.Version, time.Now().UTC()); err != nil {
			_ = tx.Rollback()
			return Outcome{}, dbErr(err)
		}
	} else {
		// ConfigureBios | SetBootOrder: reopening this target sends either
		// kind of drift through the existing whole-profile flow.
		if _, _, err := machinedb.ReadyTryReopenBootInterfaceAfterObservedDrift(ctx, tx, hostID, *desired); err != nil {
			_ = tx.Rollback()
			return Outcome{}, dbErr(err)
		}
	}
	return statecontroller.DoNothing[State]().WithTxn(tx), nil
}
