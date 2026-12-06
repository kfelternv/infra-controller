package preingestion

// The firmware states: the preingestion minimum check, starting uploads,
// waiting for the upgrade task, the resets a new firmware needs and waiting
// for the new version to be reported.

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
)

// firmwareConfigSnapshot is firmware_config_snapshot: the configured firmware
// with the `host_firmware_config` rows merged over it.
func (m *Manager) firmwareConfigSnapshot(ctx context.Context) (*FirmwareConfigSnapshot, error) {
	overrides, err := listHostFirmwareConfigs(ctx, m.db)
	if err != nil {
		return nil, databaseError(err)
	}
	return m.config.Firmware.CreateSnapshotWithOverrides(overrides), nil
}

// findFwInfoForHost is find_fw_info_for_host.
func (m *Manager) findFwInfoForHost(ctx context.Context, endpoint *explorermodel.ExploredEndpoint) (*Firmware, error) {
	snapshot, err := m.firmwareConfigSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	return snapshot.FindFwInfoForHost(endpoint), nil
}

func (m *Manager) setComplete(ctx context.Context, endpoint *explorermodel.ExploredEndpoint) error {
	return m.withTxn(ctx, func(tx *sql.Tx) error {
		return exploredb.SetPreingestionComplete(ctx, tx, endpoint.Address)
	})
}

// checkFirmwareVersionsBelowPreingestion is
// check_firmware_versions_below_preingestion: start upgrades when a component
// is below its preingestion minimum, otherwise complete. With repeat, an
// incomplete report is parked once in FirmwareCheckRefreshWait.
func (m *Manager) checkFirmwareVersionsBelowPreingestion(ctx context.Context, endpoint *explorermodel.ExploredEndpoint, repeat bool) (bool, error) {
	started, err := m.startRackFirmware(ctx, endpoint)
	if err != nil {
		return false, err
	}
	if started {
		return false, nil
	}
	repeat = repeat && m.config.Autoupdate

	fwInfo, err := m.findFwInfoForHost(ctx, endpoint)
	if err != nil {
		return false, err
	}
	if fwInfo == nil {
		// No firmware description for this host: nothing to do. This is the
		// expected path for DPUs. A known vendor with no model may be a BMC
		// still recovering from the reset this check follows: give it one
		// refreshed report first.
		model := endpoint.Report.Model
		if model == nil {
			if name, ok := endpoint.Report.ModelName(); ok {
				model = &name
			}
		}
		if endpoint.Report.Vendor != nil && model == nil && !endpoint.Report.IsDpu() && repeat {
			return false, m.deferFirmwareCheck(ctx, endpoint, "the report has no host model")
		}
		slog.Info("No host firmware definition matches this endpoint; firmware preingestion complete",
			"bmc_ip_address", endpoint.Address, "vendor", endpoint.Report.Vendor, "model", model, "repeat", repeat,
			"preingestion_state", endpoint.PreingestionState.State)
		return false, m.setComplete(ctx, endpoint)
	}

	var satisfied, notChecked []string
	for fwType, desc := range fwInfo.Components {
		if desc.PreingestUpgradeWhenBelow == nil {
			continue
		}
		minPreingestion := *desc.PreingestUpgradeWhenBelow
		inventory := FindInventory(endpoint, fwInfo, fwType)
		if inventory == nil {
			slog.Debug("No inventory entry in the exploration report matches this component; its preingestion minimum cannot be checked",
				"bmc_ip_address", endpoint.Address, "firmware_type", fwType)
			notChecked = append(notChecked, fmt.Sprintf("%s: no matching inventory entry", fwType.ConfigName()))
			continue
		}
		if inventory.Version == nil {
			slog.Debug("The matching inventory entry reports no version; this component's preingestion minimum cannot be checked",
				"bmc_ip_address", endpoint.Address, "firmware_type", fwType, "inventory_id", inventory.ID)
			notChecked = append(notChecked, fmt.Sprintf("%s: %s reports no version", fwType.ConfigName(), inventory.ID))
			continue
		}
		current := *inventory.Version
		slog.Debug("Checking firmware version against preingestion minimum", "bmc_ip_address", endpoint.Address,
			"firmware_type", fwType, "inventory_id", inventory.ID, "min_preingestion", minPreingestion, "current", current)

		// The comparison fails only when one side has no numeric part: a
		// placeholder such as "N/A" from a BMC that is still settling. That is
		// not a satisfied minimum; it is a component that cannot be checked.
		cmp, ok := bmcexplorer.CompareVersions(current, minPreingestion)
		if !ok {
			slog.Debug("The reported version cannot be compared with the preingestion minimum; this component cannot be checked",
				"bmc_ip_address", endpoint.Address, "firmware_type", fwType, "inventory_id", inventory.ID,
				"current", current, "min_preingestion", minPreingestion)
			notChecked = append(notChecked, fmt.Sprintf("%s: %s cannot be compared with %s", fwType.ConfigName(), current, minPreingestion))
			continue
		}
		if cmp < 0 {
			slog.Info("Starting firmware upload during preingestion check", "bmc_ip_address", endpoint.Address, "firmware_type", fwType)
			// One version is low enough to need upgrades first: do them all.
			return m.startFirmwareUploadsOrContinue(ctx, endpoint, false)
		}
		slog.Debug("Firmware version satisfies preingestion minimum", "bmc_ip_address", endpoint.Address, "firmware_type", fwType)
		satisfied = append(satisfied, fmt.Sprintf("%s %s", fwType.ConfigName(), current))
	}

	// A component that could not be checked gets one refreshed report first.
	if len(notChecked) > 0 && repeat {
		return false, m.deferFirmwareCheck(ctx, endpoint, strings.Join(notChecked, "; "))
	}
	slog.Info("No listed component is below its preingestion minimum; firmware preingestion complete",
		"bmc_ip_address", endpoint.Address, "satisfied", satisfied, "not_checked", notChecked, "repeat", repeat,
		"preingestion_state", endpoint.PreingestionState.State)
	return false, m.setComplete(ctx, endpoint)
}

// deferFirmwareCheck is defer_firmware_check: park the endpoint in
// FirmwareCheckRefreshWait until the explorer writes one refreshed report.
func (m *Manager) deferFirmwareCheck(ctx context.Context, endpoint *explorermodel.ExploredEndpoint, reason string) error {
	err := m.withTxn(ctx, func(tx *sql.Tx) error {
		if err := exploredb.SetPreingestionFirmwareCheckRefreshWait(ctx, tx, endpoint.Address); err != nil {
			return err
		}
		return exploredb.SetWaitingForExplorerRefresh(ctx, tx, endpoint.Address)
	})
	if err != nil {
		return err
	}
	slog.Info("Exploration report is incomplete for the firmware check; waiting for one refreshed report",
		"bmc_ip_address", endpoint.Address, "reason", reason)
	return nil
}

// startFirmwareUploadsOrContinue is start_firmware_uploads_or_continue: start
// an upgrade if any version differs from the desired one, else complete.
func (m *Manager) startFirmwareUploadsOrContinue(ctx context.Context, endpoint *explorermodel.ExploredEndpoint, repeat bool) (bool, error) {
	started, err := m.startRackFirmware(ctx, endpoint)
	if err != nil {
		return false, err
	}
	if started {
		return false, nil
	}

	if endpoint.WaitingForExplorerRefresh {
		// Something was updated; site explorer has not come back around yet.
		slog.Debug("Waiting for explorer refresh before continuing firmware uploads", "bmc_ip_address", endpoint.Address)
		return false, nil
	}

	// Machine ids may not exist yet, so only the global autoupdate value counts.
	if !m.config.Autoupdate {
		slog.Debug("Automatic firmware updates disabled", "bmc_ip_address", endpoint.Address)
		return false, m.setComplete(ctx, endpoint)
	}

	fwInfo, err := m.findFwInfoForHost(ctx, endpoint)
	if err != nil {
		return false, err
	}
	if fwInfo == nil {
		slog.Debug("No firmware info found while starting firmware uploads", "bmc_ip_address", endpoint.Address)
		return false, nil
	}

	for _, upgradeType := range fwInfo.OrderingOrDefault() {
		done, delayed, err := m.startUpgradeIfNeeded(ctx, endpoint, fwInfo, upgradeType, repeat)
		if err != nil {
			return false, err
		}
		if done {
			// Something was started and must be waited for, or there was a
			// valid reason not to start and it is retried later.
			return delayed, nil
		}
	}

	slog.Debug("No further firmware updates needed", "bmc_ip_address", endpoint.Address)
	return false, m.setComplete(ctx, endpoint)
}

// startUpgradeIfNeeded is start_upgrade_if_needed. done is true if an upgrade
// was started or other firmware should not be checked now; delayed is true if
// the upload was deferred by the upload limiter.
func (m *Manager) startUpgradeIfNeeded(ctx context.Context, endpoint *explorermodel.ExploredEndpoint, fwInfo *Firmware, fwType explorermodel.FirmwareComponentType, repeat bool) (done, delayed bool, err error) {
	toInstall := needUpgrade(endpoint, fwInfo, fwType)
	if toInstall == nil {
		slog.Debug("Firmware upgrade not needed", "bmc_ip_address", endpoint.Address, "firmware_type", fwType)
		return false, false, nil
	}
	if toInstall.Script != nil {
		return true, false, m.byScript(ctx, endpoint.Address, toInstall)
	}
	select {
	case m.uploadLimiter <- struct{}{}:
		defer func() { <-m.uploadLimiter }()
	default:
		slog.Debug("Deferring firmware installation because too many uploads are active", "bmc_ip_address", endpoint.Address,
			"firmware_type", fwType, "final_version", toInstall.Version, "firmware_number", 0)
		return true, true, nil // Don't check others
	}

	if !repeat && toInstall.PreUpdateResets {
		return true, false, m.preUpdateResets(ctx, endpoint, nil, nil)
	}

	slog.Info("Installing firmware", "bmc_ip_address", endpoint.Address, "firmware_type", fwType,
		"final_version", toInstall.Version, "firmware_number", 0)
	// initiateUpdate returns an error only for database problems. When the
	// firmware is not yet downloaded or Redfish failed, the state is unchanged
	// and the update is retried on the next pass. Either way other firmware is
	// not tried now.
	if _, err := m.initiateUpdate(ctx, endpoint, toInstall, fwType, 0); err != nil {
		return false, false, err
	}
	return true, false, nil
}

// needUpgrade is need_upgrade: the firmware entry to install when the
// endpoint's reported version of this component differs from the desired one.
func needUpgrade(endpoint *explorermodel.ExploredEndpoint, fwInfo *Firmware, firmwareType explorermodel.FirmwareComponentType) *FirmwareEntry {
	var currentVersion *string
	for _, service := range endpoint.Report.Service {
		matched := false
		for i := range service.Inventories {
			if fwInfo.MatchingVersionID(service.Inventories[i].ID, firmwareType) {
				currentVersion = service.Inventories[i].Version
				matched = true
				break
			}
		}
		if matched {
			break
		}
	}
	if currentVersion == nil {
		return nil
	}
	component := fwInfo.Components[firmwareType]
	if component == nil {
		return nil
	}
	for i := range component.KnownFirmware {
		entry := component.KnownFirmware[i]
		if (entry.Default || entry.PreingestionExclusiveConfig) && entry.Version != *currentVersion {
			return &entry
		}
	}
	return nil
}

// selectFirmwareForArtifactContinuation is
// select_firmware_for_artifact_continuation.
func selectFirmwareForArtifactContinuation(component *FirmwareComponent, finalVersion string) *FirmwareEntry {
	for i := range component.KnownFirmware {
		if component.KnownFirmware[i].Version == finalVersion {
			return &component.KnownFirmware[i]
		}
	}
	for i := range component.KnownFirmware {
		if component.KnownFirmware[i].Default {
			return &component.KnownFirmware[i]
		}
	}
	return nil
}

// inUpgradeFirmwareWait is in_upgrade_firmware_wait: waiting for the Redfish
// task of an uploaded firmware.
func (m *Manager) inUpgradeFirmwareWait(ctx context.Context, endpoint *explorermodel.ExploredEndpoint, taskID, finalVersion string, upgradeType explorermodel.FirmwareComponentType, powerDrainsNeeded *uint32, firmwareNumber uint32) error {
	client, err := m.connectBmc(ctx, endpoint.Address)
	if err != nil {
		slog.Warn("Redfish connection failed", "bmc_ip_address", endpoint.Address, "error", err)
		return nil
	}

	task, err := client.GetTask(ctx, taskID)
	if err != nil {
		actionErr, _ := asActionError(err)
		status, isHTTP := 0, false
		if actionErr != nil {
			status, isHTTP = actionErr.HTTPStatus()
		}
		if !isHTTP {
			slog.Warn("Getting Redfish task failed", "bmc_ip_address", endpoint.Address, "error", firmwareRedfishError(err))
			return nil
		}
		if status != httpNotFound {
			return nil
		}
		// Dells (maybe others) have been seen to drop the job after a host
		// reboot for a UEFI upgrade. A 404 at the right version means that
		// upgrade is done.
		fwInfo, err := m.findFwInfoForHost(ctx, endpoint)
		if err != nil {
			return err
		}
		if fwInfo == nil {
			return nil
		}
		if current := FindVersion(endpoint, fwInfo, upgradeType); current != nil && *current == finalVersion {
			slog.Debug("Marking missing firmware upgrade Redfish task complete", "bmc_ip_address", endpoint.Address)
			if err := m.withTxn(ctx, func(tx *sql.Tx) error {
				return exploredb.SetPreingestionRecheckVersions(ctx, tx, endpoint.Address)
			}); err != nil {
				return err
			}
			// The confirmed new version is the completion evidence.
			m.metrics.firmwareUpgradeTaskFinished(outcomeOK, upgradeType, "completed")
		}
		return nil
	}

	if task.TaskState == nil {
		slog.Warn("Unrecognized firmware upgrade task state", "bmc_ip_address", endpoint.Address, "task_state", "None")
		return nil
	}
	switch state := *task.TaskState; state {
	case bmcexplorer.TaskNew, bmcexplorer.TaskStarting, bmcexplorer.TaskRunning, bmcexplorer.TaskPending:
		slog.Debug("Firmware upgrade task not yet complete", "bmc_ip_address", endpoint.Address, "task_state", state)

	case bmcexplorer.TaskCompleted:
		// The update is done. If the firmware has more files, upload the next.
		fwInfo, err := m.findFwInfoForHost(ctx, endpoint)
		if err != nil {
			return err
		}
		if fwInfo != nil {
			if component := fwInfo.Components[upgradeType]; component != nil {
				if selected := selectFirmwareForArtifactContinuation(component, finalVersion); selected != nil {
					next := firmwareNumber + 1
					if int(next) < selected.ArtifactCount() {
						slog.Info("Installing firmware chain step", "bmc_ip_address", endpoint.Address, "firmware_type", upgradeType,
							"final_version", selected.Version, "firmware_number", next)
						stored, err := m.initiateUpdate(ctx, endpoint, selected, upgradeType, next)
						if err != nil {
							return err
						}
						if stored {
							m.metrics.firmwareUpgradeTaskFinished(outcomeOK, upgradeType, "completed")
						}
						return nil
					}
				}
			}
		}
		slog.Info("Marking firmware upgrade Redfish task complete", "bmc_ip_address", endpoint.Address)
		if err := m.withTxn(ctx, func(tx *sql.Tx) error {
			return exploredb.SetPreingestionResetForNewFirmware(ctx, tx, endpoint.Address, finalVersion, upgradeType, powerDrainsNeeded, nil, nil)
		}); err != nil {
			return err
		}
		m.metrics.firmwareUpgradeTaskFinished(outcomeOK, upgradeType, "completed")
		// Process immediately as that new state.
		return m.inResetForNewFirmware(ctx, endpoint, resetForNewFirmware{
			finalVersion: finalVersion, upgradeType: upgradeType, powerDrainsNeeded: powerDrainsNeeded,
		})

	case bmcexplorer.TaskException, bmcexplorer.TaskInterrupted, bmcexplorer.TaskKilled, bmcexplorer.TaskCancelled:
		taskMessage := ""
		if n := len(task.Messages); n > 0 {
			taskMessage = task.Messages[n-1].Message
		}
		msg := fmt.Sprintf("Failure in firmware upgrade for %s: %s %s", endpoint.Address, state, rustDebugString(taskMessage))
		if err := m.withTxn(ctx, func(tx *sql.Tx) error {
			// Wait for site explorer to refresh it, then try again.
			if err := exploredb.SetPreingestionRecheckVersionsReason(ctx, tx, endpoint.Address, msg); err != nil {
				return err
			}
			if _, err := exploredb.ReExploreIfVersionMatches(ctx, tx, endpoint.Address, endpoint.ReportVersion); err != nil {
				return err
			}
			// Wait for fresh inventory even if the endpoint no longer matched
			// the re-exploration request.
			return exploredb.SetWaitingForExplorerRefresh(ctx, tx, endpoint.Address)
		}); err != nil {
			return err
		}
		m.metrics.firmwareUpgradeTaskFinished(outcomeError, upgradeType, upgradeTaskFinalState(state))
		slog.Warn("Firmware upgrade task finished", "address", endpoint.Address, "error", taskMessage)

	default:
		slog.Warn("Unrecognized firmware upgrade task state", "bmc_ip_address", endpoint.Address, "task_state", state)
	}
	return nil
}

// rustDebugString is Rust's `{:?}` of a str.
func rustDebugString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case 0:
			b.WriteString(`\0`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u{%x}`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// resetForNewFirmware is the payload of PreingestionState::ResetForNewFirmware.
type resetForNewFirmware struct {
	finalVersion            string
	upgradeType             explorermodel.FirmwareComponentType
	powerDrainsNeeded       *uint32
	delayUntil              *int64
	lastPowerDrainOperation *explorermodel.PowerDrainState
}

// inResetForNewFirmware is in_reset_for_new_firmware: the power drains,
// reboots and BMC resets a finished upgrade needs before the new version is
// reported.
func (m *Manager) inResetForNewFirmware(ctx context.Context, endpoint *explorermodel.ExploredEndpoint, state resetForNewFirmware) error {
	bmc, err := m.connectBmc(ctx, endpoint.Address)
	if err != nil {
		slog.Error("Redfish connection failed", "bmc_ip_address", endpoint.Address, "error", err)
		return nil
	}
	address := endpoint.Address
	power := func(operation powerOperation, action bmcexplorer.SystemPowerControl, step powerControlStep) error {
		return m.metrics.instrumentPowerOp(operation, func() error { return bmc.Power(ctx, action) }, stepLog(address, step))
	}
	setReset := func(powerDrains uint32, delay time.Duration, last explorermodel.PowerDrainState) error {
		return m.withTxn(ctx, func(tx *sql.Tx) error {
			return exploredb.SetPreingestionResetForNewFirmware(ctx, tx, address, state.finalVersion, state.upgradeType, &powerDrains, &delay, &last)
		})
	}
	setNewReportedWait := func() error {
		return m.withTxn(ctx, func(tx *sql.Tx) error {
			return exploredb.SetPreingestionNewReportedWait(ctx, tx, address, state.finalVersion, state.upgradeType)
		})
	}
	vendor := explorermodel.BMCVendorUnknown
	if endpoint.Report.Vendor != nil {
		vendor = *endpoint.Report.Vendor
	}

	needWait := false
	if state.powerDrainsNeeded != nil {
		powerDrainsNeeded := *state.powerDrainsNeeded
		if state.delayUntil != nil && *state.delayUntil > m.now().Unix() {
			slog.Info("Waiting after power drain operation", "bmc_ip_address", address, "last_power_drain_operation", state.lastPowerDrainOperation)
			return nil
		}
		// The 1000 is for unit tests; values at or above it skip delays.
		delayOf := func(d time.Duration) time.Duration {
			if powerDrainsNeeded < 1000 {
				return d
			}
			return 0
		}
		last := explorermodel.PowerDrainOn
		if state.lastPowerDrainOperation != nil {
			last = *state.lastPowerDrainOperation
		}
		switch last {
		case explorermodel.PowerDrainOn:
			if powerDrainsNeeded == 0 || powerDrainsNeeded == 1000 {
				slog.Info("Firmware upgrade power drains complete", "bmc_ip_address", address)
				// Only this path leaves the switch and proceeds: the host has
				// been reset several times and should report the new version.
				needWait = false
			} else {
				slog.Info("Firmware upgrade task complete; initiating required power drain", "bmc_ip_address", address,
					"required_power_drain_count", powerDrainsNeeded)
				if power(opForceOff, bmcexplorer.PowerForceOff, stepPowerOff) != nil {
					return nil
				}
				// Wait 60 seconds after powering off to do the AC powercycle.
				return setReset(powerDrainsNeeded, delayOf(60*time.Second), explorermodel.PowerDrainOff)
			}
		case explorermodel.PowerDrainOff:
			if vendor == explorermodel.BMCVendorLenovo {
				slog.Info("Starting AC power cycle", "bmc_ip_address", address)
				status, err := powerState(ctx, bmc)
				if err != nil {
					slog.Error("Failed to get power state", "bmc_ip_address", address, "error", platformErrorText(err))
					return nil
				}
				if !powerStateIs(status, bmcexplorer.PowerStateOff) {
					slog.Warn("ACPowercycle requires chassis to be Off, forcing off first", "bmc_ip_address", address, "power_state", powerStateText(status))
					if power(opForceOff, bmcexplorer.PowerForceOff, stepAcPowercyclePrerequisite) != nil {
						return nil
					}
					return setReset(powerDrainsNeeded, delayOf(60*time.Second), explorermodel.PowerDrainOff)
				}
				if power(opAcPowercycle, bmcexplorer.PowerACPowercycle, stepAcPowercycle) != nil {
					return nil
				}
			}
			return setReset(powerDrainsNeeded, delayOf(90*time.Second), explorermodel.PowerDrainPowercycle)
		case explorermodel.PowerDrainPowercycle:
			slog.Info("Turning system back on", "bmc_ip_address", address)
			if power(opOn, bmcexplorer.PowerOn, stepPowerOn) != nil {
				return nil
			}
			return setReset(powerDrainsNeeded-1, delayOf(5*time.Second), explorermodel.PowerDrainOn)
		}
	} else if state.upgradeType.IsUefi() {
		// UEFI firmware activates on the next host boot. A host found powered
		// off refuses ForceRestart, so an Off host is powered on instead.
		// Every other answer, including a failed read, keeps the ForceRestart.
		operation, control, step := opForceRestart, bmcexplorer.PowerForceRestart, stepUefiReboot
		status, err := powerState(ctx, bmc)
		switch {
		case err != nil:
			slog.Warn("Failed to get power state before activating the new firmware; initiating required reboot",
				"bmc_ip_address", address, "error", platformErrorText(err))
		case powerStateIs(status, bmcexplorer.PowerStateOff):
			slog.Info("Firmware upgrade task complete; host is off, powering on to activate the new firmware", "bmc_ip_address", address)
			operation, control, step = opOn, bmcexplorer.PowerOn, stepPowerOn
		default:
			slog.Info("Firmware upgrade task complete; initiating required reboot", "bmc_ip_address", address, "power_state", powerStateText(status))
		}
		if power(operation, control, step) != nil {
			return nil
		}
		if err := setNewReportedWait(); err != nil {
			return err
		}
		needWait = true
	}

	// Lenovo and Nvidia DPU BMCs must be reset by hand after the update.
	if state.upgradeType.IsBmc() && (vendor == explorermodel.BMCVendorLenovo || vendor == explorermodel.BMCVendorNvidia) {
		slog.Info("Firmware upgrade task complete; initiating required BMC reboot", "bmc_ip_address", address)
		if m.metrics.instrumentPowerOp(opBmcReset, func() error { return bmc.BmcReset(ctx) }, stepLog(address, stepBmcReboot)) != nil {
			return nil
		}
		if err := setNewReportedWait(); err != nil {
			return err
		}
		// The new version is not reported yet.
		needWait = true
	}
	if state.upgradeType == explorermodel.FirmwareHGXBmc || state.upgradeType == explorermodel.FirmwareGpu {
		// Needs a host power reset.
		if m.powerOffForHgxReset(ctx, bmc, address) != nil {
			return nil
		}
		m.sleep(ctx, m.config.HgxBmcGpuRebootDelay)
		if power(opOn, bmcexplorer.PowerOn, stepPowerOn) != nil {
			return nil
		}
		// Does not need a wait.
	}

	if needWait {
		return m.withTxn(ctx, func(tx *sql.Tx) error {
			return exploredb.SetWaitingForExplorerRefresh(ctx, tx, address)
		})
	} else if state.upgradeType == explorermodel.FirmwareCec {
		// Best effort; the event records a failure before this continues.
		_ = m.metrics.instrumentPowerOp(opChassisReset, func() error {
			return bmc.ChassisReset(ctx, "Bluefield_ERoT", bmcexplorer.PowerGracefulRestart)
		}, stepLog(address, stepCecChassisReset))
	}
	// No resets needed: wait for the new version to show up, and check now.
	if err := setNewReportedWait(); err != nil {
		return err
	}
	return m.inNewFirmwareReportedWait(ctx, endpoint, state.finalVersion, state.upgradeType, nil)
}

// powerOffForHgxReset is power_off_for_hgx_reset: an AC power cycle where the
// BMC has one, else ForceOff.
func (m *Manager) powerOffForHgxReset(ctx context.Context, bmc BMC, address netip.Addr) error {
	log := stepLog(address, stepPowerOff)
	if bmc.ACPowercycleSupportedByPower() {
		err := m.metrics.instrumentPowerOp(opAcPowercycle, func() error { return bmc.Power(ctx, bmcexplorer.PowerACPowercycle) }, log)
		if !isUnsupported(err) {
			return err
		}
	}
	return m.metrics.instrumentPowerOp(opForceOff, func() error { return bmc.Power(ctx, bmcexplorer.PowerForceOff) }, log)
}

// inNewFirmwareReportedWait is in_new_firmware_reported_wait.
func (m *Manager) inNewFirmwareReportedWait(ctx context.Context, endpoint *explorermodel.ExploredEndpoint, finalVersion string, upgradeType explorermodel.FirmwareComponentType, previousResetTime *int64) error {
	waitForRefresh := func() error {
		return m.withTxn(ctx, func(tx *sql.Tx) error {
			return exploredb.SetWaitingForExplorerRefresh(ctx, tx, endpoint.Address)
		})
	}
	fwInfo, err := m.findFwInfoForHost(ctx, endpoint)
	if err != nil {
		return err
	}
	if fwInfo != nil {
		if current := FindVersion(endpoint, fwInfo, upgradeType); current != nil {
			if *current != finalVersion {
				// Still not reporting the new version.
				if !m.config.NoResetRetries && previousResetTime != nil && *previousResetTime+30*60 <= m.now().Unix() {
					slog.Info("Firmware upgrade has taken more than 30 minutes to report the new version; resetting again",
						"bmc_ip_address", endpoint.Address, "upgrade_type", upgradeType)
					return m.inResetForNewFirmware(ctx, endpoint, resetForNewFirmware{finalVersion: finalVersion, upgradeType: upgradeType})
				}
				if err := waitForRefresh(); err != nil {
					return err
				}
				slog.Info("Firmware upgrade task complete but reported version has not updated", "bmc_ip_address", endpoint.Address,
					"upgrade_type", upgradeType, "current_version", *current, "final_version", finalVersion)
				return nil
			}
			slog.Info("Firmware upgrade now reports the new version", "bmc_ip_address", endpoint.Address, "current_version", *current)
		} else {
			// Only if something strange happened with the version definitions.
			slog.Error("Could not find current version while waiting for firmware upgrade", "bmc_ip_address", endpoint.Address,
				"vendor", fwInfo.Vendor, "model", fwInfo.Model, "final_version", finalVersion, "firmware_type", upgradeType)
			// Make sure we wait for the new version.
			if err := waitForRefresh(); err != nil {
				return err
			}
		}
	} else {
		// Only if something strange happened with the version definitions.
		slog.Error("Could not find firmware info while waiting for firmware upgrade", "bmc_ip_address", endpoint.Address,
			"vendor", endpoint.Report.Vendor)
		if err := waitForRefresh(); err != nil {
			return err
		}
	}

	// Go back to checking versions: other things may need upgrading.
	return m.withTxn(ctx, func(tx *sql.Tx) error {
		return exploredb.SetPreingestionRecheckVersions(ctx, tx, endpoint.Address)
	})
}

// preingestionFirmwareArtifact is PreingestionFirmwareArtifact.
type preingestionFirmwareArtifact struct {
	localPath   string
	remote      bool
	url         string
	sha256      string
	bfbImageURI string
}

// legacyArtifactRemoteURL is legacy_artifact_remote_url.
func legacyArtifactRemoteURL(toInstall *FirmwareEntry) (string, bool) {
	if toInstall.URL == nil {
		return "", false
	}
	u := strings.TrimSpace(*toInstall.URL)
	return u, u != "" && u != legacyNoURLSentinel
}

// legacyBfbImageURI is legacy_bfb_image_uri.
func legacyBfbImageURI(toInstall *FirmwareEntry, localPath string) string {
	return toInstall.GetURL() + "/" + localPath
}

// resolvePreingestionFirmwareArtifact is resolve_preingestion_firmware_artifact.
func resolvePreingestionFirmwareArtifact(cacheDirectory string, toInstall *FirmwareEntry, firmwareNumber uint32) (*preingestionFirmwareArtifact, error) {
	artifact, err := resolveFilesFirmwareArtifact(cacheDirectory, toInstall, firmwareNumber)
	if err != nil {
		return nil, err
	}
	if artifact != nil {
		out := &preingestionFirmwareArtifact{localPath: artifact.localPath, remote: artifact.remote, url: artifact.url, sha256: artifact.sha256}
		if artifact.remote {
			out.bfbImageURI = artifact.url
		} else {
			out.bfbImageURI = legacyBfbImageURI(toInstall, artifact.localPath)
		}
		return out, nil
	}
	localPath := toInstall.GetFilename(firmwareNumber)
	out := &preingestionFirmwareArtifact{localPath: localPath, bfbImageURI: legacyBfbImageURI(toInstall, localPath)}
	if u, ok := legacyArtifactRemoteURL(toInstall); ok {
		out.remote, out.url, out.sha256 = true, u, toInstall.GetChecksum()
	}
	return out, nil
}

// isBfbArtifact is is_bfb_artifact: the last path component is "bfb" or the
// extension is bfb.
func isBfbArtifact(path string) bool {
	base := filepath.Base(path)
	if base == "bfb" {
		return true
	}
	// Rust's Path::extension is None for a name with no dot or only a leading dot.
	dot := strings.LastIndexByte(base, '.')
	return dot > 0 && strings.EqualFold(base[dot+1:], "bfb")
}

// initiateUpdate is initiate_update: upload one firmware artifact and store
// its Redfish task as the UpgradeFirmwareWait state. It returns true once
// that state is stored. When the artifact is not available yet or Redfish
// fails it returns false with the state unchanged; the next pass retries.
// Only database failures are errors.
func (m *Manager) initiateUpdate(ctx context.Context, endpoint *explorermodel.ExploredEndpoint, toInstall *FirmwareEntry, firmwareType explorermodel.FirmwareComponentType, firmwareNumber uint32) (bool, error) {
	address := endpoint.Address
	artifact, err := resolvePreingestionFirmwareArtifact(m.config.FirmwareDownloadCacheDirectory, toInstall, firmwareNumber)
	if err != nil {
		slog.Error("Failed to resolve firmware artifact", "bmc_ip_address", address, "error", err)
		return false, nil
	}

	isBfb := isBfbArtifact(artifact.localPath)
	if !isBfb {
		if artifact.remote {
			switch status, cause := m.downloader.Available(ctx, artifact.localPath, artifact.url, artifact.sha256); status {
			case ArtifactAvailable:
			case ArtifactDownloading:
				slog.Debug("Waiting for firmware artifact availability; update deferred", "bmc_ip_address", address, "path", artifact.localPath)
				return false, nil
			default:
				// A download failure stays retryable: the next call starts a
				// new attempt.
				slog.Warn("Firmware artifact download failed; update deferred", "bmc_ip_address", address, "path", artifact.localPath, "error", cause)
				return false, nil
			}
		} else if _, err := os.Stat(artifact.localPath); err != nil {
			slog.Error("Firmware artifact is not present", "bmc_ip_address", address, "path", artifact.localPath)
			return false, nil
		}
	}

	client, err := m.connectBmc(ctx, address)
	if err != nil {
		slog.Debug("Failed to open Redfish connection", "bmc_ip_address", address, "error", err)
		return false, nil
	}

	// Re-ingested XCC hosts may retain firmware lockdown from their previous
	// lifecycle. HostInit restores policy after pre-ingestion.
	if endpoint.Report.Vendor != nil && *endpoint.Report.Vendor == explorermodel.BMCVendorLenovo {
		if err := client.LockdownBmc(ctx, false); err != nil {
			slog.Warn("Failed to unlock Lenovo firmware updates; upload deferred", "bmc_ip_address", address, "error", platformErrorText(err))
			return false, nil
		}
	}

	slog.Debug("Started firmware upload", "bmc_ip_address", address)
	// install_only_specified false is libredfish's ComponentType::Unknown.
	componentType := "Unknown"
	if toInstall.InstallOnlySpecified {
		componentType = firmwareType.ConfigName()
	}

	var taskID string
	if isBfb {
		if err := client.EnableRshimBmc(ctx); err != nil {
			slog.Error("Failed to enable RSHIM on BMC", "bmc_ip_address", address, "error", platformErrorText(err))
		}
		slog.Debug("Using simple update for firmware upload", "bmc_ip_address", address, "firmware_type", firmwareType,
			"final_version", toInstall.Version, "firmware_number", firmwareNumber)
		task, err := client.UpdateFirmwareSimpleUpdate(ctx, artifact.bfbImageURI,
			[]string{"redfish/v1/UpdateService/FirmwareInventory/DPU_OS"}, "HTTP")
		if err != nil {
			m.metrics.firmwareUploadFinished(uploadSimpleUpdate, outcomeError)
			slog.Error("Simple firmware update failed", "bmc_ip_address", address, "error", firmwareRedfishError(err))
			return false, nil
		}
		m.metrics.firmwareUploadFinished(uploadSimpleUpdate, outcomeOK)
		taskID = task.ID
	} else {
		id, err := client.UpdateFirmwareMultipart(ctx, artifact.localPath, true, 120*time.Second, componentType)
		switch actionErr, _ := asActionError(err); {
		case err == nil:
			m.metrics.firmwareUploadFinished(uploadMultipart, outcomeOK)
			taskID = id
		case actionErr != nil && actionErr.Kind == bmcexplorer.ActionErrNotSupported:
			slog.Warn("Multipart firmware update is not supported; trying HttpPushUri", "bmc_ip_address", address, "error", err)
			task, err := client.UpdateFirmware(ctx, artifact.localPath)
			if err != nil {
				if actionErr, ok := asActionError(err); ok && actionErr.Kind == bmcexplorer.ActionErrFile {
					slog.Error("Failed to open firmware file", "bmc_ip_address", address, "error", err)
					return false, nil
				}
				m.metrics.firmwareUploadFinished(uploadHTTPPush, outcomeError)
				slog.Error("Failed to upload firmware via HttpPushUri", "bmc_ip_address", address, "error", err)
				return false, nil
			}
			m.metrics.firmwareUploadFinished(uploadHTTPPush, outcomeOK)
			taskID = task.ID
		default:
			m.metrics.firmwareUploadFinished(uploadMultipart, outcomeError)
			slog.Warn("Failed to upload firmware via multipart update", "bmc_ip_address", address, "error", err)
			return false, nil
		}
	}

	slog.Debug("Completed firmware upload", "bmc_ip_address", address)
	if err := m.withTxn(ctx, func(tx *sql.Tx) error {
		return exploredb.SetPreingestionWaittask(ctx, tx, address, taskID, toInstall.Version, firmwareType, toInstall.PowerDrainsNeeded, firmwareNumber)
	}); err != nil {
		return false, err
	}
	return true, nil
}
