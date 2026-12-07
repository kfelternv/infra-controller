// Package bmcexplorer is the Go port of the part of NICo Core's site explorer
// that crawls one BMC over Redfish and produces an endpoint exploration
// report: Core's `BmcEndpointExplorer::explore_endpoint` with the credential
// ingestion, site-wide password set and error classification it performs.
//
// Deviations from the Rust implementation, which a caller should know about:
//
//   - Redfish documents are read leniently through JSON maps. nv-redfish
//     decodes into strict generated schema types and carries "repair" quirks
//     that only make vendor documents acceptable to that decoding; neither
//     exists here. A document Rust would reject as malformed (and report as a
//     Redfish JSON error) is read as far as it goes.
//   - JSON numbers decode to float64, so a whole-valued BIOS attribute counts
//     as an integer attribute where Rust distinguishes 50 from 50.0.
//   - There is no ETag response cache and no one-hour service-root cache:
//     every exploration reads the BMC afresh.
//   - Network error texts come from Go's net/http, not reqwest. The
//     classification (connection refused, timeout, unreachable) is the same;
//     the wording inside `details` is not.
//   - The first key of the service root `Oem` object, and the reported
//     `OemKeys`, follow document order.
//   - Supermicro BIOS attribute diffs for one prefix are ordered by key.
//
// Not ported, each returning or documenting an explicit gap rather than a
// stand-in: the nico-bmc-proxy mTLS client pools (only the plain `bmc_proxy`
// host/port override is supported), the bmc-drivers backend selected by a
// driver connector, DPF BMC credential recovery
// (`reconcile_detached_dpf_bmc`), and Event instrumentation.
package bmcexplorer

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
)

// bmcAuthRetryDuration is BMC_AUTH_RETRY_DURATION: some BMCs (notably HPE
// iLO) throttle briefly after a failed authentication.
const bmcAuthRetryDuration = 3 * time.Second

// maxAuthRetries is MAX_AUTH_RETRIES: consecutive Unauthorized results with
// stored credentials that are still treated as intermittent.
const maxAuthRetries = 5

// ExpectedEntityKind says which expected-* table an ExpectedEntity is from.
type ExpectedEntityKind int

const (
	ExpectedMachine ExpectedEntityKind = iota
	ExpectedPowerShelf
	ExpectedSwitch
)

// Name is ExpectedEntity::name.
func (k ExpectedEntityKind) Name() string {
	switch k {
	case ExpectedPowerShelf:
		return "power shelf"
	case ExpectedSwitch:
		return "switch"
	}
	return "machine"
}

// ExpectedEntity is the expected machine, switch or power shelf record for
// the BMC MAC being explored, reduced to what exploration reads from it
// (Rust `ExpectedEntity::bmc_credentials_data`).
type ExpectedEntity struct {
	Kind        ExpectedEntityKind
	BMCUsername string
	BMCPassword string
	// RetainCredentials is `bmc_retain_credentials.unwrap_or(false)`: keep the
	// BMC's current password instead of rotating to the site-wide one.
	RetainCredentials bool
}

// SiteWideBmcPassword is a site-wide BMC root password and the rotation
// version it belongs to.
type SiteWideBmcPassword struct {
	Version  uint32
	Password string
}

// SiteWideBmcPasswordLoader loads the site-wide password only when an
// exploration needs it. A site explorer loop passes a loader that caches one
// load per pass; nil makes ExploreEndpoint call LoadSiteWideBmcPassword.
type SiteWideBmcPasswordLoader func(ctx context.Context) (SiteWideBmcPassword, *explorermodel.EndpointExplorationError)

// CredentialRotationType is db::credential_rotation::CredentialRotationType
// for the two families exploration touches.
type CredentialRotationType int

const (
	RotationBmc CredentialRotationType = iota
	RotationDpuBmcService
)

// RotationStore is the part of Core's `credential_rotation` database layer
// exploration uses. A nil store is Rust's `database_connection: None` (the
// standalone debug tool): version 0 is assumed and enrollment is skipped.
type RotationStore interface {
	// CurrentTargetVersion is `current_target_version`: the
	// `sitewide_credential_rotation.target_version` of the family, found
	// false when no row exists.
	CurrentTargetVersion(ctx context.Context, kind CredentialRotationType) (version int32, found bool, err error)
	// RecordDeviceEnrolled is `record_device_enrolled`, committed.
	// appliedVersion is nil for a retained password with no proven version.
	RecordDeviceEnrolled(ctx context.Context, bmcMAC nettype.MAC, kind CredentialRotationType, appliedVersion *int32) error
}

// Config configures an Explorer.
type Config struct {
	// Credentials is the credential store (Core's CredentialManager).
	Credentials secrets.CredentialManager
	// Rotation is the credential rotation bookkeeping; nil skips it.
	Rotation RotationStore
	// BMCProxy is Core's `site_explorer.bmc_proxy` override: requests go to
	// this host and/or port and carry a `Forwarded: host=<bmc>` header.
	BMCProxy *HostPortPair
	// DynamicBMCProxy, when set, is used instead of BMCProxy: the
	// `bmc_proxy` setting SetDynamicConfig can change at run time (Core's
	// `dynamic_settings.bmc_proxy`).
	DynamicBMCProxy *ProxySetting
	// ExploreDriveFirmware adds drive firmware inventory entries.
	ExploreDriveFirmware bool
	// HostSerialRules are the site's host serial rules; they decide which
	// chassis Assembly links the crawl follows.
	HostSerialRules explorermodel.HostSerialRules
	// DpfPerDpuBmcCredentials: DPF owns BF4 service-account passwords, so
	// ingestion leaves that account unchanged.
	DpfPerDpuBmcCredentials bool
}

// Explorer is Core's BmcEndpointExplorer for direct BMC access.
type Explorer struct {
	cfg     Config
	redfish *redfishOps
	nv      *nvPool
	// authRetryDelay is bmcAuthRetryDuration, shortened only by tests.
	authRetryDelay time.Duration
	// retryTimeout is the crawl's wait between retries (Rust: 1000 ms).
	retryTimeout time.Duration
}

// New builds an Explorer.
func New(cfg Config) (*Explorer, error) {
	if cfg.Credentials == nil {
		return nil, fmt.Errorf("bmcexplorer: a credential store is required")
	}
	return &Explorer{
		cfg:            cfg,
		redfish:        &redfishOps{http: newHTTPClient(lrfConnectTimeout, lrfTimeout, false), proxy: cfg.BMCProxy, dynamic: cfg.DynamicBMCProxy},
		nv:             &nvPool{http: newHTTPClient(nvConnectTimeout, nvTimeout, true), proxy: cfg.BMCProxy, dynamic: cfg.DynamicBMCProxy},
		authRetryDelay: bmcAuthRetryDuration,
		retryTimeout:   time.Second,
	}, nil
}

// Request is one endpoint exploration.
type Request struct {
	// BMCAddress is the BMC's Redfish address (Rust `bmc_ip_address`).
	BMCAddress netip.AddrPort
	// BMCMAC is the MAC of the BMC's machine interface; it keys the stored
	// credentials.
	BMCMAC nettype.MAC
	// Expected is the expected-machine/switch/power-shelf record for BMCMAC,
	// nil when there is none.
	Expected *ExpectedEntity
	// LastExplorationError is the endpoint's previous exploration error.
	LastExplorationError *explorermodel.EndpointExplorationError
	// BootInterface is the host's boot interface target, if known.
	BootInterface *explorermodel.MachineBootInterfaceTarget
	// LoadSiteWideBmcPassword overrides the Explorer's own loader.
	LoadSiteWideBmcPassword SiteWideBmcPasswordLoader
}

func toSecrets(c Credentials) secrets.Credentials {
	return secrets.NewCredentials(c.Username, c.Password)
}

func bmcRootKey(mac nettype.MAC) secrets.CredentialKey {
	return secrets.BmcCredentials{CredentialType: secrets.BmcRoot{BmcMacAddress: mac}}
}

// getCredentials is CredentialClient::get_credentials.
func (e *Explorer) getCredentials(ctx context.Context, key secrets.CredentialKey) (Credentials, *explorermodel.EndpointExplorationError) {
	creds, err := e.cfg.Credentials.GetCredentials(ctx, key)
	switch {
	case err != nil:
		return Credentials{}, explorermodel.ErrSecretsEngine(err.Error())
	case creds == nil:
		return Credentials{}, explorermodel.ErrMissingCredentials(key.ToKeyStr(), "No credentials exists")
	case creds.Password == "":
		return Credentials{}, explorermodel.ErrOther("vault does not have a valid password entry at " + key.ToKeyStr())
	}
	return Credentials{Username: creds.Username, Password: creds.Password}, nil
}

// setCredentials is CredentialClient::set_credentials.
func (e *Explorer) setCredentials(ctx context.Context, key secrets.CredentialKey, creds Credentials) *explorermodel.EndpointExplorationError {
	if err := e.cfg.Credentials.SetCredentials(ctx, key, toSecrets(creds)); err != nil {
		return explorermodel.ErrSetCredentials(key.ToKeyStr(), err.Error())
	}
	return nil
}

// currentVersion is current_sitewide_bmc_version /
// current_sitewide_dpu_bmc_service_version.
func (e *Explorer) currentVersion(ctx context.Context, kind CredentialRotationType) (uint32, *explorermodel.EndpointExplorationError) {
	if e.cfg.Rotation == nil {
		return 0, nil
	}
	what, missing := "BMC", "no site-wide BMC rotation target row exists; the backfill migration seeds one for every active credential type, so a missing row indicates a broken or unmigrated database"
	if kind == RotationDpuBmcService {
		what, missing = "DPU BMC service", "no site-wide DPU BMC service rotation target row exists; the seed migration creates one, so a missing row indicates a broken or unmigrated database"
	}
	readErr := func(cause string) *explorermodel.EndpointExplorationError {
		return explorermodel.ErrOther(fmt.Sprintf("failed to read site-wide %s rotation target: %s", what, cause))
	}
	version, found, err := e.cfg.Rotation.CurrentTargetVersion(ctx, kind)
	switch {
	case err != nil:
		return 0, readErr(err.Error())
	case !found:
		return 0, readErr(missing)
	case version < 0:
		return 0, readErr(fmt.Sprintf("site-wide %s rotation target version %d is negative; the column is constrained non-negative, so this indicates a corrupt database", what, version))
	}
	return uint32(version), nil
}

// recordEnrolled is the record_device_enrolled step of
// set_bmc_root_credentials and the DPU service rotation.
func (e *Explorer) recordEnrolled(ctx context.Context, mac nettype.MAC, kind CredentialRotationType, version *uint32) *explorermodel.EndpointExplorationError {
	if e.cfg.Rotation == nil {
		return nil
	}
	var applied *int32
	if version != nil {
		applied = ptr(int32(*version))
	}
	if err := e.cfg.Rotation.RecordDeviceEnrolled(ctx, mac, kind, applied); err != nil {
		family := "bmc"
		if kind == RotationDpuBmcService {
			family = "dpu_bmc_service"
		}
		return explorermodel.ErrSetCredentials(fmt.Sprintf("device_credential_rotation/%s/%s", family, mac), err.Error())
	}
	return nil
}

// LoadSiteWideBmcPassword is EndpointExplorer::load_sitewide_bmc_password:
// the site-wide BMC root password at the current rotation target version.
func (e *Explorer) LoadSiteWideBmcPassword(ctx context.Context) (SiteWideBmcPassword, *explorermodel.EndpointExplorationError) {
	version, err := e.currentVersion(ctx, RotationBmc)
	if err != nil {
		return SiteWideBmcPassword{}, err
	}
	creds, err := e.getCredentials(ctx, secrets.BmcCredentials{CredentialType: secrets.SiteWideRootForVersion(version)})
	if err != nil {
		return SiteWideBmcPassword{}, err
	}
	return SiteWideBmcPassword{Version: version, Password: creds.Password}, nil
}

// setBmcRootCredentials is BmcEndpointExplorer::set_bmc_root_credentials:
// store the per-BMC root credential and record the device's enrollment.
func (e *Explorer) setBmcRootCredentials(ctx context.Context, mac nettype.MAC, creds Credentials, appliedVersion *uint32) *explorermodel.EndpointExplorationError {
	if err := e.setCredentials(ctx, bmcRootKey(mac), creds); err != nil {
		return err
	}
	return e.recordEnrolled(ctx, mac, RotationBmc, appliedVersion)
}

func secretsDpuModel(m explorermodel.DpuModel) secrets.DpuModel {
	switch m {
	case explorermodel.DpuModelBlueField2:
		return secrets.DpuModelBlueField2
	case explorermodel.DpuModelBlueField3:
		return secrets.DpuModelBlueField3
	case explorermodel.DpuModelBlueField4:
		return secrets.DpuModelBlueField4
	}
	return secrets.DpuModelUnknown
}

// dpuFactoryDefaultCredentials is get_dpu_factory_default_credentials: the
// model-specific store entry, the catch-all entry, then the model's
// documented factory default. It never fails.
func (e *Explorer) dpuFactoryDefaultCredentials(ctx context.Context, bmc netip.AddrPort) Credentials {
	model := e.redfish.getDpuModelHint(ctx, bmc)
	key := func(m explorermodel.DpuModel) secrets.CredentialKey {
		return secrets.DpuRedfish{CredentialType: secrets.DpuHardwareDefault(secretsDpuModel(m))}
	}
	if creds, err := e.getCredentials(ctx, key(model)); err == nil {
		return creds
	}
	if model != explorermodel.DpuModelUnknown {
		if creds, err := e.getCredentials(ctx, key(explorermodel.DpuModelUnknown)); err == nil {
			return creds
		}
	}
	return dpuDefaultFactoryCredentials(model)
}

// sitewideDpuBmcServicePassword is get_sitewide_dpu_bmc_service_password.
// Only version 0 is generated on first use; a versioned secret is staged by
// rotation before the target advances, so a missing one is an error.
func (e *Explorer) sitewideDpuBmcServicePassword(ctx context.Context, version uint32, createIfMissing bool) (string, *explorermodel.EndpointExplorationError) {
	key := secrets.BmcCredentials{CredentialType: secrets.SiteWideDpuBmcServiceForVersion(version)}
	creds, err := e.getCredentials(ctx, key)
	if err == nil {
		return creds.Password, nil
	}
	if err.Type == explorermodel.ErrTypeMissingCredentials && createIfMissing && version == 0 {
		password := secrets.GeneratePassword()
		if err := e.setCredentials(ctx, key, Credentials{Username: "service", Password: password}); err != nil {
			return "", err
		}
		return password, nil
	}
	return "", err
}

// rotateDpuServicePasswordFromFactoryDefaults is
// rotate_dpu_service_password_from_factory_defaults.
func (e *Explorer) rotateDpuServicePasswordFromFactoryDefaults(ctx context.Context, bmc netip.AddrPort, mac nettype.MAC, root Credentials) *explorermodel.EndpointExplorationError {
	version, err := e.currentVersion(ctx, RotationDpuBmcService)
	if err != nil {
		return err
	}
	password, err := e.sitewideDpuBmcServicePassword(ctx, version, true)
	if err != nil {
		return err
	}
	if err := e.redfish.setBf4DpuServicePassword(ctx, bmc, root, password); err != nil {
		return err
	}
	// Record the password that was sent, even if a newer target was
	// published while the BMC was applying it.
	return e.recordEnrolled(ctx, mac, RotationDpuBmcService, &version)
}

// resolveRedfishVendor is resolve_redfish_vendor.
func (e *Explorer) resolveRedfishVendor(ctx context.Context, req *Request) (RedfishVendor, *explorermodel.EndpointExplorationError) {
	vendor, rootErr := e.redfish.getRedfishVendor(ctx, req.BMCAddress)
	if rootErr == nil {
		return vendor, nil
	}
	// Lite-On and Delta power shelves omit ServiceRoot vendor details, so
	// their Chassis manufacturer is the authoritative fallback. Other
	// endpoint kinds do not get this workaround.
	if req.Expected == nil || req.Expected.Kind != ExpectedPowerShelf {
		return 0, rootErr
	}
	creds, err := e.getCredentials(ctx, bmcRootKey(req.BMCMAC))
	if err != nil {
		creds = Credentials{Username: req.Expected.BMCUsername, Password: req.Expected.BMCPassword}
	}
	chassisVendor, err := e.redfish.probeVendorNameFromChassis(ctx, req.BMCAddress, creds)
	if err != nil {
		return 0, rootErr
	}
	switch lower := strings.ToLower(chassisVendor); {
	case strings.Contains(lower, "lite-on"):
		return VendorLiteOnPowerShelf, nil
	case strings.Contains(lower, "delta"):
		return VendorDeltaPowerShelf, nil
	}
	return 0, rootErr
}

// generateExplorationReport is RedfishClient::nv_generate_exploration_report.
func (e *Explorer) generateExplorationReport(ctx context.Context, req *Request, creds Credentials) (*explorermodel.EndpointExplorationReport, *explorermodel.EndpointExplorationError) {
	root, nvErr := e.nv.serviceRoot(ctx, req.BMCAddress, &creds)
	if nvErr != nil {
		return nil, explorermodel.ErrOther("Cannot Redfish service root: " + nvErr.Error())
	}
	cfg := &crawlConfig{
		retryTimeout:         e.retryTimeout,
		exploreDriveFirmware: e.cfg.ExploreDriveFirmware,
		collectChassisAssembly: func(chassis jmap) bool {
			id, _ := jStr(chassis, "Id")
			return e.cfg.HostSerialRules.NeedsChassisAssembly(id)
		},
	}
	if req.BootInterface != nil {
		cfg.bootInterfaceMAC = &req.BootInterface.MacAddress
	}
	report, crawlErr := generateExplorationReport(ctx, root, cfg)
	if crawlErr != nil {
		return nil, mapCrawlError(crawlErr)
	}
	// record_evaluated_boot_interface: the crawl matches by MAC, but the
	// observation stays correlated with the complete target requested.
	if report.MachineSetupStatus != nil && req.BootInterface != nil {
		target := *req.BootInterface
		report.MachineSetupStatus.EvaluatedBootInterface = &target
	}
	return report, nil
}

// setSitewideBmcRootPassword is set_sitewide_bmc_root_password: rotate from
// the expected/factory credentials to the site-wide password, then persist
// the per-BMC credential and the applied rotation version.
func (e *Explorer) setSitewideBmcRootPassword(ctx context.Context, req *Request, current Credentials, sitewide SiteWideBmcPassword) (Credentials, *explorermodel.EndpointExplorationError) {
	if current.Password == "" {
		return Credentials{}, explorermodel.ErrMissingCredentials("expected_entity_password",
			fmt.Sprintf("Expected entity for %s has no BMC password configured", req.BMCMAC))
	}
	if err := e.redfish.setBmcRootPassword(ctx, req.BMCAddress, current, sitewide.Password); err != nil {
		return Credentials{}, err
	}
	creds := Credentials{Username: current.Username, Password: sitewide.Password}
	if err := e.setBmcRootCredentials(ctx, req.BMCMAC, creds, &sitewide.Version); err != nil {
		return Credentials{}, err
	}
	return creds, nil
}

// trySitewideBmcRootCredentials is try_sitewide_bmc_root_credentials: the
// fallback for reingested hardware whose BMC is already on the site-wide
// password and only needs its per-BMC store entry back.
func (e *Explorer) trySitewideBmcRootCredentials(ctx context.Context, req *Request, username string, sitewide SiteWideBmcPassword) (Credentials, *explorermodel.EndpointExplorationError) {
	creds := Credentials{Username: username, Password: sitewide.Password}
	// Wait out the BMC's auth-failure throttle before validating.
	sleepCtx(ctx, e.authRetryDelay)
	if err := e.redfish.validateBmcRootCredentials(ctx, req.BMCAddress, creds); err != nil {
		return Credentials{}, err
	}
	if err := e.redfish.applyBmcRootPolicy(ctx, req.BMCAddress, creds); err != nil {
		return Credentials{}, err
	}
	if err := e.setBmcRootCredentials(ctx, req.BMCMAC, creds, &sitewide.Version); err != nil {
		return Credentials{}, err
	}
	return creds, nil
}

// ingestBmcCredentials is ingest_bmc_credentials: move a BMC with no per-BMC
// store entry onto the site-wide root password and return the credentials to
// explore it with.
func (e *Explorer) ingestBmcCredentials(ctx context.Context, req *Request, vendor RedfishVendor) (Credentials, *explorermodel.EndpointExplorationError) {
	// With no expected entity a DPU uses its per-model factory default.
	var dpuFactory Credentials
	if req.Expected == nil && vendor == VendorNvidiaDpu {
		dpuFactory = e.dpuFactoryDefaultCredentials(ctx, req.BMCAddress)
	}

	product, err := e.redfish.getRedfishProduct(ctx, req.BMCAddress)
	if err != nil {
		return Credentials{}, err
	}
	isBf4Dpu := product != nil && (*product == "B4240V" || *product == "BlueField-4")

	var current Credentials
	retain := false
	switch {
	case req.Expected != nil:
		current = Credentials{Username: req.Expected.BMCUsername, Password: req.Expected.BMCPassword}
		retain = req.Expected.RetainCredentials
	case vendor == VendorNvidiaDpu:
		current = dpuFactory
	default:
		return Credentials{}, explorermodel.ErrMissingCredentials("expected_machine",
			fmt.Sprintf("The expected machine credentials do not exist for %s machine %s/%s ", vendor, req.BMCAddress, req.BMCMAC))
	}

	var creds Credentials
	if retain && current.Password != "" {
		// bmc_retain_credentials: skip the rotation, store what is there.
		if err := e.setBmcRootCredentials(ctx, req.BMCMAC, current, nil); err != nil {
			return Credentials{}, err
		}
		creds = current
	} else {
		load := req.LoadSiteWideBmcPassword
		if load == nil {
			load = e.LoadSiteWideBmcPassword
		}
		sitewide, err := load(ctx)
		if err != nil {
			return Credentials{}, err
		}
		creds, err = e.setSitewideBmcRootPassword(ctx, req, current, sitewide)
		if err != nil {
			if err.Type != explorermodel.ErrTypeUnauthorized && err.Type != explorermodel.ErrTypeMissingCredentials {
				return Credentials{}, err
			}
			if creds, err = e.trySitewideBmcRootCredentials(ctx, req, current.Username, sitewide); err != nil {
				return Credentials{}, err
			}
		}
	}

	if isBf4Dpu && !e.cfg.DpfPerDpuBmcCredentials {
		if err := e.rotateDpuServicePasswordFromFactoryDefaults(ctx, req.BMCAddress, req.BMCMAC, creds); err != nil {
			return Credentials{}, err
		}
	}
	return creds, nil
}

// ExploreEndpoint is EndpointExplorer::explore_endpoint: authenticate to the
// BMC (ingesting its credentials on first sight) and generate its report.
func (e *Explorer) ExploreEndpoint(ctx context.Context, req Request) (*explorermodel.EndpointExplorationReport, *explorermodel.EndpointExplorationError) {
	// If the last exploration could not log in with the expected
	// credentials, wait for an operator rather than lock the BMC out.
	if req.LastExplorationError != nil && req.LastExplorationError.IsUnauthorized() {
		return nil, explorermodel.ErrAvoidLockout()
	}

	vendor, err := e.resolveRedfishVendor(ctx, &req)
	if err != nil {
		return nil, err
	}

	creds, err := e.getCredentials(ctx, bmcRootKey(req.BMCMAC))
	switch {
	case err == nil:
		// The store has this BMC's root credential: it is already on the
		// site-wide password.
		report, err := e.generateExplorationReport(ctx, &req, creds)
		if err == nil {
			return report, nil
		}
		if err.Type != explorermodel.ErrTypeUnauthorized {
			return nil, err
		}
		// BMCs can return intermittent 401s even with valid credentials.
		var previous uint32
		if req.LastExplorationError != nil {
			previous, _ = req.LastExplorationError.IntermittentUnauthorizedCount()
		}
		count := previous + 1
		if count > maxAuthRetries {
			return nil, err
		}
		return nil, explorermodel.ErrIntermittentUnauthorized(err.Details, err.ResponseBody, err.ResponseCode, count)

	case err.Type == explorermodel.ErrTypeMissingCredentials:
		// No per-BMC entry: log in with the expected/factory credentials,
		// rotate to the site-wide password, store the entry, then explore.
		creds, err := e.ingestBmcCredentials(ctx, &req, vendor)
		if err != nil {
			return nil, err
		}
		return e.generateExplorationReport(ctx, &req, creds)
	}
	return nil, err
}
