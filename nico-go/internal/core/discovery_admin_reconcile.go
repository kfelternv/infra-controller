package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

// Admin address reconciliation for a host: the port of
// crates/api-db/src/machine_interface.rs:3311-4248
// (reconcile_admin_addresses_after_commit and everything under it), of
// machine::get_network_config / try_update_network_config
// (crates/api-db/src/machine.rs:4684, :2275, :2380) and of
// explored_endpoints::request_exploration_for_machine
// (crates/api-db/src/explored_endpoints.rs:810).
//
// Errors are Core's DatabaseError as the rest of this package carries it: one
// of the variants of dhcp_model.go, adminrecNetworkConfigVersionChangedError,
// a gRPC status built by internalf (DatabaseError::Internal) or the raw SQL
// error. coreStatus maps them.

const (
	adminrecReconcileAttempts        = 3                     // RECONCILE_ATTEMPTS
	adminrecRetryDelay               = 50 * time.Millisecond // RETRY_DELAY
	adminrecNetworkConfigBumpAttempt = 3                     // NETWORK_CONFIG_BUMP_ATTEMPTS
)

// sqlx names savepoints after the nesting depth. The locked pass runs one
// level under the caller's BEGIN, and its allocation one level under that.
const (
	adminrecRepairSavepointBegin    = "SAVEPOINT _sqlx_savepoint_1"
	adminrecRepairSavepointRelease  = "RELEASE SAVEPOINT _sqlx_savepoint_1"
	adminrecRepairSavepointRollback = "ROLLBACK TO SAVEPOINT _sqlx_savepoint_1"
	adminrecAllocSavepointBegin     = "SAVEPOINT _sqlx_savepoint_2"
	adminrecAllocSavepointRelease   = "RELEASE SAVEPOINT _sqlx_savepoint_2"
	adminrecAllocSavepointRollback  = "ROLLBACK TO SAVEPOINT _sqlx_savepoint_2"
)

// adminrecNetworkConfigVersionChangedError is
// DatabaseError::NetworkConfigVersionChanged (crates/api-db/src/lib.rs:485).
type adminrecNetworkConfigVersionChangedError struct {
	machineID string
	attempts  int
}

func (e *adminrecNetworkConfigVersionChangedError) Error() string {
	return fmt.Sprintf("network configuration version of machine %s changed under the repair after %d attempts", e.machineID, e.attempts)
}

// adminrecInterface is AdminInterfaceForReconcile (:70).
type adminrecInterface struct {
	ID        string
	SegmentID string
	Hostname  string
	DomainID  *string
	Primary   bool
	DpuBacked bool // is_dpu_backed_host_link
	MAC       mac
	Addresses []addressWithType
}

// adminrecOutcome is AdminReconcile (:3326).
type adminrecOutcome struct {
	noAdminInterfaces   bool
	activeConfigChanged bool
}

// reconcileAdminAddressesAfterCommit is machine_interface::reconcile_admin_addresses_after_commit (:3383).
// It returns whether the externally visible active admin config changed. The error is the raw
// (not yet gRPC-mapped) error, as Core's DatabaseError; the caller only logs/counts it.
func (s *Server) reconcileAdminAddressesAfterCommit(ctx context.Context, hostMachineID string) (bool, error) {
	changed, err := s.adminrecInOwnTransaction(ctx, hostMachineID)
	for retry := 1; retry < adminrecReconcileAttempts; retry++ {
		if err == nil || !adminrecIsTransientFailure(err) {
			break
		}
		// tokio::time::sleep(RETRY_DELAY * retry)
		time.Sleep(adminrecRetryDelay * time.Duration(retry))
		changed, err = s.adminrecInOwnTransaction(ctx, hostMachineID)
	}
	if err != nil && adminrecIsTransientFailure(err) {
		if explorationErr := s.adminrecRequestHostExploration(ctx, hostMachineID); explorationErr != nil {
			slog.Warn("could not request exploration of the host after its admin address reconcile failed",
				"host_machine_id", hostMachineID, "error", explorationErr)
		}
	}
	return changed, err
}

// adminrecIsTransientFailure is is_transient_reconcile_failure (:3420) with
// DatabaseError::is_retryable_transaction_error (lib.rs:379, :562): TryAgain,
// NetworkConfigVersionChanged, or a Postgres deadlock (40P01) or
// serialization failure (40001).
func adminrecIsTransientFailure(err error) bool {
	var changed *adminrecNetworkConfigVersionChangedError
	if errors.Is(err, errTryAgain) || errors.As(err, &changed) {
		return true
	}
	var pg *pgconn.PgError
	return errors.As(err, &pg) && (pg.Code == "40P01" || pg.Code == "40001")
}

// adminrecRequestHostExploration is request_host_exploration (:3429) with
// explored_endpoints::request_exploration_for_machine.
func (s *Server) adminrecRequestHostExploration(ctx context.Context, hostMachineID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE explored_endpoints SET exploration_requested = true "+
		"WHERE address IN ("+
		"SELECT mia.address FROM machine_interfaces mi "+
		"JOIN machine_interface_addresses mia ON mia.interface_id = mi.id "+
		"WHERE mi.interface_type = 'Bmc' AND mi.machine_id = $1)", hostMachineID); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// adminrecInOwnTransaction is reconcile_admin_addresses_in_own_transaction
// (:3458).
func (s *Server) adminrecInOwnTransaction(ctx context.Context, hostMachineID string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	changed, err := s.adminrecReconcileAndNetworkConfig(ctx, tx, hostMachineID)
	if err != nil {
		_ = tx.Rollback()
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return changed, nil
}

// adminrecReconcileAndNetworkConfig is
// reconcile_admin_addresses_and_network_config (:3484).
func (s *Server) adminrecReconcileAndNetworkConfig(ctx context.Context, tx *sql.Tx, hostMachineID string) (bool, error) {
	outcome, err := s.adminrecReconcile(ctx, tx, hostMachineID)
	if err != nil {
		return false, err
	}
	if outcome.noAdminInterfaces {
		slog.Warn("host has no admin interfaces to reconcile", "host_machine_id", hostMachineID)
		return false, nil
	}
	if outcome.activeConfigChanged {
		if err := adminrecBumpNetworkConfigVersion(ctx, tx, hostMachineID); err != nil {
			return false, err
		}
	}
	return outcome.activeConfigChanged, nil
}

// adminrecReconcileForHost is reconcile_admin_addresses_for_host (:3311), for
// callers that reconcile inside their own transaction. See the lock order
// note in Core: the transaction must not already hold interface, address or
// machine row locks, unless it took the admin segment locks first.
func (s *Server) adminrecReconcileForHost(ctx context.Context, tx *sql.Tx, hostMachineID string) (bool, error) {
	outcome, err := s.adminrecReconcile(ctx, tx, hostMachineID)
	if err != nil {
		return false, err
	}
	return !outcome.noAdminInterfaces && outcome.activeConfigChanged, nil
}

// adminrecReconcile is reconcile_admin_addresses (:3334): the unlocked pass.
func (s *Server) adminrecReconcile(ctx context.Context, tx *sql.Tx, hostMachineID string) (adminrecOutcome, error) {
	interfaces, err := adminrecFindHostAdminInterfaces(ctx, tx, hostMachineID)
	if err != nil {
		return adminrecOutcome{}, err
	}
	if len(interfaces) == 0 {
		return adminrecOutcome{noAdminInterfaces: true}, nil
	}
	if !adminrecHasDpuBackedHostLink(interfaces) {
		return adminrecOutcome{}, nil
	}
	segments, err := adminrecLoadAdminSegments(ctx, tx)
	if err != nil {
		return adminrecOutcome{}, err
	}
	needRepair, err := s.adminrecAddressesNeedRepair(ctx, tx, hostMachineID, adminrecSegmentsByID(segments), interfaces)
	if err != nil {
		return adminrecOutcome{}, err
	}
	if !needRepair {
		return adminrecOutcome{}, nil
	}
	return s.adminrecRepairForHost(ctx, tx, hostMachineID)
}

// --- network config version (machine.rs) -------------------------------------

// adminrecBumpNetworkConfigVersion is bump_network_config_version (:3516).
func adminrecBumpNetworkConfigVersion(ctx context.Context, tx *sql.Tx, hostMachineID string) error {
	for attempt := 0; attempt < adminrecNetworkConfigBumpAttempt; attempt++ {
		config, version, err := adminrecGetNetworkConfig(ctx, tx, hostMachineID)
		if err != nil {
			return err
		}
		applied, err := adminrecTryUpdateNetworkConfig(ctx, tx, hostMachineID, version, config)
		if err != nil {
			return err
		}
		if applied {
			return nil
		}
	}
	return &adminrecNetworkConfigVersionChangedError{machineID: hostMachineID, attempts: adminrecNetworkConfigBumpAttempt}
}

// adminrecGetNetworkConfig is machine::get_network_config (machine.rs:4684).
// A missing machine is sqlx RowNotFound (sql.ErrNoRows here).
func adminrecGetNetworkConfig(ctx context.Context, q querier, machineID string) (machinemodel.ManagedHostNetworkConfig, configversion.ConfigVersion, error) {
	var (
		raw     []byte
		config  machinemodel.ManagedHostNetworkConfig
		version configversion.ConfigVersion
	)
	if err := q.QueryRowContext(ctx, "SELECT network_config, network_config_version FROM machines WHERE id=$1", machineID).Scan(&raw, &version); err != nil {
		return config, version, err
	}
	if err := config.UnmarshalJSON(raw); err != nil {
		return config, version, err
	}
	return config, version, nil
}

// adminrecLockGroupSQL and adminrecUpdateGroupSQL are LOCK_GROUP and
// UPDATE_GROUP of try_update_network_config_inner (machine.rs:2418).
const (
	adminrecLockGroupSQL = `
                WITH locked_group AS MATERIALIZED (
                    SELECT m.id
                    FROM machines AS m
                    WHERE m.id != $2
                      AND m.id IN (SELECT id FROM machine_group_member_ids($2))
                    ORDER BY m.id COLLATE "C"
                    FOR NO KEY UPDATE OF m
            `
	adminrecUpdateGroupSQL = `
                )
                UPDATE machines AS m
                SET network_config_version = $1
                FROM locked_group AS g
                WHERE m.id = g.id
            `
)

// adminrecTryUpdateNetworkConfig is machine::try_update_network_config
// (machine.rs:2275): try_update_network_config_inner (:2380) with
// reject_force_deletion false and no expected created time. It returns
// whether the write applied (ConditionalWrite::Applied).
func adminrecTryUpdateNetworkConfig(ctx context.Context, tx *sql.Tx, machineID string, expectedVersion configversion.ConfigVersion,
	newState machinemodel.ManagedHostNetworkConfig) (bool, error) {
	nextVersion := expectedVersion.Increment()
	stateJSON, err := machinemodel.Marshal(newState)
	if err != nil {
		return false, err
	}
	forceDeletionJSON, err := machinemodel.Marshal(machinemodel.ManagedHostStateForceDeletion{})
	if err != nil {
		return false, err
	}
	// Fence Admin-to-Tenant changes at the Machine row because force-delete intent need not change its version.
	fence := machineIDType(machineID) == 'h' && newState.UseAdminNetwork != nil && !*newState.UseAdminNetwork

	var id string
	err = tx.QueryRowContext(ctx, `UPDATE machines SET network_config_version=$1, network_config=$2::json
            WHERE id=$3 AND network_config_version=$4
              AND (NOT $5 OR controller_state != $6::jsonb)
              AND ($7::timestamptz IS NULL OR created = $7)
              AND (NOT $8 OR force_delete_requires_admin_ack IS NULL
                   OR network_config->'use_admin_network' = 'false'::jsonb)
            RETURNING id`,
		nextVersion, string(stateJSON), machineID, expectedVersion, false, string(forceDeletionJSON), nil, fence).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	// Lock exactly the rows this statement updates, in a shared order.
	groupQuery := adminrecLockGroupSQL + adminrecUpdateGroupSQL
	if machineIDType(machineID) == 'd' {
		groupQuery = adminrecLockGroupSQL + " NOWAIT" + adminrecUpdateGroupSQL
	}
	if _, err := tx.ExecContext(ctx, groupQuery, nextVersion, machineID); err != nil {
		return false, err
	}
	return true, nil
}

// --- deciding what to repair -------------------------------------------------

// adminrecPrimary is PrimaryAdminInterface (:3858). index is -1 and segment
// nil for NotDpuBacked; broken carries the error of Broken.
type adminrecPrimary struct {
	index   int
	segment *netSegment
	broken  error
}

func (p adminrecPrimary) dpuBacked() bool { return p.broken == nil && p.segment != nil }

// adminrecPrimaryAdminInterface is primary_admin_interface (:3874).
func adminrecPrimaryAdminInterface(ctx context.Context, q querier, hostMachineID string, segmentsByID map[string]*netSegment,
	interfaces []adminrecInterface) (adminrecPrimary, error) {
	index := -1
	for i := range interfaces {
		if interfaces[i].Primary {
			index = i
			break
		}
	}
	if index < 0 {
		// machine_has_primary_interface (:362)
		var exists bool
		if err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM machine_interfaces WHERE machine_id=$1 AND primary_interface=true)",
			hostMachineID).Scan(&exists); err != nil {
			return adminrecPrimary{}, err
		}
		if exists {
			return adminrecPrimary{index: -1}, nil
		}
		return adminrecPrimary{index: -1, broken: internalf("Host %s has DPU-backed admin interfaces but no primary admin interface", hostMachineID)}, nil
	}
	if !interfaces[index].DpuBacked {
		return adminrecPrimary{index: -1}, nil
	}
	segment, ok := segmentsByID[interfaces[index].SegmentID]
	if !ok {
		return adminrecPrimary{index: -1, broken: internalf("Primary admin segment %s was not loaded for host %s",
			interfaces[index].SegmentID, hostMachineID)}, nil
	}
	return adminrecPrimary{index: index, segment: segment}, nil
}

func adminrecHasDpuBackedHostLink(interfaces []adminrecInterface) bool {
	for i := range interfaces {
		if interfaces[i].DpuBacked {
			return true
		}
	}
	return false
}

// adminrecIsDormantLink is is_dormant_link (:3913): a DPU-backed host link
// that is not the host's primary interface.
func adminrecIsDormantLink(i *adminrecInterface) bool { return i.DpuBacked && !i.Primary }

func adminrecHasDhcpAddress(i *adminrecInterface) bool {
	for _, a := range i.Addresses {
		if a.AllocationType == "dhcp" {
			return true
		}
	}
	return false
}

func adminrecAddressesOf(i *adminrecInterface) []netip.Addr {
	out := make([]netip.Addr, len(i.Addresses))
	for k, a := range i.Addresses {
		out[k] = a.Address
	}
	return out
}

// adminrecFamiliesMissingOnPrimary is families_missing_on_primary (:3941):
// address families the segment serves that primary holds no address for.
func adminrecFamiliesMissingOnPrimary(primary *adminrecInterface, segment *netSegment) []int32 {
	var missing []int32
	for _, family := range []int32{4, 6} {
		served := false
		for _, p := range segment.Prefixes {
			if addrFamily(p.Prefix.Addr()) == family {
				served = true
				break
			}
		}
		if !served {
			continue
		}
		held := false
		for _, a := range primary.Addresses {
			if addrFamily(a.Address) == family {
				held = true
				break
			}
		}
		if !held {
			missing = append(missing, family)
		}
	}
	return missing
}

func adminrecSameDomain(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// adminrecDormantNamingIsStale is dormant_naming_is_stale (:3962).
func adminrecDormantNamingIsStale(i *adminrecInterface, hostname string) bool {
	return i.DomainID != nil || i.Hostname != hostname
}

// adminrecPrimaryNamingIsStale is primary_naming_is_stale (:3967).
func adminrecPrimaryNamingIsStale(primary *adminrecInterface, segment *netSegment, activeHostname string) bool {
	return primary.Hostname != activeHostname || !adminrecSameDomain(primary.DomainID, segment.SubdomainID)
}

// adminrecDormantHostname is host_naming::hostname_for / preview_hostname_for
// on dormant_naming_context (:3815), and adminrecActiveHostname the same on
// active_naming_context (:3837). Under the ip_address strategy, the only one
// ported (hostnameFor), the name and its preview are the same pure function
// of the MAC and the addresses; hostnameFor answers Unimplemented for the
// other strategies.
func (s *Server) adminrecDormantHostname(i *adminrecInterface) (string, error) {
	return s.hostnameFor(i.MAC, nil)
}

func (s *Server) adminrecActiveHostname(primary *adminrecInterface) (string, error) {
	return s.hostnameFor(primary.MAC, adminrecAddressesOf(primary))
}

// adminrecAddressesNeedRepair is admin_addresses_need_repair (:3545).
func (s *Server) adminrecAddressesNeedRepair(ctx context.Context, q querier, hostMachineID string, segmentsByID map[string]*netSegment,
	interfaces []adminrecInterface) (bool, error) {
	primary, err := adminrecPrimaryAdminInterface(ctx, q, hostMachineID, segmentsByID, interfaces)
	if err != nil {
		return false, err
	}
	if primary.broken != nil {
		return true, nil
	}
	if primary.dpuBacked() {
		p := &interfaces[primary.index]
		if len(adminrecFamiliesMissingOnPrimary(p, primary.segment)) > 0 || len(p.Addresses) == 0 {
			return true, nil
		}
	}
	for i := range interfaces {
		if adminrecIsDormantLink(&interfaces[i]) && adminrecHasDhcpAddress(&interfaces[i]) {
			return true, nil
		}
	}
	for i := range interfaces {
		link := &interfaces[i]
		if !adminrecIsDormantLink(link) || len(link.Addresses) != 0 {
			continue
		}
		hostname, err := s.adminrecDormantHostname(link)
		if err != nil {
			return false, err
		}
		if adminrecDormantNamingIsStale(link, hostname) {
			return true, nil
		}
	}
	if primary.dpuBacked() {
		p := &interfaces[primary.index]
		activeHostname, err := s.adminrecActiveHostname(p)
		if err != nil {
			return false, err
		}
		if adminrecPrimaryNamingIsStale(p, primary.segment, activeHostname) {
			return true, nil
		}
	}
	return false, nil
}

// --- the locked pass ---------------------------------------------------------

// adminrecRepairForHost is repair_admin_addresses_for_host (:3605). It runs
// in a nested transaction (a savepoint); an error leaves through the
// savepoint rollback sqlx queues when the nested transaction is dropped.
func (s *Server) adminrecRepairForHost(ctx context.Context, tx *sql.Tx, hostMachineID string) (adminrecOutcome, error) {
	if err := execOnly(ctx, tx, adminrecRepairSavepointBegin); err != nil {
		return adminrecOutcome{}, err
	}
	outcome, err := s.adminrecRepairLocked(ctx, tx, hostMachineID)
	if err != nil {
		_ = execOnly(ctx, tx, adminrecRepairSavepointRollback)
		return adminrecOutcome{}, err
	}
	if err := execOnly(ctx, tx, adminrecRepairSavepointRelease); err != nil {
		return adminrecOutcome{}, err
	}
	return outcome, nil
}

func (s *Server) adminrecRepairLocked(ctx context.Context, tx *sql.Tx, hostMachineID string) (adminrecOutcome, error) {
	// Lock all admin segments up front, in the allocators' mode and order:
	// segment advisory lock first, then machine interface/address row locks.
	segments, err := adminrecLoadAndLockAllAdminSegments(ctx, tx)
	if err != nil {
		return adminrecOutcome{}, err
	}
	segmentsByID := adminrecSegmentsByID(segments)

	// Lock the interface rows, then their address rows. The rows are read
	// again below once every lock is held.
	locked, err := adminrecFindHostAdminInterfacesForUpdate(ctx, tx, hostMachineID)
	if err != nil {
		return adminrecOutcome{}, err
	}
	interfaceIDs := make([]string, len(locked))
	for i := range locked {
		interfaceIDs[i] = locked[i].ID
	}
	if err := adminrecLockInterfaceAddresses(ctx, tx, interfaceIDs); err != nil {
		return adminrecOutcome{}, err
	}

	interfaces, err := adminrecFindHostAdminInterfaces(ctx, tx, hostMachineID)
	if err != nil {
		return adminrecOutcome{}, err
	}
	if len(interfaces) == 0 {
		return adminrecOutcome{noAdminInterfaces: true}, nil
	}
	if !adminrecHasDpuBackedHostLink(interfaces) {
		return adminrecOutcome{}, nil
	}
	needRepair, err := s.adminrecAddressesNeedRepair(ctx, tx, hostMachineID, segmentsByID, interfaces)
	if err != nil {
		return adminrecOutcome{}, err
	}
	if !needRepair {
		return adminrecOutcome{}, nil
	}

	primary, err := adminrecPrimaryAdminInterface(ctx, tx, hostMachineID, segmentsByID, interfaces)
	if err != nil {
		return adminrecOutcome{}, err
	}
	if primary.broken != nil {
		return adminrecOutcome{}, primary.broken
	}

	activeConfigChanged := false

	if primary.dpuBacked() {
		// Repair the active interface first. If a dormant DPU-backed interface already owns a
		// same-segment DHCP address, move it so the host keeps its current admin IP across
		// primary-DPU changes. If there is no reusable address, allocate only the missing family.
		p := &interfaces[primary.index]
		for _, family := range adminrecFamiliesMissingOnPrimary(p, primary.segment) {
			if donorIndex, donorAddress, ok := adminrecFindReusableDhcpAddress(interfaces, primary.index, family); ok {
				donor := &interfaces[donorIndex]
				if err := adminrecMoveDhcpAddressToInterface(ctx, tx, p.ID, donor.ID, donorAddress.Address); err != nil {
					return adminrecOutcome{}, err
				}
				// Keep the local snapshot aligned with the database mutations.
				kept := donor.Addresses[:0]
				for _, a := range donor.Addresses {
					if !(a.Address == donorAddress.Address && a.AllocationType == "dhcp") {
						kept = append(kept, a)
					}
				}
				donor.Addresses = kept
				p.Addresses = append(p.Addresses, addressWithType{Address: donorAddress.Address, AllocationType: "dhcp"})
				activeConfigChanged = true
			} else {
				// Existing addresses and donor transfers remain valid on Reserved segments;
				// only a new pool allocation requires Dynamic allocation policy.
				// validate_dynamic_allocation (:1635)
				if primary.segment.AllocationStrategy == "reserved" {
					return adminrecOutcome{}, reservedSegmentError(primary.segment, p.MAC)
				}
				allocated, err := s.adminrecAllocateAddressForFamily(ctx, tx, p.ID, primary.segment, family, "dhcp")
				if err != nil {
					return adminrecOutcome{}, err
				}
				for _, address := range allocated {
					p.Addresses = append(p.Addresses, addressWithType{Address: address, AllocationType: "dhcp"})
				}
				// The allocation also re-derives the hostname; refresh our local
				// copy so the final naming pass below sees the row's real name.
				row, err := interfaceFindOne(ctx, tx, p.ID)
				if err != nil {
					return adminrecOutcome{}, err
				}
				p.Hostname = row.Hostname
				activeConfigChanged = true
			}
		}
	}

	// Remove DHCP allocations from dormant interfaces and make addressless
	// rows DNS-silent with deterministic MAC-derived hostnames. This cleanup is intentionally not
	// reported as an active config change by itself.
	for i := range interfaces {
		link := &interfaces[i]
		if !adminrecIsDormantLink(link) {
			continue
		}
		deleted, err := adminrecDeleteDhcpAddressesFromInterface(ctx, tx, link.ID)
		if err != nil {
			return adminrecOutcome{}, err
		}
		if len(deleted) > 0 {
			kept := link.Addresses[:0]
			for _, a := range link.Addresses {
				if a.AllocationType != "dhcp" {
					kept = append(kept, a)
				}
			}
			link.Addresses = kept
		}
		if len(link.Addresses) == 0 {
			hostname, err := s.adminrecDormantHostname(link)
			if err != nil {
				return adminrecOutcome{}, err
			}
			if adminrecDormantNamingIsStale(link, hostname) {
				if err := updateHostnameAndDomain(ctx, tx, link.ID, hostname, nil); err != nil {
					return adminrecOutcome{}, err
				}
				link.Hostname = hostname
				link.DomainID = nil
			}
		}
	}

	if primary.dpuBacked() {
		// Finally, make the primary DPU-backed interface metadata match the address that
		// will be visible through DHCP, DNS, and DPU admin config.
		p := &interfaces[primary.index]
		if len(p.Addresses) == 0 {
			return adminrecOutcome{}, internalf("Primary admin interface %s has no address after reconciliation", p.ID)
		}
		activeHostname, err := s.adminrecActiveHostname(p)
		if err != nil {
			return adminrecOutcome{}, err
		}
		if adminrecPrimaryNamingIsStale(p, primary.segment, activeHostname) {
			if err := updateHostnameAndDomain(ctx, tx, p.ID, activeHostname, primary.segment.SubdomainID); err != nil {
				return adminrecOutcome{}, err
			}
			activeConfigChanged = true
		}
	}

	return adminrecOutcome{activeConfigChanged: activeConfigChanged}, nil
}

// adminrecAllocateAddressForFamily is allocate_address_for_family (:4527).
// dhcp_alloc.go's allocateAddressForFamily is the same loop, but it drops the
// allocated addresses the locked pass needs and names its savepoint for a
// caller at the top of a transaction; this one runs one level deeper. The
// attempt itself and the hostname sync are the shared functions.
func (s *Server) adminrecAllocateAddressForFamily(ctx context.Context, tx *sql.Tx, interfaceID string, segment *netSegment, family int32,
	allocationType string) ([]netip.Addr, error) {
	for attempt := 0; attempt < hostAllocationMaxAttempts; attempt++ {
		if err := execOnly(ctx, tx, adminrecAllocSavepointBegin); err != nil {
			return nil, err
		}
		addresses, err := tryAllocateAddressForFamily(ctx, tx, interfaceID, segment, family, allocationType)
		if err == nil {
			if err := execOnly(ctx, tx, adminrecAllocSavepointRelease); err != nil {
				return nil, err
			}
			// With no prefix for this family, leave the hostname and
			// domain exactly as they were.
			if len(addresses) > 0 {
				if err := s.syncHostnameAfterAddressAssignment(ctx, tx, interfaceID, segment.SubdomainID); err != nil {
					return nil, err
				}
			}
			return addresses, nil
		}
		if rollbackErr := execOnly(ctx, tx, adminrecAllocSavepointRollback); rollbackErr != nil {
			return nil, rollbackErr
		}
		var inUse *addressInUseError
		if !errors.As(err, &inUse) {
			return nil, err
		}
	}
	return nil, internalf("unable to allocate %s addresses for interface %s within %d attempts", familyDebug(family), interfaceID, hostAllocationMaxAttempts)
}

// --- rows --------------------------------------------------------------------

// adminrecHostAdminInterfacesSQL is HOST_ADMIN_INTERFACES_QUERY (:3975).
const adminrecHostAdminInterfacesSQL = `
SELECT
    mi.id,
    mi.segment_id,
    mi.hostname,
    mi.domain_id,
    mi.primary_interface,
    mi.attached_dpu_machine_id IS NOT NULL
        AND mi.attached_dpu_machine_id != mi.machine_id AS is_dpu_backed_host_link,
    mi.mac_address,
    mia.address,
    mia.allocation_type
FROM machine_interfaces mi
JOIN network_segments ns ON ns.id = mi.segment_id
LEFT JOIN machine_interface_addresses mia ON mia.interface_id = mi.id
WHERE mi.machine_id = $1
  AND ns.network_segment_type = 'admin'
ORDER BY mi.id, mia.address`

// adminrecFindHostAdminInterfaces is find_host_admin_interfaces (:3995).
func adminrecFindHostAdminInterfaces(ctx context.Context, q querier, hostMachineID string) ([]adminrecInterface, error) {
	return adminrecLoadHostAdminInterfaces(ctx, q, hostMachineID, adminrecHostAdminInterfacesSQL)
}

// adminrecFindHostAdminInterfacesForUpdate is
// find_host_admin_interfaces_for_update (:4003).
func adminrecFindHostAdminInterfacesForUpdate(ctx context.Context, q querier, hostMachineID string) ([]adminrecInterface, error) {
	return adminrecLoadHostAdminInterfaces(ctx, q, hostMachineID, adminrecHostAdminInterfacesSQL+"\nFOR UPDATE OF mi")
}

// adminrecLoadHostAdminInterfaces is load_host_admin_interfaces (:4015).
func adminrecLoadHostAdminInterfaces(ctx context.Context, q querier, hostMachineID, query string) ([]adminrecInterface, error) {
	rows, err := q.QueryContext(ctx, query, hostMachineID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var interfaces []adminrecInterface
	for rows.Next() {
		var (
			row                             adminrecInterface
			domain, address, allocationType sql.NullString
			macText                         string
		)
		if err := rows.Scan(&row.ID, &row.SegmentID, &row.Hostname, &domain, &row.Primary, &row.DpuBacked, &macText,
			&address, &allocationType); err != nil {
			return nil, err
		}
		if len(interfaces) == 0 || interfaces[len(interfaces)-1].ID != row.ID {
			row.DomainID = strPtr(domain)
			if row.MAC, err = mustMAC(macText); err != nil {
				return nil, err
			}
			interfaces = append(interfaces, row)
		}
		if address.Valid {
			parsed, err := dbIP(address.String)
			if err != nil {
				return nil, err
			}
			if !allocationType.Valid {
				return nil, internalf("Interface %s has address %s without allocation_type", row.ID, parsed)
			}
			last := &interfaces[len(interfaces)-1]
			last.Addresses = append(last.Addresses, addressWithType{Address: parsed, AllocationType: allocationType.String})
		}
	}
	return interfaces, rows.Err()
}

// adminrecLockInterfaceAddresses is lock_admin_interface_addresses (:4067).
// The ids are bound as the text form of a uuid[] value.
func adminrecLockInterfaceAddresses(ctx context.Context, tx *sql.Tx, interfaceIDs []string) error {
	if len(interfaceIDs) == 0 {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `
SELECT id
FROM machine_interface_addresses
WHERE interface_id = ANY($1::uuid[])
ORDER BY interface_id, address
FOR UPDATE`, adminrecUUIDArray(interfaceIDs))
	if err != nil {
		return err
	}
	for rows.Next() {
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	return rows.Close()
}

func adminrecUUIDArray(ids []string) string {
	return "{" + strings.Join(ids, ",") + "}"
}

// adminrecLoadAdminSegments is load_admin_segments (:4096): every admin
// segment, sorted by id, without locking.
func adminrecLoadAdminSegments(ctx context.Context, q querier) ([]netSegment, error) {
	// network_segment::list_segment_ids (network_segment.rs:427)
	rows, err := q.QueryContext(ctx, "SELECT id FROM network_segments where network_segment_type=$1", "admin")
	if err != nil {
		return nil, err
	}
	var segmentIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		segmentIDs = append(segmentIDs, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	segmentIDs = sortedUnique(segmentIDs)
	if len(segmentIDs) == 0 {
		return nil, nil
	}

	// network_segment::find_by(ObjectColumnFilter::List(IdColumn, ..)) (:898)
	segments, err := scanSegments(q.QueryContext(ctx, segmentSnapshotSQL+" WHERE id=ANY($1)", adminrecUUIDArray(segmentIDs)))
	if err != nil {
		return nil, err
	}
	sort.SliceStable(segments, func(i, j int) bool { return segments[i].ID < segments[j].ID })
	if len(segments) != len(segmentIDs) {
		return nil, internalf("Loaded %d admin segments for %d admin segment IDs", len(segments), len(segmentIDs))
	}
	return segments, nil
}

// adminrecLoadAndLockAllAdminSegments is load_and_lock_all_admin_segments
// (:4132): every admin segment, locked ascending in the mode the admin
// allocators use. One mode for the whole set: a single IPv6 admin prefix
// makes every admin segment exclusive.
func adminrecLoadAndLockAllAdminSegments(ctx context.Context, tx *sql.Tx) ([]netSegment, error) {
	segments, err := adminrecLoadAdminSegments(ctx, tx)
	if err != nil {
		return nil, err
	}
	segmentIDs := make([]string, len(segments))
	exclusive := false
	for i := range segments {
		segmentIDs[i] = segments[i].ID
		if segmentNeedsExclusiveLock(segments[i].Prefixes) {
			exclusive = true
		}
	}
	if err := lockSegments(ctx, tx, segmentIDs, !exclusive); err != nil {
		return nil, err
	}
	return segments, nil
}

func adminrecSegmentsByID(segments []netSegment) map[string]*netSegment {
	out := make(map[string]*netSegment, len(segments))
	for i := range segments {
		out[segments[i].ID] = &segments[i]
	}
	return out
}

// adminrecFindReusableDhcpAddress is find_reusable_dhcp_address (:4163): an
// existing same-segment DHCP address on another DPU-backed link.
func adminrecFindReusableDhcpAddress(interfaces []adminrecInterface, primaryIndex int, family int32) (int, addressWithType, bool) {
	primarySegmentID := interfaces[primaryIndex].SegmentID
	for index := range interfaces {
		link := &interfaces[index]
		if index == primaryIndex || !link.DpuBacked || link.SegmentID != primarySegmentID {
			continue
		}
		for _, a := range link.Addresses {
			if a.AllocationType == "dhcp" && addrFamily(a.Address) == family {
				return index, a, true
			}
		}
	}
	return 0, addressWithType{}, false
}

// adminrecRecordAllocationRemoval is record_allocation_removal (:247).
func adminrecRecordAllocationRemoval(ctx context.Context, tx *sql.Tx, interfaceID string, family int32) error {
	query := "UPDATE machine_interfaces SET ipv6_allocation_removed = TRUE WHERE id = $1 AND NOT ipv6_allocation_removed"
	if family == 4 {
		query = "UPDATE machine_interfaces SET ipv4_allocation_removed = TRUE WHERE id = $1 AND NOT ipv4_allocation_removed"
	}
	_, err := tx.ExecContext(ctx, query, interfaceID)
	return err
}

// adminrecMoveDhcpAddressToInterface is move_dhcp_address_to_interface
// (:4195).
func adminrecMoveDhcpAddressToInterface(ctx context.Context, tx *sql.Tx, destinationInterfaceID, sourceInterfaceID string, address netip.Addr) error {
	var moved string
	err := tx.QueryRowContext(ctx, `
UPDATE machine_interface_addresses AS mia
SET interface_id = $1
FROM machine_interfaces source_interface, machine_interfaces destination_interface
WHERE mia.interface_id = $2
  AND mia.address = $3::inet
  AND mia.allocation_type = $4
  AND source_interface.id = $2
  AND destination_interface.id = $1
  AND source_interface.segment_id = destination_interface.segment_id
RETURNING mia.address`, destinationInterfaceID, sourceInterfaceID, address, "dhcp").Scan(&moved)
	if errors.Is(err, sql.ErrNoRows) {
		return internalf("Could not move DHCP address %s from interface %s to %s", address, sourceInterfaceID, destinationInterfaceID)
	}
	if err != nil {
		return err
	}
	return adminrecRecordAllocationRemoval(ctx, tx, sourceInterfaceID, addrFamily(address))
}

// adminrecDeleteDhcpAddressesFromInterface is
// delete_dhcp_addresses_from_interface (:4233).
func adminrecDeleteDhcpAddressesFromInterface(ctx context.Context, tx *sql.Tx, interfaceID string) ([]netip.Addr, error) {
	rows, err := tx.QueryContext(ctx, "DELETE FROM machine_interface_addresses WHERE interface_id = $1 AND allocation_type = $2 RETURNING address",
		interfaceID, "dhcp")
	if err != nil {
		return nil, err
	}
	var removed []netip.Addr
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			rows.Close()
			return nil, err
		}
		address, err := dbIP(text)
		if err != nil {
			rows.Close()
			return nil, err
		}
		removed = append(removed, address)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	for _, address := range removed {
		if err := adminrecRecordAllocationRemoval(ctx, tx, interfaceID, addrFamily(address)); err != nil {
			return nil, err
		}
	}
	return removed, nil
}
