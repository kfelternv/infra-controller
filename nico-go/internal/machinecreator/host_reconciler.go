package machinecreator

import (
	"context"
	"database/sql"
	"log/slog"
	"net/netip"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// Port of crates/site-explorer/src/host_reconciler.rs: `HostReconciler`,
// which reconciles persisted state of existing hosts.

// desiredBootInterfaceReconcilePageSize is
// DESIRED_BOOT_INTERFACE_RECONCILE_PAGE_SIZE.
const desiredBootInterfaceReconcilePageSize = 100

// Host reconciliation phases (`HostReconciliationPhase`).
const (
	PhaseExploredHosts         = "explored_hosts"
	PhaseDesiredBootInterfaces = "desired_boot_interfaces"
)

// HostReconcilerEvents receives the host reconciler's Events. Every field may
// be nil.
type HostReconcilerEvents struct {
	// ExploredHostFailed is `HostReconciliationFailed::ExploredHost`.
	ExploredHostFailed func(hostBmcIP netip.Addr, err string)
	// DesiredBootInterfaceFailed is
	// `HostReconciliationFailed::DesiredBootInterface`.
	DesiredBootInterfaceFailed func(hostMachineID machinemodel.HostMachineID, err string)
	// PhaseFinished is `HostReconciliationPhaseFinished`.
	PhaseFinished func(phase string, duration time.Duration)
}

// HostReconciler is `HostReconciler`. It uses the Creator's pool, registry,
// admission gate, after-commit repair and `retained_boot_interface_window`;
// `admin_address_repair_timeout` is the Creator's `machine_creation_timeout`,
// as Core passes it.
type HostReconciler struct {
	Creator *Creator
	Events  HostReconcilerEvents
}

// HostReport is one `(address, report)` of the shared BMC reports.
type HostReport struct {
	Address netip.Addr
	Report  *explorermodel.EndpointExplorationReport
}

func (r *HostReconciler) exploredHostFailed(ip netip.Addr, err error) {
	slog.Warn("Explored host reconciliation failed; a later Site Explorer run will retry", "host_bmc_ip_address", ip, "error", err)
	if r.Events.ExploredHostFailed != nil {
		r.Events.ExploredHostFailed(ip, err.Error())
	}
}

func (r *HostReconciler) desiredBootInterfaceFailed(id machinemodel.HostMachineID, err error) {
	slog.Warn("Desired boot interface reconciliation failed; a later Site Explorer run will retry", "host_machine_id", id.String(), "error", err)
	if r.Events.DesiredBootInterfaceFailed != nil {
		r.Events.DesiredBootInterfaceFailed(id, err.Error())
	}
}

func (r *HostReconciler) phaseFinished(phase string, start time.Time) {
	if r.Events.PhaseFinished != nil {
		r.Events.PhaseFinished(phase, time.Since(start))
	}
}

// RunSingleIteration is `run_single_iteration`: reconcile existing hosts
// selected from the shared observations, then sweep incomplete desired boot
// interfaces. Per-host failures are reported as Events; the returned error is
// the desired boot interface sweep's.
func (r *HostReconciler) RunSingleIteration(ctx context.Context, hosts []*explorermodel.ExploredManagedHost, hostReports []HostReport,
	index ExpectedIndex, ingestedBmcIPs, exploredThisRun map[netip.Addr]struct{}) error {
	start := time.Now()
	r.reconcileHostsWithDpus(ctx, hosts, ingestedBmcIPs, exploredThisRun)
	r.reconcileHostsWithoutDpus(ctx, hostReports, index, ingestedBmcIPs, exploredThisRun)
	r.phaseFinished(PhaseExploredHosts, start)

	start = time.Now()
	err := r.reconcileDesiredBootInterfaces(ctx)
	r.phaseFinished(PhaseDesiredBootInterfaces, start)
	return err
}

func selectedForReconcile(ip netip.Addr, ingestedBmcIPs, exploredThisRun map[netip.Addr]struct{}) bool {
	if _, ok := exploredThisRun[ip]; ok {
		return true
	}
	_, ingested := ingestedBmcIPs[ip]
	return !ingested
}

// reconcileHostsWithDpus is `reconcile_hosts_with_dpus`.
func (r *HostReconciler) reconcileHostsWithDpus(ctx context.Context, hosts []*explorermodel.ExploredManagedHost, ingestedBmcIPs, exploredThisRun map[netip.Addr]struct{}) {
	selected := map[netip.Addr]*explorermodel.ExploredManagedHost{}
	for _, host := range hosts {
		if len(host.Dpus) == 0 {
			continue
		}
		for _, ip := range hostBmcIPs(host) {
			if selectedForReconcile(ip, ingestedBmcIPs, exploredThisRun) {
				selected[host.HostBmcIP] = host
				break
			}
		}
	}
	for _, ip := range sortedAddrs(selected) {
		if err := r.reconcileHostWithDpus(ctx, selected[ip]); err != nil {
			r.exploredHostFailed(ip, err)
		}
	}
}

// reconcileHostsWithoutDpus is `reconcile_hosts_without_dpus`. Creation
// policy may exclude an existing zero-DPU host from matching after its
// ExpectedMachine is removed: use the shared BMC reports and validate
// persisted interface ownership before refreshing an existing host.
func (r *HostReconciler) reconcileHostsWithoutDpus(ctx context.Context, hostReports []HostReport, index ExpectedIndex, ingestedBmcIPs, exploredThisRun map[netip.Addr]struct{}) {
	selected := map[netip.Addr]*explorermodel.EndpointExplorationReport{}
	for _, hr := range hostReports {
		report := hr.Report
		if report.EndpointType != explorermodel.EndpointTypeBmc || report.IsDpu() || report.IsSwitch() || report.IsPowerShelf() {
			continue
		}
		if !selectedForReconcile(hr.Address, ingestedBmcIPs, exploredThisRun) || !index.UnderlayInterfaceHasMachine(hr.Address) {
			continue
		}
		selected[hr.Address] = report
	}
	for _, ip := range sortedAddrs(selected) {
		if err := r.reconcileHostWithoutDpus(ctx, ip, selected[ip], index); err != nil {
			r.exploredHostFailed(ip, err)
		}
	}
}

// reconcileHostWithoutDpus is `reconcile_host_without_dpus`.
func (r *HostReconciler) reconcileHostWithoutDpus(ctx context.Context, address netip.Addr, report *explorermodel.EndpointExplorationReport, index ExpectedIndex) error {
	c := r.Creator
	bmcMac, ok := index.UnderlayInterfaceMac(address)
	if !ok {
		return nil
	}
	expected := index.MatchedExpectedMachine(address)
	macs := hostMacAddressesForPredictedMachine(report, expected)
	var declaredPrimary *nettype.MAC
	if expected != nil {
		declaredPrimary = expected.DeclaredPrimaryMac()
	}

	tx, err := c.Pool.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { tx.Rollback() }() //nolint:errcheck // no-op after commit; tx is reassigned below
	lookup, host, err := findZeroDpuHost(ctx, tx, bmcMac, macs)
	if err != nil {
		return err
	}
	if lookup != zeroDpuHostPredicted && lookup != zeroDpuHostStable {
		return tx.Rollback()
	}
	machineID := *host
	if lookup == zeroDpuHostPredicted {
		// Release the read transaction before waiting for admission so the
		// queue cannot occupy pool connections. Revalidate after the wait.
		if err := tx.Rollback(); err != nil {
			return err
		}
		// admin_lock_admission(): this wait does not observe cancellation in
		// Core; the context ends it here.
		release, err := c.Admission.Acquire(ctx)
		if err != nil {
			return err
		}
		defer release()
		if tx, err = c.Pool.BeginTx(ctx, nil); err != nil {
			return err
		}
		lookup, current, err := findZeroDpuHost(ctx, tx, bmcMac, macs)
		if err != nil {
			return err
		}
		if lookup != zeroDpuHostPredicted || *current != machineID {
			return tx.Rollback()
		}
		primaryMac, err := zeroDpuPrimaryMac(ctx, tx, &machineID, macs, declaredPrimary, c.Config.RetainedBootInterfaceWindow)
		if err != nil {
			return err
		}
		bootIDs := map[nettype.MAC]string{}
		for _, mac := range macs {
			if id, ok := report.FindInterfaceIDForMac(mac); ok {
				if _, dup := bootIDs[mac]; !dup {
					bootIDs[mac] = id
				}
			}
		}
		// Preserve the lock order against DHCP and admin address repair.
		if err := lockAllAdminSegments(ctx, tx); err != nil {
			return err
		}
		if err := reconcileHostInterfaces(ctx, tx, machineID.MachineID, macs, bootIDs, primaryMac); err != nil {
			return err
		}
	} else {
		// `predicted_id.and(declared_primary)`: a stable host's selection
		// source is not attributed to the declaration.
		declaredPrimary = nil
	}
	if err := reconcileDesiredBootInterface(ctx, tx, machineID, declaredPrimary); err != nil {
		return err
	}
	return tx.Commit()
}

// reconcileHostWithDpus is `reconcile_host_with_dpus`.
func (r *HostReconciler) reconcileHostWithDpus(ctx context.Context, host *explorermodel.ExploredManagedHost) error {
	c := r.Creator
	dpuIDs := make([]machinemodel.MachineID, len(host.Dpus))
	typedDpuIDs := make([]machinemodel.DpuMachineID, len(host.Dpus))
	for i := range host.Dpus {
		id, err := dpuMachineID(&host.Dpus[i])
		if err != nil {
			return err
		}
		dpuIDs[i] = id
		if typedDpuIDs[i], err = id.AsDpu(); err != nil {
			return err
		}
	}
	associations, err := machinedb.LoadDpuHostAssociations(ctx, c.Pool, typedDpuIDs)
	if err != nil {
		return err
	}
	hostMachineID, found, err := associations.CommonHostMachineID()
	if err != nil || !found {
		return err
	}

	// Prepare outside the entity transaction, preserving backend selection
	// and DPU lifetime checks for existing hosts as well as new inventory.
	// Core runs the preparations concurrently; Integrated preparation holds
	// nothing, so they run one after the other and every one is drained.
	var loopbacks []*preparedDpuLoopback
	var asns []*preparedDpuAsn
	var preparationErr error
	for _, id := range dpuIDs {
		loopback, loopbackErr := c.prepareLoopback(ctx, id, false, nil, nil)
		asn, asnErr := c.prepareAsn(ctx, id)
		if loopbackErr == nil {
			loopbacks = append(loopbacks, loopback)
		} else if preparationErr == nil {
			preparationErr = loopbackErr
		}
		if asnErr == nil {
			asns = append(asns, asn)
		} else if preparationErr == nil {
			preparationErr = asnErr
		}
	}
	if preparationErr != nil {
		return preparationErr
	}
	err = func() error {
		// Integrated preparations hold no provider reservation, so the
		// admission wait is unbounded and observes cancellation.
		release, err := c.Admission.Acquire(ctx)
		if err != nil {
			return &CancelledError{Operation: "DPU admin lock admission"}
		}
		defer release()
		return c.inTx(ctx, func(tx *sql.Tx) error {
			// Provider preparation may outlive the attachment snapshot.
			current, err := machinedb.LoadDpuHostAssociations(ctx, tx, typedDpuIDs)
			if err != nil {
				return err
			}
			currentHost, currentFound, err := current.CommonHostMachineID()
			if err != nil {
				return err
			}
			if !currentFound || currentHost != hostMachineID {
				return failedPreconditionf("DPU host attachment changed during DPU resource preparation; retry")
			}
			for _, prepared := range loopbacks {
				if err := prepared.checkIdentity(ctx, tx); err != nil {
					return err
				}
			}
			for _, prepared := range asns {
				if err := prepared.checkIdentity(ctx, tx); err != nil {
					return err
				}
			}
			for i := range host.Dpus {
				if mac := dpuOobMacAddress(host.Dpus[i].Report); mac != nil {
					if _, err := ensureDpuOobInterfaceOwnership(ctx, tx, dpuIDs[i], *mac); err != nil {
						return err
					}
				}
			}
			if err := reconcileDesiredBootInterface(ctx, tx, hostMachineID, nil); err != nil {
				return err
			}
			for _, prepared := range loopbacks {
				if err := c.attachLoopback(ctx, tx, prepared); err != nil {
					return err
				}
			}
			for _, prepared := range asns {
				if err := c.attachAsn(ctx, tx, prepared); err != nil {
					return err
				}
			}
			return nil
		})
	}()
	// Integrated preparations have nothing to cancel.
	if err != nil {
		return err
	}

	// Admin address repair takes segment locks before row locks, so it needs
	// its own transaction. Wait for admission before it occupies a connection.
	release, err := c.Admission.Acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	deadlineCtx, cancel := context.WithTimeout(ctx, c.Config.MachineCreationTimeout)
	defer cancel()
	c.reconcileHostAdminAddressesAfterCommit(deadlineCtx, hostMachineID)
	return nil
}

// reconcileDesiredBootInterface is `reconcile_desired_boot_interface`.
func reconcileDesiredBootInterface(ctx context.Context, q Querier, machineID machinemodel.HostMachineID, declaredPrimary *nettype.MAC) error {
	desired, err := machinedb.GetDesiredBootInterface(ctx, q, machineID)
	if err != nil {
		return err
	}
	var current machinemodel.MachineBootInterfaceTarget
	if desired != nil {
		current = desired.Value
		if _, isPair := current.(machinemodel.MachineBootInterfaceTargetPair); isPair {
			return nil
		}
	}

	interfaces, err := loadMachineInterfaces(ctx, q, machineID.MachineID)
	if err != nil {
		return err
	}
	lockGroup := func() error {
		locked, err := machinedb.TryLockGroupForUpdate(ctx, q, machineID.MachineID)
		if err != nil {
			return err
		}
		if !locked {
			return failedPreconditionf("machine group for %s changed or is busy; retry", machineID)
		}
		return nil
	}
	if current == nil {
		target, ok := interfaces.proposedInitialBootInterfaceTarget()
		if !ok {
			return nil
		}
		if err := lockGroup(); err != nil {
			return err
		}
		targetMac := nettype.MAC(machinemodel.BootInterfaceTargetMacAddress(target))
		source := modelSelectionSource[initialSelectionSource(targetMac, nil, declaredPrimary)]
		_, err := machinedb.InitializeDesiredBootInterfaceIfUnset(ctx, q, machineID, target, source)
		return err
	}
	// A MAC-only target: add the Redfish id of the already designated MAC.
	mac := machinemodel.BootInterfaceTargetMacAddress(current)
	interfaceID, ok := interfaces.resolveInterfaceID(nettype.MAC(mac))
	if !ok {
		return nil
	}
	if err := lockGroup(); err != nil {
		return err
	}
	_, err = machinedb.EnrichDesiredBootInterfaceID(ctx, q, machineID, mac, interfaceID)
	return err
}

// reconcileDesiredBootInterfaces is `reconcile_desired_boot_interfaces`.
func (r *HostReconciler) reconcileDesiredBootInterfaces(ctx context.Context) error {
	c := r.Creator
	var afterID *machinemodel.HostMachineID
	for {
		machineIDs, err := machinedb.FindIncompleteDesiredBootInterfaceMachineIDs(ctx, c.Pool, afterID, desiredBootInterfaceReconcilePageSize)
		if err != nil {
			return err
		}
		if len(machineIDs) == 0 {
			return nil
		}
		afterID = &machineIDs[len(machineIDs)-1]

		for _, machineID := range machineIDs {
			tx, err := c.Pool.BeginTx(ctx, nil)
			if err != nil {
				r.desiredBootInterfaceFailed(machineID, err)
				return err
			}
			if err := reconcileDesiredBootInterface(ctx, tx, machineID, nil); err != nil {
				if rollbackErr := tx.Rollback(); rollbackErr != nil {
					slog.Error("site-explorer desired boot-interface reconciliation failure: rollback failed", "error", rollbackErr)
				}
				r.desiredBootInterfaceFailed(machineID, err)
				continue
			}
			if err := tx.Commit(); err != nil {
				r.desiredBootInterfaceFailed(machineID, err)
			}
		}
	}
}

// lockAllAdminSegments is `machine_interface::lock_all_admin_segments`
// (machine_interface.rs:2677): every admin segment, exclusively.
func lockAllAdminSegments(ctx context.Context, q Querier) error {
	// network_segment::list_segment_ids (network_segment.rs:427)
	query := "SELECT id FROM network_segments where network_segment_type=$1"
	rows, err := q.QueryContext(ctx, query, "admin")
	if err != nil {
		return queryErr(query, err)
	}
	var segmentIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return queryErr(query, err)
		}
		segmentIDs = append(segmentIDs, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return queryErr(query, err)
	}
	if err := rows.Close(); err != nil {
		return queryErr(query, err)
	}
	if err := lockSegments(ctx, q, segmentIDs, false); err != nil {
		return queryErr("SELECT pg_advisory_xact_lock(hashtextextended($1::text, 0))", err)
	}
	return nil
}
