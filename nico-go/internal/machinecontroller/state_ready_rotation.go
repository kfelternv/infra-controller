package machinecontroller

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// The credential rotation entry guards of the Ready arm: rotation.rs,
// host_uefi_rotation.rs, dpu_uefi_rotation.rs and nic_lockdown_rotation.rs,
// over carbide_credential_rotation::RotationGate.

// readyRotationGateKey identifies one RotationGate: Core holds one gate per
// credential family in the handler services of a process; here they are
// kept per database pool and family.
type readyRotationGateKey struct {
	db     *sql.DB
	family machinedb.CredentialRotationType
}

// readyCachedAggregate is CachedAggregate (credential-rotation lib.rs:751).
type readyCachedAggregate struct {
	checked     bool
	checkedAt   time.Time
	workPending bool
}

var readyRotationGates = struct {
	sync.Mutex
	m map[readyRotationGateKey]*readyCachedAggregate
}{m: map[readyRotationGateKey]*readyCachedAggregate{}}

// readyRotationPending is RotationGate::rotation_pending (lib.rs:786):
// whether any device of the family lags the site-wide target, from the
// cached aggregate (refreshed at most once per TTL window).
func readyRotationPending(ctx context.Context, db *sql.DB, family machinedb.CredentialRotationType, ttl time.Duration) (bool, error) {
	key := readyRotationGateKey{db: db, family: family}
	readyRotationGates.Lock()
	cache := readyRotationGates.m[key]
	if cache != nil && cache.checked && time.Since(cache.checkedAt) < ttl {
		pending := cache.workPending
		readyRotationGates.Unlock()
		return pending, nil
	}
	readyRotationGates.Unlock()

	status, err := machinedb.ReadyCredentialRotationStatus(ctx, db, family)
	if err != nil {
		return false, err
	}
	workPending := status.TargetVersion > 0 && (status.Pending+status.Quarantined) > 0

	readyRotationGates.Lock()
	readyRotationGates.m[key] = &readyCachedAggregate{checked: true, checkedAt: time.Now(), workPending: workPending}
	readyRotationGates.Unlock()
	return workPending, nil
}

// readyRotationNeeded is RotationGate::rotation_needed (lib.rs:817): the
// device's credential is behind the site-wide target and not quarantined.
// A device with no rotation row returns false.
func (h *Handler) readyRotationNeeded(ctx context.Context, hctx *HandlerContext, family machinedb.CredentialRotationType, deviceMac nettype.MAC) (bool, error) {
	db := hctx.Services.DB
	pending, err := readyRotationPending(ctx, db, family, h.site.Ready.RotationGateTTL)
	if err != nil || !pending {
		return false, err
	}
	status, err := machinedb.ReadyDeviceCredentialRotationStatus(ctx, db, family, deviceMac)
	if err != nil {
		return false, err
	}
	// needs_rotation (lib.rs:719)
	return status != nil && !status.Converged && !status.Quarantined, nil
}

// readyBmcEndpointMac is BmcEndpoint::from_machine (lib.rs:386) reduced to
// the device MAC: a BMC missing its MAC or IP cannot be keyed or reached.
func readyBmcEndpointMac(machine *machinemodel.Machine) (nettype.MAC, bool) {
	info := machine.Row.BmcInfo
	if info.Mac == nil || info.IP == nil {
		return nettype.MAC{}, false
	}
	return nettype.MAC(*info.Mac), true
}

// readyBmcRotationForceRequested is bmc_rotation_force_requested
// (rotation.rs:233).
func readyBmcRotationForceRequested(snap *Snapshot) bool {
	if snap.HostSnapshot.Row.BmcCredentialRotationRequested {
		return true
	}
	for _, dpu := range snap.DpuSnapshots {
		if dpu.Row.BmcCredentialRotationRequested {
			return true
		}
	}
	return false
}

// readyUsesDpf is uses_dpf (rotation.rs:76). Core's
// dpf_per_dpu_bmc_credentials is
// `dpf_sdk.is_some_and(|sdk| sdk.supports_per_dpu_bmc_credentials())`.
func readyUsesDpf(snap *Snapshot, hctx *HandlerContext) bool {
	return snap.HostSnapshot.Row.Dpf.UsedForIngestion &&
		hctx.Services.Dpf != nil && hctx.Services.Dpf.SupportsPerDpuBmcCredentials()
}

// readyBmcRotationNeeded is bmc_rotation_needed (rotation.rs:87).
func (h *Handler) readyBmcRotationNeeded(ctx context.Context, snap *Snapshot, hctx *HandlerContext) (bool, error) {
	machines := append([]*machinemodel.Machine{snap.HostSnapshot}, snap.DpuSnapshots...)
	for _, machine := range machines {
		mac, ok := readyBmcEndpointMac(machine)
		if !ok {
			continue
		}
		needed, err := h.readyRotationNeeded(ctx, hctx, machinedb.CredentialRotationTypeBmc, mac)
		if err != nil {
			return false, statecontroller.GenericError(fmt.Errorf("bmc rotation gate query: %s", err))
		}
		if needed {
			return true, nil
		}
	}

	if readyUsesDpf(snap, hctx) {
		return false, nil
	}

	// NICo only configures the service BMC account on BF4s and only BF4s
	// have rows in the device_credential_rotation table.
	for _, dpu := range snap.DpuSnapshots {
		mac, ok := readyBmcEndpointMac(dpu)
		if !ok {
			continue
		}
		needed, err := h.readyRotationNeeded(ctx, hctx, machinedb.CredentialRotationTypeDpuBmcService, mac)
		if err != nil {
			return false, statecontroller.GenericError(fmt.Errorf("dpu bmc service rotation gate query for %s: %s", mac, err))
		}
		if needed {
			return true, nil
		}
	}
	return false, nil
}

// readyShouldEnterBmcRotation is should_enter_bmc_rotation
// (rotation.rs:146).
func (h *Handler) readyShouldEnterBmcRotation(ctx context.Context, snap *Snapshot, hctx *HandlerContext) (bool, error) {
	if snap.HostSnapshot.Row.Dpf.UsedForIngestion && !hctx.Services.Site.DpfEnabled {
		return false, nil
	}
	if readyBmcRotationForceRequested(snap) {
		return true, nil
	}
	if !h.site.Ready.BmcRotationEnabled {
		return false, nil
	}
	return h.readyBmcRotationNeeded(ctx, snap, hctx)
}

// readyShouldEnterHostUefiRotation is should_enter_host_uefi_rotation
// (host_uefi_rotation.rs:74).
func (h *Handler) readyShouldEnterHostUefiRotation(ctx context.Context, snap *Snapshot, hctx *HandlerContext) (bool, error) {
	host := snap.HostSnapshot
	// An operator force-converge request drives entry on its own.
	if host.Row.UefiCredentialRotationRequested {
		return true, nil
	}
	// Passive rotation only touches a host whose initial BIOS password NICo
	// actually set.
	if host.Row.BiosPasswordSetTime == nil {
		return false, nil
	}
	// Cheap site-wide flag first, so a disabled site never runs the gate
	// query.
	if !h.site.Ready.UefiRotationEnabled {
		return false, nil
	}
	// The host BMC MAC keys the host-UEFI rotation bookkeeping.
	if host.Row.BmcInfo.Mac == nil {
		return false, nil
	}
	needed, err := h.readyRotationNeeded(ctx, hctx, machinedb.CredentialRotationTypeHostUefi, nettype.MAC(*host.Row.BmcInfo.Mac))
	if err != nil {
		return false, statecontroller.GenericError(fmt.Errorf("uefi rotation gate query: %s", err))
	}
	return needed, nil
}

// readySelectDpuForUefiRotation is select_dpu_for_uefi_rotation
// (dpu_uefi_rotation.rs:98) over should_rotate_dpu_uefi and
// dpu_uefi_rotation_needed: the first DPU, in snapshot order, that is
// force-requested or (with UEFI rotation enabled site-wide) lags the staged
// dpu_uefi target.
func (h *Handler) readySelectDpuForUefiRotation(ctx context.Context, snap *Snapshot, hctx *HandlerContext) (*machinemodel.DpuMachineID, error) {
	for _, dpu := range snap.DpuSnapshots {
		rotate := dpu.Row.UefiCredentialRotationRequested
		if !rotate && h.site.Ready.UefiRotationEnabled && dpu.Row.BmcInfo.Mac != nil {
			needed, err := h.readyRotationNeeded(ctx, hctx, machinedb.CredentialRotationTypeDpuUefi, nettype.MAC(*dpu.Row.BmcInfo.Mac))
			if err != nil {
				return nil, statecontroller.GenericError(fmt.Errorf("dpu uefi rotation gate query: %s", err))
			}
			rotate = needed
		}
		if rotate {
			dpuID, err := dpu.ID.AsDpu()
			if err != nil {
				return nil, statecontroller.GenericError(err)
			}
			return &dpuID, nil
		}
	}
	return nil, nil
}

// readyShouldEnterNicLockdownRotation is should_enter_nic_lockdown_rotation
// (nic_lockdown_rotation.rs:72).
func (h *Handler) readyShouldEnterNicLockdownRotation(ctx context.Context, snap *Snapshot, hctx *HandlerContext) (bool, error) {
	// An operator force-converge request drives entry on its own.
	if snap.HostSnapshot.Row.LockdownIkmCredentialRotationRequested {
		return true, nil
	}
	// Cheap site-wide flag first, so a disabled site never runs the gate
	// query.
	if !h.site.Ready.NicLockdownIkmRotationEnabled {
		return false, nil
	}
	macs, err := readySvpcInterfaceMacs(ctx, snap, hctx)
	if err != nil {
		return false, err
	}
	for _, text := range macs {
		mac, err := nettype.ParseMAC(text)
		if err != nil {
			return false, statecontroller.GenericError(err)
		}
		needed, err := h.readyRotationNeeded(ctx, hctx, machinedb.CredentialRotationTypeLockdownIkm, mac)
		if err != nil {
			return false, statecontroller.GenericError(fmt.Errorf("nic lockdown rotation gate query: %s", err))
		}
		if needed {
			return true, nil
		}
	}
	return false, nil
}
