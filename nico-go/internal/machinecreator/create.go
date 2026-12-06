package machinecreator

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"sort"
	"strings"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/resourcepool"
)

// Port of crates/site-explorer/src/inventory_creator/machine_creator/mod.rs:
// `MachineCreator`, `CreationRun`, `CreationBudget`.
//
// The zero-DPU host path is in zero_dpu.go.

// AdmissionGate is Core's process-wide admin-lock admission gate
// (`machine_interface::admin_lock_admission`). Core shares one gate between
// DHCP, DiscoverMachine and machine creation; pass the gate the rest of the
// process uses.
type AdmissionGate interface {
	// Acquire waits for a permit; release returns it.
	Acquire(ctx context.Context) (release func(), err error)
	// Permits is `admin_lock_admission_permits()`.
	Permits() int
}

type semaphoreGate chan struct{}

// NewAdmissionGate is a gate of its own with this many permits.
func NewAdmissionGate(permits int) AdmissionGate { return make(semaphoreGate, max(permits, 1)) }

func (g semaphoreGate) Acquire(ctx context.Context) (func(), error) {
	select {
	case g <- struct{}{}:
		return func() { <-g }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (g semaphoreGate) Permits() int { return cap(g) }

// AdminAddressReconciler is
// `machine_interface::reconcile_admin_addresses_after_commit`: normalize a
// created host's admin address ownership in its own transaction. internal/core
// ports it unexported (reconcileAdminAddressesAfterCommit).
type AdminAddressReconciler interface {
	ReconcileAdminAddressesAfterCommit(ctx context.Context, hostMachineID machinemodel.HostMachineID) error
}

// MachineInfoProvider is the part of Rust's `MachineInfoProvider` creation
// uses: `validate_profile` for the rack profile with this id.
type MachineInfoProvider interface {
	ValidateProfile(rackProfileID string) error
}

// Config is the part of `SiteExplorerConfig` and the creator's site policy
// this package reads.
type Config struct {
	// DpuPolicy is `dpu_policy`.
	DpuPolicy *HostDpuPolicy
	// MachinesCreatedPerRun is `machines_created_per_run`.
	MachinesCreatedPerRun uint64
	// MachineCreationConcurrency is `machine_creation_concurrency`.
	MachineCreationConcurrency uint64
	// MachineCreationTimeout is `machine_creation_timeout`.
	MachineCreationTimeout time.Duration
	// SwitchAndPowerShelfPassInterval is `switch_and_power_shelf_pass_interval`.
	SwitchAndPowerShelfPassInterval time.Duration
	// AdminFnnEnabled is `admin_fnn_enabled`.
	AdminFnnEnabled bool
	// RetainedBootInterfaceWindow is `retained_boot_interface_window`.
	RetainedBootInterfaceWindow *time.Duration
	// DpfEnabledAtSite is `dpf_enabled_at_site`.
	DpfEnabledAtSite bool
}

// Creation outcomes (`ManagedHostCreationFinished` variants).
const (
	OutcomeCreated           = "created"
	OutcomeSkippedExisting   = "skipped_existing"
	OutcomeSkippedUnexpected = "skipped_unexpected"
	OutcomeFailed            = "failed"
)

// Creation stages (`ManagedHostCreationStage`).
const (
	StageAdmissionWait     = "admission_wait"
	StageTransaction       = "transaction"
	StageAfterCommitRepair = "after_commit_repair"
)

// CreationFinished is `ManagedHostCreationFinished`.
type CreationFinished struct {
	Outcome       string
	Latency       time.Duration
	HostBmcIP     netip.Addr
	HostMachineID *machinemodel.HostMachineID
	DpuCount      int
	Error         string
}

// Events receives the Events Core emits through its Instrumentation. Every
// field may be nil.
type Events struct {
	// CreationFinished is `ManagedHostCreationFinished`.
	CreationFinished func(CreationFinished)
	// StageFinished is `ManagedHostCreationStageFinished`.
	StageFinished func(stage string, latency time.Duration)
	// AdminAddressReconcileFailed is
	// `SiteExplorerHostAdminAddressReconcileFailed`.
	AdminAddressReconcileFailed func(hostMachineID machinemodel.HostMachineID, err string)
}

// Creator is `MachineCreator`.
type Creator struct {
	// Pool is the database pool.
	Pool *sql.DB
	// Config is the site explorer configuration.
	Config Config
	// Registry is the resource pool registry.
	Registry *resourcepool.Registry
	// Pools is `common_pools` as `db::machine::create` uses it.
	Pools machinedb.DpuPools
	// Admission is the admin-lock admission gate.
	Admission AdmissionGate
	// AdminAddresses runs the after-commit admin address repair.
	AdminAddresses AdminAddressReconciler
	// RackProfiles holds the configured rack profile ids (`rack_profiles`).
	RackProfiles map[string]struct{}
	// MachineInfo is `machine_info_provider`; nil is `None`.
	MachineInfo MachineInfoProvider
	// Events receives Core's Events.
	Events Events
}

// creationConcurrency is `creation_concurrency`: the configured value, at
// least 1 and at most one below the admission permit count.
func creationConcurrency(configured uint64, admissionPermits int) int {
	ceiling := max(admissionPermits-1, 1)
	c := int(min(configured, uint64(1<<31)))
	c = max(c, 1)
	if c > ceiling {
		slog.Warn("machine_creation_concurrency exceeds the admin-lock admission permits minus one; using the ceiling",
			"configured", c, "ceiling", ceiling, "admission_permits", admissionPermits)
	}
	return min(c, ceiling)
}

// managedHostCreation is `ManagedHostCreation`.
type managedHostCreation struct {
	outcome       string
	hostMachineID machinemodel.HostMachineID
}

func modelMachineID(id explorermodel.MachineID) (machinemodel.MachineID, error) {
	return machinemodel.ParseMachineID(id.String())
}

// dpuMachineID is `machine_id_if_valid_report` as a database id.
func dpuMachineID(dpu *explorermodel.ExploredDpu) (machinemodel.MachineID, error) {
	id, err := dpu.MachineIDIfValidReport()
	if err != nil {
		return machinemodel.MachineID{}, err
	}
	return modelMachineID(id)
}

// hostDpuResources is `HostDpuResources`.
type hostDpuResources struct {
	existingHost      *machinemodel.HostMachineID
	reservations      []DpuLoopbackReservation
	reservationsByDpu map[machinemodel.MachineID]int
	loopbacks         []*preparedDpuLoopback
	asns              []*preparedDpuAsn
}

func (c *Creator) stage(stage string, start time.Time) {
	if c.Events.StageFinished != nil {
		c.Events.StageFinished(stage, time.Since(start))
	}
}

// CreateManagedHost is `MachineCreator::create_managed_host`: create the
// machines of an identified managed host. created is true only when new
// machines have been created; an existing host is left unchanged.
func (c *Creator) CreateManagedHost(ctx context.Context, exploredHost *explorermodel.ExploredManagedHost, report *explorermodel.EndpointExplorationReport, expected *ExpectedMachine) (created bool, err error) {
	creation, err := c.createManagedHostWithSelection(ctx, exploredHost, report, expected, nil)
	if err != nil {
		return false, err
	}
	return creation.outcome == OutcomeCreated, nil
}

// createManagedHostWithSelection is `create_managed_host_with_selection`.
func (c *Creator) createManagedHostWithSelection(ctx context.Context, exploredHost *explorermodel.ExploredManagedHost, report *explorermodel.EndpointExplorationReport,
	expected *ExpectedMachine, selection *explorermodel.HostPrimaryInterfaceSelection) (managedHostCreation, error) {
	var none managedHostCreation
	if expected == nil {
		slog.Warn("Refusing to create managed host, expected machines entry not found", "host_bmc_ip_address", exploredHost.HostBmcIP)
		return managedHostCreation{outcome: OutcomeSkippedUnexpected}, nil
	}

	dpuIDs := make([]machinemodel.MachineID, len(exploredHost.Dpus))
	typedDpuIDs := make([]machinemodel.DpuMachineID, len(exploredHost.Dpus))
	for i := range exploredHost.Dpus {
		id, err := dpuMachineID(&exploredHost.Dpus[i])
		if err != nil {
			return none, err
		}
		dpuIDs[i] = id
		if typedDpuIDs[i], err = id.AsDpu(); err != nil {
			return none, err
		}
	}
	associations, err := machinedb.LoadDpuHostAssociations(ctx, c.Pool, typedDpuIDs)
	if err != nil {
		return none, err
	}
	var existingHost *machinemodel.HostMachineID
	if host, found, err := associations.CommonHostMachineID(); err != nil {
		return none, err
	} else if found {
		existingHost = &host
	}
	policy := ResolveHostDpuPolicy(&expected.DpuPolicy, c.Config.DpuPolicy)
	var reservations []DpuLoopbackReservation
	if existingHost == nil && !(len(dpuIDs) == 0 && !policy.ExpectsManagedDpus()) {
		// Existing hosts ignore future ingestion intent. Nic and Ignore
		// retain declarations without allocating loopbacks.
		if reservations, err = findReservationsForMachine(ctx, c.Pool, expected.BmcMacAddress); err != nil {
			return none, err
		}
	}
	if len(dpuIDs) == 0 && len(reservations) > 0 {
		return none, internalf("DPU loopback declarations exist but discovery reported no DPUs; defer creation")
	}
	reservationsByDpu := map[machinemodel.MachineID]int{}
	for index := range reservations {
		reservation := &reservations[index]
		var matching []int
		for i := range exploredHost.Dpus {
			if mac := dpuOobMacAddress(exploredHost.Dpus[i].Report); mac != nil && *mac == reservation.DpuOobNet0MacAddress {
				matching = append(matching, i)
			}
		}
		if len(matching) != 1 {
			var reported []string
			for i := range exploredHost.Dpus {
				if mac := dpuOobMacAddress(exploredHost.Dpus[i].Report); mac != nil {
					reported = append(reported, mac.String())
				}
			}
			return none, internalf("cannot resolve DPU loopback MAC %s unambiguously from discovery (%d matching DPUs; selected OS/admin MACs: [%s]); defer creation",
				reservation.DpuOobNet0MacAddress, len(matching), strings.Join(reported, ", "))
		}
		id := dpuIDs[matching[0]]
		if _, dup := reservationsByDpu[id]; dup {
			return none, internalf("multiple loopback MAC declarations resolve to DPU %s; defer creation", id)
		}
		reservationsByDpu[id] = index
	}

	// Resolve siblings together. Core runs the preparations concurrently
	// (`join_all`); Integrated preparation holds nothing, so they run here
	// one after the other, in report order, and every one is drained.
	resources := &hostDpuResources{existingHost: existingHost, reservations: reservations, reservationsByDpu: reservationsByDpu}
	var preparationErr error
	for _, id := range dpuIDs {
		var requestedV4, requestedV6 *netip.Addr
		if index, ok := reservationsByDpu[id]; ok {
			requestedV4, requestedV6 = reservations[index].LoopbackIPv4, reservations[index].LoopbackIPv6
		}
		var loopback *preparedDpuLoopback
		var loopbackErr error
		if existingHost != nil {
			// Existing hosts skip creation before attachment, so they need
			// no IPv6 preparation.
			loopback, loopbackErr = c.prepareLoopback(ctx, id, false, nil, nil)
		} else {
			loopback, loopbackErr = c.prepareLoopback(ctx, id, true, requestedV4, requestedV6)
		}
		asn, asnErr := c.prepareAsn(ctx, id)
		if loopbackErr == nil {
			resources.loopbacks = append(resources.loopbacks, loopback)
		} else if preparationErr == nil {
			preparationErr = loopbackErr
		}
		if asnErr == nil {
			resources.asns = append(resources.asns, asn)
		} else if preparationErr == nil {
			preparationErr = asnErr
		}
	}
	// Integrated preparations hold no provider reservation: there is nothing
	// to cancel after the attempt (`PreparedDpuLoopback::cancel`).
	if preparationErr != nil {
		return none, preparationErr
	}

	// acquire_admin_admission: without a provider reservation the wait has
	// no deadline but still observes cancellation.
	admissionStart := time.Now()
	release, err := c.Admission.Acquire(ctx)
	c.stage(StageAdmissionWait, admissionStart)
	if err != nil {
		return none, &CancelledError{Operation: "DPU admin lock admission"}
	}
	defer release()
	// The deadline starts with the permit, so the admission wait does not
	// shorten it.
	deadlineCtx, cancel := context.WithTimeout(ctx, c.Config.MachineCreationTimeout)
	defer cancel()
	transactionStart := time.Now()
	creation, err := c.createManagedHostInTransaction(deadlineCtx, exploredHost, report, expected, selection, resources)
	if err != nil && deadlineCtx.Err() != nil && ctx.Err() == nil {
		// The transaction was still running at the deadline: its context
		// ended, which rolls it back and discards the connection.
		err = internalf("managed host creation transaction exceeded machine_creation_timeout and was abandoned")
	}
	c.stage(StageTransaction, transactionStart)
	if err != nil {
		return none, err
	}

	if creation.outcome == OutcomeCreated {
		// Normalize host admin address ownership now that every DPU-backed
		// host interface is attached and the primary flags are committed.
		repairStart := time.Now()
		c.reconcileHostAdminAddressesAfterCommit(deadlineCtx, creation.hostMachineID)
		c.stage(StageAfterCommitRepair, repairStart)
	}
	return creation, nil
}

// reconcileHostAdminAddressesAfterCommit is
// `reconcile_host_admin_addresses_after_commit`.
func (c *Creator) reconcileHostAdminAddressesAfterCommit(deadlineCtx context.Context, hostMachineID machinemodel.HostMachineID) {
	err := c.AdminAddresses.ReconcileAdminAddressesAfterCommit(deadlineCtx, hostMachineID)
	if err == nil {
		return
	}
	message := err.Error()
	if errors.Is(deadlineCtx.Err(), context.DeadlineExceeded) {
		message = "admin address repair exceeded machine_creation_timeout and was abandoned"
	}
	if c.Events.AdminAddressReconcileFailed != nil {
		c.Events.AdminAddressReconcileFailed(hostMachineID, message)
	}
}

// createManagedHostInTransaction is `create_managed_host_in_transaction`:
// create the inventory in one transaction, holding the admin segment locks in
// allocation mode for a new DPU-backed host. An existing host causes a
// read-only rollback.
func (c *Creator) createManagedHostInTransaction(ctx context.Context, exploredHost *explorermodel.ExploredManagedHost, report *explorermodel.EndpointExplorationReport,
	expected *ExpectedMachine, selection *explorermodel.HostPrimaryInterfaceSelection, resources *hostDpuResources) (managedHostCreation, error) {
	var none managedHostCreation
	skippedExisting := managedHostCreation{outcome: OutcomeSkippedExisting}
	machineData := &expected.Data
	tx, err := c.Pool.BeginTx(ctx, nil)
	if err != nil {
		return none, err
	}
	// Every return but the commit rolls back, as dropping Core's transaction
	// does.
	defer tx.Rollback() //nolint:errcheck // no-op after commit

	policy := ResolveHostDpuPolicy(&expected.DpuPolicy, c.Config.DpuPolicy)
	if resources.existingHost == nil && (len(exploredHost.Dpus) > 0 || policy.ExpectsManagedDpus()) {
		// Preparation can call a provider outside this transaction. Fence
		// all host intent before taking admin or interface locks so a
		// concurrent edit retries instead of attaching stale reservations.
		if err := lockReservationsForMachine(ctx, tx, expected.BmcMacAddress); err != nil {
			return none, err
		}
		reservations, err := findReservationsForMachine(ctx, tx, expected.BmcMacAddress)
		if err != nil {
			return none, err
		}
		if !sameReservations(reservations, resources.reservations) {
			return none, internalf("DPU loopback declarations changed during preparation; retry creation")
		}
	}
	checkIdentities := func() error {
		for _, prepared := range resources.loopbacks {
			if err := prepared.checkIdentity(ctx, tx); err != nil {
				return err
			}
		}
		for _, prepared := range resources.asns {
			if err := prepared.checkIdentity(ctx, tx); err != nil {
				return err
			}
		}
		return nil
	}
	if err := checkIdentities(); err != nil {
		return none, err
	}

	// `ManagedHost::init`: the host machine id, set once the host exists.
	var hostMachineID *machinemodel.HostMachineID

	// Zero-dpu case: If the explored host had no DPUs, we can create the machine now
	if len(exploredHost.Dpus) == 0 {
		host, err := c.createZeroDpuHost(ctx, tx, exploredHost, report, expected)
		if err != nil {
			return none, err
		}
		if host == nil {
			if err := tx.Rollback(); err != nil {
				return none, err
			}
			return skippedExisting, nil
		}
		hostMachineID = host
		slog.Info("Created managed_host with zero DPUs")
	}

	dpuIDs := make([]machinemodel.MachineID, len(exploredHost.Dpus))
	typedDpuIDs := make([]machinemodel.DpuMachineID, len(exploredHost.Dpus))
	for i := range exploredHost.Dpus {
		// machine_id_if_valid_report makes sure that all optional fields on
		// the DPU report are actually set and returns the machine id.
		if dpuIDs[i], err = dpuMachineID(&exploredHost.Dpus[i]); err != nil {
			return none, err
		}
		if typedDpuIDs[i], err = dpuIDs[i].AsDpu(); err != nil {
			return none, err
		}
	}

	associations, err := machinedb.LoadDpuHostAssociations(ctx, tx, typedDpuIDs)
	if err != nil {
		return none, err
	}
	existingHost, existingFound, err := associations.CommonHostMachineID()
	if err != nil {
		return none, err
	}
	// An attempt that skipped ingestion intent must not become a creation.
	if resources.existingHost != nil && (!existingFound || *resources.existingHost != existingHost) {
		return none, internalf("DPU host attachments changed during preparation; retry creation")
	}
	if existingFound {
		// A stale creation candidate can already have an attached host. The
		// complete DPU set was validated above; leave existing state unchanged.
		if err := tx.Rollback(); err != nil {
			return none, err
		}
		return skippedExisting, nil
	}

	// Advisory-lock the admin segments, in the allocators' mode, before the
	// first machine-interface row write (`attach_dpu_to_host` allocates each
	// DPU-backed host link), so the allocator's own segment locks re-acquire
	// held keys and this transaction never requests a segment lock after a
	// row lock.
	if len(exploredHost.Dpus) > 0 {
		if err := lockAllAdminSegmentsForAllocation(ctx, tx); err != nil {
			return none, err
		}
		// IPv4 allocation uses shared segment locks; force cleanup needs
		// them exclusively. Recheck after that fence and hold it through
		// creation, so an intervening create/delete cannot become absence.
		if err := checkIdentities(); err != nil {
			return none, err
		}
	}

	for i := range exploredHost.Dpus {
		dpu := &exploredHost.Dpus[i]
		dpuID := dpuIDs[i]
		created, err := c.createDpu(ctx, tx, dpu, dpuID)
		if err != nil {
			return none, err
		}
		if !created {
			return none, internalf("BUG: DPU machine %s was already found, but we already verified that it did not exist?", dpuID)
		}

		// Creating a DPU leaves an already-owned interface alone. Before
		// committing a reservation, require the same ownership as a restore.
		if index, ok := resources.reservationsByDpu[dpuID]; ok {
			reservation := &resources.reservations[index]
			owns, err := dpuOwnsOobMac(ctx, tx, dpuID, reservation.DpuOobNet0MacAddress)
			if err != nil {
				return none, err
			}
			if !owns {
				return none, internalf("cannot verify ownership of loopback MAC %s for DPU %s; defer creation", reservation.DpuOobNet0MacAddress, dpuID)
			}
		}
		host, err := c.attachDpuToHost(ctx, tx, exploredHost, hostMachineID, dpu, dpuID, machineData)
		if err != nil {
			return none, err
		}
		hostMachineID = &host
	}

	// Every host link exists before the machine-group configuration updates.
	for _, prepared := range resources.loopbacks {
		if err := c.attachLoopback(ctx, tx, prepared); err != nil {
			return none, err
		}
	}
	for _, prepared := range resources.asns {
		if err := c.attachAsn(ctx, tx, prepared); err != nil {
			return none, err
		}
	}

	// Now since all DPUs are created, update host and DPUs state correctly.
	if hostMachineID == nil {
		return none, internalf("Failed to get machine ID for host: %s", exploredHost.HostBmcIP)
	}
	host := *hostMachineID

	if err := machinedb.UpdateState(ctx, tx, host, machinemodel.ManagedHostStateConfigureAstra{ConfigureAstraState: machinemodel.ConfigureAstraStateEnableNics{}}); err != nil {
		return none, err
	}

	possible, err := c.dpfBasedDpuProvisioningPossible(ctx, tx, host)
	if err != nil {
		return none, err
	}
	if possible {
		if err := machinedb.MarkMachineIngestionDoneWithDpf(ctx, tx, host.MachineID); err != nil {
			return none, err
		}
	}

	var rackProfileID *string
	if machineData.RackID != nil {
		slog.Info("Ensuring rack exists for host machine", "rack_id", *machineData.RackID, "host_machine_id", host.String())
		rack, err := ensureRackExists(ctx, tx, *machineData.RackID)
		if err != nil {
			return none, err
		}
		if rack != nil {
			rackProfileID = rack.RackProfileID
		}
	}

	// Own a declared integrated boot NIC so a managed-DPU host can boot from
	// it while its DPUs stay managed. Only for hosts with explored DPUs.
	if len(exploredHost.Dpus) > 0 {
		if err := c.ownDeclaredHostBootNic(ctx, tx, host, report, expected); err != nil {
			return none, err
		}
	}

	if err := initializeDesiredBootInterface(ctx, tx, host, selection, expected.DeclaredPrimaryMac()); err != nil {
		return none, err
	}

	if machineData.RackID != nil && c.MachineInfo != nil {
		if rackProfileID == nil {
			return none, &InvalidArgumentError{Message: fmt.Sprintf(
				"rack %s has no rack_profile_id for RMS slot and tray lookup for host machine %s", *machineData.RackID, host)}
		}
		if _, ok := c.RackProfiles[*rackProfileID]; !ok {
			return none, &InvalidArgumentError{Message: fmt.Sprintf(
				"rack profile %s is not configured for RMS slot and tray lookup for host machine %s", *rackProfileID, host)}
		}
		if err := c.MachineInfo.ValidateProfile(*rackProfileID); err != nil {
			return none, &InvalidArgumentError{Message: err.Error()}
		}
	}

	if err := tx.Commit(); err != nil {
		return none, err
	}
	return managedHostCreation{outcome: OutcomeCreated, hostMachineID: host}, nil
}

// dpfBasedDpuProvisioningPossible is
// `MachineCreator::dpf_based_dpu_provisioning_possible` over the model
// function of the same name with `reprovisioning_case = false`.
func (c *Creator) dpfBasedDpuProvisioningPossible(ctx context.Context, q Querier, host machinemodel.HostMachineID) (bool, error) {
	snapshot, err := machinedb.LoadSnapshot(ctx, q, host.MachineID, machinedb.LoadSnapshotOptions{})
	if err != nil {
		return false, err
	}
	if snapshot == nil {
		return false, internalf("managed host %s disappeared while being created", host)
	}
	// DPF is disabled at site.
	if !c.Config.DpfEnabledAtSite {
		return false, nil
	}
	// DPF should be enabled for host.
	if !snapshot.HostSnapshot.Row.Dpf.Enabled {
		slog.Info("DPF based DPU provisioning is not possible because DPF is not enabled for the host.", "machine_id", host.String())
		return false, nil
	}
	if len(snapshot.DpuSnapshots) == 0 {
		slog.Info("DPF based DPU provisioning is not possible because the host has no DPUs.", "machine_id", host.String())
		return false, nil
	}
	// All DPUs should not be Bluefield 2.
	for _, dpu := range snapshot.DpuSnapshots {
		partNumber, ok, err := dpuPartNumber(dpu.HardwareInfo)
		if err != nil {
			return false, err
		}
		if ok && machinemodel.IsBf2DpuPartNumber(partNumber) {
			slog.Info("DPF-based DPU provisioning is not possible because some DPUs are BlueField-2", "machine_id", host.String())
			return false, nil
		}
	}
	// All DPUs support BFB install via Redfish.
	for _, dpu := range snapshot.DpuSnapshots {
		// machinemodel's SupportsBfbInstall refuses firmware versions that
		// are not dotted decimal ("24.10-17"); see version_compare.go.
		supported := supportsBfbInstall(dpu.Row.BmcInfo.FirmwareVersion)
		if !supported {
			slog.Info("DPF based DPU provisioning is not possible because some DPUs do not support BFB install via Redfish.")
			return false, nil
		}
	}
	return true, nil
}

// createDpu is `create_dpu` with `create_dpu_machine`: create the DPU
// machine, own its OOB interface and write its topology. created is false
// when the DPU machine already exists.
func (c *Creator) createDpu(ctx context.Context, q Querier, dpu *explorermodel.ExploredDpu, dpuID machinemodel.MachineID) (created bool, err error) {
	existing, err := machinedb.FindOne(ctx, q, dpuID, machinedb.MachineSearchConfig{})
	if err != nil {
		return false, err
	}
	if existing != nil {
		// Do nothing if machine exists. It'll be reprovisioned via redfish
		return false, nil
	}
	// Prepared loopbacks and ASN attach after all host interfaces exist:
	// `common_pools` is None here.
	if _, err := machinedb.Create(ctx, q, nil, dpuID, machinemodel.ManagedHostStateCreated{}, nil, machinemodel.CurrentStateModelVersion); err != nil {
		slog.Error("Can't create DPU machine", "error", err)
		return false, err
	}
	slog.Info("Created DPU machine", "machine_id", dpuID.String())

	// ensure_dpu_oob_interface_ownership
	if oobMac := dpuOobMacAddress(dpu.Report); oobMac != nil {
		if _, err := ensureDpuOobInterfaceOwnership(ctx, q, dpuID, *oobMac); err != nil {
			return false, err
		}
	}
	hw, err := dpu.HardwareInfo()
	if err != nil {
		return false, err
	}
	if err := updateMachineTopology(ctx, q, dpuID, dpu.BmcInfo(), hw); err != nil {
		return false, err
	}
	return true, nil
}

// updateMachineTopology is `update_machine_topology`.
func updateMachineTopology(ctx context.Context, q Querier, machineID machinemodel.MachineID, bmcInfo explorermodel.BmcInfo, hw *explorermodel.HardwareInfo) error {
	if _, err := machinedb.CreateOrUpdateTopology(ctx, q, machineID, hw); err != nil {
		return err
	}
	// Forge scout will update this topology with a full information.
	if err := machinedb.SetTopologyUpdateNeeded(ctx, q, machineID, true); err != nil {
		return err
	}
	// call enrich_mac_address to fill the MAC address info from the machine_interfaces table
	if err := enrichMacAddress(ctx, q, &bmcInfo, "SiteExplorer::update_machine_topology", machineID, true); err != nil {
		return err
	}
	return updateBmcNetworkIntoMachineInterfaces(ctx, q, machineID, &bmcInfo)
}

// attachDpuToHost is `attach_dpu_to_host`: create or reuse the host's admin
// interface behind this DPU and attach it to the host machine, creating the
// host machine for the first DPU.
func (c *Creator) attachDpuToHost(ctx context.Context, q Querier, exploredHost *explorermodel.ExploredManagedHost, hostMachineID *machinemodel.HostMachineID,
	dpu *explorermodel.ExploredDpu, dpuID machinemodel.MachineID, machineData *machinedb.ExpectedMachineData) (machinemodel.HostMachineID, error) {
	var none machinemodel.HostMachineID
	hw, err := dpu.HardwareInfo()
	if err != nil {
		return none, err
	}
	// Create Host proactively. In case host interface is created, this
	// method will return existing one, instead creating new everytime.
	hostInterface, err := createHostMachineDpuInterfaceProactively(ctx, q, hw, dpuID, c.Config.AdminFnnEnabled, c.Config.RetainedBootInterfaceWindow)
	if err != nil {
		return none, err
	}
	if hostInterface.MachineID != nil {
		return none, internalf("The host's machine interface for DPU %s already has the machine ID set--something is wrong: %+v", dpuID, *hostInterface)
	}

	// configure_host_machine
	var host machinemodel.HostMachineID
	if hostMachineID != nil {
		// This is not the primary interface for this host. The primary
		// interface *must* have already been created for this host.
		if err := setPrimaryInterface(ctx, q, hostInterface.ID, false); err != nil {
			return none, err
		}
		host = *hostMachineID
	} else {
		// This is the primary interface for the host: generate the host id
		// from *this* DPU's hardware info and create the host machine.
		if host, err = c.createHostFromDpuHwInfo(ctx, q, exploredHost, hw, machineData); err != nil {
			return none, err
		}
		slog.Info("Created host machine proactively in site-explorer", "host_machine_interface_id", hostInterface.ID, "machine_id", host.String())
		if err := setPrimaryInterface(ctx, q, hostInterface.ID, true); err != nil {
			return none, err
		}
	}

	if err := associateInterfaceWithMachine(ctx, q, hostInterface.ID, host.MachineID); err != nil {
		return none, err
	}
	return host, nil
}

// createHostFromDpuHwInfo is `create_host_from_dpu_hw_info`.
func (c *Creator) createHostFromDpuHwInfo(ctx context.Context, q Querier, exploredHost *explorermodel.ExploredManagedHost, dpuHw *explorermodel.HardwareInfo,
	machineData *machinedb.ExpectedMachineData) (machinemodel.HostMachineID, error) {
	var none machinemodel.HostMachineID
	predicted, err := explorermodel.HostIDFromDpuHardwareInfo(dpuHw)
	if err != nil {
		return none, &InvalidArgumentError{Message: fmt.Sprintf("hardware info missing: %s", err)}
	}
	predictedID, err := modelMachineID(predicted)
	if err != nil {
		return none, err
	}
	if _, err := machinedb.Create(ctx, q, c.Pools, predictedID, machinemodel.ManagedHostStateCreated{}, machineData, machinemodel.CurrentStateModelVersion); err != nil {
		return none, err
	}
	if err := updateMachineTopology(ctx, q, predictedID, exploredHost.BmcInfo(), &explorermodel.HardwareInfo{}); err != nil {
		return none, err
	}
	// PredictedHostMachineId::try_from
	if predictedID.MachineType() != machinemodel.MachineTypePredictedHost {
		return none, internalf("expected a predicted host machine ID, got %s", predictedID)
	}
	return predictedID.AsHost()
}

// ownDeclaredHostBootNic is `own_declared_host_boot_nic`.
func (c *Creator) ownDeclaredHostBootNic(ctx context.Context, q Querier, host machinemodel.HostMachineID, report *explorermodel.EndpointExplorationReport, expected *ExpectedMachine) error {
	declared := expected.DeclaredPrimaryMac()
	if declared == nil {
		return nil
	}
	declaredMac := *declared

	existing, err := interfacesByMAC(ctx, q, declaredMac)
	if err != nil {
		return err
	}
	if len(existing) > 0 {
		iface := &existing[0]
		if iface.MachineID != nil {
			// Owned by THIS host already (e.g. a declared DPU host-PF): its
			// primary flag is settled by the DPU attach / promotion paths.
			// Owned by a DIFFERENT machine: surface it.
			if *iface.MachineID != host.String() {
				return &AlreadyFoundError{Kind: "MachineInterface", ID: declaredMac.String()}
			}
			return nil
		}
		// The integrated NIC leased before ingestion: adopt its anonymous
		// row as the host's sole primary, demoting the interim DPU primary.
		if err := demotePrimaryInterfacesForMachine(ctx, q, host.MachineID); err != nil {
			return err
		}
		if !iface.Primary {
			if err := setPrimaryInterface(ctx, q, iface.ID, true); err != nil {
				return err
			}
		}
		if err := associateInterfaceWithMachine(ctx, q, iface.ID, host.MachineID); err != nil {
			return err
		}
		slog.Info("Adopted declared integrated boot NIC as the managed-DPU host's primary",
			"declared_mac_address", declaredMac.String(), "host_machine_id", host.String())
		return nil
	}

	// A prediction may already exist from a prior ingestion of this host.
	prediction, err := predictedInterfaceByMAC(ctx, q, declaredMac)
	if err != nil {
		return err
	}
	if prediction != nil {
		if prediction.MachineID != host.String() {
			return &AlreadyFoundError{Kind: "PredictedMachineInterface", ID: declaredMac.String()}
		}
		return nil
	}

	// Not yet leased: mint a HostInband prediction carrying primary.
	var bootInterfaceID *string
	if id, ok := report.FindInterfaceIDForMac(declaredMac); ok {
		bootInterfaceID = &id
	}
	if err := createPredictedInterface(ctx, q, host.MachineID, declaredMac, "host_inband", bootInterfaceID, true); err != nil {
		return err
	}
	slog.Info("Minted HostInband boot-NIC prediction for managed-DPU host's declared integrated primary",
		"declared_mac_address", declaredMac.String(), "host_machine_id", host.String())
	return nil
}

// --- CreationRun -------------------------------------------------------------

// creationBudget is `CreationBudget`: the per-run creation cap applied at
// dispatch. In-flight creations count against the cap.
type creationBudget struct {
	cap         uint64
	concurrency int
	inFlight    int
	created     uint64
}

func (b *creationBudget) exhausted() bool   { return b.created+uint64(b.inFlight) >= b.cap }
func (b *creationBudget) canDispatch() bool { return b.inFlight < b.concurrency && !b.exhausted() }
func (b *creationBudget) dispatched()       { b.inFlight++ }
func (b *creationBudget) finished(created bool) {
	b.inFlight--
	if created {
		b.created++
	}
}

// CreationProgress is why `CreateHosts` returned.
type CreationProgress int

const (
	// CreationDone: every pending host within the cap has had its attempt.
	CreationDone CreationProgress = iota
	// CreationPassDue: `switch_and_power_shelf_pass_interval` has elapsed
	// and hosts remain to dispatch. Nothing is in flight, so the caller can
	// run the switch and power shelf pass and call CreateHosts again.
	CreationPassDue
)

// CreationRun is `CreationRun`: the hosts of one run that still need a
// creation attempt, with the run's creation budget.
type CreationRun struct {
	creator       *Creator
	index         ExpectedIndex
	pending       []*IdentifiedManagedHost
	budget        creationBudget
	racksToEnsure []string
	passInterval  time.Duration
	lastPass      time.Time
}

func hostBmcIPs(host *explorermodel.ExploredManagedHost) []netip.Addr {
	out := []netip.Addr{host.HostBmcIP}
	for i := range host.Dpus {
		out = append(out, host.Dpus[i].BmcIP)
	}
	return out
}

// NewCreationRun is `MachineCreator::creation_run`. Hosts whose BMCs are all
// ingested are left to the host reconciler.
func (c *Creator) NewCreationRun(hosts []IdentifiedManagedHost, index ExpectedIndex, ingestedBmcIPs map[netip.Addr]struct{}) *CreationRun {
	skipped := 0
	var pending []*IdentifiedManagedHost
	racks := map[string]struct{}{}
	for i := range hosts {
		identified := &hosts[i]
		allIngested := true
		for _, ip := range hostBmcIPs(&identified.ExploredHost) {
			if _, ok := ingestedBmcIPs[ip]; !ok {
				allIngested = false
				break
			}
		}
		if allIngested {
			skipped++
			continue
		}
		hostBmcIP := identified.ExploredHost.HostBmcIP
		if _, ingested := ingestedBmcIPs[hostBmcIP]; !ingested {
			if expected := index.MatchedExpectedMachine(hostBmcIP); expected != nil && expected.Data.RackID != nil {
				racks[*expected.Data.RackID] = struct{}{}
			}
		}
		pending = append(pending, identified)
	}
	if skipped > 0 {
		slog.Info("Skipped existing hosts during machine creation", "skipped_existing_hosts", skipped)
	}
	racksToEnsure := make([]string, 0, len(racks))
	for id := range racks {
		racksToEnsure = append(racksToEnsure, id)
	}
	sort.Strings(racksToEnsure)
	return &CreationRun{
		creator: c,
		index:   index,
		pending: pending,
		budget: creationBudget{
			cap:         c.Config.MachinesCreatedPerRun,
			concurrency: creationConcurrency(c.Config.MachineCreationConcurrency, c.Admission.Permits()),
		},
		racksToEnsure: racksToEnsure,
		passInterval:  c.Config.SwitchAndPowerShelfPassInterval,
		lastPass:      time.Now(),
	}
}

// ensureRacksBeforeDispatch is `ensure_racks_before_dispatch`: create the
// rack rows in one short transaction before the first host is dispatched. A
// failure is logged; `ensure_rack_exists` in the host transaction remains the
// fallback.
func (c *Creator) ensureRacksBeforeDispatch(ctx context.Context, rackIDs []string) {
	err := c.inTx(ctx, func(tx *sql.Tx) error {
		for _, id := range rackIDs {
			if _, err := ensureRackExists(ctx, tx, id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		slog.Warn("Could not ensure the racks before dispatching their hosts; the host transactions retry",
			"rack_count", len(rackIDs), "error", err)
	}
}

type creationAttempt struct {
	created bool
	event   CreationFinished
}

// createIdentifiedHost is `create_identified_host`: one creation attempt,
// with the Event for its outcome.
func (c *Creator) createIdentifiedHost(ctx context.Context, identified *IdentifiedManagedHost, expected *ExpectedMachine) creationAttempt {
	start := time.Now()
	creation, err := c.createManagedHostWithSelection(ctx, &identified.ExploredHost, identified.Report, expected, identified.PrimaryInterfaceSelection)
	event := CreationFinished{Latency: time.Since(start)}
	switch {
	case err != nil:
		event.Outcome, event.HostBmcIP, event.Error = OutcomeFailed, identified.ExploredHost.HostBmcIP, err.Error()
	case creation.outcome == OutcomeCreated:
		host := creation.hostMachineID
		event.Outcome, event.HostBmcIP, event.HostMachineID, event.DpuCount = OutcomeCreated, identified.ExploredHost.HostBmcIP, &host, len(identified.ExploredHost.Dpus)
	default:
		event.Outcome = creation.outcome
	}
	return creationAttempt{created: err == nil && creation.outcome == OutcomeCreated, event: event}
}

// CreateHosts is `CreationRun::create_hosts`: create the pending hosts in
// order, up to `machine_creation_concurrency` at once, each in its own
// transaction under its own admission permit, and wait for every in-flight
// creation before returning. `machines_created_per_run` is applied at
// dispatch and counts in-flight creations.
func (r *CreationRun) CreateHosts(ctx context.Context, metrics *Metrics) CreationProgress {
	racks := r.racksToEnsure
	r.racksToEnsure = nil
	if len(racks) > 0 && !r.budget.exhausted() {
		r.creator.ensureRacksBeforeDispatch(ctx, racks)
	}
	results := make(chan creationAttempt)
	passDue := false
	for {
		for !passDue && r.budget.canDispatch() && len(r.pending) > 0 {
			identified := r.pending[0]
			r.pending = r.pending[1:]
			r.budget.dispatched()
			expected := r.index.MatchedExpectedMachine(identified.ExploredHost.HostBmcIP)
			go func() { results <- r.creator.createIdentifiedHost(ctx, identified, expected) }()
		}
		if r.budget.inFlight == 0 {
			break
		}
		attempt := <-results
		r.budget.finished(attempt.created)
		if attempt.created {
			metrics.CreatedMachines++
		}
		if r.creator.Events.CreationFinished != nil {
			r.creator.Events.CreationFinished(attempt.event)
		}
		if r.passInterval != 0 && time.Since(r.lastPass) >= r.passInterval {
			passDue = true
		}
	}

	hostsRemain := len(r.pending) > 0 && !r.budget.exhausted()
	if passDue && hostsRemain {
		r.lastPass = time.Now()
		return CreationPassDue
	}
	return CreationDone
}

// --- desired boot interface --------------------------------------------------

// machineInterfaces is `MachineInterfaces`: a machine's non-BMC interfaces
// and pending interface predictions.
type machineInterfaces struct {
	interfaces  []ifaceSnap
	predictions []predictedInterface
}

// loadMachineInterfaces is `MachineInterfaces::load`.
func loadMachineInterfaces(ctx context.Context, q Querier, machineID machinemodel.MachineID) (*machineInterfaces, error) {
	interfaces, err := interfacesByMachineID(ctx, q, machineID)
	if err != nil {
		return nil, err
	}
	predictions, err := predictedInterfacesByMachineID(ctx, q, machineID)
	if err != nil {
		return nil, err
	}
	return &machineInterfaces{interfaces: interfaces, predictions: predictions}, nil
}

func macLess(a, b nettype.MAC) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

// bootInterface is `pick_boot_interface`: the primary, otherwise the
// lowest-MAC non-underlay interface.
func (m *machineInterfaces) bootInterface() *ifaceSnap {
	for i := range m.interfaces {
		if m.interfaces[i].Primary {
			return &m.interfaces[i]
		}
	}
	var best *ifaceSnap
	for i := range m.interfaces {
		iface := &m.interfaces[i]
		if iface.SegType == "underlay" {
			continue
		}
		if best == nil || macLess(iface.MAC, best.MAC) {
			best = iface
		}
	}
	return best
}

// bootPrediction is `pick_boot_prediction`: a primary prediction, otherwise
// the sole non-underlay prediction.
func (m *machineInterfaces) bootPrediction() *predictedInterface {
	for i := range m.predictions {
		if m.predictions[i].Primary {
			return &m.predictions[i]
		}
	}
	var only *predictedInterface
	for i := range m.predictions {
		if m.predictions[i].SegType == "underlay" {
			continue
		}
		if only != nil {
			return nil
		}
		only = &m.predictions[i]
	}
	return only
}

// uniqueInterfaceID is `unique_interface_id`: missing (ok false, ambiguous
// false), unique, or ambiguous.
func uniqueInterfaceID(ids []*string) (id string, ok, ambiguous bool) {
	for _, raw := range ids {
		if raw == nil {
			continue
		}
		canonical, valid := machinemodel.CanonicalRedfishBootInterfaceID(*raw)
		if !valid {
			continue
		}
		if !ok {
			id, ok = canonical, true
		} else if canonical != id {
			return "", false, true
		}
	}
	return id, ok, false
}

// resolveInterfaceID is `MachineInterfaces::resolve_interface_id`: an
// unambiguous Redfish id, preferring owned interfaces; ambiguous owned ids
// block the prediction fallback.
func (m *machineInterfaces) resolveInterfaceID(mac nettype.MAC) (string, bool) {
	var owned []*string
	for i := range m.interfaces {
		if m.interfaces[i].MAC == mac {
			owned = append(owned, m.interfaces[i].BootInterfaceID)
		}
	}
	if id, ok, ambiguous := uniqueInterfaceID(owned); ok {
		return id, true
	} else if ambiguous {
		return "", false
	}
	var predicted []*string
	for i := range m.predictions {
		if m.predictions[i].MAC == mac {
			predicted = append(predicted, m.predictions[i].BootInterfaceID)
		}
	}
	id, ok, _ := uniqueInterfaceID(predicted)
	return id, ok
}

// proposedInitialBootInterfaceTarget is
// `MachineInterfacesExt::proposed_boot_interface_target(None)`: an explicit
// primary prediction outranks an interim owned interface.
func (m *machineInterfaces) proposedInitialBootInterfaceTarget() (machinemodel.MachineBootInterfaceTarget, bool) {
	prediction := m.bootPrediction()
	var selected *nettype.MAC
	switch {
	case prediction != nil && prediction.Primary:
		selected = &prediction.MAC
	case m.bootInterface() != nil:
		selected = &m.bootInterface().MAC
	case prediction != nil:
		selected = &prediction.MAC
	}
	if selected == nil {
		return nil, false
	}
	var interfaceID *string
	if id, ok := m.resolveInterfaceID(*selected); ok {
		interfaceID = &id
	}
	return machinemodel.MachineBootInterfaceTargetFromParts(machinemodel.MAC(*selected), interfaceID), true
}

var modelSelectionSource = map[explorermodel.BootInterfaceSelectionSource]machinemodel.BootInterfaceSelectionSource{
	explorermodel.BootSourceExpectedMachine:     machinemodel.BootInterfaceSelectionSourceExpectedMachine,
	explorermodel.BootSourceOperator:            machinemodel.BootInterfaceSelectionSourceOperator,
	explorermodel.BootSourceRedfishUefiPci:      machinemodel.BootInterfaceSelectionSourceRedfishUefiPci,
	explorermodel.BootSourceRedfishChassisID:    machinemodel.BootInterfaceSelectionSourceRedfishChassisID,
	explorermodel.BootSourceRedfishSerialNumber: machinemodel.BootInterfaceSelectionSourceRedfishSerialNumber,
	explorermodel.BootSourceScoutReportPci:      machinemodel.BootInterfaceSelectionSourceScoutReportPci,
	explorermodel.BootSourceLegacyUnknown:       machinemodel.BootInterfaceSelectionSourceLegacyUnknown,
}

// initializeDesiredBootInterface is
// `MachineCreator::initialize_desired_boot_interface`: initialize a new
// host's desired target in its inventory transaction.
func initializeDesiredBootInterface(ctx context.Context, q Querier, host machinemodel.HostMachineID,
	selection *explorermodel.HostPrimaryInterfaceSelection, declaredPrimary *nettype.MAC) error {
	interfaces, err := loadMachineInterfaces(ctx, q, host.MachineID)
	if err != nil {
		return err
	}
	target, ok := interfaces.proposedInitialBootInterfaceTarget()
	if !ok {
		return nil
	}
	locked, err := machinedb.TryLockGroupForUpdate(ctx, q, host.MachineID)
	if err != nil {
		return err
	}
	if !locked {
		return failedPreconditionf("machine group for %s changed or is busy; retry", host)
	}
	targetMac := nettype.MAC(machinemodel.BootInterfaceTargetMacAddress(target))
	source := modelSelectionSource[initialSelectionSource(targetMac, selection, declaredPrimary)]
	_, err = machinedb.InitializeDesiredBootInterfaceIfUnset(ctx, q, host, target, source)
	return err
}

// dpuPartNumber is `hardware_info.dpu_info.part_number` of a DPU snapshot;
// ok is false when the DPU has no hardware info or no dpu_info.
func dpuPartNumber(hardwareInfo json.RawMessage) (partNumber string, ok bool, err error) {
	if len(hardwareInfo) == 0 {
		return "", false, nil
	}
	var view struct {
		DpuInfo *struct {
			PartNumber string `json:"part_number"`
		} `json:"dpu_info"`
	}
	if err := json.Unmarshal(hardwareInfo, &view); err != nil {
		return "", false, err
	}
	if view.DpuInfo == nil {
		return "", false, nil
	}
	return view.DpuInfo.PartNumber, true, nil
}
