package preingestion

// Core's preingestion-manager metrics.rs: the point-in-time gauges and the
// occurrence events (counters and one histogram), with Core's metric names,
// descriptions and label values.

import (
	"context"
	"log/slog"
	"net/netip"
	"sync"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// iterationMetrics is PreingestionMetrics.
type iterationMetrics struct {
	machinesInPreingestion uint64
	waitingForInstallation uint64
	delayedUploading       uint64
}

// metricHolder is MetricHolder over SharedMetricsHolder::with_hold_period:
// the last iteration's values are exported until they are holdPeriod old.
type metricHolder struct {
	mu         sync.Mutex
	holdPeriod time.Duration
	updatedAt  time.Time
	have       bool
	last       iterationMetrics
}

func (h *metricHolder) ifAvailable(f func(iterationMetrics)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.have && time.Since(h.updatedAt) <= h.holdPeriod {
		f(h.last)
	}
}

func (h *metricHolder) update(m iterationMetrics) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.last, h.updatedAt, h.have = m, time.Now(), true
}

type instruments struct {
	holder          *metricHolder
	bfbCopyDuration *statecontroller.Histogram
	firmwareUpload  *statecontroller.Counter
	upgradeTasks    *statecontroller.Counter
	powerControl    *statecontroller.Counter
}

func newInstruments(meter *statecontroller.Meter, holdPeriod time.Duration) *instruments {
	holder := &metricHolder{holdPeriod: holdPeriod}
	// carbide_preingestion_total is preserved for existing queries; both names
	// report the current machine count.
	for _, name := range []string{"carbide_preingestion_total", "carbide_preingestion_count"} {
		meter.ObservableGauge(name, "Number of known machines currently being evaluated prior to ingestion",
			func(observe statecontroller.Observer) {
				holder.ifAvailable(func(m iterationMetrics) { observe(m.machinesInPreingestion) })
			})
	}
	meter.ObservableGauge("carbide_preingestion_waiting_installation",
		"Number of machines which have had firmware uploaded to them and are currently in the process of installing that firmware",
		func(observe statecontroller.Observer) {
			holder.ifAvailable(func(m iterationMetrics) { observe(m.waitingForInstallation) })
		})
	meter.ObservableGauge("carbide_preingestion_waiting_download",
		"Number of machines that are waiting for firmware downloads on other machines to complete before doing their own",
		func(observe statecontroller.Observer) {
			holder.ifAvailable(func(m iterationMetrics) { observe(m.delayedUploading) })
		})
	return &instruments{
		holder: holder,
		bfbCopyDuration: meter.Histogram("carbide_preingestion_bfb_copy_duration_seconds",
			"Duration of preingestion BFB copies to a DPU rshim, by outcome; the _count series, split by outcome, is the copy and failure rate.", "s"),
		firmwareUpload: meter.Counter("carbide_preingestion_firmware_upload_total",
			"Number of preingestion firmware uploads to a BMC, by upload method and outcome."),
		upgradeTasks: meter.Counter("carbide_preingestion_firmware_upgrade_tasks_total",
			"Number of preingestion firmware upgrade Redfish tasks reaching a terminal state, by firmware component, final task state, and outcome."),
		powerControl: meter.Counter("carbide_preingestion_power_control_total",
			"Number of preingestion Redfish power operations (host power control, BMC and chassis resets), by operation and outcome."),
	}
}

const (
	outcomeOK    = "ok"
	outcomeError = "error"
)

// Firmware upload methods (FirmwareUploadMethod label values).
const (
	uploadSimpleUpdate = "simple_update"
	uploadMultipart    = "multipart"
	uploadHTTPPush     = "http_push"
)

func (i *instruments) firmwareUploadFinished(method, outcome string) {
	i.firmwareUpload.Add(1, statecontroller.KV("outcome", outcome), statecontroller.KV("method", method))
}

// firmwareComponentLabel is FirmwareComponentLabel::label_value.
func firmwareComponentLabel(t explorermodel.FirmwareComponentType) string {
	switch t {
	case explorermodel.FirmwareBmc:
		return "bmc"
	case explorermodel.FirmwareCec:
		return "cec"
	case explorermodel.FirmwareUefi:
		return "uefi"
	case explorermodel.FirmwareNic:
		return "nic"
	case explorermodel.FirmwareCpldMb:
		return "cpld_mb"
	case explorermodel.FirmwareCpldPdb:
		return "cpld_pdb"
	case explorermodel.FirmwareHGXBmc:
		return "hgx_bmc"
	case explorermodel.FirmwareCombinedBmcUefi:
		return "combined_bmc_uefi"
	case explorermodel.FirmwareGpu:
		return "gpu"
	case explorermodel.FirmwareCx7:
		return "cx7"
	case explorermodel.FirmwareCx8:
		return "cx8"
	}
	if _, ok := t.DriveModel(); ok {
		return "drive"
	}
	return "unknown"
}

// upgradeTaskFinalState is UpgradeTaskFinalState::from_failed_task_state.
func upgradeTaskFinalState(state bmcexplorer.TaskState) string {
	switch state {
	case bmcexplorer.TaskException:
		return "exception"
	case bmcexplorer.TaskInterrupted:
		return "interrupted"
	case bmcexplorer.TaskCancelled:
		return "cancelled"
	}
	return "killed"
}

func (i *instruments) firmwareUpgradeTaskFinished(outcome string, firmware explorermodel.FirmwareComponentType, finalState string) {
	i.upgradeTasks.Add(1, statecontroller.KV("outcome", outcome),
		statecontroller.KV("firmware", firmwareComponentLabel(firmware)), statecontroller.KV("final_state", finalState))
}

// BFB copy outcomes (BfbCopyOutcome label values).
const (
	bfbOutcomeOK      = "ok"
	bfbOutcomeError   = "error"
	bfbOutcomeTimeout = "timeout"
)

func (i *instruments) bfbCopyFinished(outcome string, took time.Duration, address netip.Addr, errText string) {
	i.bfbCopyDuration.Record(took.Seconds(), statecontroller.KV("outcome", outcome))
	if outcome == bfbOutcomeOK {
		slog.Info("BFB copy finished", "address", address, "took", took)
		return
	}
	slog.Error("BFB copy finished", "address", address, "took", took, "error", errText)
}

// powerOperation is PowerOperation; the value is its label.
type powerOperation string

const (
	opOn           powerOperation = "on"
	opForceOff     powerOperation = "force_off"
	opForceRestart powerOperation = "force_restart"
	opAcPowercycle powerOperation = "ac_powercycle"
	opBmcReset     powerOperation = "bmc_reset"
	opChassisReset powerOperation = "chassis_reset"
)

// treatsUnnecessaryAsOK is PowerOperation::treats_unnecessary_as_ok.
func (o powerOperation) treatsUnnecessaryAsOK() bool {
	return o == opOn || o == "graceful_shutdown" || o == opForceOff
}

// powerControlStep is PowerControlStep; the value is its Display.
type powerControlStep string

const (
	stepPowerOff                   powerControlStep = "power_off"
	stepAcPowercyclePrerequisite   powerControlStep = "ac_powercycle_prerequisite"
	stepAcPowercycle               powerControlStep = "ac_powercycle"
	stepPowerOn                    powerControlStep = "power_on"
	stepUefiReboot                 powerControlStep = "uefi_reboot"
	stepBmcReboot                  powerControlStep = "bmc_reboot"
	stepCecChassisReset            powerControlStep = "cec_chassis_reset"
	stepCecChassisResetUnsupported powerControlStep = "cec_chassis_reset_unsupported"
	stepRecoveryPowerOff           powerControlStep = "recovery_power_off"
	stepRecoveryPowerOffNotNeeded  powerControlStep = "recovery_power_off_not_needed"
	stepRecoveryBmcReset           powerControlStep = "recovery_bmc_reset"
	stepRecoveryPowerOn            powerControlStep = "recovery_power_on"
	stepRecoveryPowerOnNotNeeded   powerControlStep = "recovery_power_on_not_needed"
	stepRecoveryPowerControl       powerControlStep = "recovery_power_control"
)

var powerStepMessages = map[powerControlStep]string{
	stepPowerOff:                   "Failed to power off",
	stepAcPowercyclePrerequisite:   "Failed to force off",
	stepAcPowercycle:               "Failed to power cycle",
	stepPowerOn:                    "Failed to power on",
	stepUefiReboot:                 "Failed to reboot",
	stepBmcReboot:                  "Failed to reboot BMC",
	stepCecChassisReset:            "Failed to call chassis reset",
	stepCecChassisResetUnsupported: "Chassis reset is not supported by current CEC firmware; host power cycle required",
	stepRecoveryPowerOff:           "Could not turn off power",
	stepRecoveryPowerOffNotNeeded:  "Power off not needed",
	stepRecoveryBmcReset:           "Could not reset BMC",
	stepRecoveryPowerOn:            "Could not turn on power",
	stepRecoveryPowerOnNotNeeded:   "Power on not needed",
	stepRecoveryPowerControl:       "Power control failed",
}

// powerControlLog is PowerControlLog: which workflow asked, for the log
// record only.
type powerControlLog struct {
	kind powerControlLogKind

	bmcIPAddress netip.Addr
	step         powerControlStep
	attempt      uint32
	maxAttempts  uint32
	// BfbPlatformPowercycle
	dpuBmcIPAddress  netip.Addr
	hostBmcIPAddress netip.Addr
	postInstall      bool
}

type powerControlLogKind int

const (
	logStep powerControlLogKind = iota
	logInitialBmcReset
	logRecoverySequence
	logBfbPlatformPowercycle
)

func stepLog(address netip.Addr, step powerControlStep) powerControlLog {
	return powerControlLog{kind: logStep, bmcIPAddress: address, step: step}
}

func recoveryLog(address netip.Addr) powerControlLog {
	return powerControlLog{kind: logRecoverySequence, bmcIPAddress: address}
}

// instrumentPowerOp is instrument_power_op: the call's result is returned
// untouched; the counter is updated and the terminal log written. A 409 on an
// operation that targets a power state counts as ok.
func (i *instruments) instrumentPowerOp(operation powerOperation, call func() error, log powerControlLog) error {
	result := call()
	unnecessary := isBmcStatus(result, 409)
	unsupported := isUnsupported(result)
	outcome := outcomeOK
	if result != nil && !(unnecessary && operation.treatsUnnecessaryAsOK()) {
		outcome = outcomeError
	}
	errText := ""
	if result != nil {
		errText = platformErrorText(result)
	}
	i.powerControl.Add(1, statecontroller.KV("operation", string(operation)), statecontroller.KV("outcome", outcome))

	switch log.kind {
	case logStep:
		step := log.step
		if step == stepCecChassisReset && unsupported {
			step = stepCecChassisResetUnsupported
		}
		logPowerControlFinished(log.bmcIPAddress, step, errText)
	case logInitialBmcReset:
		if errText != "" {
			message := "Initial BMC reset failed; will retry"
			if log.attempt >= log.maxAttempts {
				message = "Initial BMC reset failed; proceeding with preingestion without it"
			}
			slog.Warn(message, "bmc_ip_address", log.bmcIPAddress, "attempt", log.attempt,
				"max_attempts", log.maxAttempts, "error", errText)
		}
	case logRecoverySequence:
		var step powerControlStep
		switch {
		case operation == opForceOff && unnecessary:
			step = stepRecoveryPowerOffNotNeeded
		case operation == opForceOff:
			step = stepRecoveryPowerOff
		case operation == opBmcReset:
			step = stepRecoveryBmcReset
		case operation == opOn && unnecessary:
			step = stepRecoveryPowerOnNotNeeded
		case operation == opOn:
			step = stepRecoveryPowerOn
		default:
			step = stepRecoveryPowerControl
		}
		logPowerControlFinished(log.bmcIPAddress, step, errText)
	case logBfbPlatformPowercycle:
		if outcome == outcomeError {
			message := "Failed to power off host during BFB power cycle; will retry"
			if operation == opOn {
				message = "Failed to power on host during BFB power cycle; will retry"
			}
			slog.Error(message, "dpu_bmc_ip_address", log.dpuBmcIPAddress, "host_bmc_ip_address", log.hostBmcIPAddress,
				"post_install", log.postInstall, "error", errText)
		}
	}
	return result
}

// logPowerControlFinished is PowerControlFinished's dynamic log: nothing on
// success, DEBUG for an already-satisfied recovery step, WARN for the other
// recovery steps, ERROR otherwise.
func logPowerControlFinished(address netip.Addr, step powerControlStep, errText string) {
	if errText == "" {
		return
	}
	level := slog.LevelError
	switch step {
	case stepRecoveryPowerOffNotNeeded, stepRecoveryPowerOnNotNeeded:
		level = slog.LevelDebug
	case stepRecoveryPowerOff, stepRecoveryBmcReset, stepRecoveryPowerOn, stepRecoveryPowerControl:
		level = slog.LevelWarn
	}
	slog.Log(context.Background(), level, powerStepMessages[step], "bmc_ip_address", address, "power_step", string(step), "error", errText)
}
