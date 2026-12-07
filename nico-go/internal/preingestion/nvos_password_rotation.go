package preingestion

// Initial NVOS password rotation before switch ingestion and mTLS setup
// (crates/preingestion-manager/src/nvos_password_rotation.rs), behind the
// dependency check of rotate_switch_nvos_password in deps.go.
//
// The rotation itself is done by the component manager's NV switch backend.
// No backend is ported to nico-go: Core's only backend that supports
// password rotation is RMS (`rack_manager.RackManager/UpdateSwitchSystemPassword`
// and `/GetJobStatus` over gRPC). A server gives this manager a
// componentmanager.Manager only when it has one; without it the manager
// returns Core's "dependencies are unavailable" error.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/netip"

	"github.com/NVIDIA/infra-controller/nico-go/internal/componentmanager"
	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
)

// ComponentManager is preingestion-manager's `ComponentManager` struct
// (lib.rs): the component manager and the credential manager the NVOS
// rotation writes through.
type ComponentManager struct {
	// Manager is `component_manager`.
	Manager componentmanager.Manager
	// Credentials is `credential_manager`.
	Credentials secrets.CredentialManager
}

// componentManagerError is `PreingestionManagerError::from(ComponentManagerError)`.
func componentManagerError(err error) error {
	if err == nil {
		return nil
	}
	return &Error{Kind: ErrComponentManager, Message: err.Error(), Err: err}
}

// credentialsError is `PreingestionManagerError::from(SecretsError)`.
func credentialsError(err error) error {
	if err == nil {
		return nil
	}
	return &Error{Kind: ErrCredentials, Message: err.Error(), Err: err}
}

// rotateSwitchNvosPasswordWith is the part of rotate_switch_nvos_password
// after the dependency check.
func (m *Manager) rotateSwitchNvosPasswordWith(ctx context.Context, dependencies *ComponentManager, endpoint *explorermodel.ExploredEndpoint, bmcMac nettype.MAC, state explorermodel.NvosPasswordRotationState) error {
	if !dependencies.Manager.SupportsPasswordRotation() {
		return internalError("NVOS password rotation is not supported by the configured backend")
	}

	switch {
	case state.Kind == explorermodel.NvosRotationCheck:
		return m.claimNvosPasswordRotation(ctx, endpoint.Address, bmcMac)

	case state.JobID == nil:
		results, err := componentmanager.ResolvePreIngestionSwitchEndpoints(ctx, m.db, dependencies.Credentials, []nettype.MAC{bmcMac})
		if err != nil {
			return componentManagerError(err)
		}
		if len(results) == 0 {
			return internalError(fmt.Sprintf("Switch endpoint resolution returned no result for BMC %s", bmcMac))
		}
		result := results[len(results)-1]
		if result.Err != nil {
			return componentManagerError(result.Err)
		}
		switchEndpoint := result.Endpoint
		target, err := getTargetCredentials(ctx, dependencies, state.TargetVersion, switchEndpoint.NvosCredentials)
		if err != nil {
			return err
		}
		// The target was persisted in Check. Retry this exact version if
		// dispatch or saving its returned job ID is interrupted.
		jobID, err := dependencies.Manager.EnsureSwitchPasswordRotation(ctx, switchEndpoint, target.Password)
		if err != nil {
			return componentManagerError(err)
		}
		if jobID == "" {
			return internalError("NVOS password submission returned an empty job ID")
		}
		return m.setNvosRotationState(ctx, endpoint.Address, state.TargetVersion, &jobID)
	}

	status, err := dependencies.Manager.GetSwitchPasswordRotationJobStatus(ctx, *state.JobID)
	if err != nil {
		return componentManagerError(err)
	}
	switch status {
	case componentmanager.PasswordRotationPending:
		return nil
	case componentmanager.PasswordRotationCompleted:
		return m.completeNvosPasswordRotation(ctx, endpoint.Address, bmcMac, state.TargetVersion, dependencies)
	}
	// Failed, NotFound, Unknown
	slog.Info("Retrying captured NVOS password target", "bmc_mac", bmcMac.String(), "status", status.String())
	return m.setNvosRotationState(ctx, endpoint.Address, state.TargetVersion, nil)
}

// completeNvosPasswordRotation is complete_nvos_password_rotation.
func (m *Manager) completeNvosPasswordRotation(ctx context.Context, address netip.Addr, bmcMac nettype.MAC, targetVersion uint32, dependencies *ComponentManager) error {
	key := secrets.SwitchNvosAdmin{BmcMacAddress: bmcMac}
	// get_current_nvos_credentials: the expected-switch credentials until a
	// per-switch credential has been stored.
	current, err := componentmanager.ResolveCredentials(ctx, m.db, dependencies.Credentials, componentmanager.RackComponentSwitchNvos, bmcMac)
	if err != nil {
		return componentManagerError(err)
	}
	target, err := getTargetCredentials(ctx, dependencies, targetVersion, current)
	if err != nil {
		return err
	}
	if err := persistNvosCredentials(ctx, dependencies, key, target); err != nil {
		return err
	}
	if targetVersion > math.MaxInt32 {
		return internalError("NVOS target version exceeds database range")
	}
	// record_nvos_password_rotation_succeeded
	return m.withTxn(ctx, func(tx *sql.Tx) error {
		if err := exploredb.RecordNvosPreingestionRotationSucceeded(ctx, tx, bmcMac, int32(targetVersion)); err != nil {
			return err
		}
		return exploredb.SetPreingestionForAddresses(ctx, tx, []netip.Addr{address},
			explorermodel.PreingestionState{State: explorermodel.PreingestionCheckFirmware})
	})
}

// setNvosRotationState is set_nvos_rotation_state.
func (m *Manager) setNvosRotationState(ctx context.Context, address netip.Addr, targetVersion uint32, jobID *string) error {
	return m.withTxn(ctx, func(tx *sql.Tx) error {
		return exploredb.SetPreingestionForAddresses(ctx, tx, []netip.Addr{address}, explorermodel.PreingestionState{
			State: explorermodel.PreingestionNvosPasswordRotation,
			RotationState: explorermodel.NvosPasswordRotationState{
				Kind: explorermodel.NvosRotationRotate, TargetVersion: targetVersion, JobID: jobID},
		})
	})
}

// machineInterfaceByMacQuery is db::machine_interface::find_by_mac_address:
// `machine_interface_snapshot_query!()` filtered on the MAC column.
const machineInterfaceByMacQuery = `
    SELECT
        mi.id, mi.attached_dpu_machine_id, mi.machine_id, mi.segment_id,
        mi.domain_id, mi.hostname, mi.interface_type, mi.mac_address, mi.boot_interface_id,
        mi.primary_interface, mi.created, mi.last_dhcp, mi.power_shelf_id, mi.switch_id,
        mi.association_type,
        COALESCE(addresses_agg.json, '[]'::json) AS addresses,
        COALESCE(vendors_agg.json, '[]'::json) AS vendors,
        ns.network_segment_type
    FROM machine_interfaces mi
    JOIN network_segments ns ON ns.id = mi.segment_id
    LEFT JOIN LATERAL (
        SELECT a.interface_id,
            json_agg(a.address) AS json
        FROM machine_interface_addresses a
        WHERE a.interface_id = mi.id
        GROUP BY a.interface_id
    ) AS addresses_agg ON true
    LEFT JOIN LATERAL (
        SELECT d.machine_interface_id,
            json_agg(d.vendor_string) AS json
        FROM dhcp_entries d
        WHERE d.machine_interface_id = mi.id
        GROUP BY d.machine_interface_id
    ) AS vendors_agg ON true WHERE mi.mac_address=$1`

// findInterfaceAddressesByMacForUpdate is
// db::machine_interface::find_by_mac_address_for_update
// (machine_interface.rs:535), returning the addresses of the locked
// interfaces (the part of the snapshots claim_nvos_password_rotation reads).
func findInterfaceAddressesByMacForUpdate(ctx context.Context, tx *sql.Tx, mac nettype.MAC) ([]netip.Addr, error) {
	const lockQuery = "SELECT id FROM machine_interfaces WHERE mac_address = $1 ORDER BY id FOR UPDATE"
	locked, err := tx.QueryContext(ctx, lockQuery, mac.HW())
	if err != nil {
		return nil, &exploredb.QueryError{Query: lockQuery, Err: err}
	}
	for locked.Next() {
	}
	if err := errors.Join(locked.Err(), locked.Close()); err != nil {
		return nil, &exploredb.QueryError{Query: lockQuery, Err: err}
	}

	rows, err := tx.QueryContext(ctx, machineInterfaceByMacQuery, mac.HW())
	if err != nil {
		return nil, &exploredb.QueryError{Query: machineInterfaceByMacQuery, Err: err}
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, &exploredb.QueryError{Query: machineInterfaceByMacQuery, Err: err}
	}
	var out []netip.Addr
	for rows.Next() {
		values := make([]sql.RawBytes, len(columns))
		dest := make([]any, len(columns))
		for i := range values {
			dest[i] = &values[i]
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, &exploredb.QueryError{Query: machineInterfaceByMacQuery, Err: err}
		}
		for i, name := range columns {
			if name != "addresses" {
				continue
			}
			var addresses []string
			if err := json.Unmarshal(values[i], &addresses); err != nil {
				return nil, &exploredb.QueryError{Query: machineInterfaceByMacQuery, Err: err}
			}
			for _, text := range addresses {
				// json_agg of an inet prints a host address without its
				// prefix length; tolerate one.
				prefix, err := netip.ParsePrefix(text)
				if err == nil {
					out = append(out, prefix.Addr())
					continue
				}
				addr, err := netip.ParseAddr(text)
				if err != nil {
					return nil, &exploredb.QueryError{Query: machineInterfaceByMacQuery, Err: err}
				}
				out = append(out, addr)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, &exploredb.QueryError{Query: machineInterfaceByMacQuery, Err: err}
	}
	return out, nil
}

// nvosDeviceCurrentVersion is the `current_version` of
// db::credential_rotation::device_rotation_operation_state
// (credential_rotation.rs:1032) for the NVOS type; nil when there is no row
// or no confirmed version.
func nvosDeviceCurrentVersion(ctx context.Context, q exploredb.Querier, deviceMac nettype.MAC) (*int32, error) {
	const query = "SELECT current_version, " +
		"rotating_to_version, " +
		"rotate_job_id, " +
		"rotate_attempts, " +
		"rotate_last_attempt_at, " +
		"rotate_last_error_redacted " +
		"FROM device_credential_rotation " +
		"WHERE credential_type = $1 AND device_mac = $2"
	var (
		current, rotating sql.NullInt32
		jobID, lastError  sql.NullString
		attempts          int32
		lastAttempt       sql.NullTime
	)
	err := q.QueryRowContext(ctx, query, string(exploredb.RotationTypeNvos), deviceMac.HW()).Scan(
		&current, &rotating, &jobID, &attempts, &lastAttempt, &lastError)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, &exploredb.QueryError{Query: query, Err: err}
	}
	if !current.Valid {
		return nil, nil
	}
	return &current.Int32, nil
}

func isNvosRotation(state explorermodel.PreingestionState, kind explorermodel.NvosPasswordRotationKind) bool {
	return state.State == explorermodel.PreingestionNvosPasswordRotation && state.RotationState.Kind == kind
}

// claimNvosPasswordRotation is claim_nvos_password_rotation: claim the
// rotation under the common interface lock, respecting aliases excluded
// from the current iteration by an exploration error or refresh wait.
func (m *Manager) claimNvosPasswordRotation(ctx context.Context, address netip.Addr, bmcMac nettype.MAC) error {
	return m.withTxn(ctx, func(tx *sql.Tx) error {
		addresses, err := findInterfaceAddressesByMacForUpdate(ctx, tx, bmcMac)
		if err != nil {
			return err
		}
		// Read aliases before the version: completion atomically publishes
		// the version and removes the Rotate owner, so a claimant sees at
		// least one.
		aliases, err := exploredb.FindByIPs(ctx, tx, addresses)
		if err != nil {
			return err
		}
		claimable := false
		for _, alias := range aliases {
			if alias.Address == address && isNvosRotation(alias.PreingestionState, explorermodel.NvosRotationCheck) {
				claimable = true
			}
		}
		if !claimable {
			// A stale Check must not overwrite a claim or a later state.
			return nil
		}

		currentVersion, err := nvosDeviceCurrentVersion(ctx, tx, bmcMac)
		if err != nil {
			return err
		}
		if currentVersion != nil {
			slog.Info("NVOS password already has a confirmed site version; continuing to firmware checks",
				"bmc_mac", bmcMac.String(), "bmc_ip_address", address, "current_version", *currentVersion)
			return exploredb.SetPreingestionForAddresses(ctx, tx, []netip.Addr{address},
				explorermodel.PreingestionState{State: explorermodel.PreingestionCheckFirmware})
		}

		for _, alias := range aliases {
			if isNvosRotation(alias.PreingestionState, explorermodel.NvosRotationRotate) {
				slog.Info("Waiting for the NVOS password rotation owner",
					"bmc_mac", bmcMac.String(), "bmc_ip_address", address, "owner_ip_address", alias.Address)
				return nil
			}
		}
		targetVersion, found, err := exploredb.CurrentTargetVersion(ctx, tx, exploredb.RotationTypeNvos)
		if err != nil {
			return err
		}
		if !found {
			return internalError(fmt.Sprintf("NVOS site password target is missing during preingestion for BMC %s", bmcMac))
		}
		if targetVersion < 0 {
			return internalError("NVOS target version is negative")
		}

		// Capture the target with the claim; Rotate validates credentials
		// before dispatch.
		return exploredb.SetPreingestionForAddresses(ctx, tx, []netip.Addr{address}, explorermodel.PreingestionState{
			State: explorermodel.PreingestionNvosPasswordRotation,
			RotationState: explorermodel.NvosPasswordRotationState{
				Kind: explorermodel.NvosRotationRotate, TargetVersion: uint32(targetVersion)},
		})
	})
}

// getTargetCredentials is get_target_credentials: the captured site
// password with the switch's username.
func getTargetCredentials(ctx context.Context, dependencies *ComponentManager, targetVersion uint32, current secrets.Credentials) (secrets.Credentials, error) {
	if current.Username == "" || current.Password == "" {
		return secrets.Credentials{}, internalError("current NVOS username and password must both be nonempty")
	}
	target, err := dependencies.Credentials.GetCredentialsFromWriter(ctx, secrets.SwitchNvosSiteAdminForVersion(targetVersion))
	if err != nil {
		return secrets.Credentials{}, credentialsError(err)
	}
	if target == nil {
		return secrets.Credentials{}, internalError(fmt.Sprintf("NVOS target credential version %d is missing", targetVersion))
	}
	if target.Password == "" {
		return secrets.Credentials{}, internalError("NVOS target password must not be empty")
	}
	return secrets.NewCredentials(current.Username, target.Password), nil
}

// persistNvosCredentials is persist_credentials.
func persistNvosCredentials(ctx context.Context, dependencies *ComponentManager, key secrets.CredentialKey, credentials secrets.Credentials) error {
	if err := dependencies.Credentials.SetCredentials(ctx, key, credentials); err != nil {
		return credentialsError(err)
	}
	fromWriter, err := dependencies.Credentials.GetCredentialsFromWriter(ctx, key)
	if err != nil {
		return credentialsError(err)
	}
	if fromWriter != nil && *fromWriter == credentials {
		effective, err := dependencies.Credentials.GetCredentials(ctx, key)
		if err != nil {
			return credentialsError(err)
		}
		if effective != nil && *effective == credentials {
			return nil
		}
	}
	return internalError("Stored NVOS credential does not match the configured writer and effective reader")
}
