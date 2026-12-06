package exploredb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// This file ports the part of crates/api-db/src/credential_rotation.rs that
// exploration and preingestion use: enrollment, the NVOS preingestion
// convergence record, the staged-rotation pair and the site-wide target.
// The rotation engine's own functions (attempt bookkeeping, status
// aggregation) are not ported here.

// CredentialRotationType mirrors the `credential_rotation_type` Postgres
// enum; the value is the enum label.
type CredentialRotationType string

const (
	RotationTypeBmc           CredentialRotationType = "bmc"
	RotationTypeHostUefi      CredentialRotationType = "host_uefi"
	RotationTypeDpuUefi       CredentialRotationType = "dpu_uefi"
	RotationTypeNvos          CredentialRotationType = "nvos"
	RotationTypeLockdownIkm   CredentialRotationType = "lockdown_ikm"
	RotationTypeDpuBmcService CredentialRotationType = "dpu_bmc_service"
)

// RecordDeviceEnrolled is `record_device_enrolled`: tracks a device's
// credential after enrollment. An existing row is left untouched.
// appliedVersion nil records an unknown site version.
func RecordDeviceEnrolled(ctx context.Context, q Querier, deviceMAC nettype.MAC, credentialType CredentialRotationType, appliedVersion *int32) error {
	insert := "INSERT INTO device_credential_rotation " +
		"(device_mac, credential_type, current_version) " +
		"VALUES ($1, $2, $3) " +
		"ON CONFLICT (device_mac, credential_type) DO NOTHING"
	return exec(ctx, q, insert, deviceMAC.HW(), string(credentialType), appliedVersion)
}

// RecordNvosPreingestionRotationSucceeded is
// `record_nvos_preingestion_rotation_succeeded`.
func RecordNvosPreingestionRotationSucceeded(ctx context.Context, q Querier, deviceMAC nettype.MAC, appliedVersion int32) error {
	query := "INSERT INTO device_credential_rotation " +
		"(device_mac, credential_type, current_version) " +
		"VALUES ($1, $2, $3) " +
		"ON CONFLICT (device_mac, credential_type) DO UPDATE SET " +
		"current_version = EXCLUDED.current_version, " +
		"rotating_to_version = NULL, " +
		"rotate_job_id = NULL, " +
		"rotate_quarantined_until = NULL, " +
		"rotate_last_error_redacted = NULL"
	return exec(ctx, q, query, deviceMAC.HW(), string(RotationTypeNvos), appliedVersion)
}

// MarkDeviceRotatingToVersion is `mark_device_rotating_to_version`.
func MarkDeviceRotatingToVersion(ctx context.Context, q Querier, deviceMAC nettype.MAC, credentialType CredentialRotationType, rotatingToVersion int32) error {
	query := "INSERT INTO device_credential_rotation " +
		"(device_mac, credential_type, rotating_to_version) " +
		"VALUES ($1, $2, $3) " +
		"ON CONFLICT (device_mac, credential_type) " +
		"DO UPDATE SET rotating_to_version = EXCLUDED.rotating_to_version " +
		"WHERE device_credential_rotation.rotating_to_version " +
		"IS DISTINCT FROM EXCLUDED.rotating_to_version"
	return exec(ctx, q, query, deviceMAC.HW(), string(credentialType), rotatingToVersion)
}

// PromoteRotatingToCurrent is `promote_rotating_to_current`. applied is
// false when the row is missing or has nothing staged
// (NoStagedCredentialRotation).
func PromoteRotatingToCurrent(ctx context.Context, q Querier, deviceMAC nettype.MAC, credentialType CredentialRotationType) (applied bool, err error) {
	query := "UPDATE device_credential_rotation " +
		"SET current_version = rotating_to_version, " +
		"rotating_to_version = NULL, " +
		"rotate_attempts = 0, " +
		"rotate_quarantined_until = NULL, " +
		"rotate_last_error_redacted = NULL " +
		"WHERE device_mac = $1 AND credential_type = $2 " +
		"AND rotating_to_version IS NOT NULL"
	n, err := execAffected(ctx, q, query, deviceMAC.HW(), string(credentialType))
	return n > 0, err
}

// CurrentTargetVersion is `current_target_version`: the site-wide rotation
// target of the credential type; found is false when no target row exists.
func CurrentTargetVersion(ctx context.Context, q Querier, credentialType CredentialRotationType) (version int32, found bool, err error) {
	query := "SELECT target_version FROM sitewide_credential_rotation " +
		"WHERE credential_type = $1"
	err = q.QueryRowContext(ctx, query, string(credentialType)).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, queryErr(query, err)
	}
	return version, true, nil
}

// StagedRotation is a site-wide rotation target published by
// SetInitialTargetVersion.
type StagedRotation struct {
	TargetVersion int32
	StartedAt     time.Time
}

// SetInitialTargetVersion is `set_initial_target_version`: publishes version
// zero when no target row exists. requestMeta is the JSON document Core
// stores. staged is nil when another request already initialized the target
// (RotationTargetNotCurrent).
func SetInitialTargetVersion(ctx context.Context, q Querier, credentialType CredentialRotationType, requestMeta string) (staged *StagedRotation, err error) {
	query := "INSERT INTO sitewide_credential_rotation " +
		"(credential_type, target_version, started_at, request_meta) " +
		"VALUES ($1, 0, now(), $2) " +
		"ON CONFLICT (credential_type) DO NOTHING " +
		"RETURNING target_version, started_at"
	var out StagedRotation
	err = q.QueryRowContext(ctx, query, string(credentialType), requestMeta).Scan(&out.TargetVersion, &out.StartedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, queryErr(query, err)
	}
	out.StartedAt = out.StartedAt.UTC()
	return &out, nil
}

// RotationStore implements bmcexplorer.RotationStore on Core's rotation
// tables, as BmcEndpointExplorer uses its `database_connection`: the target
// is read on a pool connection and an enrollment is its own transaction.
type RotationStore struct {
	pool *sql.DB
}

// NewRotationStore returns the rotation bookkeeping for a database.
func NewRotationStore(pool *sql.DB) *RotationStore { return &RotationStore{pool: pool} }

var _ bmcexplorer.RotationStore = (*RotationStore)(nil)

func rotationType(kind bmcexplorer.CredentialRotationType) (CredentialRotationType, error) {
	switch kind {
	case bmcexplorer.RotationBmc:
		return RotationTypeBmc, nil
	case bmcexplorer.RotationDpuBmcService:
		return RotationTypeDpuBmcService, nil
	}
	return "", fmt.Errorf("unknown credential rotation type %d", int(kind))
}

// CurrentTargetVersion implements bmcexplorer.RotationStore.
func (s *RotationStore) CurrentTargetVersion(ctx context.Context, kind bmcexplorer.CredentialRotationType) (int32, bool, error) {
	t, err := rotationType(kind)
	if err != nil {
		return 0, false, err
	}
	return CurrentTargetVersion(ctx, s.pool, t)
}

// RecordDeviceEnrolled implements bmcexplorer.RotationStore.
func (s *RotationStore) RecordDeviceEnrolled(ctx context.Context, bmcMAC nettype.MAC, kind bmcexplorer.CredentialRotationType, appliedVersion *int32) error {
	t, err := rotationType(kind)
	if err != nil {
		return err
	}
	tx, err := s.pool.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	if err := RecordDeviceEnrolled(ctx, tx, bmcMAC, t, appliedVersion); err != nil {
		return err
	}
	return tx.Commit()
}
