package machinecontroller

import (
	"context"
	"database/sql"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

// This file holds the calls into the controller_*.go additions of
// machinemodel, machinedb and bmcexplorer that the shared handler code
// makes.

// BuildVersion is carbide_version::v!(build_version), the version the
// stale-DPU-agent check of derive_aggregate_health compares against.
var BuildVersion = ""

// loadSnapshot is the load of io.rs:69.
func loadSnapshot(ctx context.Context, pool *sql.DB, hostID machinemodel.HostMachineID, hostHealth machinemodel.HostHealthConfig) (*Snapshot, error) {
	return machinedb.LoadSnapshotWithHealth(ctx, pool, hostID.MachineID, false,
		machinedb.SnapshotHealthOptions{HostHealthConfig: hostHealth, BuildVersion: BuildVersion})
}

// serviceVpcReconcileIsNoop reports that
// extension_services::service_vpc::reconcile would do nothing for the
// snapshot.
func serviceVpcReconcileIsNoop(snap *Snapshot) bool {
	return machinemodel.ServiceVpcReconcileIsNoop(snap)
}

// instanceRebootPendingRequest reports whether
// instance_reboot::pending_request finds a request.
func instanceRebootPendingRequest(snap *Snapshot) (bool, error) {
	return machinemodel.InstanceRebootPendingRequest(snap)
}

// persistMachineHealthHistory is MachineWriteOp::PersistMachineHealthHistory.
func persistMachineHealthHistory(ctx context.Context, tx *sql.Tx, hostID machinemodel.HostMachineID, report machinemodel.HealthReport) error {
	return machinedb.PersistMachineHealthHistory(ctx, tx, hostID, report, time.Now())
}

// clearScoutTimeoutAlert is clear_scout_timeout_alert (handler.rs:883).
func clearScoutTimeoutAlert(ctx context.Context, tx *sql.Tx, hostID machinemodel.HostMachineID) error {
	return dbErr(machinedb.ClearScoutTimeoutAlert(ctx, tx, hostID))
}

// dpuAgentHeartbeatTimeoutReport is the report of handler.rs:942.
func dpuAgentHeartbeatTimeoutReport(message string) machinemodel.HealthReport {
	return machinemodel.HeartbeatTimeoutHealthReport(machinemodel.HealthReportDpuAgentSource, machinemodel.HealthReportDpuAgentSource, message, true, false, time.Now())
}

// bootHTTPOnce is platform_config::boot_http_once (platform_config.rs:284).
func bootHTTPOnce(ctx context.Context, bmc *bmcexplorer.Actions) error {
	return bmc.BootHTTPOnce(ctx)
}

// bmcEventLogMessages is `get_bmc_event_log(Some(since))`, reduced to the
// messages check_restart_in_logs reads.
func bmcEventLogMessages(ctx context.Context, bmc *bmcexplorer.Actions, since time.Time) ([]string, error) {
	entries, err := bmc.GetBmcEventLog(ctx, &since)
	if err != nil {
		return nil, err
	}
	messages := make([]string, len(entries))
	for i, e := range entries {
		messages[i] = e.Message
	}
	return messages, nil
}
