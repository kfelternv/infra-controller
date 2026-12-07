package machinecontroller

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// ReadyBomValidationConfig is the part of BomValidationConfig
// (config/bom_validation.rs:25) that handle_bom_validation_requested reads
// for a Ready host.
type ReadyBomValidationConfig struct {
	// Enabled is `bom_validation.enabled`.
	Enabled bool
	// IgnoreUnassignedMachines lets machines without an assigned SKU bypass
	// SKU validation.
	IgnoreUnassignedMachines bool
	// AllowAllocationOnValidationFailure keeps a machine whose assigned SKU
	// is missing in Ready.
	AllowAllocationOnValidationFailure bool
	// FindMatchInterval is the interval between attempts to find an
	// existing SKU that matches the machine.
	FindMatchInterval time.Duration
}

// ReadyConfig is the site configuration the Ready state reads.
type ReadyConfig struct {
	// BomValidation is `[bom_validation]`.
	BomValidation ReadyBomValidationConfig
	// BmcRotationEnabled is `bmc_rotation_enabled`.
	BmcRotationEnabled bool
	// UefiRotationEnabled is `uefi_rotation_enabled`.
	UefiRotationEnabled bool
	// NicLockdownIkmRotationEnabled is `nic_lockdown_ikm_rotation_enabled`.
	NicLockdownIkmRotationEnabled bool
	// DpuServiceSyncEnabled is `dpf.dpu_service_sync_enabled`.
	DpuServiceSyncEnabled bool
	// RotationGateTTL is how long a credential rotation gate caches the
	// site-wide aggregate (carbide_credential_rotation DEFAULT_AGGREGATE_TTL).
	// Zero disables the cache, as RotationGate::with_ttl_and_family says.
	RotationGateTTL time.Duration
}

func defaultReadyConfig() ReadyConfig {
	return ReadyConfig{
		BomValidation: ReadyBomValidationConfig{
			// BomValidationConfig::default_bom_validation_interval
			FindMatchInterval: 300 * time.Second,
		},
		// default_to_true (api-core/src/cfg/file.rs:2241)
		DpuServiceSyncEnabled: true,
		// DEFAULT_AGGREGATE_TTL (credential-rotation/src/lib.rs:326)
		RotationGateTTL: 15 * time.Second,
	}
}

// handleReady is the Ready arm (handler.rs:1384).
func (h *Handler) handleReady(ctx context.Context, hostMachineID machinemodel.HostMachineID, snap *Snapshot, hctx *HandlerContext) (Outcome, error) {
	host := snap.HostSnapshot

	if outcome, err := h.readyHandleScoutHeartbeatTimeout(ctx, snap, hctx); err != nil {
		return Outcome{}, err
	} else if outcome != nil {
		return *outcome, nil
	}

	// maintenance::maintenance_transition_if_requested (maintenance.rs:456)
	if request := host.MachineMaintenanceRequested; request != nil {
		return statecontroller.Transition[State](machinemodel.MaintenanceForRequest(*request)), nil
	}

	// Health and maintenance handling take precedence. A pending request is
	// cleared in the same transaction that enters Decommissioning. If an
	// instance exists, the request stays pending and the instance path runs.
	if host.Row.DecommissionRequested && snap.Instance == nil {
		tx, err := beginTxn(ctx, hctx)
		if err != nil {
			return Outcome{}, err
		}
		if err := machinedb.ClearDecommissionRequested(ctx, tx, hostMachineID.MachineID); err != nil {
			_ = tx.Rollback()
			return Outcome{}, dbErr(err)
		}
		return statecontroller.Transition[State](machinemodel.ManagedHostStateDecommissioning{
			DecommissioningState: machinemodel.DecommissioningStateSuppressingSiteExplorer{},
		}).WithTxn(tx), nil
	}

	// An already-committed instance wins before disruptive boot
	// reconciliation.
	if snap.Instance != nil {
		return statecontroller.Transition[State](machinemodel.ManagedHostStatePreAssignedMeasuring{
			SpdmMeasuringState: machinemodel.SpdmMeasuringStateTriggerMeasurements{},
		}), nil
	}

	// pending_ready_boot_config_state (handler.rs:7746)
	if desired := host.DesiredBootInterface; desired != nil {
		if _, pending := host.PendingBootInterfaceConfigVersion(); pending {
			return statecontroller.Transition[State](machinemodel.ManagedHostStateBootConfiguring{
				DesiredVersion:                 desired.Version,
				DesiredBootInterface:           desired.Value,
				PostLockVerificationRetryCount: 0,
				BootConfigState:                machinemodel.ReadyBootConfigStatePrepare{},
			}), nil
		}
	}

	if outcome, err := h.readyHandleBomValidationRequested(ctx, snap, hctx); err != nil {
		return Outcome{}, err
	} else if outcome != nil {
		return *outcome, nil
	}

	// host_reprovisioning_requested (handler.rs:5348)
	if request := host.Row.HostReprovisioningRequested; request != nil {
		// is_rack_level_reprovisioning (handler.rs:5354)
		if strings.HasPrefix(request.Initiator, "rack-") {
			return statecontroller.Transition[State](machinemodel.ManagedHostStateHostReprovision{
				RetryCount:       1,
				ReprovisionState: machinemodel.HostReprovisionStateWaitingForRackFirmwareUpgrade{},
			}), nil
		}
		return Outcome{}, notPorted("Ready: host reprovision requested (HostUpgradeState::handle_host_reprovision with HostFirmwareScenario::Ready, host_checking_fw)")
	}

	if outcome, err := h.readyHandleMachineValidationRequested(ctx, snap, hctx); err != nil {
		return Outcome{}, err
	} else if outcome != nil {
		return *outcome, nil
	}

	if dpuReprovisioningNeeded(snap.DpuSnapshots) {
		return h.readyStartDpuReprovision(ctx, hostMachineID, snap, hctx)
	}

	// Check to see if measurement machine (i.e. attestation) state has
	// changed.
	if h.site.AttestationEnabled {
		return Outcome{}, notPorted("Ready: measurement state check of a site with attestation_enabled (check_if_should_redo_measurements)")
	}

	// This feature has only been tested thoroughly on Dells and Lenovos.
	vendor, err := host.BmcVendor()
	if err != nil {
		return Outcome{}, statecontroller.GenericError(err)
	}
	if (vendor.IsDell() || vendor.IsLenovo()) && host.Row.BiosPasswordSetTime == nil {
		return statecontroller.Transition[State](machinemodel.ManagedHostStateHostInit{
			MachineState: machinemodel.MachineStateUefiSetup{
				UefiSetupInfo: machinemodel.UefiSetupInfo{
					UefiPasswordJid:   nil,
					CredentialVersion: nil,
					UefiSetupState:    machinemodel.UefiSetupStateUnlockHost{},
				},
			},
		}), nil
	}

	// Lowest precedence: only converge BMC credentials once the host is
	// otherwise idle in Ready.
	if enter, err := h.readyShouldEnterBmcRotation(ctx, snap, hctx); err != nil {
		return Outcome{}, err
	} else if enter {
		// With rotation::uses_dpf (rotation.rs:76) Core enters RotatingBmc
		// with dpf_bmc_rotation::start, which is not ported.
		if readyUsesDpf(snap, hctx) {
			return Outcome{}, notPorted("Ready: BMC rotation of a DPF-ingested host whose DPF operator supports per-DPU BMC credentials (dpf_bmc_rotation::start)")
		}
		return statecontroller.Transition[State](machinemodel.ManagedHostStateRotatingBmc{
			RetryCount:  0,
			DpfRotation: nil,
		}), nil
	}

	// Same lowest-precedence idle-only rule as BMC rotation: converge the
	// host UEFI password only from an otherwise-idle Ready host.
	if enter, err := h.readyShouldEnterHostUefiRotation(ctx, snap, hctx); err != nil {
		return Outcome{}, err
	} else if enter {
		return statecontroller.Transition[State](machinemodel.ManagedHostStateRotatingHostUefi{
			UefiSetupInfo: machinemodel.UefiSetupInfo{
				UefiPasswordJid:   nil,
				CredentialVersion: nil,
				UefiSetupState:    machinemodel.UefiSetupStateUnlockHost{},
			},
		}), nil
	}

	// Same lowest-precedence idle-only rule again, for each DPU's UEFI
	// password.
	if dpuID, err := h.readySelectDpuForUefiRotation(ctx, snap, hctx); err != nil {
		return Outcome{}, err
	} else if dpuID != nil {
		return statecontroller.Transition[State](machinemodel.ManagedHostStateRotatingDpuUefi{DpuMachineID: *dpuID}), nil
	}

	// Same lowest-precedence idle-only rule again, for the host's NIC
	// lockdown keys.
	if enter, err := h.readyShouldEnterNicLockdownRotation(ctx, snap, hctx); err != nil {
		return Outcome{}, err
	} else if enter {
		return statecontroller.Transition[State](machinemodel.ManagedHostStateRotatingNicLockdown{}), nil
	}

	// Releasing a DPF maintenance hold restarts DPU services, so it belongs
	// with the idle-only work above rather than ahead of it.
	if err := h.readyHandlePendingDpuActions(ctx, snap, hctx); err != nil {
		return Outcome{}, err
	}

	// Periodic BMC observation is deliberately Ready's final work, so it
	// cannot preempt lifecycle or operator-requested actions.
	return h.readyObserveVerifiedBootInterface(ctx, snap, hctx)
}

// readyHandleScoutHeartbeatTimeout is handle_scout_heartbeat_timeout
// (handler.rs:3031). A nil outcome means the pass continues.
//
// Not ported: ctx.metrics.host_with_scout_heartbeat_timeout (the machine
// metrics are not ported).
func (h *Handler) readyHandleScoutHeartbeatTimeout(ctx context.Context, snap *Snapshot, hctx *HandlerContext) (*Outcome, error) {
	hostID := snap.HostSnapshot.ID
	lastScoutContact := snap.HostSnapshot.Row.LastScoutContactTime
	if lastScoutContact == nil {
		return nil, nil
	}

	sinceLastContact := time.Since(*lastScoutContact)
	timeoutThreshold := h.reachability().ScoutReportingTimeout
	_, scoutTimeoutAlertExists := snap.HostSnapshot.HealthReports.Merges[machinemodel.ScoutHealthReportSource]

	if sinceLastContact >= timeoutThreshold && !scoutTimeoutAlertExists {
		message := fmt.Sprintf("Last scout heartbeat over %s ago", chronoDurationString(timeoutThreshold))
		hostHealth := hctx.Services.Site.HostHealth
		report := machinemodel.HeartbeatTimeoutHealthReport(
			machinemodel.ScoutHealthReportSource,
			machinemodel.ScoutHealthReportSource,
			message,
			hostHealth.PreventAllocationsOnScoutHeartbeatTimeout,
			hostHealth.SuppressExternalAlertingOnScoutHeartbeatTimeout,
			time.Now(),
		)
		tx, err := beginTxn(ctx, hctx)
		if err != nil {
			return nil, err
		}
		if err := machinedb.InsertHealthReport(ctx, tx, hostID, machinemodel.HealthReportApplyModeMerge, report, false); err != nil {
			_ = tx.Rollback()
			return nil, dbErr(err)
		}
		o := statecontroller.DoNothing[State]().WithTxn(tx)
		return &o, nil
	}

	if sinceLastContact < timeoutThreshold && scoutTimeoutAlertExists {
		tx, err := beginTxn(ctx, hctx)
		if err != nil {
			return nil, err
		}
		if err := clearScoutTimeoutAlert(ctx, tx, machinemodel.HostMachineID{MachineID: hostID}); err != nil {
			_ = tx.Rollback()
			return nil, err
		}
		o := statecontroller.DoNothing[State]().WithTxn(tx)
		return &o, nil
	}

	return nil, nil
}

// readyIsSkuVerificationRequested is is_sku_verification_requested
// (sku.rs:203).
func readyIsSkuVerificationRequested(snap *Snapshot, status *machinemodel.SkuStatus) bool {
	return status != nil && status.VerifyRequestTime != nil &&
		status.VerifyRequestTime.After(snap.HostSnapshot.State.Version.Timestamp())
}

// readyBomValidationContext is get_bom_validation_context (sku.rs:36) for a
// host that is not in BomValidating.
func readyBomValidationContext() machinemodel.BomValidatingContext {
	return machinemodel.BomValidatingContext{MachineValidationContext: nil, RebootRetryCount: nil}
}

// readyHandleBomValidationRequested is handle_bom_validation_requested
// (sku.rs:216) for a Ready host. A nil outcome means the pass continues.
func (h *Handler) readyHandleBomValidationRequested(ctx context.Context, snap *Snapshot, hctx *HandlerContext) (*Outcome, error) {
	cfg := h.site.Ready.BomValidation
	if !cfg.Enabled {
		return nil, nil
	}
	host := snap.HostSnapshot
	skuStatus, err := host.HwSkuStatus()
	if err != nil {
		return nil, statecontroller.GenericError(err)
	}

	tx, err := beginTxn(ctx, hctx)
	if err != nil {
		return nil, err
	}
	// Case 1: Machine has no SKU assigned.
	if host.Row.HwSku == nil {
		// Always try to find a matching SKU for machine regardless of
		// configs (match_sku_for_machine, sku.rs:71).
		matching, err := bomMatchSku(ctx, tx, snap, cfg.FindMatchInterval)
		if err != nil {
			_ = tx.Rollback()
			return nil, err
		}
		if matching != nil {
			// Case 1.1: Found a matching SKU. A possible match has been
			// found but inventory may be out of date. Update the machine's
			// inventory and do the match again
			// (advance_to_updating_inventory).
			slog.Info("Possible SKU match found, attempting verification",
				"machine_id", host.ID.String(), "sku_id", matching.ID)
			if err := machinedb.SetTopologyUpdateNeeded(ctx, tx, host.ID, true); err != nil {
				_ = tx.Rollback()
				return nil, dbErr(err)
			}
			o := statecontroller.Transition[State](machinemodel.ManagedHostStateBomValidating{
				BomValidatingState: machinemodel.BomValidatingUpdatingInventory{Context: readyBomValidationContext()},
			}).WithTxn(tx)
			return &o, nil
		}
		// Case 1.2: Cannot find a matching SKU.
		if cfg.IgnoreUnassignedMachines {
			// Case 1.2.1: the machine stays Ready and repeats this check on
			// every pass.
			if err := tx.Commit(); err != nil {
				return nil, statecontroller.TransactionError(err)
			}
			return nil, nil
		}
		// Case 1.2.2: Block allocation, wait for SKU assignment
		// (advance_to_waiting_for_sku_assignment).
		o := statecontroller.Transition[State](machinemodel.ManagedHostStateBomValidating{
			BomValidatingState: machinemodel.BomValidatingWaitingForSkuAssignment{Context: readyBomValidationContext()},
		}).WithTxn(tx)
		return &o, nil
	}

	// Case 2: Machine has SKU assigned.
	skuID := *host.Row.HwSku

	// Case 2.1: Verification explicitly requested
	// (advance_to_updating_inventory).
	if readyIsSkuVerificationRequested(snap, skuStatus) {
		if err := machinedb.SetTopologyUpdateNeeded(ctx, tx, host.ID, true); err != nil {
			_ = tx.Rollback()
			return nil, dbErr(err)
		}
		o := statecontroller.Transition[State](machinemodel.ManagedHostStateBomValidating{
			BomValidatingState: machinemodel.BomValidatingUpdatingInventory{Context: readyBomValidationContext()},
		}).WithTxn(tx)
		return &o, nil
	}

	// Case 2.2: Check if the assigned SKU got deleted from the database.
	found, err := machinedb.ReadySkuFindIDs(ctx, tx, []string{skuID})
	if err != nil {
		_ = tx.Rollback()
		return nil, dbErr(err)
	}
	if len(found) == 0 {
		if cfg.AllowAllocationOnValidationFailure {
			// Case 2.2.1: Allow allocation despite missing SKU. (Core drops
			// the transaction here.)
			_ = tx.Rollback()
			return nil, nil
		}
		// Case 2.2.2: Block allocation, transition to SkuMissing state
		// (advance_to_sku_missing).
		report := machinemodel.SkuMissingHealthReport(skuID, time.Now().UTC())
		if err := machinedb.ReadyUpdateSkuValidationHealthReport(ctx, tx, host.ID, report); err != nil {
			_ = tx.Rollback()
			return nil, dbErr(err)
		}
		o := statecontroller.Transition[State](machinemodel.ManagedHostStateBomValidating{
			BomValidatingState: machinemodel.BomValidatingSkuMissing{Context: readyBomValidationContext()},
		}).WithTxn(tx)
		return &o, nil
	}

	// Case 2.3: SKU exists and no verification requested. (Core drops the
	// transaction here.)
	_ = tx.Rollback()
	return nil, nil
}

// readyHandleMachineValidationRequested is
// handle_machine_validation_requested (machine_validation.rs:603) with
// clear_failure_details = false. A nil outcome means the pass continues.
func (h *Handler) readyHandleMachineValidationRequested(ctx context.Context, snap *Snapshot, hctx *HandlerContext) (*Outcome, error) {
	host := snap.HostSnapshot
	// is_machine_validation_requested (handler.rs:15191)
	if request := host.Row.OnDemandMachineValidationRequest; request == nil || !*request {
		return nil, nil
	}
	tx, err := beginTxn(ctx, hctx)
	if err != nil {
		return nil, err
	}
	var run *machinedb.MachineValidationRun
	if validationID := host.Row.OnDemandMachineValidationID; validationID != nil {
		run, err = machinedb.ReadyFindActiveOnDemandMachineValidation(ctx, tx, *validationID, host.ID)
	} else {
		err = &machinedb.MachineValidationInvalidArgumentError{Message: "on-demand validation request has no current run ID"}
	}
	if err != nil {
		// Failed to retrieve the current active on-demand machine
		// validation; retaining the request for retry.
		if err := machinedb.SetMachineValidationRequest(ctx, tx, host.ID, true); err != nil {
			_ = tx.Rollback()
			return nil, dbErr(err)
		}
		o := statecontroller.DoNothing[State]().WithTxn(tx)
		return &o, nil
	}

	o := statecontroller.Transition[State](machinemodel.ManagedHostStateValidation{
		ValidationState: machinemodel.ValidationStateMachineValidation{
			MachineValidation: machinemodel.MachineValidatingStateRebootHost{ValidationID: run.ID},
		},
	}).WithTxn(tx)
	return &o, nil
}

// readyBfbInstallSupport is bfb_install_support (mod.rs:2301).
func readyBfbInstallSupport(dpus []*machinemodel.Machine) bool {
	if len(dpus) == 0 {
		return false
	}
	for _, dpu := range dpus {
		if !dpu.Row.BmcInfo.ReadySupportsBfbInstall() {
			return false
		}
	}
	return true
}

// readyDpfBasedDpuProvisioningPossible is
// dpf_based_dpu_provisioning_possible (mod.rs:4136) with
// reprovisioning_case = true.
func readyDpfBasedDpuReprovisioningPossible(snap *Snapshot, dpfEnabledAtSite bool) bool {
	// DPF is disabled at site.
	if !dpfEnabledAtSite {
		return false
	}
	// DPF should be enabled for host.
	if !snap.HostSnapshot.Row.Dpf.Enabled {
		return false
	}
	if len(snap.DpuSnapshots) == 0 {
		return false
	}
	// Initial ingestion should be done with DPF to continue, or all the DPUs
	// are being reprovisioned (switching to DPF).
	if !snap.HostSnapshot.Row.Dpf.UsedForIngestion {
		for _, dpu := range snap.DpuSnapshots {
			if dpu.Row.ReprovisioningRequested == nil {
				return false
			}
		}
	}
	return true
}

// readyNextReprovisionSubstate is
// `ReprovisionState::next_substate_based_on_bfb_support` (mod.rs:2279).
func readyNextReprovisionSubstate(enableSecureBoot bool, snap *Snapshot, dpfEnabledAtSite bool) machinemodel.ReprovisionState {
	bfbSupport := readyBfbInstallSupport(snap.DpuSnapshots)
	switch {
	case readyDpfBasedDpuReprovisioningPossible(snap, dpfEnabledAtSite):
		return machinemodel.ReprovisionStateDpfStates{Substate: machinemodel.DpfStateReprovisioning{}}
	case enableSecureBoot && bfbSupport:
		// Move with a redfish install path.
		return machinemodel.ReprovisionStateInstallDpuOs{Substate: machinemodel.InstallDpuOsStateInstallingBFB{}}
	}
	return machinemodel.ReprovisionStateWaitingForNetworkInstall{}
}

// readyHostUpdateHealthReport is create_host_update_health_report
// (health_report.rs:25).
func readyHostUpdateHealthReport(target, message string, forHostFw bool) machinemodel.HealthReport {
	source := machinemodel.HostUpdateHealthReportSource
	if forHostFw {
		source = machinemodel.HostFwUpdateHealthReportSource
	}
	now := time.Now().UTC()
	inAlertSince := time.Now().UTC()
	return machinemodel.HealthReport{
		Source:      source,
		TriggeredBy: nil,
		ObservedAt:  &now,
		Successes:   []machinemodel.HealthProbeSuccess{},
		Alerts: []machinemodel.HealthProbeAlert{{
			ID:           machinemodel.HostUpdateHealthProbeID,
			Target:       &target,
			InAlertSince: &inAlertSince,
			Message:      message,
			// While the Machine is in process of being updated, no tenant
			// should be able to acquire the Machine, and no pages should be
			// triggered.
			Classifications: []string{
				machinemodel.HealthAlertClassificationPreventAllocations,
				machinemodel.HealthAlertClassificationSuppressExternalAlerting,
			},
		}},
	}
}

// readyHostUpdateHealthReportDpufw is create_host_update_health_report_dpufw
// (health_report.rs:67). The message is
// DpuReprovisionInitiator::Automatic{from: "", to: ""} displayed.
func readyHostUpdateHealthReportDpufw() machinemodel.HealthReport {
	return readyHostUpdateHealthReport(machinemodel.DpuFirmwareUpdateTarget,
		fmt.Sprintf("%s/%s/%s", machinemodel.AutomaticFirmwareUpdateReference, "", ""), false)
}

// readyStartDpuReprovision is the `dpu_reprovisioning_needed` branch of the
// Ready arm (handler.rs:1509).
//
// Not ported: the DPF branch (defer_dpf_reprovision,
// dpf::validate_reprovision_compatibility, claim_ready_dpf_reprovision),
// taken when the host was ingested with DPF and the reprovision goes through
// DPF.
func (h *Handler) readyStartDpuReprovision(ctx context.Context, hostMachineID machinemodel.HostMachineID, snap *Snapshot, hctx *HandlerContext) (Outcome, error) {
	reprovState := readyNextReprovisionSubstate(h.site.DpuEnableSecureBoot, snap, hctx.Services.Site.DpfEnabled)
	usedForIngestion := snap.HostSnapshot.Row.Dpf.UsedForIngestion
	// Labels and expected inventory can change after queueing.
	_, isDpfState := reprovState.(machinemodel.ReprovisionStateDpfStates)
	if usedForIngestion && isDpfState {
		return Outcome{}, notPorted("Ready: DPU reprovision of a DPF-ingested host through DPF (defer_dpf_reprovision, dpf::validate_reprovision_compatibility, claim_ready_dpf_reprovision)")
	}

	var dpusForReprov []*machinemodel.Machine
	for _, dpu := range snap.DpuSnapshots {
		if dpu.Row.ReprovisioningRequested == nil {
			continue
		}
		if err := readyHandlerRestartDpu(ctx, dpu, hctx, usedForIngestion); err != nil {
			return Outcome{}, err
		}
		dpuID, err := dpu.ID.AsDpu()
		if err != nil {
			return Outcome{}, statecontroller.GenericError(err)
		}
		startedAt := time.Now().UTC()
		// MachineWriteOp::UpdateDpuReprovisionStartTime
		hctx.PendingDBWrites.Push(func(ctx context.Context, tx *sql.Tx) error {
			return machinedb.UpdateDpuReprovisionExplicitStartTime(ctx, tx, dpuID, startedAt)
		})
		dpusForReprov = append(dpusForReprov, dpu)
	}

	setManagedHostTopologyUpdateNeeded(hctx, snap.HostSnapshot, dpusForReprov)

	// ReprovisionStateHelper::next_state_with_all_dpus_updated
	// (helpers.rs:495) for a host in Ready: the DPUs under reprovision get
	// the substate, the rest NotUnderReprovision.
	states := make(map[machinemodel.DpuMachineID]machinemodel.ReprovisionState, len(snap.DpuSnapshots))
	for _, dpu := range snap.DpuSnapshots {
		dpuID, err := dpu.ID.AsDpu()
		if err != nil {
			return Outcome{}, statecontroller.GenericError(err)
		}
		states[dpuID] = machinemodel.ReprovisionStateNotUnderReprovision{}
		for _, selected := range dpusForReprov {
			if selected.ID == dpu.ID {
				states[dpuID] = reprovState
			}
		}
	}
	nextState := machinemodel.ManagedHostStateDPUReprovision{DpuStates: machinemodel.DpuReprovisionStates{States: states}}

	healthOverride := readyHostUpdateHealthReportDpufw()

	// Mark the Host as in update.
	tx, err := beginTxn(ctx, hctx)
	if err != nil {
		return Outcome{}, err
	}
	if err := machinedb.InsertHealthReport(ctx, tx, hostMachineID.MachineID, machinemodel.HealthReportApplyModeMerge, healthOverride, false); err != nil {
		_ = tx.Rollback()
		return Outcome{}, dbErr(err)
	}
	return statecontroller.Transition[State](nextState).WithTxn(tx), nil
}

// readyHandlePendingDpuActions is dpu_action_handler::handle_pending_dpu_actions
// (dpu_action_handler.rs:67). Core's function always reports do_nothing and
// the Ready arm discards it, so a nil error means the pass continues.
//
// The release itself is dpfReleaseHoldForPendingSync (dpf_service_sync.go).
func (h *Handler) readyHandlePendingDpuActions(ctx context.Context, snap *Snapshot, hctx *HandlerContext) error {
	host := snap.HostSnapshot
	if !h.site.Ready.DpuServiceSyncEnabled || !host.Row.Dpf.UsedForIngestion {
		return nil
	}
	// `used_for_ingestion` does not guarantee the SDK was configured.
	if hctx.Services.Dpf == nil {
		return nil
	}
	// pending_sync_is_outstanding. A database failure here is logged like
	// every other failure in this function rather than returned.
	outstanding, err := machinedb.ReadyMachinePendingActionIsOutstanding(ctx, hctx.Services.DB, host.ID, machinedb.MachinePendingActionKindDpuServiceSync)
	if err != nil || !outstanding {
		return nil
	}
	dpfReleaseHoldForPendingSync(ctx, hctx.Services.Dpf, hctx, snap)
	return nil
}

// readySvpcInterfaceMacs is nic_lockdown_rotation::svpc_interfaces
// (nic_lockdown_rotation.rs:107) reduced to the MAC addresses: the host's
// SuperNIC (SVPC) DPA interfaces. Core reads them from the snapshot's
// dpa_interface_snapshots, which io.rs loads with
// db::dpa_interface::find_by_machine_id; the snapshot here does not carry
// them, so they are loaded with the same query.
func readySvpcInterfaceMacs(ctx context.Context, snap *Snapshot, hctx *HandlerContext) ([]string, error) {
	rows, err := machinedb.FindDpaInterfaceRowsByMachineID(ctx, hctx.Services.DB, machinemodel.HostMachineID{MachineID: snap.HostSnapshot.ID})
	if err != nil {
		return nil, dbErr(err)
	}
	var macs []string
	for _, raw := range rows {
		var row struct {
			MacAddress    string `json:"mac_address"`
			InterfaceType string `json:"interface_type"`
		}
		if err := json.Unmarshal(raw, &row); err != nil {
			return nil, statecontroller.GenericError(err)
		}
		if row.InterfaceType == "Svpc" {
			macs = append(macs, row.MacAddress)
		}
	}
	return macs, nil
}

// readyHandlerRestartDpu is handler_restart_dpu (handler.rs:14186) and
// restart_dpu (handler.rs:14909). It repeats handlerRestartDpu/restartDpu of
// power.go with BmcInfo::supports_bfb_install compared as Core compares it:
// the shared copy returns an error for every firmware version that is not
// dotted decimal, such as "BF-24.07-14".
func readyHandlerRestartDpu(ctx context.Context, machine *machinemodel.Machine, hctx *HandlerContext, dpfUsedForIngestion bool) error {
	bmc, err := hctx.Services.ConnectBMC(ctx, machine)
	if err != nil {
		return err
	}
	redfishInstall := machine.Row.BmcInfo.ReadySupportsBfbInstall() && hctx.Services.Site.DpuEnableSecureBoot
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
	pushUpdateRebootRequestedTime(hctx, machine.ID, machinemodel.MachineLastRebootRequestedModeReboot, time.Now().UTC())
	return nil
}
