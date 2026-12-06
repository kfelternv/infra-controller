package siteexplorer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"sync"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// IterationWorkKey is `SiteExplorer::ITERATION_WORK_KEY`: the work lock one
// iteration holds, so only one replica explores at a time.
const IterationWorkKey = "SiteExplorer::run_single_iteration"

// healthReportWriteBatchSize is SITE_EXPLORER_HEALTH_REPORT_WRITE_BATCH_SIZE.
const healthReportWriteBatchSize = 500

// Options are the collaborators of a SiteExplorer.
type Options struct {
	// DB is the application pool (Rust `database_connection`).
	DB *sql.DB
	// Config is the site explorer configuration. Its Enabled and
	// CreateMachines flags may be flipped while the explorer runs.
	Config *Config
	// Meter receives the site explorer's instruments. Nil creates one.
	Meter *statecontroller.Meter
	// EndpointExplorer crawls one BMC.
	EndpointExplorer EndpointExplorer
	// BmcClient runs the authenticated BMC actions of remediation and the
	// host ingestion gate.
	BmcClient BmcClient
	// FirmwareConfig yields the firmware entries reports are enriched with.
	FirmwareConfig FirmwareConfig
	// WorkLocks vends the iteration lock.
	WorkLocks WorkLocker
	// Preallocator creates the Fixed reservations of expected machines,
	// switches and power shelves. Nil leaves that step out and logs it.
	Preallocator Preallocator
	// MachineCreator runs `explore_site` steps 5-10. Nil leaves them out and
	// logs it; no managed host is then identified.
	MachineCreator MachineCreator
	// MachineLocationReconciler reconciles RMS machine locations at the end
	// of an iteration. Nil leaves that step out and logs it.
	MachineLocationReconciler MachineLocationReconciler
	// TrackHosts is `BootOrderTracker::track_hosts`, called by Run after a
	// successful iteration. Nil leaves it out.
	TrackHosts func(now time.Time, identifiedHosts []IdentifiedHost)
}

// SiteExplorer is Rust's `SiteExplorer`.
type SiteExplorer struct {
	db                        *sql.DB
	config                    *Config
	metricHolder              *metricHolder
	endpointExplorer          EndpointExplorer
	bmcClient                 BmcClient
	firmwareConfig            FirmwareConfig
	workLocks                 WorkLocker
	preallocator              Preallocator
	machineCreator            MachineCreator
	machineLocationReconciler MachineLocationReconciler
	trackHosts                func(now time.Time, identifiedHosts []IdentifiedHost)

	locks           endpointLocks
	recentBmcResets recentBmcResets
}

// New is `SiteExplorer::new`.
func New(opts Options) (*SiteExplorer, error) {
	switch {
	case opts.DB == nil:
		return nil, errors.New("siteexplorer: DB is required")
	case opts.Config == nil:
		return nil, errors.New("siteexplorer: Config is required")
	case opts.EndpointExplorer == nil:
		return nil, errors.New("siteexplorer: EndpointExplorer is required")
	case opts.BmcClient == nil:
		return nil, errors.New("siteexplorer: BmcClient is required")
	case opts.FirmwareConfig == nil:
		return nil, errors.New("siteexplorer: FirmwareConfig is required")
	case opts.WorkLocks == nil:
		return nil, errors.New("siteexplorer: WorkLocks is required")
	}
	meter := opts.Meter
	if meter == nil {
		meter = statecontroller.NewMeter()
	}
	return &SiteExplorer{
		db:                        opts.DB,
		config:                    opts.Config,
		metricHolder:              newMetricHolder(meter, opts.Config),
		endpointExplorer:          opts.EndpointExplorer,
		bmcClient:                 opts.BmcClient,
		firmwareConfig:            opts.FirmwareConfig,
		workLocks:                 opts.WorkLocks,
		preallocator:              opts.Preallocator,
		machineCreator:            opts.MachineCreator,
		machineLocationReconciler: opts.MachineLocationReconciler,
		trackHosts:                opts.TrackHosts,
		locks:                     endpointLocks{inFlight: map[netip.Addr]struct{}{}},
		recentBmcResets:           recentBmcResets{times: map[netip.Addr]bmcResetTimes{}},
	}, nil
}

// endpointLocks is Rust's `EndpointExplorationLocks`: in-process
// coordination so one BMC is never explored twice at once.
type endpointLocks struct {
	mu       sync.Mutex
	inFlight map[netip.Addr]struct{}
}

// tryClaim is `try_claim`. release is the guard's drop.
func (l *endpointLocks) tryClaim(bmcIP netip.Addr) (release func(), claimed bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, busy := l.inFlight[bmcIP]; busy {
		return nil, false
	}
	l.inFlight[bmcIP] = struct{}{}
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		delete(l.inFlight, bmcIP)
	}, true
}

// bmcResetTimes is Rust's `BmcResetTimes`.
type bmcResetTimes struct {
	redfish  *time.Time
	ipmitool *time.Time
}

// recentBmcResets is Rust's `RecentBmcResets`: the BMC resets this process
// issued, so the rate limit holds even when persisting a timestamp failed.
type recentBmcResets struct {
	mu    sync.Mutex
	times map[netip.Addr]bmcResetTimes
}

func (r *recentBmcResets) recordRedfish(address netip.Addr, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	t := r.times[address]
	t.redfish = &at
	r.times[address] = t
}

func (r *recentBmcResets) recordIpmitool(address netip.Addr, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	t := r.times[address]
	t.ipmitool = &at
	r.times[address] = t
}

func (r *recentBmcResets) get(address netip.Addr) bmcResetTimes {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.times[address]
}

// runContext is Rust's `SiteExplorerRunContext`.
type runContext struct {
	suppressedBmcMacs      map[nettype.MAC]struct{}
	dpfProvisioningBmcMacs map[nettype.MAC]struct{}
}

// exploredThisRun is Rust's `ExploredThisRun`.
type exploredThisRun struct {
	endpoints map[netip.Addr]struct{}
	refreshed map[netip.Addr]struct{}
}

// begin is `txn_begin`.
func (s *SiteExplorer) begin(ctx context.Context) (*sql.Tx, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, DatabaseError(err)
	}
	return tx, nil
}

// Run is `SiteExplorer::run`: one iteration per run interval until ctx is
// done. A disabled explorer skips its iterations.
func (s *SiteExplorer) Run(ctx context.Context) {
	for {
		tick := time.Now()

		if s.config.Enabled.Load() {
			identifiedHosts, err := s.RunSingleIteration(ctx)
			if err != nil {
				slog.Warn("SiteExplorer error", "error", err)
			} else if s.trackHosts != nil {
				s.trackHosts(time.Now(), identifiedHosts)
			}
		} else {
			slog.Warn("SiteExplorer is disabled, skipping iteration")
		}

		timer := time.NewTimer(time.Until(tick.Add(s.config.RunInterval)))
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			slog.Info("SiteExplorer stop was requested")
			return
		}
	}
}

// lastRunStatus is `SiteExplorer::last_run_status`.
func lastRunStatus(startedAt, finishedAt time.Time, metrics *Metrics, err error) explorermodel.SiteExplorerLastRun {
	lastRun := explorermodel.SiteExplorerLastRun{
		StartedAt:                   startedAt,
		FinishedAt:                  finishedAt,
		Success:                     err == nil,
		EndpointExplorations:        int64(metrics.EndpointExplorations),
		EndpointExplorationsSuccess: int64(metrics.EndpointExplorationsSuccess),
		EndpointExplorationsFailed:  int64(metrics.failedExplorations()),
	}
	if err != nil {
		category, message := runFailureCategory(err), operatorErrorMessage(err)
		lastRun.FailureCategory, lastRun.Error = &category, &message
		lastRun.LastFailedFinishedAt = &finishedAt
	} else {
		lastRun.LastSuccessfulFinishedAt = &finishedAt
	}
	return lastRun
}

// recordRunStatusMetric is `record_run_status_metric`.
func recordRunStatusMetric(metrics *Metrics, err error) {
	metrics.RunFailureCategory = nil
	if err != nil {
		category := runFailureCategory(err)
		metrics.RunFailureCategory = &category
	}
}

// recordLastRunResult is `record_last_run_result`: the status row is written
// in its own transaction and a failure to write it is only logged.
func (s *SiteExplorer) recordLastRunResult(ctx context.Context, startedAt time.Time, metrics *Metrics, runErr error) {
	lastRun := lastRunStatus(startedAt, time.Now().UTC(), metrics, runErr)
	var err error
	if upsertErr := upsertRunStatus(ctx, s.db, &lastRun); upsertErr != nil {
		err = DatabaseError(upsertErr)
	}
	if err != nil {
		slog.Error("Failed to record SiteExplorer last run status", "error", err)
	}
}

// emitIterationFinished is `emit_iteration_finished`: both outcomes sample
// the duration, only a failure logs.
func (s *SiteExplorer) emitIterationFinished(metrics *Metrics, err error) {
	latency := time.Since(metrics.RecordingStartedAt)
	s.metricHolder.iterationLatency.Record(latency.Seconds() * 1000.0)
	if err != nil {
		slog.Error("SiteExplorer run failed", "error", err, "latency", latency)
	}
}

// RunSingleIteration is `SiteExplorer::run_single_iteration`: takes the
// iteration work lock, explores the site, records the run status and
// publishes the iteration's metrics. It returns the identified managed
// hosts.
func (s *SiteExplorer) RunSingleIteration(ctx context.Context) ([]IdentifiedHost, error) {
	startedAt := time.Now().UTC()
	metrics := NewMetrics()

	lock, err := s.workLocks.TryAcquireLock(ctx, IterationWorkKey)
	if err != nil {
		result := InternalError(fmt.Sprintf("Failed to acquire connection: %v", err))
		recordRunStatusMetric(metrics, result)
		s.recordLastRunResult(ctx, startedAt, metrics, result)
		// Run already records this returned error at WARN. Passing no error
		// keeps the iteration event metric-only, so expected replica
		// contention does not also produce an ERROR.
		s.emitIterationFinished(metrics, nil)
		s.metricHolder.updateMetrics(metrics)
		return nil, result
	}
	defer lock.Drop()

	identifiedHosts, err := s.exploreSite(ctx, metrics)

	recordRunStatusMetric(metrics, err)
	s.recordLastRunResult(ctx, startedAt, metrics, err)
	s.emitIterationFinished(metrics, err)

	// Cache all other metrics that have been captured in this iteration.
	s.metricHolder.updateMetrics(metrics)

	return identifiedHosts, err
}

// exploreSite is `SiteExplorer::explore_site`.
func (s *SiteExplorer) exploreSite(ctx context.Context, metrics *Metrics) ([]IdentifiedHost, error) {
	runCtx, err := s.acknowledgeSiteExplorerSuppressions(ctx)
	if err != nil {
		return nil, err
	}
	sitewideBmcPassword, explorationErr := s.endpointExplorer.LoadSiteWideBmcPassword(ctx)
	if explorationErr != nil {
		return nil, ExplorationError("load_sitewide_bmc_password", explorationErr)
	}

	updateStart := time.Now()
	index, explored, err := s.updateExploredEndpoints(ctx, metrics, runCtx, sitewideBmcPassword)
	if err != nil {
		return nil, err
	}
	metrics.RecordPhaseLatency("update_explored_endpoints", time.Since(updateStart))

	// Create a list of DPUs and hosts that site explorer should try to
	// ingest: preingestion must have completed, a DPU must expose the MAC of
	// its pf0 interface, and a host must be on with infinite boot enabled.
	identifyStart := time.Now()
	exploredDpus, exploredHosts, alreadyIngestedBmcIPs, err := s.identifyMachinesToIngest(ctx, metrics, index, runCtx, explored.refreshed)
	if err != nil {
		return nil, err
	}
	metrics.RecordPhaseLatency("identify_machines_to_ingest", time.Since(identifyStart))

	// Steps 5-10 of explore_site: host/DPU matching, managed-host
	// identification and persistence, host creation, host reconciliation,
	// switch and power shelf creation.
	var identifiedHosts []IdentifiedHost
	if s.machineCreator != nil {
		identifiedHosts, err = s.machineCreator.IdentifyAndCreate(ctx, &MachineCreatorInput{
			Metrics:                metrics,
			ExploredDpus:           exploredDpus,
			ExploredHosts:          exploredHosts,
			AlreadyIngestedBmcIPs:  alreadyIngestedBmcIPs,
			Index:                  index,
			SuppressedBmcMacs:      runCtx.suppressedBmcMacs,
			DpfProvisioningBmcMacs: runCtx.dpfProvisioningBmcMacs,
			ExploredThisRun:        explored.endpoints,
			RefreshedThisRun:       explored.refreshed,
		})
		if err != nil {
			return nil, err
		}
	} else {
		slog.Warn("Site Explorer has no MachineCreator: explore_site steps 5-10 are not ported "+
			"(host/DPU matching, identify_managed_hosts, explored_managed_host and boot interface persistence, "+
			"create_hosts, host reconciliation, create_switches_and_power_shelves); no managed host is identified",
			"ingestable_dpus", len(exploredDpus), "ingestable_hosts", len(exploredHosts))
	}

	// Audit after everything has been explored, identified, and created.
	auditStart := time.Now()
	if err := s.auditExplorationResults(ctx, metrics, index, identifiedHosts); err != nil {
		return nil, err
	}
	metrics.RecordPhaseLatency("audit_exploration_results", time.Since(auditStart))

	// Retained boot interface records that aged out of the configured window
	// are already ignored at read time; sweep them once per pass so MACs that
	// never return don't occupy table rows indefinitely.
	if window := s.config.RetainedBootInterfaceWindow; window != nil {
		tx, err := s.begin(ctx)
		if err != nil {
			return nil, err
		}
		swept, err := deleteExpiredRetainedBootInterfaces(ctx, tx, *window)
		if err != nil {
			tx.Rollback()
			return nil, DatabaseError(err)
		}
		if err := tx.Commit(); err != nil {
			return nil, DatabaseError(err)
		}
		if swept > 0 {
			slog.Info("Removed expired retained boot interface records",
				"removed_retained_boot_interface_count", swept)
		}
	}

	reconcileStart := time.Now()
	hostBmcIPs := make([]netip.Addr, len(identifiedHosts))
	for i := range identifiedHosts {
		hostBmcIPs[i] = identifiedHosts[i].ExploredHost.HostBmcIP
	}
	if s.machineLocationReconciler != nil {
		if err := s.machineLocationReconciler.ReconcileMachineLocations(ctx, hostBmcIPs); err != nil {
			slog.Warn("Machine RMS location reconciliation failed; a later Site Explorer run will retry", "error", err)
		}
	} else {
		slog.Warn("Site Explorer has no MachineLocationReconciler: reconcile_machine_locations is not ported",
			"identified_host_count", len(hostBmcIPs))
	}
	metrics.RecordPhaseLatency("reconcile_machine_locations", time.Since(reconcileStart))

	return identifiedHosts, nil
}

// acknowledgeSiteExplorerSuppressions is
// `acknowledge_site_explorer_suppressions`: loads the BMCs suppressed for
// the site explorer and acknowledges the pending requests whose endpoints
// are not being explored right now.
func (s *SiteExplorer) acknowledgeSiteExplorerSuppressions(ctx context.Context) (*runContext, error) {
	suppressions, err := exploredb.SuppressionFindAllBySubsystem(ctx, s.db, exploredb.SubsystemSiteExplorer)
	if err != nil {
		return nil, DatabaseError(err)
	}
	var rotationMacs []nettype.MAC
	for i := range suppressions {
		if suppressions[i].Source == exploredb.SourceBmcCredentialRotation {
			rotationMacs = append(rotationMacs, suppressions[i].BmcMacAddress)
		}
	}
	recovering := map[nettype.MAC]struct{}{}
	if len(rotationMacs) > 0 {
		if recovering, err = detachedMacs(ctx, s.db, rotationMacs); err != nil {
			return nil, DatabaseError(err)
		}
	}
	runCtx := &runContext{
		suppressedBmcMacs:      map[nettype.MAC]struct{}{},
		dpfProvisioningBmcMacs: map[nettype.MAC]struct{}{},
	}
	for i := range suppressions {
		suppression := &suppressions[i]
		_, isRecovering := recovering[suppression.BmcMacAddress]
		if suppression.Source != exploredb.SourceBmcCredentialRotation || !isRecovering {
			runCtx.suppressedBmcMacs[suppression.BmcMacAddress] = struct{}{}
		}
		if suppression.Source == exploredb.SourceDpfProvisioning {
			runCtx.dpfProvisioningBmcMacs[suppression.BmcMacAddress] = struct{}{}
		}
	}

	var guards []func()
	defer func() {
		for _, release := range guards {
			release()
		}
	}()
	var acknowledgements []nettype.MAC
	seen := map[nettype.MAC]struct{}{}
	for i := range suppressions {
		suppression := &suppressions[i]
		if suppression.AcknowledgedAt != nil || suppression.Source == exploredb.SourceDpfProvisioning {
			continue
		}
		if _, dup := seen[suppression.BmcMacAddress]; dup {
			continue
		}
		seen[suppression.BmcMacAddress] = struct{}{}

		bmcIPs, err := lookupBmcIPByMacAddress(ctx, s.db, suppression.BmcMacAddress)
		if err != nil {
			return nil, DatabaseError(err)
		}
		var suppressionGuards []func()
		allEndpointsAvailable := true
		for _, bmcIP := range bmcIPs {
			release, claimed := s.locks.tryClaim(bmcIP)
			if !claimed {
				allEndpointsAvailable = false
				break
			}
			suppressionGuards = append(suppressionGuards, release)
		}
		if allEndpointsAvailable {
			guards = append(guards, suppressionGuards...)
			acknowledgements = append(acknowledgements, suppression.BmcMacAddress)
		} else {
			for _, release := range suppressionGuards {
				release()
			}
		}
	}

	if len(acknowledgements) > 0 {
		tx, err := s.begin(ctx)
		if err != nil {
			return nil, err
		}
		if _, err := exploredb.SuppressionAcknowledgeUnacknowledged(ctx, tx, acknowledgements, exploredb.SubsystemSiteExplorer); err != nil {
			tx.Rollback()
			return nil, DatabaseError(err)
		}
		if err := tx.Commit(); err != nil {
			return nil, DatabaseError(err)
		}
	}
	return runCtx, nil
}
