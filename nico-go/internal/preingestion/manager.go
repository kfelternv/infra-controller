// Package preingestion is the Go port of NICo Core's preingestion manager
// (crates/preingestion-manager): the state machine that takes an explored
// BMC endpoint through its initial BMC reset, NTP setup, clock check and
// firmware checks before site explorer ingests it. It reads and writes
// `explored_endpoints` through exploredb (Core's SQL) and talks to BMCs
// through bmcexplorer's libredfish-equivalent actions.
package preingestion

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/netip"
	"sync"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
	"github.com/NVIDIA/infra-controller/nico-go/internal/worklock"
)

const (
	// IterationWorkKey is PreingestionManager::ITERATION_WORK_KEY.
	IterationWorkKey = "PreingestionManager::run_single_iteration"

	httpNotFound        = 404
	legacyNoURLSentinel = "file://dev/null"

	// How long to wait for a BFB rshim copy before declaring failure.
	bfbCopyTimeout = 35 * time.Minute
	// Minimum wait after the BFB copy before checking the DPU console.
	bfbInstallationMinWait = 10 * time.Minute
	// How long to wait for BFB installation before declaring failure.
	bfbInstallationTimeout = 45 * time.Minute

	// Attempts at the Redfish BMC reset command before preingestion goes on
	// without it. An unreachable BMC does not count.
	initialBmcResetMaxAttempts = 3
	// Failed Redfish attempts to set NTP servers before preingestion goes on.
	setNtpServersMaxAttempts = 3
	// Time given to a BMC to converge after NTP servers are set.
	setNtpServersConvergenceWait = time.Minute
	// How long a host may fail to power on after a BMC reset.
	bmcResetPowerOnTimeout = 30 * time.Minute

	maxTimeSyncResetAttempts = 3
	ntpDriftThreshold        = 300 // seconds
	hostBootWait             = 20 * time.Minute

	defaultUploadLimit = 5
)

// Config is Core's PreingestionManagerConfig. The defaults are those of
// `FirmwareGlobal` (crates/machine-controller/src/config/firmware_global.rs).
type Config struct {
	// RunInterval is `firmware_global.run_interval`.
	RunInterval time.Duration
	// ConcurrencyLimit is `firmware_global.concurrency_limit`.
	ConcurrencyLimit int
	// HgxBmcGpuRebootDelay is `firmware_global.hgx_bmc_gpu_reboot_delay`.
	HgxBmcGpuRebootDelay time.Duration
	// MaxConcurrentBfbCopies is `firmware_global.max_concurrent_bfb_copies`.
	MaxConcurrentBfbCopies int
	// Autoupdate is `firmware_global.autoupdate`.
	Autoupdate bool
	// NoResetRetries is `firmware_global.no_reset_retries`.
	NoResetRetries bool
	// FirmwareDownloadCacheDirectory is `firmware_global.firmware_download_cache_directory`.
	FirmwareDownloadCacheDirectory string
	// Firmware is the configured firmware (`FirmwareConfig`).
	Firmware *FirmwareConfig
}

// DefaultConfig is the configuration Core builds from a default
// `FirmwareGlobal` with no host or DPU models and no firmware directory.
func DefaultConfig() Config {
	return Config{
		RunInterval:                    30 * time.Second,
		ConcurrencyLimit:               16,
		HgxBmcGpuRebootDelay:           30 * time.Second,
		MaxConcurrentBfbCopies:         10,
		Autoupdate:                     false,
		NoResetRetries:                 false,
		FirmwareDownloadCacheDirectory: "/mnt/persistence/fw/download-cache",
		Firmware:                       NewFirmwareConfig("", nil, nil),
	}
}

// BMC is the libredfish client surface the manager uses; *bmcexplorer.Actions
// implements it.
type BMC interface {
	BmcReset(ctx context.Context) error
	Power(ctx context.Context, action bmcexplorer.SystemPowerControl) error
	GetPowerState(ctx context.Context) (bmcexplorer.PowerState, error)
	ACPowercycleSupportedByPower() bool
	ChassisReset(ctx context.Context, chassisID string, resetType bmcexplorer.SystemPowerControl) error
	SetNtpServers(ctx context.Context, servers []string) error
	SetUtcTimezone(ctx context.Context) error
	ManagerDateTime(ctx context.Context) (*time.Time, error)
	GetServiceRoot(ctx context.Context) error
	GetTasks(ctx context.Context) ([]string, error)
	GetTask(ctx context.Context, id string) (*bmcexplorer.Task, error)
	UpdateFirmwareSimpleUpdate(ctx context.Context, imageURI string, targets []string, transferProtocol string) (*bmcexplorer.Task, error)
	UpdateFirmware(ctx context.Context, filename string) (*bmcexplorer.Task, error)
	UpdateFirmwareMultipart(ctx context.Context, filename string, reboot bool, timeout time.Duration, componentType string) (string, error)
	LockdownBmc(ctx context.Context, enable bool) error
	EnableRshimBmc(ctx context.Context) error
}

// BMCConnector is the part of Core's RedfishClientPool the manager uses.
type BMCConnector interface {
	// ClientByMAC is client_by_info: a client authenticated with the stored
	// root credentials of the BMC with this MAC.
	ClientByMAC(ctx context.Context, address netip.Addr, mac nettype.MAC) (BMC, error)
	// ProbeRedfishEndpoint is probe_redfish_endpoint.
	ProbeRedfishEndpoint(ctx context.Context, address netip.Addr) error
}

// PoolConnector adapts a bmcexplorer.ActionsPool; BMCs are reached on port
// 443 (BmcAccessInfo.port None), which the pool's proxy override may replace.
type PoolConnector struct{ Pool *bmcexplorer.ActionsPool }

func (c PoolConnector) ClientByMAC(ctx context.Context, address netip.Addr, mac nettype.MAC) (BMC, error) {
	client, err := c.Pool.ClientByMAC(ctx, netip.AddrPortFrom(address, 443), mac)
	if err != nil {
		return nil, err
	}
	return client, nil
}

func (c PoolConnector) ProbeRedfishEndpoint(ctx context.Context, address netip.Addr) error {
	return c.Pool.ProbeRedfishEndpoint(ctx, netip.AddrPortFrom(address, 443))
}

// WorkLocker is worklock.Handle's TryAcquireLock.
type WorkLocker interface {
	TryAcquireLock(ctx context.Context, workKey string) (*worklock.WorkLock, error)
}

// Options are the manager's collaborators. DB, Connector and Meter are
// required.
type Options struct {
	DB        *sql.DB
	Config    Config
	Connector BMCConnector
	Meter     *statecontroller.Meter
	// WorkLock serializes iterations across instances. nil runs without the
	// lock (single instance, tests).
	WorkLock WorkLocker
	// NtpServers is Core's `ntp_servers` (IPv4 addresses).
	NtpServers []netip.Addr
	// UploadLimit is the upload limiter's size; 0 means Core's default of 5.
	UploadLimit int

	// Downloader fetches remote firmware artifacts. nil reports every remote
	// artifact as an unported path and local artifacts by their presence on
	// disk.
	Downloader FirmwareDownloader
	// BfbCopier copies a BFB to a DPU's rshim over SSH and reads the DPU
	// console. nil makes the BFB copy fail with an explicit unported error
	// and the console check report "not complete".
	BfbCopier BfbCopier
	// Credentials is Core's `credential_reader`: the BMC credentials handed
	// to a firmware upgrade script and to the DPU console check. nil is
	// Core's None.
	Credentials secrets.CredentialReader
	// ComponentManager is Core's `component_manager`: the NV switch backend
	// and credential manager of the NVOS password rotation. nil is Core's
	// None (no `[component_manager]` section).
	ComponentManager *ComponentManager
}

// Manager is PreingestionManager.
type Manager struct {
	db          *sql.DB
	config      Config
	connector   BMCConnector
	workLock    WorkLocker
	ntpServers  []netip.Addr
	metrics     *instruments
	downloader  FirmwareDownloader
	bfbCopier   BfbCopier
	credentials secrets.CredentialReader
	// componentManager is nil for Core's None.
	componentManager *ComponentManager

	uploadLimiter      chan struct{}
	bfbCopyLimiter     chan struct{}
	upgradeScriptState *updateScriptManager
	bfbCopyState       *bfbCopyManager

	// now and sleep are the clock; tests replace them.
	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration)
}

// New is PreingestionManager::new.
func New(opts Options) *Manager {
	cfg := opts.Config
	if cfg.Firmware == nil {
		cfg.Firmware = NewFirmwareConfig("", nil, nil)
	}
	uploadLimit := opts.UploadLimit
	if uploadLimit == 0 {
		uploadLimit = defaultUploadLimit
	}
	m := &Manager{
		db:                 opts.DB,
		config:             cfg,
		connector:          opts.Connector,
		workLock:           opts.WorkLock,
		ntpServers:         opts.NtpServers,
		metrics:            newInstruments(opts.Meter, cfg.RunInterval+60*time.Second),
		downloader:         opts.Downloader,
		bfbCopier:          opts.BfbCopier,
		credentials:        opts.Credentials,
		componentManager:   opts.ComponentManager,
		uploadLimiter:      make(chan struct{}, uploadLimit),
		bfbCopyLimiter:     make(chan struct{}, max(cfg.MaxConcurrentBfbCopies, 0)),
		upgradeScriptState: &updateScriptManager{active: map[netip.Addr]*bool{}},
		bfbCopyState:       &bfbCopyManager{active: map[netip.Addr]*bfbCopyResult{}},
		now:                time.Now,
		sleep: func(ctx context.Context, d time.Duration) {
			select {
			case <-time.After(d):
			case <-ctx.Done():
			}
		},
	}
	if m.downloader == nil {
		m.downloader = localOnlyDownloader{}
	}
	if m.bfbCopier == nil {
		m.bfbCopier = unportedBfbCopier{}
	}
	return m
}

// Run is PreingestionManager::run: one iteration every RunInterval until ctx
// is cancelled.
func (m *Manager) Run(ctx context.Context) {
	ticker := time.NewTicker(max(m.config.RunInterval, time.Millisecond))
	defer ticker.Stop()
	for {
		if err := m.RunSingleIteration(ctx); err != nil {
			slog.Warn("Preingestion manager error", "error", err)
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			slog.Info("Preingestion manager stop was requested")
			return
		}
	}
}

// RunSingleIteration is run_single_iteration: one pass of the state machine
// over every explored endpoint that is in preingestion, not waiting for an
// explorer refresh and not in error.
func (m *Manager) RunSingleIteration(ctx context.Context) error {
	var metrics iterationMetrics

	if m.workLock != nil {
		lock, err := m.workLock.TryAcquireLock(ctx, IterationWorkKey)
		if err != nil {
			// Another instance holds the lock; try again next iteration.
			slog.Warn("Unable to acquire lock; will try again on next iteration", "work_key", IterationWorkKey, "error", err)
			return nil
		}
		defer lock.Drop()
	}

	items, err := exploredb.FindPreingestNotWaitingNotError(ctx, m.db)
	if err != nil {
		return databaseError(err)
	}
	slog.Debug("Preingestion manager working on items", "item_count", len(items))

	// Limit the number of concurrent preingestion tasks: this bounds the
	// simultaneous postgres transactions, not how many endpoints a pass does.
	limit := make(chan struct{}, max(m.config.ConcurrencyLimit, 1))
	var wg sync.WaitGroup
	var mu sync.Mutex
	for i := range items {
		endpoint := &items[i]
		limit <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-limit }()
			defer func() {
				if r := recover(); r != nil {
					slog.Warn("Error handling preingestion update", "error", fmt.Sprint(r))
				}
			}()
			delayed, err := m.oneEndpoint(ctx, endpoint)
			if err != nil {
				slog.Warn("Error handling preingestion update", "error", err)
				return
			}
			if delayed {
				mu.Lock()
				metrics.delayedUploading++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	inPreingestion, err := exploredb.CountPreingestNotWaitingNotError(ctx, m.db)
	if err != nil {
		return databaseError(err)
	}
	installing, err := exploredb.CountPreingestInstalling(ctx, m.db)
	if err != nil {
		return databaseError(err)
	}
	metrics.machinesInPreingestion = uint64(max(inPreingestion, 0))
	metrics.waitingForInstallation = uint64(max(installing, 0))
	slog.Debug("Preingestion metrics updated", "machines_in_preingestion", metrics.machinesInPreingestion,
		"waiting_for_installation", metrics.waitingForInstallation, "delayed_uploading", metrics.delayedUploading)
	m.metrics.holder.update(metrics)
	return nil
}

// oneEndpoint is one_endpoint; the returned bool is EndpointResult.delayed_upgrade.
func (m *Manager) oneEndpoint(ctx context.Context, endpoint *explorermodel.ExploredEndpoint) (bool, error) {
	slog.Debug("Running preingestion", "bmc_ip_address", endpoint.Address, "preingestion_state", endpoint.PreingestionState.State)
	state := &endpoint.PreingestionState

	// BFB preingestion does not work for a DPU running in NIC mode (the Arm OS
	// never boots). Skip BfbRecoveryNeeded and BfbInstallationWait; leave the
	// mid-flight BfbPlatformPowercycle and BfbCopyInProgress alone.
	if state.State == explorermodel.PreingestionBfbRecoveryNeeded || state.State == explorermodel.PreingestionBfbInstallationWait {
		if mode := endpoint.Report.BluefieldOperatingMode(); mode != nil && *mode == explorermodel.BlueFieldModeNic {
			hostBmcIP := state.HostBmcIP
			slog.Info("DPU is in NIC mode; skipping BFB preingestion path and marking complete",
				"bmc_ip_address", endpoint.Address, "host_bmc_ip_address", hostBmcIP, "previous_state", state.State)
			err := m.withTxn(ctx, func(tx *sql.Tx) error {
				if err := exploredb.SetPreingestionComplete(ctx, tx, endpoint.Address); err != nil {
					return err
				}
				if err := exploredb.SetWaitingForExplorerRefresh(ctx, tx, endpoint.Address); err != nil {
					return err
				}
				return exploredb.SetPauseRemediation(ctx, tx, hostBmcIP, false)
			})
			return false, err
		}
	}

	switch state.State {
	case explorermodel.PreingestionInitial:
		// A one-shot BMC reset before the time-sync and firmware checks, so
		// pairing sees a stable BMC.
		return false, m.withTxn(ctx, func(tx *sql.Tx) error {
			return exploredb.SetPreingestionInitialBmcReset(ctx, tx, endpoint.Address,
				explorermodel.InitialBmcResetPhase{Kind: explorermodel.InitialBmcResetStart, Attempts: 0})
		})
	case explorermodel.PreingestionInitialBMCReset:
		return m.initialBmcReset(ctx, endpoint, state.InitialBmcResetPhase)
	case explorermodel.PreingestionSetNtpServers:
		return m.setNtpServers(ctx, endpoint, state.SetAt, state.Attempts)
	case explorermodel.PreingestionCheckFirmware:
		return m.checkFirmwareVersionsBelowPreingestion(ctx, endpoint, true)
	case explorermodel.PreingestionFirmwareCheckRefreshWait:
		// The work list returns this endpoint only once the explorer wrote the
		// refreshed report it asked for: decide on that report.
		return m.checkFirmwareVersionsBelowPreingestion(ctx, endpoint, false)
	case explorermodel.PreingestionRecheckVersionsAfterFailure, explorermodel.PreingestionRecheckVersions:
		return m.startFirmwareUploadsOrContinue(ctx, endpoint, true)
	case explorermodel.PreingestionInitialReset:
		phase, lastTime := state.InitialResetPhase, state.LastTime
		return false, m.preUpdateResets(ctx, endpoint, &phase, &lastTime)
	case explorermodel.PreingestionTimeSyncReset:
		lastTime := state.LastTime
		return false, discard(m.timeSyncResets(ctx, endpoint, state.TimeSyncResetPhase, &lastTime, state.Attempt))
	case explorermodel.PreingestionRackFirmwareUpdateWait:
		return false, m.waitForRackFirmware(ctx, endpoint)
	case explorermodel.PreingestionNvosPasswordRotation:
		return false, m.rotateSwitchNvosPassword(ctx, endpoint, state.RotationState)
	case explorermodel.PreingestionUpgradeFirmwareWait:
		var firmwareNumber uint32
		if state.FirmwareNumber != nil {
			firmwareNumber = *state.FirmwareNumber
		}
		return false, m.inUpgradeFirmwareWait(ctx, endpoint, state.TaskID, state.FinalVersion, state.UpgradeType, state.PowerDrainsNeeded, firmwareNumber)
	case explorermodel.PreingestionResetForNewFirmware:
		return false, m.inResetForNewFirmware(ctx, endpoint, resetForNewFirmware{
			finalVersion: state.FinalVersion, upgradeType: state.UpgradeType, powerDrainsNeeded: state.PowerDrainsNeeded,
			delayUntil: state.DelayUntil, lastPowerDrainOperation: state.LastPowerDrainOperation,
		})
	case explorermodel.PreingestionNewFirmwareReportedWait:
		return false, m.inNewFirmwareReportedWait(ctx, endpoint, state.FinalVersion, state.UpgradeType, state.PreviousResetTime)
	case explorermodel.PreingestionScriptRunning:
		return false, m.waitingForScript(ctx, endpoint)
	case explorermodel.PreingestionBfbRecoveryNeeded:
		return false, m.inBfbRecoveryNeeded(ctx, endpoint, state.HostBmcIP, state.PreCopyPowercycle)
	case explorermodel.PreingestionBfbPlatformPowercycle:
		return false, m.inBfbPlatformPowercycle(ctx, endpoint, state.HostBmcIP, state.BfbPhase, state.PostInstall)
	case explorermodel.PreingestionBfbCopyInProgress:
		return false, m.inBfbCopyInProgress(ctx, endpoint, state.StartedAt, state.HostBmcIP)
	case explorermodel.PreingestionBfbInstallationWait:
		return false, m.inBfbInstallationWait(ctx, endpoint, state.StartedAt, state.HostBmcIP)
	case explorermodel.PreingestionComplete:
		// The work-list query filters this out.
		slog.Warn("Endpoint showed complete preingestion and should not have been here", "bmc_ip_address", endpoint.Address)
	case explorermodel.PreingestionFailed:
		// A serious failure: never left automatically; waits for a force delete.
	}
	return false, nil
}

func discard(_ bool, err error) error { return err }

// withTxn is Core's `with_txn`: fn's statements in one transaction, committed
// when fn succeeds.
func (m *Manager) withTxn(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return databaseError(err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return databaseError(err)
	}
	if err := tx.Commit(); err != nil {
		return databaseError(err)
	}
	return nil
}

// connectBmc is connect_bmc and create_client_for_ingested_host: look up the
// BMC's MAC by its address and build a client with its stored root
// credentials. Both Core paths end in the same libredfish client here (Core's
// `bmc_backend` drivers connector is not ported).
func (m *Manager) connectBmc(ctx context.Context, address netip.Addr) (BMC, error) {
	mac, found, err := findInterfaceMacByIP(ctx, m.db, address)
	if err != nil {
		return nil, databaseError(err)
	}
	if !found {
		return nil, databaseError(&notFoundError{kind: "Machine Interface", id: address.String()})
	}
	client, err := m.connector.ClientByMAC(ctx, address, mac)
	if err != nil {
		if actionErr, ok := asActionError(err); ok {
			switch actionErr.Kind {
			case bmcexplorer.ActionErrMissingCredentials, bmcexplorer.ActionErrCredentialLookup, bmcexplorer.ActionErrUnported:
				return nil, internalError(actionErr.Error())
			}
			return nil, &Error{Kind: ErrRedfish, Message: actionErr.Error(), Err: err}
		}
		return nil, internalError(err.Error())
	}
	return client, nil
}

// powerState is BackendPower::state under libredfish: nil for a state NICo
// does not classify.
func powerState(ctx context.Context, bmc BMC) (*bmcexplorer.PowerState, error) {
	state, err := bmc.GetPowerState(ctx)
	if err != nil {
		return nil, err
	}
	switch state {
	case bmcexplorer.PowerStateReset:
		state = bmcexplorer.PowerStatePoweringOn
	case bmcexplorer.PowerStateUnknown:
		return nil, nil
	}
	return &state, nil
}

func powerStateIs(state *bmcexplorer.PowerState, want bmcexplorer.PowerState) bool {
	return state != nil && *state == want
}

func powerStateText(state *bmcexplorer.PowerState) string {
	if state == nil {
		return "None"
	}
	return "Some(" + string(*state) + ")"
}
