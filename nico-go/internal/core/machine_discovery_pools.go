package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/netip"
	"strconv"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

// The DPU loopback and ASN preparation DiscoverMachine runs around its main
// transaction: carbide_site_explorer::dpu_loopback::PreparedDpuLoopback and
// carbide_site_explorer::dpu_asn::PreparedDpuAsn, on the resource pool
// registry of crates/resource-pool.
//
// Only the Integrated pool backend (values held in the resource_pool table)
// is ported. A pool bound to a remote (gRPC) provider answers Unimplemented:
// its preparation, attachment and cancellation protocol is not ported.

const (
	discPoolLoopbackIP   = "lo-ip"    // model::resource_pool::common::LOOPBACK_IP
	discPoolLoopbackIPv6 = "lo-ip-v6" // model::resource_pool::common::LOOPBACK_IP_V6
	discPoolFnnAsn       = "fnn-asn"  // model::resource_pool::common::FNN_ASN

	discSlotLoopbackIPv4 = "loopback-ipv4" // DPU_IPV4_LOOPBACK_SLOT
	discSlotLoopbackIPv6 = "loopback-ipv6" // DPU_IPV6_LOOPBACK_SLOT
	discSlotAsn          = "fnn-asn"       // DPU_ASN_SLOT

	discOwnerTypeMachine = "machine" // Display for OwnerType::Machine

	// PREPARATION_LOOKUP_TIMEOUT
	discPreparationLookupTimeout = 5 * time.Second
)

func discRemotePoolUnimplemented(pool string) error {
	return unimplemented("DiscoverMachine: resource pool `%s` is bound to a remote provider; remote resource pool backends are not ported", pool)
}

// discPoolStatus maps a machinedb error raised while preparing or attaching
// pool values (`From<ResourcePoolBackendError> for CarbideError`).
func discPoolStatus(err error) error {
	if err == nil {
		return nil
	}
	var fp *machinedb.FailedPreconditionError
	if errors.As(err, &fp) {
		return failedPrecondition("%s", fp.Message)
	}
	return discStatus(err)
}

// discPoolIsRemote is whether the resolved registry binds the pool to a
// remote backend.
func (s *Server) discPoolIsRemote(pool string) bool {
	b, ok := seedRegistry(s)[pool]
	return ok && b.BackendKind != seedBackendIntegrated
}

// discGetOrLoadBackend is ResourcePoolRegistry::get_or_load_backend
// (registry.rs:196): the resolved backend, or for a pool added after
// startup the Integrated backend when it has a valid saved binding or stored
// values. found false is `None`: neither a binding nor values.
func (s *Server) discGetOrLoadBackend(ctx context.Context, q seedQuerier, pool string) (found bool, err error) {
	if b, ok := seedRegistry(s)[pool]; ok {
		if b.BackendKind != seedBackendIntegrated {
			return false, discRemotePoolUnimplemented(pool)
		}
		return true, nil
	}
	stored, err := seedLoadBinding(ctx, q, pool)
	if err != nil {
		return false, err
	}
	if stored != nil {
		if err := seedValidateIntegrated(stored.PoolName, stored.BackendKind, stored.AuthorityID, stored.RemotePool); err != nil {
			return false, err
		}
		return true, nil
	}
	hasRows, err := seedPoolHasRows(ctx, q, pool)
	if err != nil {
		return false, err
	}
	return hasRows, nil
}

// discPoolIsConfigured is ResourcePoolRegistry::is_configured
// (membership.rs:23) for an Integrated pool: it has stored inventory.
func (s *Server) discPoolIsConfigured(ctx context.Context, q seedQuerier, pool string) (bool, error) {
	if b, ok := seedRegistry(s)[pool]; ok {
		if b.BackendKind != seedBackendIntegrated {
			return false, discRemotePoolUnimplemented(pool)
		}
	} else if _, err := s.discGetOrLoadBackend(ctx, q, pool); err != nil {
		// accepted_definition validates the saved binding of an unresolved pool.
		return false, err
	}
	return seedPoolHasRows(ctx, q, pool)
}

func discAllocatedStateJSON(ownerType, ownerID string) string {
	b, _ := json.Marshal(struct {
		State     string `json:"state"`
		Owner     string `json:"owner"`
		OwnerType string `json:"owner_type"`
	}{"allocated", ownerID, ownerType})
	return string(b)
}

// discFindOwned is ResourcePoolRegistry::find_owned (owned.rs:413) for an
// Integrated pool: lock the owner slot's unfinished remote generations, then
// the value the owner holds in the pool. nil is no ownership.
func (s *Server) discFindOwned(ctx context.Context, tx *sql.Tx, pool, ownerType, ownerID, slot string) (*string, error) {
	// db::resource_pool::remote::active_for_owner_slot (remote.rs:221)
	rows, err := tx.QueryContext(ctx, `SELECT allocation_id, pool_name, owner_type, owner_id, state,
        created_at, updated_at, integrated_resource_id, value, value_type,
        auto_assign, allocated_at, binding_id, remote_request, result
        FROM resource_pool_allocations
        WHERE binding_id IS NOT NULL AND owner_type = $1
          AND public.digest(owner_id, 'sha256') = public.digest($2::text, 'sha256')
          AND public.digest(remote_request->>'slot', 'sha256') = public.digest($3::text, 'sha256')
          AND owner_id = $2 AND remote_request->>'slot' = $3
          AND state IN ('pending', 'attached', 'cancel_requested', 'release_requested')
        ORDER BY remote_request->'generation' FOR UPDATE`, ownerType, ownerID, slot)
	if err != nil {
		return nil, discDbErr(err)
	}
	if err := seedCloseRows(rows); err != nil {
		return nil, discDbErr(err)
	}
	_, selected := seedRegistry(s)[pool]
	if s.discPoolIsRemote(pool) {
		return nil, discRemotePoolUnimplemented(pool)
	}

	// db::resource_pool::find_owned_allocation (resource_pool.rs:468)
	valueRows, err := tx.QueryContext(ctx, `SELECT value FROM resource_pool
        WHERE name = $1 AND state = $2
        ORDER BY value
        LIMIT 2
        FOR UPDATE`, pool, discAllocatedStateJSON(ownerType, ownerID))
	if err != nil {
		return nil, discDbErr(err)
	}
	var values []string
	for valueRows.Next() {
		var v string
		if err := valueRows.Scan(&v); err != nil {
			valueRows.Close()
			return nil, discDbErr(err)
		}
		values = append(values, v)
	}
	if err := valueRows.Close(); err != nil {
		return nil, discDbErr(err)
	}
	if err := valueRows.Err(); err != nil {
		return nil, discDbErr(err)
	}
	if len(values) > 1 {
		return nil, failedPrecondition("resource pool `%s` has multiple values allocated to %s `%s`", pool, ownerType, ownerID)
	}
	if len(values) == 0 {
		if !selected {
			if _, err := s.discGetOrLoadBackend(ctx, tx, pool); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}
	return &values[0], nil
}

// discPoolEmptyError is ResourcePoolError::Empty.
type discPoolEmptyError struct{}

func (discPoolEmptyError) Error() string { return "resource pool is empty, cannot allocate" }

// discPoolAllocate is db::resource_pool::allocate (resource_pool.rs:287): an
// automatic value when requested is nil, otherwise that value from the
// non-auto-assign partition. Errors are gRPC statuses as
// `From<ResourcePoolDatabaseError> for CarbideError` maps them, except
// discPoolEmptyError, which callers translate themselves.
func discPoolAllocate(ctx context.Context, tx *sql.Tx, pool, ownerType, ownerID string, requested *string) (string, error) {
	autoAssign := requested == nil
	const freeState = `{"state":"free"}`
	var value string
	err := tx.QueryRowContext(ctx, `
WITH allocate AS (
 SELECT id FROM resource_pool
    WHERE
        name = $1
        AND state = $2
        AND auto_assign=$4
        -- Either auto_assign is true or we only want
        -- the requested value.
        AND (auto_assign='t' OR value=$5)
    ORDER BY random()
    LIMIT 1
    FOR UPDATE SKIP LOCKED
), allocated AS (
    UPDATE resource_pool SET
        state=$3,
        allocated=NOW()
    FROM allocate
    WHERE resource_pool.id = allocate.id
    RETURNING resource_pool.id, resource_pool.name, resource_pool.value,
        resource_pool.value_type, resource_pool.state, resource_pool.auto_assign,
        resource_pool.allocated
)
INSERT INTO resource_pool_allocations (
    pool_name, owner_type, owner_id, state, integrated_resource_id,
    value, value_type, auto_assign, allocated_at
)
SELECT name, state->>'owner_type', state->>'owner', 'attached', id,
    value, value_type, auto_assign, allocated
FROM allocated
RETURNING value
`, pool, freeState, discAllocatedStateJSON(ownerType, ownerID), autoAssign, nullable(requested)).Scan(&value)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// `stats`, read at failure time.
		var autoUsed, autoFree, manualUsed, manualFree, used, free int64
		serr := tx.QueryRowContext(ctx, `SELECT
                            auto_assign_used,
                            auto_assign_free,
                            non_auto_assign_used,
                            non_auto_assign_free,
                            (auto_assign_used + non_auto_assign_used) AS used,
                            (auto_assign_free + non_auto_assign_free) AS free
                        FROM
                            (
                                SELECT
                                COUNT(*) FILTER (WHERE state != $1 AND auto_assign) AS auto_assign_used,
                                COUNT(*) FILTER (WHERE state = $1 AND auto_assign) AS auto_assign_free,
                                COUNT(*) FILTER (WHERE state != $1 AND NOT auto_assign) AS non_auto_assign_used,
                                COUNT(*) FILTER (WHERE state = $1 AND NOT auto_assign) AS non_auto_assign_free
                                FROM resource_pool WHERE NAME = $2
                        ) split_stats`, freeState, pool).
			Scan(&autoUsed, &autoFree, &manualUsed, &manualFree, &used, &free)
		if serr != nil {
			return "", discDbErr(serr)
		}
		poolFree, poolUsed := autoFree, autoUsed
		if !autoAssign {
			poolFree, poolUsed = manualFree, manualUsed
		}
		if poolFree == 0 {
			if poolUsed != 0 {
				return "", discPoolEmptyError{}
			}
			kind := "automatic"
			if !autoAssign {
				kind = "explicit"
			}
			// ResourcePoolError::MissingAllocationRange
			return "", failedPrecondition("resource-pool `%s` has no %s allocation range", pool, kind)
		}
		if !autoAssign {
			return "", failedPrecondition("`%s` not an available value for resource-pool `%s`", *requested, pool)
		}
		// Free rows existed but none was selected (all locked and skipped).
		return "", discDbErr(err)
	case err != nil:
		return "", discDbErr(err)
	}
	return value, nil
}

// discPoolParseError is ResourcePoolError::Parse inside
// CarbideError::ResourcePoolDatabaseError.
func discPoolParseError(value, pool, ownerID string, cause error) error {
	return status.Errorf(codes.Internal,
		"resource pool database error: cannot convert '%s' to %s's pool type for %s %s: %s",
		value, pool, discOwnerTypeMachine, ownerID, cause)
}

// --- loopback ---------------------------------------------------------------------

// discPreparedLoopback is PreparedDpuLoopback after prepare_with_ipv6 with
// Integrated pools: the machine lifetime each lookup captured and whether
// that lookup selected an allocation.
type discPreparedLoopback struct {
	machineID machinemodel.MachineID
	identity  machinedb.MachineCreationIdentity
	// allocation is `Some(Allocation)`: no configured or owned IPv4
	// loopback was found, so attach allocates one.
	allocation bool
	// requestedV4 is the reserved address, kept only for a new machine.
	requestedV4 *netip.Addr

	ipv6Identity machinedb.MachineCreationIdentity
	// ipv6Allocation is PreparedDpuIpv6Loopback.allocation being Some.
	ipv6Allocation bool
	// requestedV6 is PreparedDpuIpv6Loopback.requested.
	requestedV6 *netip.Addr
}

// discLookupTx runs one preparation lookup in a transaction of its own
// under PREPARATION_LOOKUP_TIMEOUT, mapping expiry and cancellation the way
// ResourcePoolBackendError::{DeadlineExceeded, Cancelled} map.
func (s *Server) discLookupTx(ctx context.Context, operation string, timeout time.Duration, fn func(ctx context.Context, tx *sql.Tx) error) error {
	lookupCtx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		lookupCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	err := s.inTx(lookupCtx, func(tx *sql.Tx) error { return fn(lookupCtx, tx) })
	if err != nil {
		switch {
		case ctx.Err() != nil:
			return status.Errorf(codes.Canceled, "%s was cancelled", operation)
		case lookupCtx.Err() != nil:
			return status.Errorf(codes.DeadlineExceeded, "%s timed out", operation)
		}
	}
	return err
}

// discPrepareLoopback is PreparedDpuLoopback::prepare_with_ipv6
// (dpu_loopback.rs:210). Core runs the IPv4 and IPv6 lookups concurrently;
// here they run one after the other, each in its own transaction, and the
// IPv4 error wins when both fail, as in Core.
func (s *Server) discPrepareLoopback(ctx context.Context, machineID machinemodel.MachineID, requestedV4, requestedV6 *netip.Addr) (*discPreparedLoopback, error) {
	prepared := &discPreparedLoopback{machineID: machineID}
	ownerID := machineID.String()

	// PreparedDpuLoopback::prepare (:101)
	ipv4Err := s.discLookupTx(ctx, "DPU loopback lookup", discPreparationLookupTimeout, func(ctx context.Context, tx *sql.Tx) error {
		identity, err := machinedb.CaptureMachineCreationIdentity(ctx, tx, machineID)
		if err != nil {
			return discPoolStatus(err)
		}
		if err := identity.Check(ctx, tx, machineID); err != nil {
			return discPoolStatus(err)
		}
		configured := false
		if identity.Created != nil {
			config, err := machinedb.GetNetworkConfig(ctx, tx, machineID)
			if err != nil {
				return discPoolStatus(err)
			}
			configured = config.Value.LoopbackIP != nil
		}
		owned := false
		if !configured {
			value, err := s.discFindOwned(ctx, tx, discPoolLoopbackIP, discOwnerTypeMachine, ownerID, discSlotLoopbackIPv4)
			if err != nil {
				return err
			}
			owned = value != nil
		}
		if !configured && !owned {
			// registry.select: a pool with neither binding nor values is Empty.
			found, err := s.discGetOrLoadBackend(ctx, tx, discPoolLoopbackIP)
			if err != nil {
				return err
			}
			if !found {
				return status.Error(codes.ResourceExhausted, "pool lo-ip")
			}
			prepared.allocation = true
		}
		prepared.identity = identity
		return nil
	})
	if ipv4Err == nil && prepared.identity.Created == nil {
		prepared.requestedV4 = requestedV4
	}

	// PreparedDpuIpv6Loopback::prepare (:489) with Ipv6LoopbackRequest::Create
	ipv6Err := s.discLookupTx(ctx, "DPU IPv6 loopback lookup", discPreparationLookupTimeout, func(ctx context.Context, tx *sql.Tx) error {
		identity, err := machinedb.CaptureMachineCreationIdentity(ctx, tx, machineID)
		if err != nil {
			return discPoolStatus(err)
		}
		if err := identity.Check(ctx, tx, machineID); err != nil {
			return discPoolStatus(err)
		}
		configured := false
		if identity.Created != nil {
			config, err := machinedb.GetNetworkConfig(ctx, tx, machineID)
			if err != nil {
				return discPoolStatus(err)
			}
			configured = config.Value.LoopbackIPv6 != nil
		}
		selected := false
		if !configured {
			owned, err := s.discFindOwned(ctx, tx, discPoolLoopbackIPv6, discOwnerTypeMachine, ownerID, discSlotLoopbackIPv6)
			if err != nil {
				return err
			}
			if owned == nil {
				isConfigured, err := s.discPoolIsConfigured(ctx, tx, discPoolLoopbackIPv6)
				if err != nil {
					return err
				}
				if isConfigured {
					found, err := s.discGetOrLoadBackend(ctx, tx, discPoolLoopbackIPv6)
					if err != nil {
						return err
					}
					if !found {
						return failedPrecondition("resource pool %s disappeared during preparation", discPoolLoopbackIPv6)
					}
					selected = true
				} else if requestedV6 != nil && identity.Created == nil {
					return failedPrecondition("requested IPv6 loopback requires a configured %s pool", discPoolLoopbackIPv6)
				}
			}
		}
		prepared.ipv6Identity = identity
		prepared.ipv6Allocation = selected
		return nil
	})
	if ipv6Err == nil && prepared.ipv6Identity.Created == nil {
		prepared.requestedV6 = requestedV6
	}

	// Integrated preparation reserves nothing, so there is nothing to cancel
	// when the sibling preparation failed.
	if ipv4Err != nil {
		return nil, ipv4Err
	}
	if ipv6Err != nil {
		return nil, ipv6Err
	}
	return prepared, nil
}

// checkIdentity is PreparedDpuLoopback::check_identity (:288).
func (p *discPreparedLoopback) checkIdentity(ctx context.Context, tx *sql.Tx) error {
	if err := p.identity.Check(ctx, tx, p.machineID); err != nil {
		return discPoolStatus(err)
	}
	return discPoolStatus(p.ipv6Identity.Check(ctx, tx, p.machineID))
}

func discAddrText(a *netip.Addr) *string {
	if a == nil {
		return nil
	}
	t := a.String()
	return &t
}

// attach is PreparedDpuLoopback::attach (:304): fill the DPU's missing
// loopbacks in one conditional network-config write.
func (s *Server) discAttachLoopback(ctx context.Context, tx *sql.Tx, p *discPreparedLoopback) error {
	config, err := machinedb.GetNetworkConfig(ctx, tx, p.machineID)
	if err != nil {
		return discPoolStatus(err)
	}
	missingIPv4 := config.Value.LoopbackIP == nil
	missingIPv6 := false
	if config.Value.LoopbackIPv6 == nil {
		if missingIPv6, err = s.discPoolIsConfigured(ctx, tx, discPoolLoopbackIPv6); err != nil {
			return err
		}
	}
	if missingIPv4 || missingIPv6 {
		locked, err := machinedb.TryLockGroupForUpdate(ctx, tx, p.machineID)
		if err != nil {
			return discPoolStatus(err)
		}
		if !locked {
			return failedPrecondition("machine group for %s changed or is busy; retry", p.machineID)
		}
	}
	current, err := machinedb.CaptureMachineCreationIdentity(ctx, tx, p.machineID)
	if err != nil {
		return discPoolStatus(err)
	}
	if err := current.Check(ctx, tx, p.machineID); err != nil {
		return discPoolStatus(err)
	}
	if current.Created == nil {
		return notFound("machine", p.machineID.String())
	}
	created := *current.Created
	if p.identity.Created != nil && !p.identity.Created.Equal(created) {
		return failedPrecondition("machine %s lifetime changed during loopback preparation", p.machineID)
	}
	if !missingIPv4 && !missingIPv6 {
		return nil
	}
	// A writer may have completed the fill while we waited for the group.
	versioned, err := machinedb.GetNetworkConfig(ctx, tx, p.machineID)
	if err != nil {
		return discPoolStatus(err)
	}
	newConfig, version := versioned.Take()
	changed := false
	ownerID := p.machineID.String()

	if newConfig.LoopbackIP == nil {
		owned, err := s.discFindOwned(ctx, tx, discPoolLoopbackIP, discOwnerTypeMachine, ownerID, discSlotLoopbackIPv4)
		if err != nil {
			return err
		}
		var value string
		if owned != nil {
			value = *owned
		} else {
			if !p.allocation {
				return failedPrecondition("DPU %s loopback ownership changed during preparation", ownerID)
			}
			value, err = discPoolAllocate(ctx, tx, discPoolLoopbackIP, discOwnerTypeMachine, ownerID, discAddrText(p.requestedV4))
			if err != nil {
				if errors.As(err, &discPoolEmptyError{}) {
					return status.Error(codes.ResourceExhausted, "pool lo-ip")
				}
				return err
			}
		}
		addr, perr := netip.ParseAddr(value)
		if perr != nil {
			return discPoolParseError(value, discPoolLoopbackIP, ownerID, errors.New("invalid IP address syntax"))
		}
		newConfig.LoopbackIP = &machinemodel.IPAddr{Addr: addr}
		changed = true
	}

	if missingIPv6 && newConfig.LoopbackIPv6 == nil {
		if p.ipv6Identity.Created != nil && !p.ipv6Identity.Created.Equal(created) {
			return failedPrecondition("machine %s lifetime changed during IPv6 loopback preparation", p.machineID)
		}
		// PreparedDpuIpv6Loopback::allocate (:603)
		value, err := s.discAllocateLoopbackIPv6(ctx, tx, p, ownerID)
		if err != nil {
			return err
		}
		if value != nil {
			addr, perr := netip.ParseAddr(*value)
			if perr != nil || !addr.Is6() {
				return discPoolParseError(*value, discPoolLoopbackIPv6, ownerID, errors.New("invalid IPv6 address syntax"))
			}
			newConfig.LoopbackIPv6 = &machinemodel.IPv6Addr{Addr: addr}
			changed = true
		}
	}

	if changed {
		applied, err := machinedb.TryUpdateNetworkConfigForCreated(ctx, tx, p.machineID, created, version, newConfig)
		if err != nil {
			return discPoolStatus(err)
		}
		if !applied {
			// DatabaseError::ConcurrentModificationError("machine", version)
			return discPoolStatus(&machinedb.ConcurrentModificationError{Kind: "machine", Version: version.String()})
		}
	}
	return nil
}

func (s *Server) discAllocateLoopbackIPv6(ctx context.Context, tx *sql.Tx, p *discPreparedLoopback, ownerID string) (*string, error) {
	configured, err := s.discPoolIsConfigured(ctx, tx, discPoolLoopbackIPv6)
	if err != nil {
		return nil, err
	}
	if !configured {
		return nil, nil
	}
	owned, err := s.discFindOwned(ctx, tx, discPoolLoopbackIPv6, discOwnerTypeMachine, ownerID, discSlotLoopbackIPv6)
	if err != nil {
		return nil, err
	}
	if owned != nil {
		return owned, nil
	}
	if !p.ipv6Allocation {
		// Integrated growth may add the first values after preparation.
		found, err := s.discGetOrLoadBackend(ctx, tx, discPoolLoopbackIPv6)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, failedPrecondition("resource pool %s disappeared during attachment", discPoolLoopbackIPv6)
		}
	}
	value, err := discPoolAllocate(ctx, tx, discPoolLoopbackIPv6, discOwnerTypeMachine, ownerID, discAddrText(p.requestedV6))
	if err != nil {
		if errors.As(err, &discPoolEmptyError{}) {
			return nil, status.Error(codes.ResourceExhausted, "pool "+discPoolLoopbackIPv6)
		}
		return nil, err
	}
	return &value, nil
}

// --- ASN ---------------------------------------------------------------------------

type discAsnPreparation int

const (
	discAsnUnneeded discAsnPreparation = iota
	discAsnIntegrated
	discAsnOwned
)

// discPreparedAsn is PreparedDpuAsn with FailurePolicy::BestEffort.
type discPreparedAsn struct {
	machineID   machinemodel.MachineID
	identity    machinedb.MachineCreationIdentity
	preparation discAsnPreparation
}

// discPrepareAsn is PreparedDpuAsn::prepare (dpu_asn.rs:82).
func (s *Server) discPrepareAsn(ctx context.Context, machineID machinemodel.MachineID) (*discPreparedAsn, error) {
	if s.discPoolIsRemote(discPoolFnnAsn) {
		return nil, discRemotePoolUnimplemented(discPoolFnnAsn)
	}
	prepared := &discPreparedAsn{machineID: machineID}
	ownerID := machineID.String()
	// The Integrated lookup has no deadline of its own.
	err := s.discLookupTx(ctx, "DPU ASN lookup", 0, func(ctx context.Context, tx *sql.Tx) error {
		identity, err := machinedb.CaptureMachineCreationIdentity(ctx, tx, machineID)
		if err != nil {
			return discPoolStatus(err)
		}
		if err := identity.Check(ctx, tx, machineID); err != nil {
			return discPoolStatus(err)
		}
		if _, err := s.discGetOrLoadBackend(ctx, tx, discPoolFnnAsn); err != nil {
			return err
		}
		prepared.identity = identity
		if identity.Created != nil {
			// (FailurePolicy::BestEffort(_), true, false)
			prepared.preparation = discAsnUnneeded
			return nil
		}
		owned, err := s.discFindOwned(ctx, tx, discPoolFnnAsn, discOwnerTypeMachine, ownerID, discSlotAsn)
		if err != nil {
			return err
		}
		if owned != nil {
			prepared.preparation = discAsnOwned
		} else {
			prepared.preparation = discAsnIntegrated
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return prepared, nil
}

// checkIdentity is PreparedDpuAsn::check_identity (:243).
func (p *discPreparedAsn) checkIdentity(ctx context.Context, tx *sql.Tx) error {
	return discPoolStatus(p.identity.Check(ctx, tx, p.machineID))
}

// discAttachAsn is PreparedDpuAsn::attach (:254). With the BestEffort
// policy an allocation failure leaves the DPU without an ASN and is not an
// error (handle_allocation_failure, :393).
func (s *Server) discAttachAsn(ctx context.Context, tx *sql.Tx, p *discPreparedAsn) error {
	if p.preparation == discAsnUnneeded {
		return nil
	}
	current, err := machinedb.CaptureMachineCreationIdentity(ctx, tx, p.machineID)
	if err != nil {
		return discPoolStatus(err)
	}
	if current.Created == nil {
		return nil
	}
	created := *current.Created
	if p.identity.Created != nil && !p.identity.Created.Equal(created) {
		return failedPrecondition("machine %s lifetime changed during ASN preparation", p.machineID)
	}
	asn, err := machinedb.GetAsn(ctx, tx, p.machineID)
	if err != nil {
		return discPoolStatus(err)
	}
	if asn != nil {
		return nil
	}
	ownerID := p.machineID.String()

	// Transaction::begin_inner: a savepoint under the entity transaction.
	if err := execOnly(ctx, tx, savepointBegin); err != nil {
		return discDbErr(err)
	}
	rollback := func() error {
		if err := execOnly(ctx, tx, savepointRollback); err != nil {
			return discDbErr(err)
		}
		return nil
	}
	locked, err := machinedb.TryLockGroupForUpdate(ctx, tx, p.machineID)
	if err != nil {
		return discPoolStatus(err)
	}
	if !locked {
		if err := rollback(); err != nil {
			return err
		}
		return failedPrecondition("machine group for %s changed or is busy; retry", p.machineID)
	}
	if asn, err = machinedb.GetAsn(ctx, tx, p.machineID); err != nil {
		return discPoolStatus(err)
	}
	if asn != nil {
		return rollback()
	}
	owned, err := s.discFindOwned(ctx, tx, discPoolFnnAsn, discOwnerTypeMachine, ownerID, discSlotAsn)
	if err != nil {
		return err
	}
	var valueText string
	if owned != nil {
		valueText = *owned
	} else {
		if p.preparation != discAsnIntegrated {
			return rollback()
		}
		found, err := s.discGetOrLoadBackend(ctx, tx, discPoolFnnAsn)
		if err != nil {
			return err
		}
		var allocErr error
		if !found {
			// ResourcePoolError::MissingAllocationRange{auto_assign: true}
			allocErr = failedPrecondition("resource-pool `%s` has no automatic allocation range", discPoolFnnAsn)
		} else {
			valueText, allocErr = discPoolAllocate(ctx, tx, discPoolFnnAsn, discOwnerTypeMachine, ownerID, nil)
		}
		if allocErr != nil {
			if err := rollback(); err != nil {
				return err
			}
			// Shutdown still stops admission when it races an optional error.
			if ctx.Err() != nil {
				return status.Error(codes.Canceled, "DPU ASN allocation was cancelled")
			}
			// BestEffort: Core counts the failure and carries on.
			return nil
		}
	}
	value, perr := strconv.ParseUint(valueText, 10, 32)
	if perr != nil {
		return discPoolParseError(valueText, discPoolFnnAsn, ownerID, perr)
	}
	applied, err := machinedb.TryUpdateAsnForCreated(ctx, tx, p.machineID, created, uint32(value))
	if err != nil {
		return discPoolStatus(err)
	}
	if applied {
		if err := execOnly(ctx, tx, savepointRelease); err != nil {
			return discDbErr(err)
		}
		return nil
	}
	return rollback()
}
