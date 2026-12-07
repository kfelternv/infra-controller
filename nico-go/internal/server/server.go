package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/core"
	"github.com/NVIDIA/infra-controller/nico-go/internal/db"
	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinecontroller"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinecreator"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/preingestion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/resourcepool"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
	"github.com/NVIDIA/infra-controller/nico-go/internal/siteexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
	"github.com/NVIDIA/infra-controller/nico-go/internal/worklock"
)

// Options are the command-line settings of the server. Each non-empty value
// replaces the config file's.
type Options struct {
	// ConfigPath is the JSON config file; empty is every setting at Core's
	// default.
	ConfigPath string
	// DatabaseURL replaces `database_url`.
	DatabaseURL string
	// MigrationsDir holds Core's migrations (crates/api-db/migrations). When
	// set they are applied before anything else touches the database.
	MigrationsDir string
	// Listen replaces `listen`; MetricsEndpoint replaces `metrics_endpoint`.
	Listen          string
	MetricsEndpoint string
	// TLSCert, TLSKey and TLSClientCA replace `[tls]`.
	TLSCert, TLSKey, TLSClientCA string
	// Version is the build version the Version RPC and the DPU agent
	// upgrade policy report.
	Version string
}

// Run starts every ported service and blocks until ctx is done or a
// listener fails.
func Run(ctx context.Context, opts Options) error {
	cfg, err := LoadConfig(opts.ConfigPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	databaseURL := opts.DatabaseURL
	if databaseURL == "" && cfg.DatabaseURL != nil {
		databaseURL = *cfg.DatabaseURL
	}
	if databaseURL == "" {
		return errors.New("no database URL: set -database-url, NICO_GO_DATABASE_URL or `database_url` in the config file")
	}

	coreConfig, err := cfg.coreConfig(opts.Version)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	coreConfig.Build = core.BuildInfo{BuildVersion: opts.Version}
	seedConfig, err := cfg.initialNetworkConfig()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	explorerConfig, siteDpuPolicy, err := cfg.siteExplorerConfig()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	machineSite, err := cfg.machineControllerSiteConfig()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	// CarbideConfig::get_firmware_config (cfg/file.rs:3868): one firmware
	// config for the Forge server (GetDesiredFirmwareVersions), the site
	// explorer, the preingestion manager and the machine state handler. It
	// holds `host_models` (not read: none) and `dpu_config.dpu_models`
	// (Core's default BlueField-2/3 models).
	// The config the machine read handlers and Version(display_config) read
	// (config_runtime.go).
	coreConfig.MachineRead = cfg.machineReadConfig(machineSite)
	if coreConfig.Runtime, err = cfg.runtimeConfigSource(databaseURL); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	// The command line replaces `listen` and `metrics_endpoint`.
	if opts.Listen != "" {
		coreConfig.Runtime.Listen = socketAddrString(opts.Listen)
	}
	if opts.MetricsEndpoint != "" {
		endpoint := socketAddrString(opts.MetricsEndpoint)
		coreConfig.Runtime.MetricsEndpoint = &endpoint
	}
	preingestionConfig := cfg.preingestionConfig()
	preingestionConfig.Firmware = machineSite.Dpu.HardwareModels
	coreConfig.Firmware = preingestionConfig.Firmware
	secretsConfig, err := cfg.secretsConfig()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	// The keys of config_scale.go: Core's own validation, then the values
	// that turn on behaviour this port does not have.
	if err := cfg.scaleValidate(); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if err := cfg.scaleUnported(); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	cfg.scaleNotStarted()
	routeServers, err := cfg.routeServers()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	initialUpgradePolicy, err := cfg.initialDpuAgentUpgradePolicy()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	machineValidationStartup, err := cfg.machineValidationStartupConfig()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	bluefieldRules, err := machinecreator.NewHostBlueFieldRules(nil)
	if err != nil {
		return err
	}
	tlsConfig, err := serverTLS(cfg, opts)
	if err != nil {
		return err
	}

	// --- database -----------------------------------------------------------
	pool, err := db.Open(ctx, databaseURL, cfg.maxDatabaseConnections())
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer pool.Close()
	if opts.MigrationsDir != "" {
		applied, err := db.Migrate(ctx, pool, opts.MigrationsDir)
		if err != nil {
			return fmt.Errorf("migrate: %w", err)
		}
		slog.Info("Applied database migrations", "applied", applied, "dir", opts.MigrationsDir)
	}

	// --- Forge server and startup seeding (setup.rs, db_init.rs) -------------
	forge := core.New(pool, coreConfig)
	if mc := cfg.MachineCertificates; mc != nil {
		caCert, err := os.ReadFile(mc.CaCertPath)
		if err != nil {
			return fmt.Errorf("machine_certificates.ca_cert_path: %w", err)
		}
		caKey, err := os.ReadFile(mc.CaKeyPath)
		if err != nil {
			return fmt.Errorf("machine_certificates.ca_key_path: %w", err)
		}
		provider, err := core.NewX509CertificateProvider(caCert, caKey)
		if err != nil {
			return fmt.Errorf("machine_certificates: %w", err)
		}
		forge.SetCertificateProvider(provider)
	} else {
		slog.Warn("No machine_certificates configured: DiscoverMachine cannot issue machine certificates")
	}

	if cfg.InitialDomainName != nil {
		created, err := forge.CreateInitialDomain(ctx, *cfg.InitialDomainName)
		if err != nil {
			return fmt.Errorf("create initial domain: %w", err)
		}
		if created {
			slog.Info("Created initial domain", "domain_name", *cfg.InitialDomainName)
		}
	}
	if err := forge.DefineResourcePools(ctx, seedConfig); err != nil {
		return fmt.Errorf("define resource pools: %w", err)
	}
	// setup.rs:525 and :620: the configured route servers, then the
	// mandatory pools.
	if err := forge.ReplaceConfigRouteServers(ctx, routeServers); err != nil {
		return fmt.Errorf("replace route servers: %w", err)
	}
	if err := forge.CheckCommonPools(ctx); err != nil {
		return err
	}
	networksSeeded := false
	if len(seedConfig.Networks) > 0 {
		seeded, err := forge.CreateInitialNetworks(ctx, seedConfig)
		if err != nil {
			return fmt.Errorf("create initial networks: %w", err)
		}
		networksSeeded = seeded
		slog.Info("Initial networks checked", "seeded", seeded, "networks", len(seedConfig.Networks))
	}
	// setup.rs:2030-2040: the admin VPC of an FNN site, else the retained
	// routing audit; then SVI addresses for segments attached to FNN VPCs.
	if seedConfig.AdminFnnEnabled {
		if err := forge.CreateConfiguredAdminVpc(ctx, seedConfig, networksSeeded); err != nil {
			return fmt.Errorf("create admin VPC: %w", err)
		}
	} else if err := forge.ValidateRetainedState(ctx, seedConfig); err != nil {
		return fmt.Errorf("validate retained state: %w", err)
	}
	if err := forge.UpdateNetworkSegmentsSviIP(ctx); err != nil {
		return fmt.Errorf("update network segment SVI addresses: %w", err)
	}
	// setup.rs:2041.
	if err := forge.StoreInitialDpuAgentUpgradePolicy(ctx, initialUpgradePolicy); err != nil {
		return fmt.Errorf("store initial DPU agent upgrade policy: %w", err)
	}
	registry, err := resourcepool.LoadRegistry(ctx, pool)
	if err != nil {
		return fmt.Errorf("load resource pool registry: %w", err)
	}

	// --- credentials --------------------------------------------------------
	credentialResources, err := secrets.NewCredentialManager(ctx, secretsConfig, pool)
	if err != nil {
		return fmt.Errorf("credential manager: %w", err)
	}
	defer credentialResources.Close()
	credentialManager := credentialResources.CredentialManager

	// --- RMS client and component manager (componentmanager.go) --------------
	componentManager, err := buildComponentManager(cfg, pool)
	if err != nil {
		return fmt.Errorf("component manager: %w", err)
	}
	defer componentManager.Close()
	forge.SetCredentialRotation(componentManager.credentialRotation(credentialManager))

	// --- work locks and metrics ---------------------------------------------
	workLocks, err := worklock.Start(ctx, databaseURL, worklock.DefaultKeepaliveConfig(), worklock.PoolOptions{})
	if err != nil {
		return fmt.Errorf("work lock manager: %w", err)
	}
	defer workLocks.Shutdown()
	meter := statecontroller.NewMeter()

	// --- DPF (setup.rs:778) -------------------------------------------------
	dpfSDK, err := initializeDpfSdk(ctx, cfg, pool, credentialManager,
		secretsConfig.BmcSiteWideRootSource == secrets.BmcRootSourceLocal)
	if err != nil {
		return err
	}

	// --- BMC access ---------------------------------------------------------
	// `site_explorer.bmc_proxy` is one setting shared by every Redfish
	// client; SetDynamicConfig can replace it while the server runs.
	bmcProxy := bmcexplorer.NewProxySetting(explorerConfig.BmcProxy)
	endpointExplorer, err := bmcexplorer.New(bmcexplorer.Config{
		Credentials:             credentialManager,
		Rotation:                exploredb.NewRotationStore(pool),
		DynamicBMCProxy:         bmcProxy,
		ExploreDriveFirmware:    explorerConfig.ExploreDriveFirmware,
		HostSerialRules:         explorerConfig.HostSerialRules,
		DpfPerDpuBmcCredentials: dpfSDK != nil && dpfSDK.SupportsPerDpuBmcCredentials(),
	})
	if err != nil {
		return err
	}
	actionsPool := bmcexplorer.NewActionsPoolWithProxySetting(credentialManager, bmcProxy)
	bmcClient := &siteexplorer.ActionsBmcClient{Pool: actionsPool}

	// --- site explorer: explore_site steps 5-10 (machinecreator) -------------
	rackProfiles := cfg.rackProfiles()
	creator := &machinecreator.Creator{
		Pool: pool,
		Config: machinecreator.Config{
			DpuPolicy:                       siteDpuPolicy,
			MachinesCreatedPerRun:           explorerConfig.MachinesCreatedPerRun,
			MachineCreationConcurrency:      explorerConfig.MachineCreationConcurrency,
			MachineCreationTimeout:          explorerConfig.MachineCreationTimeout,
			SwitchAndPowerShelfPassInterval: explorerConfig.SwitchAndPowerShelfPassInterval,
			AdminFnnEnabled:                 explorerConfig.AdminFnnEnabled,
			RetainedBootInterfaceWindow:     explorerConfig.RetainedBootInterfaceWindow,
			// Core: `dpf.enabled && dpf_sdk.is_some()`.
			DpfEnabledAtSite: cfg.dpfEnabled() && dpfSDK != nil,
		},
		Registry: registry,
		Pools: &resourcepool.DpuPools{
			OnAsnAllocationFailure: func(ownerID string, err error) {
				slog.Warn("Best-effort DPU ASN allocation failed", "owner_id", ownerID, "error", err)
			},
			OnLoopbackIPv6Exhausted: func(ownerID string, err error) {
				slog.Warn("DPU IPv6 loopback pool is exhausted", "owner_id", ownerID, "error", err)
			},
		},
		// One admission gate for the process: DHCP, DiscoverMachine and
		// machine creation share the Forge server's.
		Admission:      forge.AdminLockAdmission(),
		AdminAddresses: adminAddresses{core: forge},
		RackProfiles:   rackProfiles,
		// MachineInfo is Core's `machine_info_provider` (the RMS component
		// manager), which is not ported: nil is Core's `None`, as on a site
		// with `rms.enabled = false`.
		MachineInfo: nil,
	}
	creator.Events.CreationFinished = func(f machinecreator.CreationFinished) {
		attrs := []any{"outcome", f.Outcome, "host_bmc_ip_address", f.HostBmcIP.String(), "dpu_count", f.DpuCount,
			"latency_ms", f.Latency.Milliseconds()}
		if f.HostMachineID != nil {
			attrs = append(attrs, "host_machine_id", f.HostMachineID.String())
		}
		if f.Error != "" {
			slog.Warn("Managed host creation finished", append(attrs, "error", f.Error)...)
			return
		}
		slog.Info("Managed host creation finished", attrs...)
	}
	creator.Events.AdminAddressReconcileFailed = func(id machinemodel.HostMachineID, err string) {
		slog.Warn("Host admin address reconciliation failed after machine creation", "host_machine_id", id.String(), "error", err)
	}
	hook := &creatorHook{
		pool:          pool,
		config:        explorerConfig,
		siteDpuPolicy: siteDpuPolicy,
		rules:         bluefieldRules,
		configurator: &machinecreator.Configurator{
			Pool:               pool,
			Bmc:                &bmcActions{pool: actionsPool, client: bmcClient},
			ResetRateLimit:     explorerConfig.ResetRateLimit,
			OverrideTargetPort: explorerConfig.OverrideTargetPort,
		},
		inventory: &machinecreator.InventoryCreator{
			Machines: creator,
			Config: machinecreator.InventoryConfig{
				CreateMachines:            explorerConfig.CreateMachines.Load(),
				CreatePowerShelves:        explorerConfig.CreatePowerShelves,
				PowerShelvesCreatedPerRun: explorerConfig.PowerShelvesCreatedPerRun,
				CreateSwitches:            explorerConfig.CreateSwitches,
				SwitchesCreatedPerRun:     explorerConfig.SwitchesCreatedPerRun,
			},
		},
		reconciler: &machinecreator.HostReconciler{Creator: creator},
	}

	explorer, err := siteexplorer.New(siteexplorer.Options{
		DB:               pool,
		Config:           explorerConfig,
		Meter:            meter,
		EndpointExplorer: endpointExplorer,
		BmcClient:        bmcClient,
		FirmwareConfig:   &firmwareConfig{pool: pool, firmware: preingestionConfig.Firmware},
		WorkLocks:        workLocks,
		Preallocator:     preallocator{core: forge},
		MachineCreator:   hook,
		MachineLocationReconciler: &machinecreator.MachineLocationReconciler{
			Pool:         pool,
			RackProfiles: rackProfiles,
			MachineInfo:  nil, // see Creator.MachineInfo above
			Credentials:  bmcRootCredentials{reader: credentialManager},
		},
		// TrackHosts is Core's BootOrderTracker, which belongs to the
		// machine controller's metrics and is not ported.
	})
	if err != nil {
		return err
	}

	// --- preingestion manager -----------------------------------------------
	ntpServers := coreConfig.NtpServers
	preingestionManager := preingestion.New(preingestion.Options{
		DB:          pool,
		Config:      preingestionConfig,
		Connector:   preingestion.PoolConnector{Pool: actionsPool},
		Meter:       meter,
		WorkLock:    workLocks,
		NtpServers:  ntpServers,
		Credentials: credentialManager,
		// with_component_manager (setup.rs:2830)
		ComponentManager: componentManager.preingestion(credentialManager),
	})

	// --- dynamic settings (SetDynamicConfig) --------------------------------
	var tracingEnabled atomic.Bool
	forge.SetDynamicSettings(core.DynamicSettings{
		CreateMachines:        &explorerConfig.CreateMachines,
		SiteExplorerEnabled:   &explorerConfig.Enabled,
		SetBmcProxy:           bmcProxy.Store,
		AllowChangingBmcProxy: explorerConfig.AllowChangingBmcProxy,
		TracingEnabled:        &tracingEnabled,
	})

	// --- machine state controller -------------------------------------------
	// setup.rs:2330: the machine state handler drives created machines from
	// their first controller state to Ready. The power shelf, rack and
	// switch state controllers start after it (rackcontrollers.go).
	//
	// It runs on its own context so that on shutdown it stops after the
	// gRPC server has stopped taking requests.
	machinecontroller.BuildVersion = opts.Version
	controllerCtx, stopController := context.WithCancel(context.WithoutCancel(ctx))
	defer stopController()
	machineController, err := machinecontroller.Start(controllerCtx, machinecontroller.Options{
		Pool:        pool,
		Locks:       workLocks,
		ProcessorID: newProcessorID(),
		Services: machinecontroller.Services{
			DB:          pool,
			BMC:         actionsPool,
			Credentials: credentialManager,
			// Dpf is Core's dpf_sdk; nil is Core's `None` (DPF disabled).
			Dpf: dpfOperations(controllerCtx, dpfSDK, pool, credentialManager),
		},
		Site:  machineSite,
		Meter: meter,
	})
	if err != nil {
		return fmt.Errorf("machine state controller: %w", err)
	}
	defer func() {
		stopController()
		machineController.Wait()
	}()

	// --- power shelf, rack and switch state controllers ---------------------
	rackScale, err := startRackScaleControllers(controllerCtx, cfg, pool, workLocks, credentialManager, actionsPool, meter, componentManager)
	defer func() {
		stopController()
		rackScale.Wait()
	}()
	if err != nil {
		return err
	}

	// setup.rs:2881: with the controllers started, the stored machine
	// validation tests take their enabled flags from the config.
	if err := forge.ApplyMachineValidationConfigOnStartup(ctx, machineValidationStartup); err != nil {
		return fmt.Errorf("apply machine validation config: %w", err)
	}

	// --- listeners ----------------------------------------------------------
	grpcOptions := []grpc.ServerOption{
		grpc.MaxRecvMsgSize(64 << 20),
		grpc.MaxSendMsgSize(64 << 20),
		// listener.rs:416: Core pings idle connections every 30 s and drops
		// a peer that does not answer within 20 s.
		grpc.KeepaliveParams(keepalive.ServerParameters{Time: 30 * time.Second, Timeout: 20 * time.Second}),
		// Core's HTTP/2 server (hyper) accepts client keepalive pings at any
		// rate, with or without an open stream. Core's own clients ping
		// every 10 s, also while idle (rpc carbide_tls_client.rs:701-705);
		// grpc-go's default policy (one ping per 5 minutes, none without a
		// stream) answers that with GOAWAY too_many_pings and closes the
		// connection, which ends every long-lived stream such as ScoutStream.
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: time.Second, PermitWithoutStream: true}),
	}
	if tlsConfig != nil {
		grpcOptions = append(grpcOptions, grpc.Creds(credentials.NewTLS(tlsConfig)))
	}
	grpcServer := grpc.NewServer(grpcOptions...)
	pb.RegisterForgeServer(grpcServer, forge)
	listen := opts.Listen
	if listen == "" {
		listen = cfg.listen()
	}
	grpcListener, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}

	errs := make(chan error, 2)
	metricsEndpoint := opts.MetricsEndpoint
	if metricsEndpoint == "" && cfg.MetricsEndpoint != nil {
		metricsEndpoint = *cfg.MetricsEndpoint
	}
	var metricsServer *http.Server
	if metricsEndpoint != "" {
		mux := http.NewServeMux()
		mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain; version=0.0.4")
			// `alt_metric_prefix`: Core's metric families a second time
			// under the alternative prefix (config_scale.go).
			var text bytes.Buffer
			meter.WritePrometheus(&text)
			workLocks.Failures().WritePrometheus(&text)
			if cfg.AltMetricPrefix != nil {
				_, _ = w.Write(altMetricPrefix(text.Bytes(), *cfg.AltMetricPrefix))
			} else {
				_, _ = w.Write(text.Bytes())
			}
			writePoolStats(w, pool)
		})
		metricsServer = &http.Server{Addr: metricsEndpoint, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
		go func() { errs <- metricsServer.ListenAndServe() }()
	}

	slog.Info("nico-go started", "listen", listen, "metrics_endpoint", metricsEndpoint, "tls", tlsConfig != nil,
		"mtls", tlsConfig != nil && tlsConfig.ClientAuth == tls.RequireAndVerifyClientCert, "version", opts.Version,
		"site_explorer_enabled", explorerConfig.Enabled.Load(), "create_machines", explorerConfig.CreateMachines.Load(),
		"machine_controller_max_concurrency", machineSite.MachineStateController.Controller.MaxConcurrency)
	go func() { errs <- grpcServer.Serve(grpcListener) }()
	go explorer.Run(ctx)
	go preingestionManager.Run(ctx)

	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
	}
	stopped := make(chan struct{})
	go func() { grpcServer.GracefulStop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		grpcServer.Stop()
	}
	if metricsServer != nil {
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return metricsServer.Shutdown(shutdown)
	}
	return nil
}

// serverTLS builds the gRPC server's TLS config: the server identity and,
// when a root CA is named, mutual TLS. nil is plaintext.
func serverTLS(cfg *Config, opts Options) (*tls.Config, error) {
	certPath, keyPath, caPath := opts.TLSCert, opts.TLSKey, opts.TLSClientCA
	if cfg.TLS != nil {
		if certPath == "" {
			certPath = cfg.TLS.IdentityPemfilePath
		}
		if keyPath == "" {
			keyPath = cfg.TLS.IdentityKeyfilePath
		}
		if caPath == "" {
			caPath = cfg.TLS.RootCafilePath
		}
	}
	if certPath == "" {
		return nil, nil
	}
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, fmt.Errorf("load TLS certificate: %w", err)
	}
	out := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	if caPath != "" {
		pem, err := os.ReadFile(caPath)
		if err != nil {
			return nil, fmt.Errorf("read client CA: %w", err)
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(pem) {
			return nil, errors.New("client CA holds no certificate")
		}
		// `tls.admin_root_cafile_path` (listener.rs:176 get_tls_acceptor):
		// its certificates join the same client trust store. A file that
		// does not exist adds none; any other failure refuses to start.
		if cfg.TLS != nil && cfg.TLS.AdminRootCafilePath != "" {
			adminPem, err := os.ReadFile(cfg.TLS.AdminRootCafilePath)
			switch {
			case errors.Is(err, os.ErrNotExist):
			case err != nil:
				return nil, fmt.Errorf("read admin client CA: %w", err)
			case !roots.AppendCertsFromPEM(adminPem):
				return nil, errors.New("admin client CA holds no certificate")
			}
		}
		out.ClientCAs, out.ClientAuth = roots, tls.RequireAndVerifyClientCert
	}
	return out, nil
}

// writePoolStats writes the database pool's state. These series are
// nico-go's own (Core's sqlx pool metrics are not ported).
func writePoolStats(w http.ResponseWriter, pool *sql.DB) {
	stats := pool.Stats()
	fmt.Fprintf(w, "# TYPE nico_go_db_pool_open_connections gauge\nnico_go_db_pool_open_connections %d\n", stats.OpenConnections)
	fmt.Fprintf(w, "# TYPE nico_go_db_pool_in_use_connections gauge\nnico_go_db_pool_in_use_connections %d\n", stats.InUse)
	fmt.Fprintf(w, "# TYPE nico_go_db_pool_idle_connections gauge\nnico_go_db_pool_idle_connections %d\n", stats.Idle)
	fmt.Fprintf(w, "# TYPE nico_go_db_pool_wait_count counter\nnico_go_db_pool_wait_count %d\n", stats.WaitCount)
}
