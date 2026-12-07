package core

import (
	"context"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// RotateCredential: crates/api-core/src/handlers/credential_rotation.rs, with
// the queries of crates/api-db/src/credential_rotation.rs and
// crates/api-db/src/switch.rs.

// PasswordRotationBackend is the part of Core's `api.component_manager` the
// handler reads: `component_manager.nv_switch.supports_password_rotation()`.
// componentmanager.Manager implements it.
type PasswordRotationBackend interface {
	SupportsPasswordRotation() bool
}

// CredentialRotationDeps is what Core's `Api` holds for RotateCredential
// besides the database pool.
type CredentialRotationDeps struct {
	// Credentials is Core's `api.credential_manager`.
	Credentials secrets.CredentialManager
	// ComponentManager is Core's `api.component_manager`: nil is Core's
	// None (no `[component_manager]` section, or it failed to build).
	// Assign nil itself, not a nil pointer of some type.
	ComponentManager PasswordRotationBackend
}

// SetCredentialRotation hands the server the credential manager and the
// component manager. Without a call, RotateCredential answers an internal
// error for the missing credential manager (Core always has one).
func (s *Server) SetCredentialRotation(deps CredentialRotationDeps) {
	s.credentialRotation.Store(&deps)
}

// switchQueuedObjectsTable is SwitchStateControllerIO::DB_QUEUED_OBJECTS_TABLE_NAME
// (crates/switch-controller/src/io.rs).
const switchQueuedObjectsTable = "switch_controller_queued_objects"

// concurrentModification is CarbideError::ConcurrentModificationError
// (errors.rs:166), which errors.rs:906 maps to failed_precondition.
func concurrentModification(kind, version string) error {
	return status.Errorf(codes.FailedPrecondition,
		"an object of type %s was intended to be modified did not have the expected version %s", kind, version)
}

// rotationRequestMeta is RotationRequestMeta (credential_rotation.rs:48).
type rotationRequestMeta struct {
	Reason    *string  `json:"reason"`
	Initiator []string `json:"initiator"`
}

// initiatorIdentifiers is initiator_identifiers (credential_rotation.rs:72):
// `Principal::as_identifier` of the principals in the request's AuthContext,
// empty without one.
//
// nico-go's listener derives two of Core's principals from the peer's
// verified client certificate (crates/authn/src/middleware.rs:669-708): a
// machine certificate is `spiffe-machine-id`, and any verified certificate
// adds `trusted-certificate`. Service identifiers (`spiffe-service-id/..`)
// and external users (`external-role/..`) are not derived here, so they are
// absent from the audit record where Core would list them.
func initiatorIdentifiers(ctx context.Context) []string {
	out := []string{}
	if c, ok := ctx.Value(callerKey{}).(Caller); ok {
		if !c.HasAuthContext {
			return out
		}
		if c.SpiffeMachineID != "" {
			out = append(out, "spiffe-machine-id")
		}
		return append(out, "trusted-certificate")
	}
	p, ok := peer.FromContext(ctx)
	if !ok {
		return out
	}
	tlsInfo, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok {
		return out
	}
	var leaf *x509.Certificate
	if len(tlsInfo.State.VerifiedChains) > 0 && len(tlsInfo.State.VerifiedChains[0]) > 0 {
		leaf = tlsInfo.State.VerifiedChains[0][0]
	}
	if leaf == nil {
		return out
	}
	for _, u := range leaf.URIs {
		if machineIDFromSpiffe(u.String()) != "" {
			out = append(out, "spiffe-machine-id")
			break
		}
	}
	return append(out, "trusted-certificate")
}

// toRotationType is to_rotation_type (credential_rotation.rs:86).
func toRotationType(credentialType pb.RotationCredentialType) (exploredb.CredentialRotationType, error) {
	switch credentialType {
	case pb.RotationCredentialType_ROTATION_BMC:
		return exploredb.RotationTypeBmc, nil
	case pb.RotationCredentialType_ROTATION_HOST_UEFI:
		return exploredb.RotationTypeHostUefi, nil
	case pb.RotationCredentialType_ROTATION_DPU_UEFI:
		return exploredb.RotationTypeDpuUefi, nil
	case pb.RotationCredentialType_ROTATION_LOCKDOWN_IKM:
		return exploredb.RotationTypeLockdownIkm, nil
	case pb.RotationCredentialType_ROTATION_NVOS:
		return exploredb.RotationTypeNvos, nil
	case pb.RotationCredentialType_ROTATION_DPU_BMC_SERVICE:
		return exploredb.RotationTypeDpuBmcService, nil
	case pb.RotationCredentialType_ROTATION_CREDENTIAL_TYPE_UNSPECIFIED:
		// The proto3 zero value: rejected rather than defaulted.
		return "", invalidArg("credential_type must be set to a specific rotation family")
	}
	return "", notFound("rotation_credential_type", strconv.Itoa(int(credentialType)))
}

// versionedRotationKey is versioned_rotation_key (credential_rotation.rs:112).
func versionedRotationKey(rotationType exploredb.CredentialRotationType, version uint32) secrets.CredentialKey {
	switch rotationType {
	case exploredb.RotationTypeBmc:
		return secrets.BmcCredentials{CredentialType: secrets.SiteWideRootVersioned{Version: version}}
	case exploredb.RotationTypeHostUefi:
		return secrets.HostUefiSiteVersioned{Version: version}
	case exploredb.RotationTypeDpuUefi:
		return secrets.DpuUefiSiteVersioned{Version: version}
	case exploredb.RotationTypeLockdownIkm:
		return secrets.NicLockdownIkm{CredentialType: secrets.NicLockdownIkmSiteWide{Version: version}}
	case exploredb.RotationTypeNvos:
		return secrets.SwitchNvosSiteAdminForVersion(version)
	}
	// RotationType::DpuBmcService
	return secrets.BmcCredentials{CredentialType: secrets.SiteWideDpuBmcServiceVersioned{Version: version}}
}

// rotationTypeDebug is the `{rotation_type:?}` name of
// db::credential_rotation::CredentialRotationType.
func rotationTypeDebug(rotationType exploredb.CredentialRotationType) string {
	switch rotationType {
	case exploredb.RotationTypeBmc:
		return "Bmc"
	case exploredb.RotationTypeHostUefi:
		return "HostUefi"
	case exploredb.RotationTypeDpuUefi:
		return "DpuUefi"
	case exploredb.RotationTypeLockdownIkm:
		return "LockdownIkm"
	case exploredb.RotationTypeNvos:
		return "Nvos"
	}
	return "DpuBmcService"
}

// setNextTargetVersion is db::credential_rotation::set_next_target_version
// (credential_rotation.rs:724). staged is nil when no row matched
// expectedCurrent (RotationTargetNotCurrent).
func setNextTargetVersion(ctx context.Context, q querier, credentialType exploredb.CredentialRotationType, expectedCurrent int32, requestMeta string) (*exploredb.StagedRotation, error) {
	query := "UPDATE sitewide_credential_rotation " +
		"SET target_version = target_version + 1, " +
		"started_at = now(), " +
		"request_meta = $3 " +
		"WHERE credential_type = $1 AND target_version = $2 " +
		"RETURNING target_version, started_at"
	var out exploredb.StagedRotation
	err := q.QueryRowContext(ctx, query, string(credentialType), expectedCurrent, requestMeta).Scan(&out.TargetVersion, &out.StartedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out.StartedAt = out.StartedAt.UTC()
	return &out, nil
}

// nvosCredentialSourceGap is a row of nvos_credential_source_gaps.
type nvosCredentialSourceGap struct {
	switchID                     string
	bmcMacAddress                *nettype.MAC
	malformedExpectedCredentials bool
}

// nvosCredentialSourceGaps is
// db::credential_rotation::nvos_credential_source_gaps
// (credential_rotation.rs:785): live switches that cannot bootstrap from
// complete expected-switch credentials.
func nvosCredentialSourceGaps(ctx context.Context, q querier) ([]nvosCredentialSourceGap, error) {
	query := "SELECT s.id AS switch_id, s.bmc_mac_address, " +
		"es.nvos_username IS NOT NULL " +
		"OR es.nvos_password IS NOT NULL AS malformed_expected_credentials " +
		"FROM switches s " +
		"LEFT JOIN expected_switches es " +
		"ON es.bmc_mac_address = s.bmc_mac_address " +
		"WHERE s.deleted IS NULL " +
		"AND (NULLIF(es.nvos_username, '') IS NULL " +
		"OR NULLIF(es.nvos_password, '') IS NULL) " +
		"ORDER BY s.id"
	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []nvosCredentialSourceGap
	for rows.Next() {
		var gap nvosCredentialSourceGap
		var bmcMac sql.NullString
		if err := rows.Scan(&gap.switchID, &bmcMac, &gap.malformedExpectedCredentials); err != nil {
			return nil, err
		}
		if bmcMac.Valid {
			m, err := nettype.ParseMAC(bmcMac.String)
			if err != nil {
				return nil, fmt.Errorf("macaddr %q from database: %w", bmcMac.String, err)
			}
			gap.bmcMacAddress = &m
		}
		out = append(out, gap)
	}
	return out, rows.Err()
}

// requireNvosCredentialSources is require_nvos_credential_sources
// (credential_rotation.rs:297): rejects target publication when a live
// switch currently has no credential source.
func (s *Server) requireNvosCredentialSources(ctx context.Context, credentialManager secrets.CredentialManager) error {
	gaps, err := nvosCredentialSourceGaps(ctx, s.db)
	if err != nil {
		return dbErr(err)
	}

	var missing []string
	for _, gap := range gaps {
		if gap.bmcMacAddress == nil {
			missing = append(missing, gap.switchID+" (BMC MAC unavailable)")
			continue
		}
		bmcMac := *gap.bmcMacAddress
		if gap.malformedExpectedCredentials {
			missing = append(missing, bmcMac.String()+" (expected-switch NVOS credentials are partial or empty)")
			continue
		}
		creds, err := credentialManager.GetCredentials(ctx, secrets.SwitchNvosAdmin{BmcMacAddress: bmcMac})
		if err != nil {
			return internalf("failed to check current NVOS credential for %s: %v", bmcMac, err)
		}
		if creds == nil || creds.Username == "" || creds.Password == "" {
			missing = append(missing, bmcMac.String())
		}
	}

	if len(missing) == 0 {
		return nil
	}
	return failedPrecondition("NVOS rotation requires current credentials for all live switches; missing credential source for %s",
		strings.Join(missing, ", "))
}

// enqueueNvosRotationSwitches is enqueue_nvos_rotation_switches
// (credential_rotation.rs:350): db::switch::find_ids (api-db switch.rs:231)
// with the default filter excluding deleted switches, then queue_objects on
// the switch controller's queue.
func enqueueNvosRotationSwitches(ctx context.Context, tx *sql.Tx) (int, error) {
	switchIDs, err := scanStrings(tx.QueryContext(ctx, "SELECT DISTINCT s.id FROM switches s WHERE TRUE AND s.deleted IS NULL"))
	if err != nil {
		return 0, err
	}
	return statecontroller.QueueObjects(ctx, tx, switchQueuedObjectsTable, switchIDs)
}

// stageVersionedSecret is stage_versioned_secret (credential_rotation.rs:386):
// writes the rotate-TO secret at its versioned path and verifies the writer
// and effective readbacks. Where Core formats a secrets error with `{:?}`,
// this formats the Go error's text.
func stageVersionedSecret(ctx context.Context, credentialManager secrets.CredentialManager, versionedKey secrets.CredentialKey, newCredentials secrets.Credentials, operatorSuppliedPassword bool, nextVersion uint32) error {
	staged := newCredentials
	if createErr := credentialManager.CreateCredentials(ctx, versionedKey, newCredentials); createErr != nil {
		existing, err := credentialManager.GetCredentialsFromWriter(ctx, versionedKey)
		if err != nil || existing == nil {
			return internalf("failed to stage the rotate-to secret at version %d: %v", nextVersion, createErr)
		}
		if operatorSuppliedPassword && *existing != newCredentials {
			return concurrentModification("credential rotation",
				fmt.Sprintf("rotate-to version %d is already staged with a different password", nextVersion))
		}
		staged = *existing
	}

	persisted, err := credentialManager.GetCredentialsFromWriter(ctx, versionedKey)
	if err != nil {
		return internalf("failed to read back the rotate-to secret at version %d: %v", nextVersion, err)
	}
	if persisted == nil || *persisted != staged {
		return internalf("rotate-to secret readback did not match version %d", nextVersion)
	}

	effective, err := credentialManager.GetCredentials(ctx, versionedKey)
	if err != nil {
		return internalf("failed to read the effective rotate-to secret at version %d: %v", nextVersion, err)
	}
	if effective == nil || *effective != staged {
		return internalf("effective rotate-to secret readback did not match version %d", nextVersion)
	}
	return nil
}

// RotateCredential is rotate_credential (credential_rotation.rs:136): stores
// and publishes the next site-wide credential target. The versioned
// credential is created and read back before its database target is
// published. Existing targets advance through a version CAS; NVOS publishes
// version zero through a row-absence CAS when initialized for the first
// time.
func (s *Server) RotateCredential(ctx context.Context, req *pb.RotateCredentialRequest) (*pb.RotateCredentialResult, error) {
	initiator := initiatorIdentifiers(ctx)
	credentialType := req.GetCredentialType()
	rotationType, err := toRotationType(credentialType)
	if err != nil {
		return nil, err
	}

	deps := s.credentialRotation.Load()
	if deps == nil {
		deps = &CredentialRotationDeps{}
	}

	// Check if the backend supports NVOS password rotation.
	if rotationType == exploredb.RotationTypeNvos {
		if deps.ComponentManager == nil {
			return nil, failedPrecondition("NVOS rotation requires component manager to be configured")
		}
		if !deps.ComponentManager.SupportsPasswordRotation() {
			return nil, failedPrecondition("NVOS rotation requires a component-manager switch backend that supports password rotation")
		}
		if deps.Credentials == nil {
			return nil, internalf("credential manager is not configured")
		}
		if err := s.requireNvosCredentialSources(ctx, deps.Credentials); err != nil {
			return nil, err
		}
	}

	// Resolve the rotate-TO password: an operator-supplied password is
	// validated against the policy the generator guarantees; otherwise one
	// is generated.
	operatorSuppliedPassword := req.Password != nil
	var password string
	if req.Password != nil {
		if err := secrets.ValidatePasswordStrength(*req.Password); err != nil {
			return nil, invalidArg("%s", err.Error())
		}
		password = *req.Password
	} else {
		password = secrets.GeneratePassword()
	}
	// Site-wide credentials carry no username.
	newCredentials := secrets.NewCredentials("", password)

	// Existing targets advance by one. NVOS is initialized at version zero
	// only after that immutable secret has been stored and read back below.
	current, found, err := exploredb.CurrentTargetVersion(ctx, s.db, rotationType)
	if err != nil {
		return nil, dbErr(err)
	}
	var nextVersionI32 int32
	switch {
	case found:
		if current == math.MaxInt32 {
			return nil, internalf("rotation target version %d cannot be advanced", current)
		}
		nextVersionI32 = current + 1
	case rotationType == exploredb.RotationTypeNvos:
		nextVersionI32 = 0
	default:
		return nil, failedPrecondition("no site-wide rotation target exists for %s", rotationTypeDebug(rotationType))
	}
	if nextVersionI32 < 0 {
		return nil, internalf("rotation target version %d is not representable: out of range integral type conversion attempted", nextVersionI32)
	}
	nextVersion := uint32(nextVersionI32)

	versionedCredential := versionedRotationKey(rotationType, nextVersion)

	// Crash-safe ordering: write the immutable versioned rotate-TO secret
	// first, then publish the new target via CAS.
	if deps.Credentials == nil {
		return nil, internalf("credential manager is not configured")
	}
	if err := stageVersionedSecret(ctx, deps.Credentials, versionedCredential, newCredentials, operatorSuppliedPassword, nextVersion); err != nil {
		return nil, err
	}

	requestMeta, err := json.Marshal(rotationRequestMeta{Reason: req.Reason, Initiator: initiator})
	if err != nil {
		return nil, internalf("failed to serialize rotation request metadata: %v", err)
	}

	// Publish last. Existing rows use a version CAS; initial NVOS
	// publication uses row absence as its CAS.
	var staged *exploredb.StagedRotation
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		var err error
		if found {
			staged, err = setNextTargetVersion(ctx, tx, rotationType, current, string(requestMeta))
		} else {
			staged, err = exploredb.SetInitialTargetVersion(ctx, tx, rotationType, string(requestMeta))
		}
		if err != nil {
			return dbErr(err)
		}
		if staged == nil {
			return concurrentModification("credential rotation",
				fmt.Sprintf("the site-wide target for %s changed during this rotation", rotationTypeDebug(rotationType)))
		}
		if rotationType == exploredb.RotationTypeNvos {
			if _, err := enqueueNvosRotationSwitches(ctx, tx); err != nil {
				return dbErr(err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	if staged.TargetVersion < 0 {
		return nil, internalf("staged target version %d is not representable: out of range integral type conversion attempted", staged.TargetVersion)
	}
	return &pb.RotateCredentialResult{
		CredentialType: credentialType,
		TargetVersion:  uint32(staged.TargetVersion),
		StartedAt:      timestamppb.New(staged.StartedAt.Truncate(time.Microsecond)),
	}, nil
}
