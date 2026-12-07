package machinedb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

// The database functions the BomValidating, Validation and Failed states of
// the machine controller call: crates/api-db/src/sku.rs, the SKU functions
// of machine.rs, machine_validation.rs, expected_machine.rs,
// predicted_machine_interface.rs and attestation/spdm.rs.

// ValidationInvalidArgumentError is DatabaseError::InvalidArgument with
// Core's display text ("argument is invalid: ...").
type ValidationInvalidArgumentError struct{ Message string }

func (e *ValidationInvalidArgumentError) Error() string { return "argument is invalid: " + e.Message }

// ValidationAlreadyFoundError is DatabaseError::AlreadyFoundError.
type ValidationAlreadyFoundError struct{ Kind, ID string }

func (e *ValidationAlreadyFoundError) Error() string {
	return fmt.Sprintf("%s already exists: %s", e.Kind, e.ID)
}

// ValidationCoreError returns err with Core's display text when it is the
// machine validation InvalidArgument error (whose text in this package
// differs from Core's `argument is invalid: ...`).
func ValidationCoreError(err error) error {
	var invalid *MachineValidationInvalidArgumentError
	if errors.As(err, &invalid) {
		return &ValidationInvalidArgumentError{Message: invalid.Message}
	}
	return err
}

// CurrentSkuVersion is CURRENT_SKU_VERSION (sku.rs:49).
const CurrentSkuVersion uint32 = 5

// skuColumns is Sku::db_table_columns().
const skuColumns = "schema_version, id, description, created, updated, components, device_type"

type skuScanner interface{ Scan(dest ...any) error }

// skuScan is `FromRow for Sku` (api-model/src/sku.rs:64).
func skuScan(row skuScanner) (*machinemodel.Sku, error) {
	var (
		schemaVersion int32
		sku           machinemodel.Sku
		updated       sql.NullTime
		components    []byte
		deviceType    sql.NullString
	)
	if err := row.Scan(&schemaVersion, &sku.ID, &sku.Description, &sku.Created, &updated, &components, &deviceType); err != nil {
		return nil, err
	}
	if schemaVersion < 0 {
		return nil, &machinemodel.ColumnDecodeError{Index: "schema_version", Err: errors.New("out of range integral type conversion attempted")}
	}
	sku.SchemaVersion = uint32(schemaVersion)
	if updated.Valid {
		t := updated.Time.UTC()
		sku.Updated = &t
	}
	sku.Created = sku.Created.UTC()
	if err := json.Unmarshal(components, &sku.Components); err != nil {
		return nil, &machinemodel.ColumnDecodeError{Index: "components", Err: err}
	}
	if deviceType.Valid {
		sku.DeviceType = &deviceType.String
	}
	return &sku, nil
}

type skuMatchKind int

const (
	skuMatchObservedHardware skuMatchKind = iota
	skuMatchDuplicateDefinition
)

// skuFindMatching is find_matching_sku (sku.rs:76).
func skuFindMatching(ctx context.Context, q Querier, sku *machinemodel.Sku, excludedSkuID *string, kind skuMatchKind) (*machinemodel.Sku, error) {
	query := "SELECT " + skuColumns + " FROM machine_skus"
	var args []any
	if excludedSkuID != nil {
		query += " WHERE id != $1"
		args = append(args, *excludedSkuID)
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, queryErr(query, err)
	}
	defer rows.Close()
	for rows.Next() {
		existing, err := skuScan(rows)
		if err != nil {
			return nil, queryErr(query, err)
		}
		// diff_skus treats each candidate storage entry as one drive, so
		// definition checks add equality; hardware matching stays unchanged.
		exactDuplicate := kind == skuMatchDuplicateDefinition &&
			sku.ID != existing.ID &&
			sku.SchemaVersion == existing.SchemaVersion &&
			machinemodel.SkuEqualComponents(sku.Components, existing.Components)
		if exactDuplicate || len(machinemodel.DiffSkus(sku, existing)) == 0 {
			return existing, nil
		}
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(query, err)
	}
	return nil, nil
}

// SkuFindMatching is sku::find_matching (sku.rs:54): a stored SKU whose
// requirements match the observed hardware according to diff_skus.
func SkuFindMatching(ctx context.Context, q Querier, sku *machinemodel.Sku) (*machinemodel.Sku, error) {
	return skuFindMatching(ctx, q, sku, nil, skuMatchObservedHardware)
}

// skuValidateStorageForCreate is validate_storage_for_create (sku.rs:125).
// The pattern check uses Go's regexp; the error text of an uncompilable
// pattern is Go's.
func skuValidateStorageForCreate(components *machinemodel.SkuComponents, schemaVersion uint32) error {
	for _, storage := range components.Storage {
		for _, pattern := range storage.PciPatterns {
			if _, err := regexp.Compile(pattern); err != nil {
				return &ValidationInvalidArgumentError{Message: fmt.Sprintf("invalid storage PCI pattern \"%s\": %s", pattern, err)}
			}
		}
		if storage.MinSizeMb != nil && storage.MaxSizeMb != nil && *storage.MinSizeMb > *storage.MaxSizeMb {
			return &ValidationInvalidArgumentError{Message: fmt.Sprintf("storage entry (model %s) has min_size_mb (%d) greater than max_size_mb (%d)",
				strconv.Quote(storage.Model), *storage.MinSizeMb, *storage.MaxSizeMb)}
		}
		if schemaVersion >= machinemodel.SkuVersionWithDriveLocation && len(storage.PciPatterns) == 0 && storage.MinSizeMb == nil && storage.MaxSizeMb == nil {
			return &ValidationInvalidArgumentError{Message: fmt.Sprintf("v5 storage entry (model %s) has no size bounds or PCI patterns; re-enumerate the machine's hardware before creating this SKU",
				strconv.Quote(storage.Model))}
		}
	}
	return nil
}

const (
	sqlSkuLockTable = "LOCK TABLE machine_skus IN ACCESS EXCLUSIVE MODE"
	// purposely leaves out Created. it will be generated by the DB.
	sqlSkuInsert = "INSERT INTO machine_skus (id, description, components, schema_version, device_type) values ($1, $2, $3, $4, $5) RETURNING id"
)

// SkuCreate is sku::create (sku.rs:165). Core runs the lock, the duplicate
// check and the insert in a nested transaction (a savepoint) of the
// caller's transaction, so a failure leaves the caller's transaction
// usable.
func SkuCreate(ctx context.Context, q Querier, sku *machinemodel.Sku) error {
	if sku.SchemaVersion != CurrentSkuVersion {
		return &ValidationInvalidArgumentError{Message: "SKU version is no longer supported"}
	}
	if sku.ID == "" {
		return &ValidationInvalidArgumentError{Message: "SKU ID must not be empty"}
	}
	if err := skuValidateStorageForCreate(&sku.Components, sku.SchemaVersion); err != nil {
		return err
	}

	if _, err := q.ExecContext(ctx, sqlSavepoint); err != nil {
		return queryErr(sqlSavepoint, err)
	}
	rollback := func(err error) error {
		_, _ = q.ExecContext(ctx, sqlRollbackSavepoint)
		return err
	}
	if _, err := q.ExecContext(ctx, sqlSkuLockTable); err != nil {
		return rollback(queryErr(sqlSkuLockTable, err))
	}
	existing, err := skuFindMatching(ctx, q, sku, nil, skuMatchDuplicateDefinition)
	if err != nil {
		return rollback(err)
	}
	if existing != nil {
		return rollback(&ValidationInvalidArgumentError{Message: fmt.Sprintf("Specified SKU matches SKU with ID: %s", existing.ID)})
	}
	components, err := json.Marshal(sku.Components)
	if err != nil {
		return rollback(err)
	}
	var deviceType any
	if sku.DeviceType != nil {
		deviceType = *sku.DeviceType
	}
	var id string
	if err := q.QueryRowContext(ctx, sqlSkuInsert, sku.ID, sku.Description, string(components), int32(sku.SchemaVersion), deviceType).Scan(&id); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return rollback(&ValidationAlreadyFoundError{Kind: "SKU", ID: sku.ID})
		}
		return rollback(queryErr("create sku", err))
	}
	if _, err := q.ExecContext(ctx, sqlReleaseSavepoint); err != nil {
		return queryErr(sqlReleaseSavepoint, err)
	}
	return nil
}

// SkuFind is sku::find (sku.rs:250).
func SkuFind(ctx context.Context, q Querier, skuIDs []string) ([]*machinemodel.Sku, error) {
	if len(skuIDs) == 0 {
		return []*machinemodel.Sku{}, nil
	}
	query := "SELECT " + skuColumns + " FROM machine_skus WHERE id=ANY($1)"
	rows, err := q.QueryContext(ctx, query, skuIDs)
	if err != nil {
		return nil, queryErr("find skus", err)
	}
	defer rows.Close()
	out := []*machinemodel.Sku{}
	for rows.Next() {
		sku, err := skuScan(rows)
		if err != nil {
			return nil, queryErr("find skus", err)
		}
		out = append(out, sku)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr("find skus", err)
	}
	return out, nil
}

// SkuGenerateFromMachine is sku::generate_sku_from_machine (sku.rs:450).
func SkuGenerateFromMachine(ctx context.Context, q Querier, machineID machinemodel.MachineID) (*machinemodel.Sku, error) {
	return SkuGenerateFromMachineAtVersion(ctx, q, machineID, CurrentSkuVersion)
}

// SkuGenerateFromMachineAtVersion is
// sku::generate_sku_from_machine_at_version (sku.rs:457): load the machine
// (predicted hosts included) and build the SKU of the given schema version
// from its hardware info.
func SkuGenerateFromMachineAtVersion(ctx context.Context, q Querier, machineID machinemodel.MachineID, schemaVersion uint32) (*machinemodel.Sku, error) {
	if schemaVersion > CurrentSkuVersion {
		return nil, queryErr("generate_sku_from_machine_at_version", sql.ErrNoRows)
	}
	machines, err := Find(ctx, q, FilterOne(machineID), MachineSearchConfig{IncludePredictedHost: true})
	if err != nil {
		return nil, err
	}
	var machine *machinemodel.Machine
	if len(machines) > 0 {
		machine = machines[0]
	}
	sku, err := machinemodel.GenerateSkuFromMachineAtVersion(machine, schemaVersion, time.Now())
	if err != nil {
		if op, ok := machinemodel.SkuGenerateOp(err); ok {
			return nil, queryErr(op, sql.ErrNoRows)
		}
		return nil, err
	}
	return sku, nil
}

const (
	sqlAssignSku                  = "UPDATE machines SET hw_sku=$1 WHERE id=$2 RETURNING id"
	sqlSkuStatusLastMatchAttempt  = "UPDATE machines SET hw_sku_status=jsonb_set(coalesce(hw_sku_status, '{}'), '{last_match_attempt}', $1) WHERE id=$2 RETURNING id"
	sqlSkuStatusLastGenerateAttem = "UPDATE machines SET hw_sku_status=jsonb_set(coalesce(hw_sku_status, '{}'), '{last_generate_attempt}', $1) WHERE id=$2 RETURNING id"
)

// AssignSku is machine::assign_sku (machine.rs:4513).
func AssignSku(ctx context.Context, q Querier, machineID machinemodel.MachineID, skuID string) error {
	var id string
	if err := q.QueryRowContext(ctx, sqlAssignSku, skuID, machineID.String()).Scan(&id); err != nil {
		return queryErr("assign sku to machine", err)
	}
	return nil
}

func skuStatusNow() string {
	// sqlx::types::Json(Utc::now())
	return strconv.Quote(machinemodel.FormatTime(time.Now()))
}

// UpdateSkuStatusLastMatchAttempt is
// machine::update_sku_status_last_match_attempt (machine.rs:4545).
func UpdateSkuStatusLastMatchAttempt(ctx context.Context, q Querier, machineID machinemodel.MachineID) error {
	var id string
	if err := q.QueryRowContext(ctx, sqlSkuStatusLastMatchAttempt, skuStatusNow(), machineID.String()).Scan(&id); err != nil {
		return queryErr("update sku last match attempt", err)
	}
	return nil
}

// UpdateSkuStatusLastGenerateAttempt is
// machine::update_sku_status_last_generate_attempt (machine.rs:4561).
func UpdateSkuStatusLastGenerateAttempt(ctx context.Context, q Querier, machineID machinemodel.MachineID) error {
	var id string
	if err := q.QueryRowContext(ctx, sqlSkuStatusLastGenerateAttem, skuStatusNow(), machineID.String()).Scan(&id); err != nil {
		return queryErr("update sku last generate attempt", err)
	}
	return nil
}

// UpdateSkuValidationHealthReport is
// machine::update_sku_validation_health_report (machine.rs:2024): a report
// without alerts removes the machine's sku-validation merge report;
// otherwise the report is stored under that source.
func UpdateSkuValidationHealthReport(ctx context.Context, q Querier, machineID machinemodel.MachineID, report machinemodel.HealthReport) error {
	if len(report.Alerts) == 0 {
		return RemoveHealthReport(ctx, q, machineID, machinemodel.HealthReportApplyModeMerge, machinemodel.HealthReportSkuValidationSource)
	}
	report = report.Clone()
	report.Source = machinemodel.HealthReportSkuValidationSource
	return InsertHealthReport(ctx, q, machineID, machinemodel.HealthReportApplyModeMerge, report, false)
}

// sqlExpectedMachineByBmcMac is select_expected_machine!("WHERE
// bmc_mac_address=$1") (expected_machine.rs:53).
const sqlExpectedMachineByBmcMac = "SELECT id, bmc_mac_address, bmc_username, bmc_password, serial_number, " +
	"fallback_dpu_serial_numbers, metadata_name, metadata_description, metadata_labels, " +
	"sku_id, host_nics, rack_id, default_pause_ingestion_and_poweron, dpf_enabled, " +
	"bmc_ip_address, bmc_retain_credentials, dpu_mode, bmc_ip_allocation, " +
	"host_lifecycle_profile, server_name, " +
	"(SELECT COALESCE(json_agg(json_build_object(" +
	"'dpu_oob_net0_mac_address', r.dpu_oob_net0_mac_address, " +
	"'loopback_ipv4', host(r.loopback_ipv4), " +
	"'loopback_ipv6', host(r.loopback_ipv6)) ORDER BY r.dpu_oob_net0_mac_address), '[]'::json) " +
	"FROM expected_dpu_loopback_reservations r " +
	"WHERE r.host_bmc_mac_address = expected_machines.bmc_mac_address) AS dpu_loopback_reservations " +
	"FROM expected_machines " +
	"WHERE bmc_mac_address=$1"

// ExpectedMachineSkuIDByBmcMac is expected_machine::find_by_bmc_mac_address
// (expected_machine.rs:73) reduced to what the SKU generator reads of the
// row: found reports the expected machine exists, skuID is its
// `data.sku_id`. The other columns are read and not decoded.
func ExpectedMachineSkuIDByBmcMac(ctx context.Context, q Querier, bmcMac machinemodel.MAC) (skuID *string, found bool, err error) {
	dest := make([]any, 21)
	raw := make([]any, 21)
	for i := range dest {
		dest[i] = &raw[i]
	}
	var sku sql.NullString
	dest[9] = &sku
	switch err := q.QueryRowContext(ctx, sqlExpectedMachineByBmcMac, net.HardwareAddr(bmcMac[:])).Scan(dest...); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, false, nil
	case err != nil:
		return nil, false, queryErr(sqlExpectedMachineByBmcMac, err)
	}
	if sku.Valid {
		return &sku.String, true, nil
	}
	return nil, true, nil
}

const sqlFindActiveOnDemandValidation = `
        SELECT
            id, machine_id, name, start_time, end_time, filter, context, state, total,
            completed, duration_to_complete, last_heartbeat_at
        FROM machine_validation
        WHERE id = $1
        AND machine_id = $2
        AND context = 'OnDemand'
        AND end_time IS NULL
        AND state IN ('Started', 'InProgress')`

// MachineValidationFindActiveOnDemandByIDAndMachineID is
// machine_validation::find_active_on_demand_machine_validation_by_id_and_machine_id
// (machine_validation.rs:383).
func MachineValidationFindActiveOnDemandByIDAndMachineID(ctx context.Context, q Querier, id machinemodel.MachineValidationID, machineID machinemodel.MachineID) (*MachineValidationRun, error) {
	run, err := mvRunOptional(ctx, q, sqlFindActiveOnDemandValidation, id.String(), machineID.String())
	if err != nil {
		return nil, err
	}
	if run == nil {
		return nil, &ValidationInvalidArgumentError{Message: fmt.Sprintf("Machine validation run %s is not active for machine %s", id, machineID)}
	}
	return run, nil
}

// PredictedBootInterface is the part of model's PredictedMachineInterface
// boot interface resolution reads.
type PredictedBootInterface struct {
	MacAddress                 machinemodel.MAC
	ExpectedNetworkSegmentType machinemodel.NetworkSegmentType
	BootInterfaceID            *string
	PrimaryInterface           bool
}

// sqlPredictedInterfacesByMachine is predicted_machine_interface::find_by
// with ObjectColumnFilter::One(MachineIdColumn, id)
// (predicted_machine_interface.rs:51).
const sqlPredictedInterfacesByMachine = "SELECT id, machine_id, mac_address, expected_network_segment_type, boot_interface_id, primary_interface FROM predicted_machine_interfaces WHERE machine_id=$1"

func validationText(v any) (string, error) {
	switch x := v.(type) {
	case string:
		return x, nil
	case []byte:
		return string(x), nil
	case net.HardwareAddr:
		return x.String(), nil
	case fmt.Stringer:
		return x.String(), nil
	}
	return "", fmt.Errorf("unexpected column value %T", v)
}

// PredictedBootInterfacesByMachineID is
// predicted_machine_interface::find_by_machine_id
// (predicted_machine_interface.rs:136).
func PredictedBootInterfacesByMachineID(ctx context.Context, q Querier, machineID machinemodel.MachineID) ([]PredictedBootInterface, error) {
	rows, err := q.QueryContext(ctx, sqlPredictedInterfacesByMachine, machineID.String())
	if err != nil {
		return nil, queryErr(sqlPredictedInterfacesByMachine, err)
	}
	defer rows.Close()
	out := []PredictedBootInterface{}
	for rows.Next() {
		var (
			id, owner, mac, segmentType any
			bootID                      sql.NullString
			p                           PredictedBootInterface
		)
		if err := rows.Scan(&id, &owner, &mac, &segmentType, &bootID, &p.PrimaryInterface); err != nil {
			return nil, queryErr(sqlPredictedInterfacesByMachine, err)
		}
		macText, err := validationText(mac)
		if err != nil {
			return nil, queryErr(sqlPredictedInterfacesByMachine, err)
		}
		hw, err := net.ParseMAC(macText)
		if err != nil || len(hw) != len(p.MacAddress) {
			return nil, queryErr(sqlPredictedInterfacesByMachine, fmt.Errorf("mac_address %q", macText))
		}
		copy(p.MacAddress[:], hw)
		segmentText, err := validationText(segmentType)
		if err != nil {
			return nil, queryErr(sqlPredictedInterfacesByMachine, err)
		}
		p.ExpectedNetworkSegmentType, err = predictedSegmentType(segmentText)
		if err != nil {
			return nil, queryErr(sqlPredictedInterfacesByMachine, err)
		}
		if bootID.Valid {
			p.BootInterfaceID = &bootID.String
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(sqlPredictedInterfacesByMachine, err)
	}
	return out, nil
}

// predictedSegmentType maps the network_segment_type enum label to model's
// NetworkSegmentType.
func predictedSegmentType(label string) (machinemodel.NetworkSegmentType, error) {
	switch label {
	case "tenant":
		return machinemodel.NetworkSegmentTypeTenant, nil
	case "admin":
		return machinemodel.NetworkSegmentTypeAdmin, nil
	case "underlay":
		return machinemodel.NetworkSegmentTypeUnderlay, nil
	case "host_inband":
		return machinemodel.NetworkSegmentTypeHostInband, nil
	}
	return "", fmt.Errorf("unknown network_segment_type %q", label)
}

const sqlSpdmLockMachineAttestations = `SELECT device_id FROM spdm_machine_devices_attestation
        WHERE machine_id = $1 AND device_id = ANY($2)
        ORDER BY device_id, job_id FOR UPDATE`

// SpdmLockMachineAttestations is attestation::spdm::lock_machine_attestations
// (attestation/spdm.rs:143).
func SpdmLockMachineAttestations(ctx context.Context, q Querier, machineID machinemodel.MachineID, deviceIDs []string) error {
	if deviceIDs == nil {
		deviceIDs = []string{}
	}
	rows, err := q.QueryContext(ctx, sqlSpdmLockMachineAttestations, machineID.String(), deviceIDs)
	if err != nil {
		return queryErr(sqlSpdmLockMachineAttestations, err)
	}
	defer rows.Close()
	for rows.Next() {
	}
	if err := rows.Err(); err != nil {
		return queryErr(sqlSpdmLockMachineAttestations, err)
	}
	return nil
}
