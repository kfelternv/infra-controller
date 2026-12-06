package machinecreator

import (
	"context"
	"database/sql"
	"errors"
	"net/netip"
	"strconv"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/resourcepool"
)

// PreparedDpuLoopback (crates/site-explorer/src/dpu_loopback.rs) and
// PreparedDpuAsn (dpu_asn.rs) on Integrated resource pools.
//
// This file is internal/core/machine_discovery_pools.go (the same two Rust
// types, as DiscoverMachine uses them) with the gRPC status errors replaced
// by this package's error types and the registry taken from
// internal/resourcepool. It is duplicated because internal/core does not
// export it. A pool bound to a remote provider is refused
// (resourcepool.RemoteUnportedError): provider reservations, their
// cancellation and the bounded admission wait they need are not ported, so
// `has_provider_reservation` is always false and `cancel` has nothing to do.
// Core's allocation failure events are not emitted.

// preparationLookupTimeout is PREPARATION_LOOKUP_TIMEOUT.
const preparationLookupTimeout = 5 * time.Second

// CancelledError is ResourcePoolBackendError::Cancelled.
type CancelledError struct{ Operation string }

func (e *CancelledError) Error() string { return e.Operation + " was cancelled" }

// DeadlineExceededError is ResourcePoolBackendError::DeadlineExceeded.
type DeadlineExceededError struct{ Operation string }

func (e *DeadlineExceededError) Error() string { return e.Operation + " timed out" }

// poolParseError is ResourcePoolError::Parse.
func poolParseError(value, pool, ownerID string, cause error) error {
	return &resourcepool.ParseError{Value: value, Pool: pool, OwnerType: resourcepool.OwnerTypeMachine, OwnerID: ownerID, Cause: cause}
}

// inTx runs fn in a transaction of its own on the pool.
func (c *Creator) inTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := c.Pool.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// --- loopback ---------------------------------------------------------------------

// preparedDpuLoopback is PreparedDpuLoopback after prepare_with_ipv6 with
// Integrated pools: the machine lifetime each lookup captured and whether
// that lookup selected an allocation.
type preparedDpuLoopback struct {
	machineID machinemodel.MachineID
	identity  machinedb.MachineCreationIdentity
	// allocation is `Some(Allocation)`: no configured or owned IPv4
	// loopback was found, so attach allocates one.
	allocation bool
	// requestedV4 is the reserved address, kept only for a new machine.
	requestedV4 *netip.Addr

	// hasIPv6 is PreparedDpuLoopback.ipv6 being Some: prepare_with_ipv6 ran.
	hasIPv6      bool
	ipv6Identity machinedb.MachineCreationIdentity
	// ipv6Allocation is PreparedDpuIpv6Loopback.allocation being Some.
	ipv6Allocation bool
	// requestedV6 is PreparedDpuIpv6Loopback.requested.
	requestedV6 *netip.Addr
}

// lookupTx runs one preparation lookup in a transaction of its own
// under PREPARATION_LOOKUP_TIMEOUT, mapping expiry and cancellation the way
// ResourcePoolBackendError::{DeadlineExceeded, Cancelled} map.
func (c *Creator) lookupTx(ctx context.Context, operation string, timeout time.Duration, fn func(ctx context.Context, tx *sql.Tx) error) error {
	lookupCtx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		lookupCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	err := c.inTx(lookupCtx, func(tx *sql.Tx) error { return fn(lookupCtx, tx) })
	if err != nil {
		switch {
		case ctx.Err() != nil:
			return &CancelledError{Operation: operation}
		case lookupCtx.Err() != nil:
			return &DeadlineExceededError{Operation: operation}
		}
	}
	return err
}

// prepareLoopback is PreparedDpuLoopback::prepare_with_ipv6
// (dpu_loopback.rs:210), or with withIPv6 false PreparedDpuLoopback::prepare
// (:101), which keeps an existing host IPv4-only. Core runs the IPv4 and IPv6 lookups concurrently;
// here they run one after the other, each in its own transaction, and the
// IPv4 error wins when both fail, as in Core.
func (c *Creator) prepareLoopback(ctx context.Context, machineID machinemodel.MachineID, withIPv6 bool, requestedV4, requestedV6 *netip.Addr) (*preparedDpuLoopback, error) {
	prepared := &preparedDpuLoopback{machineID: machineID, hasIPv6: withIPv6}
	ownerID := machineID.String()

	// PreparedDpuLoopback::prepare (:101)
	ipv4Err := c.lookupTx(ctx, "DPU loopback lookup", preparationLookupTimeout, func(ctx context.Context, tx *sql.Tx) error {
		identity, err := machinedb.CaptureMachineCreationIdentity(ctx, tx, machineID)
		if err != nil {
			return err
		}
		if err := identity.Check(ctx, tx, machineID); err != nil {
			return err
		}
		configured := false
		if identity.Created != nil {
			config, err := machinedb.GetNetworkConfig(ctx, tx, machineID)
			if err != nil {
				return err
			}
			configured = config.Value.LoopbackIP != nil
		}
		owned := false
		if !configured {
			value, err := c.Registry.FindOwned(ctx, tx, resourcepool.PoolLoopbackIP, resourcepool.OwnerTypeMachine, ownerID, resourcepool.SlotLoopbackIPv4)
			if err != nil {
				return err
			}
			owned = value != nil
		}
		if !configured && !owned {
			// registry.select: a pool with neither binding nor values is Empty.
			found, err := c.Registry.GetOrLoadBackend(ctx, tx, resourcepool.PoolLoopbackIP)
			if err != nil {
				return err
			}
			if !found {
				return &ResourceExhaustedError{Resource: "pool lo-ip"}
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
	var ipv6Err error
	if withIPv6 {
		ipv6Err = c.lookupTx(ctx, "DPU IPv6 loopback lookup", preparationLookupTimeout, func(ctx context.Context, tx *sql.Tx) error {
			identity, err := machinedb.CaptureMachineCreationIdentity(ctx, tx, machineID)
			if err != nil {
				return err
			}
			if err := identity.Check(ctx, tx, machineID); err != nil {
				return err
			}
			configured := false
			if identity.Created != nil {
				config, err := machinedb.GetNetworkConfig(ctx, tx, machineID)
				if err != nil {
					return err
				}
				configured = config.Value.LoopbackIPv6 != nil
			}
			selected := false
			if !configured {
				owned, err := c.Registry.FindOwned(ctx, tx, resourcepool.PoolLoopbackIPv6, resourcepool.OwnerTypeMachine, ownerID, resourcepool.SlotLoopbackIPv6)
				if err != nil {
					return err
				}
				if owned == nil {
					isConfigured, err := c.Registry.IsConfigured(ctx, tx, resourcepool.PoolLoopbackIPv6)
					if err != nil {
						return err
					}
					if isConfigured {
						found, err := c.Registry.GetOrLoadBackend(ctx, tx, resourcepool.PoolLoopbackIPv6)
						if err != nil {
							return err
						}
						if !found {
							return failedPreconditionf("resource pool %s disappeared during preparation", resourcepool.PoolLoopbackIPv6)
						}
						selected = true
					} else if requestedV6 != nil && identity.Created == nil {
						return failedPreconditionf("requested IPv6 loopback requires a configured %s pool", resourcepool.PoolLoopbackIPv6)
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
func (p *preparedDpuLoopback) checkIdentity(ctx context.Context, tx Querier) error {
	if err := p.identity.Check(ctx, tx, p.machineID); err != nil {
		return err
	}
	if !p.hasIPv6 {
		return nil
	}
	return p.ipv6Identity.Check(ctx, tx, p.machineID)
}

func addrText(a *netip.Addr) *string {
	if a == nil {
		return nil
	}
	t := a.String()
	return &t
}

// attach is PreparedDpuLoopback::attach (:304): fill the DPU's missing
// loopbacks in one conditional network-config write.
func (c *Creator) attachLoopback(ctx context.Context, tx Querier, p *preparedDpuLoopback) error {
	config, err := machinedb.GetNetworkConfig(ctx, tx, p.machineID)
	if err != nil {
		return err
	}
	missingIPv4 := config.Value.LoopbackIP == nil
	missingIPv6 := false
	if p.hasIPv6 && config.Value.LoopbackIPv6 == nil {
		if missingIPv6, err = c.Registry.IsConfigured(ctx, tx, resourcepool.PoolLoopbackIPv6); err != nil {
			return err
		}
	}
	if missingIPv4 || missingIPv6 {
		locked, err := machinedb.TryLockGroupForUpdate(ctx, tx, p.machineID)
		if err != nil {
			return err
		}
		if !locked {
			return failedPreconditionf("machine group for %s changed or is busy; retry", p.machineID)
		}
	}
	current, err := machinedb.CaptureMachineCreationIdentity(ctx, tx, p.machineID)
	if err != nil {
		return err
	}
	if err := current.Check(ctx, tx, p.machineID); err != nil {
		return err
	}
	if current.Created == nil {
		return &NotFoundError{Kind: "machine", ID: p.machineID.String()}
	}
	created := *current.Created
	if p.identity.Created != nil && !p.identity.Created.Equal(created) {
		return failedPreconditionf("machine %s lifetime changed during loopback preparation", p.machineID)
	}
	if !missingIPv4 && !missingIPv6 {
		return nil
	}
	// A writer may have completed the fill while we waited for the group.
	versioned, err := machinedb.GetNetworkConfig(ctx, tx, p.machineID)
	if err != nil {
		return err
	}
	newConfig, version := versioned.Take()
	changed := false
	ownerID := p.machineID.String()

	if newConfig.LoopbackIP == nil {
		owned, err := c.Registry.FindOwned(ctx, tx, resourcepool.PoolLoopbackIP, resourcepool.OwnerTypeMachine, ownerID, resourcepool.SlotLoopbackIPv4)
		if err != nil {
			return err
		}
		var value string
		if owned != nil {
			value = *owned
		} else {
			if !p.allocation {
				return failedPreconditionf("DPU %s loopback ownership changed during preparation", ownerID)
			}
			value, err = resourcepool.Allocate(ctx, tx, resourcepool.PoolLoopbackIP, resourcepool.OwnerTypeMachine, ownerID, addrText(p.requestedV4))
			if err != nil {
				if errors.As(err, &resourcepool.EmptyError{}) {
					return &ResourceExhaustedError{Resource: "pool lo-ip"}
				}
				return err
			}
		}
		addr, perr := netip.ParseAddr(value)
		if perr != nil {
			return poolParseError(value, resourcepool.PoolLoopbackIP, ownerID, errors.New("invalid IP address syntax"))
		}
		newConfig.LoopbackIP = &machinemodel.IPAddr{Addr: addr}
		changed = true
	}

	if missingIPv6 && newConfig.LoopbackIPv6 == nil {
		if p.ipv6Identity.Created != nil && !p.ipv6Identity.Created.Equal(created) {
			return failedPreconditionf("machine %s lifetime changed during IPv6 loopback preparation", p.machineID)
		}
		// PreparedDpuIpv6Loopback::allocate (:603)
		value, err := c.allocateLoopbackIPv6(ctx, tx, p, ownerID)
		if err != nil {
			return err
		}
		if value != nil {
			addr, perr := netip.ParseAddr(*value)
			if perr != nil || !addr.Is6() {
				return poolParseError(*value, resourcepool.PoolLoopbackIPv6, ownerID, errors.New("invalid IPv6 address syntax"))
			}
			newConfig.LoopbackIPv6 = &machinemodel.IPv6Addr{Addr: addr}
			changed = true
		}
	}

	if changed {
		applied, err := machinedb.TryUpdateNetworkConfigForCreated(ctx, tx, p.machineID, created, version, newConfig)
		if err != nil {
			return err
		}
		if !applied {
			// DatabaseError::ConcurrentModificationError("machine", version)
			return (&machinedb.ConcurrentModificationError{Kind: "machine", Version: version.String()})
		}
	}
	return nil
}

func (c *Creator) allocateLoopbackIPv6(ctx context.Context, tx Querier, p *preparedDpuLoopback, ownerID string) (*string, error) {
	configured, err := c.Registry.IsConfigured(ctx, tx, resourcepool.PoolLoopbackIPv6)
	if err != nil {
		return nil, err
	}
	if !configured {
		return nil, nil
	}
	owned, err := c.Registry.FindOwned(ctx, tx, resourcepool.PoolLoopbackIPv6, resourcepool.OwnerTypeMachine, ownerID, resourcepool.SlotLoopbackIPv6)
	if err != nil {
		return nil, err
	}
	if owned != nil {
		return owned, nil
	}
	if !p.ipv6Allocation {
		// Integrated growth may add the first values after preparation.
		found, err := c.Registry.GetOrLoadBackend(ctx, tx, resourcepool.PoolLoopbackIPv6)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, failedPreconditionf("resource pool %s disappeared during attachment", resourcepool.PoolLoopbackIPv6)
		}
	}
	value, err := resourcepool.Allocate(ctx, tx, resourcepool.PoolLoopbackIPv6, resourcepool.OwnerTypeMachine, ownerID, addrText(p.requestedV6))
	if err != nil {
		if errors.As(err, &resourcepool.EmptyError{}) {
			return nil, &ResourceExhaustedError{Resource: "pool " + resourcepool.PoolLoopbackIPv6}
		}
		return nil, err
	}
	return &value, nil
}

// --- ASN ---------------------------------------------------------------------------

type asnPreparation int

const (
	asnUnneeded asnPreparation = iota
	asnIntegrated
	asnOwned
)

// preparedDpuAsn is PreparedDpuAsn with FailurePolicy::BestEffort.
type preparedDpuAsn struct {
	machineID   machinemodel.MachineID
	identity    machinedb.MachineCreationIdentity
	preparation asnPreparation
}

// prepareAsn is PreparedDpuAsn::prepare (dpu_asn.rs:82).
func (c *Creator) prepareAsn(ctx context.Context, machineID machinemodel.MachineID) (*preparedDpuAsn, error) {
	if c.Registry.IsRemote(resourcepool.PoolFnnAsn) {
		return nil, &resourcepool.RemoteUnportedError{Pool: resourcepool.PoolFnnAsn}
	}
	prepared := &preparedDpuAsn{machineID: machineID}
	ownerID := machineID.String()
	// The Integrated lookup has no deadline of its own.
	err := c.lookupTx(ctx, "DPU ASN lookup", 0, func(ctx context.Context, tx *sql.Tx) error {
		identity, err := machinedb.CaptureMachineCreationIdentity(ctx, tx, machineID)
		if err != nil {
			return err
		}
		if err := identity.Check(ctx, tx, machineID); err != nil {
			return err
		}
		if _, err := c.Registry.GetOrLoadBackend(ctx, tx, resourcepool.PoolFnnAsn); err != nil {
			return err
		}
		prepared.identity = identity
		if identity.Created != nil {
			// (FailurePolicy::BestEffort(_), true, false)
			prepared.preparation = asnUnneeded
			return nil
		}
		owned, err := c.Registry.FindOwned(ctx, tx, resourcepool.PoolFnnAsn, resourcepool.OwnerTypeMachine, ownerID, resourcepool.SlotAsn)
		if err != nil {
			return err
		}
		if owned != nil {
			prepared.preparation = asnOwned
		} else {
			prepared.preparation = asnIntegrated
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return prepared, nil
}

// checkIdentity is PreparedDpuAsn::check_identity (:243).
func (p *preparedDpuAsn) checkIdentity(ctx context.Context, tx Querier) error {
	return p.identity.Check(ctx, tx, p.machineID)
}

// attachAsn is PreparedDpuAsn::attach (:254). With the BestEffort
// policy an allocation failure leaves the DPU without an ASN and is not an
// error (handle_allocation_failure, :393).
func (c *Creator) attachAsn(ctx context.Context, tx Querier, p *preparedDpuAsn) error {
	if p.preparation == asnUnneeded {
		return nil
	}
	current, err := machinedb.CaptureMachineCreationIdentity(ctx, tx, p.machineID)
	if err != nil {
		return err
	}
	if current.Created == nil {
		return nil
	}
	created := *current.Created
	if p.identity.Created != nil && !p.identity.Created.Equal(created) {
		return failedPreconditionf("machine %s lifetime changed during ASN preparation", p.machineID)
	}
	asn, err := machinedb.GetAsn(ctx, tx, p.machineID)
	if err != nil {
		return err
	}
	if asn != nil {
		return nil
	}
	ownerID := p.machineID.String()

	// Transaction::begin_inner: a savepoint under the entity transaction.
	if err := execOnly(ctx, tx, savepointBegin); err != nil {
		return err
	}
	rollback := func() error {
		if err := execOnly(ctx, tx, savepointRollback); err != nil {
			return err
		}
		return nil
	}
	locked, err := machinedb.TryLockGroupForUpdate(ctx, tx, p.machineID)
	if err != nil {
		return err
	}
	if !locked {
		if err := rollback(); err != nil {
			return err
		}
		return failedPreconditionf("machine group for %s changed or is busy; retry", p.machineID)
	}
	if asn, err = machinedb.GetAsn(ctx, tx, p.machineID); err != nil {
		return err
	}
	if asn != nil {
		return rollback()
	}
	owned, err := c.Registry.FindOwned(ctx, tx, resourcepool.PoolFnnAsn, resourcepool.OwnerTypeMachine, ownerID, resourcepool.SlotAsn)
	if err != nil {
		return err
	}
	var valueText string
	if owned != nil {
		valueText = *owned
	} else {
		if p.preparation != asnIntegrated {
			return rollback()
		}
		found, err := c.Registry.GetOrLoadBackend(ctx, tx, resourcepool.PoolFnnAsn)
		if err != nil {
			return err
		}
		var allocErr error
		if !found {
			// ResourcePoolError::MissingAllocationRange{auto_assign: true}
			allocErr = failedPreconditionf("resource-pool `%s` has no automatic allocation range", resourcepool.PoolFnnAsn)
		} else {
			valueText, allocErr = resourcepool.Allocate(ctx, tx, resourcepool.PoolFnnAsn, resourcepool.OwnerTypeMachine, ownerID, nil)
		}
		if allocErr != nil {
			if err := rollback(); err != nil {
				return err
			}
			// Shutdown still stops admission when it races an optional error.
			if ctx.Err() != nil {
				return &CancelledError{Operation: "DPU ASN allocation"}
			}
			// BestEffort: Core counts the failure and carries on.
			return nil
		}
	}
	value, perr := strconv.ParseUint(valueText, 10, 32)
	if perr != nil {
		return poolParseError(valueText, resourcepool.PoolFnnAsn, ownerID, perr)
	}
	applied, err := machinedb.TryUpdateAsnForCreated(ctx, tx, p.machineID, created, uint32(value))
	if err != nil {
		return err
	}
	if applied {
		if err := execOnly(ctx, tx, savepointRelease); err != nil {
			return err
		}
		return nil
	}
	return rollback()
}
