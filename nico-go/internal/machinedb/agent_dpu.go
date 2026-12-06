package machinedb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

// The database functions RecordDpuNetworkStatus runs
// (crates/api-core/src/handlers/dpu.rs:1576), with Core's SQL text.

const (
	// machine::find_dpu_network_status_inputs (machine.rs:277)
	dpunetSQLFindStatusInputs = `SELECT network_config, network_config_version,
                        COALESCE(network_status_observation, 'null'::jsonb)
                            AS network_status_observation,
                        COALESCE(health_reports, 'null'::jsonb) AS health_reports
                 FROM machines WHERE id = $1`

	// machine::clear_use_admin_network_changed_if_version_matches (machine.rs:2492)
	dpunetSQLClearUseAdminNetworkChanged = `
        UPDATE machines
        SET network_config = jsonb_set(COALESCE(network_config, '{}'::jsonb), '{use_admin_network_changed}', 'false'::jsonb)
        WHERE id = $1
          AND network_config_version = $2
          AND network_config -> 'use_admin_network_changed' = 'true'::jsonb
    `

	// health_report::insert_health_report (health_report.rs:28) for table
	// "machines": the text sqlx's QueryBuilder produces.
	dpunetSQLInsertHealthReport = `UPDATE machines SET health_reports = jsonb_set(
            coalesce(health_reports, '{"merges": {}}'::jsonb),
            $1, $2) WHERE id = $3 RETURNING id`

	// carbide_version::date_superseded (carbide_version.rs:83)
	dpunetSQLDateSuperseded = "SELECT superseded FROM forge_versions WHERE version = $1"

	// machine_interface::update_reported_last_dhcp (machine_interface.rs:4644)
	dpunetSQLUpdateReportedLastDhcp = `UPDATE machine_interfaces SET last_dhcp = $1::TIMESTAMPTZ
                 WHERE id = $2::uuid AND last_dhcp IS DISTINCT FROM $1::TIMESTAMPTZ`

	// dpu_agent_upgrade_policy::get (dpu_agent_upgrade_policy.rs:24)
	dpunetSQLGetUpgradePolicy = "SELECT policy FROM dpu_agent_upgrade_policy ORDER BY created DESC LIMIT 1"

	// machine::find_dpu_agent_upgrade_status (machine.rs:3205)
	dpunetSQLFindUpgradeStatus = `
        SELECT dpu.id,
               dpu.network_status_observation->>'agent_version' AS agent_version,
               COALESCE((dpu.dpu_agent_upgrade_requested->>'should_upgrade')::bool, false)
                   AS upgrade_requested,
               (host.dpf->>'used_for_ingestion')::bool AS host_dpf_used_for_ingestion
        FROM machines dpu
        JOIN machines host ON host.id = $2
        WHERE dpu.id = $1
          AND EXISTS (
              SELECT 1 FROM machine_interfaces mi
              WHERE mi.machine_id = host.id
                AND mi.attached_dpu_machine_id = dpu.id
                AND mi.attached_dpu_machine_id != mi.machine_id
                AND mi.interface_type != 'Bmc'
          )`

	// machine::set_dpu_agent_upgrade_requested (machine.rs:3269)
	dpunetSQLSetUpgradeRequested = "UPDATE machines SET dpu_agent_upgrade_requested = $1::json WHERE id = $2"
)

// DpuNetworkStatusInputs is machine::DpuNetworkStatusInputs (machine.rs:266).
type DpuNetworkStatusInputs struct {
	NetworkConfig            configversion.Versioned[machinemodel.ManagedHostNetworkConfig]
	NetworkStatusObservation *machinemodel.MachineNetworkStatusObservation
	// DpuAgentHealthReport is the previous merge report of the DPU agent.
	DpuAgentHealthReport *machinemodel.HealthReport
}

// FindDpuNetworkStatusInputs is machine::find_dpu_network_status_inputs
// (machine.rs:277): nil for an absent machine.
func FindDpuNetworkStatusInputs(ctx context.Context, q Querier, id machinemodel.DpuMachineID) (*DpuNetworkStatusInputs, error) {
	var (
		networkConfig, observation, healthReports []byte
		version                                   configversion.ConfigVersion
	)
	switch err := q.QueryRowContext(ctx, dpunetSQLFindStatusInputs, id.String()).Scan(&networkConfig, &version, &observation, &healthReports); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, queryErr(dpunetSQLFindStatusInputs, err)
	}
	out := &DpuNetworkStatusInputs{}
	out.NetworkConfig.Version = version
	if err := machinemodel.Unmarshal(networkConfig, &out.NetworkConfig.Value); err != nil {
		return nil, queryErr(dpunetSQLFindStatusInputs, &machinemodel.ColumnDecodeError{Index: "network_config", Err: err})
	}
	// SQL NULL and JSON null both mean no observation or health reports.
	if err := machinemodel.Unmarshal(observation, &out.NetworkStatusObservation); err != nil {
		return nil, queryErr(dpunetSQLFindStatusInputs, &machinemodel.ColumnDecodeError{Index: "network_status_observation", Err: err})
	}
	var sources *machinemodel.HealthReportSources
	if err := machinemodel.Unmarshal(healthReports, &sources); err != nil {
		return nil, queryErr(dpunetSQLFindStatusInputs, &machinemodel.ColumnDecodeError{Index: "health_reports", Err: err})
	}
	if sources != nil {
		if report, ok := sources.Merges[machinemodel.HealthReportDpuAgentSource]; ok {
			out.DpuAgentHealthReport = &report
		}
	}
	return out, nil
}

// ClearUseAdminNetworkChangedIfVersionMatches is
// machine::clear_use_admin_network_changed_if_version_matches
// (machine.rs:2492). applied false is AdminNetworkChangeNotPending.
func ClearUseAdminNetworkChangedIfVersionMatches(ctx context.Context, q Querier, id machinemodel.DpuMachineID, expectedVersion configversion.ConfigVersion) (applied bool, err error) {
	result, err := q.ExecContext(ctx, dpunetSQLClearUseAdminNetworkChanged, id.String(), expectedVersion)
	if err != nil {
		return false, queryErr(dpunetSQLClearUseAdminNetworkChanged, err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, queryErr(dpunetSQLClearUseAdminNetworkChanged, err)
	}
	return n > 0, nil
}

// UpdateDpuAgentHealthReport is machine::update_dpu_agent_health_report
// (machine.rs:1951): store the report as the machine's "forge-dpu-agent"
// merge report (health_report::insert_health_report, Merge mode). A machine
// that does not exist is sqlx RowNotFound.
func UpdateDpuAgentHealthReport(ctx context.Context, q Querier, id machinemodel.DpuMachineID, report machinemodel.HealthReport) error {
	report.Source = machinemodel.HealthReportDpuAgentSource
	reportJSON, err := jsonArg(report)
	if err != nil {
		return err
	}
	path := []string{"merges", report.Source}
	var updated string
	if err := q.QueryRowContext(ctx, dpunetSQLInsertHealthReport, path, reportJSON, id.String()).Scan(&updated); err != nil {
		return queryErr("insert machines health report", err)
	}
	return nil
}

// ForgeVersionDateSuperseded is carbide_version::date_superseded
// (carbide_version.rs:83): when the given version was superseded, nil if it
// is unknown or still current.
func ForgeVersionDateSuperseded(ctx context.Context, q Querier, version string) (*time.Time, error) {
	var superseded sql.NullTime
	switch err := q.QueryRowContext(ctx, dpunetSQLDateSuperseded, version).Scan(&superseded); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, queryErr(dpunetSQLDateSuperseded, err)
	}
	if !superseded.Valid {
		return nil, nil
	}
	t := superseded.Time.UTC()
	return &t, nil
}

// dpunetRFC3339 is chrono's DateTime<Utc>::to_rfc3339(): `+00:00` offset and
// 0, 3, 6 or 9 fractional digits.
func dpunetRFC3339(t time.Time) string {
	t = t.UTC()
	base := t.Format("2006-01-02T15:04:05")
	ns := t.Nanosecond()
	switch {
	case ns == 0:
	case ns%1_000_000 == 0:
		base += fmt.Sprintf(".%03d", ns/1_000_000)
	case ns%1_000 == 0:
		base += fmt.Sprintf(".%06d", ns/1_000)
	default:
		base += fmt.Sprintf(".%09d", ns)
	}
	return base + "+00:00"
}

// UpdateReportedLastDhcp is machine_interface::update_reported_last_dhcp
// (machine_interface.rs:4644). The timestamp is bound as text, as in Core,
// so Postgres rounds it to microseconds.
func UpdateReportedLastDhcp(ctx context.Context, q Querier, interfaceID string, timestamp time.Time) error {
	return execute(ctx, q, dpunetSQLUpdateReportedLastDhcp, dpunetRFC3339(timestamp), interfaceID)
}

// GetDpuAgentUpgradePolicy is dpu_agent_upgrade_policy::get
// (dpu_agent_upgrade_policy.rs:24): the latest stored policy, found false
// when none was ever stored.
func GetDpuAgentUpgradePolicy(ctx context.Context, q Querier) (policy machinemodel.AgentUpgradePolicy, found bool, err error) {
	var name string
	switch err := q.QueryRowContext(ctx, dpunetSQLGetUpgradePolicy).Scan(&name); {
	case errors.Is(err, sql.ErrNoRows):
		return "", false, nil
	case err != nil:
		return "", false, queryErr(dpunetSQLGetUpgradePolicy, err)
	}
	return machinemodel.AgentUpgradePolicyFromDB(name), true, nil
}

// DpuAgentUpgradeStatus is model::machine::DpuAgentUpgradeStatus
// (crates/api-model/src/machine/mod.rs:3189).
type DpuAgentUpgradeStatus struct {
	ID                      machinemodel.DpuMachineID
	AgentVersion            *string
	UpgradeRequested        bool
	HostDpfUsedForIngestion bool
}

// FindDpuAgentUpgradeStatus is machine::find_dpu_agent_upgrade_status
// (machine.rs:3205): nil if the DPU, its host or their non-BMC attachment is
// absent.
func FindDpuAgentUpgradeStatus(ctx context.Context, q Querier, id machinemodel.DpuMachineID) (*DpuAgentUpgradeStatus, error) {
	hosts, err := LoadDpuHostAssociations(ctx, q, []machinemodel.DpuMachineID{id})
	if err != nil {
		return nil, err
	}
	hostID, ok := hosts.HostMachineID(id)
	if !ok {
		return nil, nil
	}
	var (
		status       DpuAgentUpgradeStatus
		agentVersion sql.NullString
	)
	switch err := q.QueryRowContext(ctx, dpunetSQLFindUpgradeStatus, id.String(), hostID.String()).
		Scan(&status.ID, &agentVersion, &status.UpgradeRequested, &status.HostDpfUsedForIngestion); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, queryErr(dpunetSQLFindUpgradeStatus, err)
	}
	if agentVersion.Valid {
		status.AgentVersion = &agentVersion.String
	}
	return &status, nil
}

// SetDpuAgentUpgradeRequested is machine::set_dpu_agent_upgrade_requested
// (machine.rs:3269).
func SetDpuAgentUpgradeRequested(ctx context.Context, q Querier, id machinemodel.DpuMachineID, shouldUpgrade bool, toVersion string) error {
	decision, err := jsonArg(machinemodel.UpgradeDecision{ShouldUpgrade: shouldUpgrade, ToVersion: toVersion, LastUpdated: time.Now().UTC()})
	if err != nil {
		return err
	}
	return execute(ctx, q, dpunetSQLSetUpgradeRequested, decision, id.String())
}

// ApplyAgentUpgradePolicy is machine::apply_agent_upgrade_policy
// (machine.rs:3247). buildVersion is Core's own build version.
func ApplyAgentUpgradePolicy(ctx context.Context, q Querier, policy machinemodel.AgentUpgradePolicy, status *DpuAgentUpgradeStatus, buildVersion string) error {
	if policy == machinemodel.AgentUpgradePolicyOff {
		return nil
	}
	if status.AgentVersion == nil {
		return nil
	}
	shouldUpgrade, err := policy.ShouldUpgrade(*status.AgentVersion, buildVersion)
	if err != nil {
		return &InternalError{Message: err.Error()}
	}
	if shouldUpgrade != status.UpgradeRequested {
		return SetDpuAgentUpgradeRequested(ctx, q, status.ID, shouldUpgrade, buildVersion)
	}
	return nil
}
