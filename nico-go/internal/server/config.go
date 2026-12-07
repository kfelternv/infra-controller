// Package server wires the ported NICo Core packages into one process: the
// Forge gRPC server, the site explorer loop with its machine-creation steps,
// the preingestion manager, the credential store and the metrics endpoint.
// It holds no logic of its own beyond configuration loading and the adapters
// between the packages' types.
package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/core"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinecreator"
	"github.com/NVIDIA/infra-controller/nico-go/internal/preingestion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
	"github.com/NVIDIA/infra-controller/nico-go/internal/siteexplorer"
)

// Duration is a duration written as a string ("30s", "10m", "1h30m"), the
// way Core's TOML config writes them. It accepts what time.ParseDuration
// accepts.
type Duration time.Duration

// UnmarshalJSON implements json.Unmarshaler.
func (d *Duration) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return fmt.Errorf("a duration is a string such as \"30s\": %w", err)
	}
	v, err := time.ParseDuration(text)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

func (d *Duration) std() *time.Duration {
	if d == nil {
		return nil
	}
	v := time.Duration(*d)
	return &v
}

// Config is nico-go's config file: a JSON document whose keys and nesting
// are those of Core's TOML config (crates/api-core/src/cfg/file.rs) for the
// sections the ported code reads. A key that is left out takes Core's
// default. Unknown keys are rejected, so a setting this port does not read is
// never silently ignored.
type Config struct {
	// The keys of the scale-test Core config this struct did not carry; see
	// config_scale.go.
	ScaleKeys

	// Listen is `listen`, the Forge gRPC address. Default "[::]:1079".
	Listen *string `json:"listen"`
	// MetricsEndpoint is `metrics_endpoint`. Absent: no metrics endpoint.
	MetricsEndpoint *string `json:"metrics_endpoint"`
	// DatabaseURL is `database_url`.
	DatabaseURL *string `json:"database_url"`
	// MaxDatabaseConnections is `max_database_connections`. Default 1000.
	MaxDatabaseConnections *int `json:"max_database_connections"`

	// TLS is `[tls]`. Without an identity the gRPC server is plaintext.
	TLS *TLSConfig `json:"tls"`
	// MachineCertificates configures the certificate provider that signs
	// machine certificates in DiscoverMachine. Core gets them from Vault or
	// cert-manager (`[certificates]`); this port signs with a local CA
	// (core.X509CertificateProvider). Absent: no provider.
	MachineCertificates *MachineCertificatesConfig `json:"machine_certificates"`

	InitialDomainName      *string   `json:"initial_domain_name"`
	AllowInsecureDiscovery bool      `json:"allow_insecure_discovery"`
	AttestationEnabled     bool      `json:"attestation_enabled"`
	TpmRequired            *bool     `json:"tpm_required"`
	Asn                    uint32    `json:"asn"`
	DatacenterAsn          *uint32   `json:"datacenter_asn"`
	DhcpServers            []string  `json:"dhcp_servers"`
	NtpServers             []string  `json:"ntp_servers"`
	DenyPrefixes           []string  `json:"deny_prefixes"`
	SiteFabricPrefixes     []string  `json:"site_fabric_prefixes"`
	AnycastSitePrefixes    []string  `json:"anycast_site_prefixes"`
	EnableRouteServers     bool      `json:"enable_route_servers"`
	HostNamingStrategy     string    `json:"host_naming_strategy"`
	AdminLockAdmission     *int      `json:"admin_lock_admission_permits"`
	RetainedBootIfaceWin   *Duration `json:"retained_boot_interface_window"`
	ScoutBootIfaceCorrect  bool      `json:"scout_boot_interface_correction_enabled"`
	ExternalAPIURL         *string   `json:"external_api_url"`
	ExternalPxeURL         *string   `json:"external_pxe_url"`
	ExternalStaticPxeURL   *string   `json:"external_static_pxe_url"`
	TenantPrefixOverlap    bool      `json:"tenant_prefix_overlap_enabled"`
	SiteFabricNullRoutes   *[]string `json:"site_fabric_null_routes"`

	// Networks is `[networks.<name>]`.
	Networks map[string]NetworkConfig `json:"networks"`
	// Pools is `[pools.<name>]`.
	Pools map[string]PoolConfig `json:"pools"`

	SiteExplorer      *SiteExplorerConfig      `json:"site_explorer"`
	FirmwareGlobal    *FirmwareGlobalConfig    `json:"firmware_global"`
	Dpf               *DpfConfig               `json:"dpf"`
	BomValidation     *BomValidationConfig     `json:"bom_validation"`
	NvlinkConfig      *NvlinkConfig            `json:"nvlink_config"`
	Fnn               *FnnConfig               `json:"fnn"`
	MachineValidation *MachineValidationConfig `json:"machine_validation_config"`
	// The machine state controller's settings; see machinecontroller.go.
	MachineStateController *MachineStateControllerConfig `json:"machine_state_controller"`
	// The switch, power shelf and rack state controllers' settings; see
	// rackcontrollers.go.
	SwitchStateController     *SwitchStateControllerConfig     `json:"switch_state_controller"`
	PowerShelfStateController *PowerShelfStateControllerConfig `json:"power_shelf_state_controller"`
	RackStateController       *RackStateControllerConfig       `json:"rack_state_controller"`
	RackValidationConfig      *RackValidationConfig            `json:"rack_validation_config"`
	HostHealth                *HostHealthConfig                `json:"host_health"`
	PowerManagerOptions       *PowerManagerOptionsConfig       `json:"power_manager_options"`
	EwethersConfig            *EwethersConfig                  `json:"ewethers_config"`
	Spdm                      *EnabledConfig                   `json:"spdm"`
	DpuConfig                 *DpuConfig                       `json:"dpu_config"`
	BmcRotationEnabled        bool                             `json:"bmc_rotation_enabled"`
	UefiRotationEnabled       bool                             `json:"uefi_rotation_enabled"`
	NicLockdownIkmRotation    bool                             `json:"nic_lockdown_ikm_rotation_enabled"`
	// RackProfiles is `[rack_profiles.<ID>]`. The ported code reads only the
	// profile ids; each value is kept as written. Absent: the profiles of the
	// shipped helm config (core.DefaultRackProfileIDs).
	RackProfiles map[string]json.RawMessage `json:"rack_profiles"`

	// CredentialStore is the CARBIDE_CREDENTIAL_STORE environment variable
	// of Core, as a config value: "memory" (this port's default) or "vault"
	// (Core's default, not ported). Ignored with a `secrets` section.
	CredentialStore *string `json:"credential_store"`
	// Credentials is `[credentials]`.
	Credentials *CredentialsConfig `json:"credentials"`
	// Secrets is `[secrets]`: the Postgres credential backend.
	Secrets *SecretsConfig `json:"secrets"`
}

// TLSConfig is `[tls]`.
type TLSConfig struct {
	IdentityPemfilePath string `json:"identity_pemfile_path"`
	IdentityKeyfilePath string `json:"identity_keyfile_path"`
	// RootCafilePath is the CA client certificates must chain to. Empty: no
	// client certificate is required.
	RootCafilePath string `json:"root_cafile_path"`
	// AdminRootCafilePath is a second bundle of client CAs. A file that does
	// not exist adds none (listener.rs:176 get_tls_acceptor).
	AdminRootCafilePath string `json:"admin_root_cafile_path"`
}

// MachineCertificatesConfig names the CA that signs machine certificates.
type MachineCertificatesConfig struct {
	CaCertPath string `json:"ca_cert_path"`
	CaKeyPath  string `json:"ca_key_path"`
}

// EnabledConfig is a section of which only `enabled` is read.
type EnabledConfig struct {
	Enabled bool `json:"enabled"`
}

// MachineValidationConfig is `[machine_validation_config]`.
type MachineValidationConfig struct {
	Enabled         bool      `json:"enabled"`
	MaxFindByIDs    *uint32   `json:"max_find_by_ids"`
	RunInterval     *Duration `json:"run_interval"`
	StaleRunTimeout *Duration `json:"stale_run_timeout"`
	// TestSelectionMode and Tests set the enabled flag of the stored
	// validation tests at startup (config_scale.go).
	TestSelectionMode *string                       `json:"test_selection_mode"`
	Tests             []MachineValidationTestConfig `json:"tests"`
}

// NetworkConfig is one `[networks.<name>]` table (NetworkDefinition).
type NetworkConfig struct {
	Type                     string  `json:"type"`
	Prefix                   string  `json:"prefix"`
	PrefixV6                 *string `json:"prefix_v6"`
	Gateway                  *string `json:"gateway"`
	DHCPv6LinkAddress        *string `json:"dhcpv6_link_address"`
	MTU                      int32   `json:"mtu"`
	ReserveFirst             int32   `json:"reserve_first"`
	AllocationStrategy       string  `json:"allocation_strategy"`
	InferSlaacEui64Addresses bool    `json:"infer_slaac_eui64_addresses"`
	VpcName                  *string `json:"vpc_name"`
}

// PoolRangeConfig is one entry of `ranges` in `[pools.<name>]`.
type PoolRangeConfig struct {
	Start      string `json:"start"`
	End        string `json:"end"`
	AutoAssign *bool  `json:"auto_assign"`
}

// PoolConfig is one `[pools.<name>]` table (ResourcePoolConfig).
type PoolConfig struct {
	Type              string            `json:"type"`
	Ranges            []PoolRangeConfig `json:"ranges"`
	Prefix            *string           `json:"prefix"`
	DelegatePrefixLen *uint8            `json:"delegate_prefix_len"`
	Backend           *string           `json:"backend"`
	RemotePool        *string           `json:"remote_pool"`
}

// SiteExplorerConfig is `[site_explorer]` (SiteExplorerConfig in
// crates/site-explorer/src/config.rs). `host_bluefield_rules` and
// `host_serial_rules` are not read: only the built-in rules apply.
type SiteExplorerConfig struct {
	Enabled                                     *bool     `json:"enabled"`
	RunInterval                                 *Duration `json:"run_interval"`
	ConcurrentExplorations                      *uint64   `json:"concurrent_explorations"`
	ExplorationsPerRun                          *uint64   `json:"explorations_per_run"`
	ExplorationTimeoutsBeforePreventAllocations *uint32   `json:"exploration_timeouts_before_prevent_allocations"`
	CreateMachines                              *bool     `json:"create_machines"`
	MachinesCreatedPerRun                       *uint64   `json:"machines_created_per_run"`
	MachineCreationConcurrency                  *uint64   `json:"machine_creation_concurrency"`
	SwitchAndPowerShelfPassInterval             *Duration `json:"switch_and_power_shelf_pass_interval"`
	MachineCreationTimeout                      *Duration `json:"machine_creation_timeout"`
	RotateSwitchNvosCredentials                 *bool     `json:"rotate_switch_nvos_credentials"`
	OverrideTargetIP                            *string   `json:"override_target_ip"`
	OverrideTargetPort                          *uint16   `json:"override_target_port"`
	BmcProxy                                    *string   `json:"bmc_proxy"`
	AllowChangingBmcProxy                       *bool     `json:"allow_changing_bmc_proxy"`
	ResetRateLimit                              *Duration `json:"reset_rate_limit"`
	AdminSegmentTypeNonDpu                      *bool     `json:"admin_segment_type_non_dpu"`
	CreatePowerShelves                          *bool     `json:"create_power_shelves"`
	PowerShelvesCreatedPerRun                   *uint64   `json:"power_shelves_created_per_run"`
	CreateSwitches                              *bool     `json:"create_switches"`
	SwitchesCreatedPerRun                       *uint64   `json:"switches_created_per_run"`
	ExploreDriveFirmware                        *bool     `json:"explore_drive_firmware"`
	// DpuPolicy is `dpu_policy`: "dpu_mode", "nic_mode" or "no_dpu".
	DpuPolicy *string `json:"dpu_policy"`
}

// FirmwareGlobalConfig is `[firmware_global]` (FirmwareGlobal in
// crates/machine-controller/src/config/firmware_global.rs). Host and DPU
// firmware models (`[host_models]`, `[dpu_config]`) and the firmware
// directory are not read: the configured firmware set is empty.
type FirmwareGlobalConfig struct {
	Autoupdate                     *bool     `json:"autoupdate"`
	RunInterval                    *Duration `json:"run_interval"`
	ConcurrencyLimit               *int      `json:"concurrency_limit"`
	HgxBmcGpuRebootDelay           *Duration `json:"hgx_bmc_gpu_reboot_delay"`
	MaxConcurrentBfbCopies         *int      `json:"max_concurrent_bfb_copies"`
	NoResetRetries                 *bool     `json:"no_reset_retries"`
	FirmwareDownloadCacheDirectory *string   `json:"firmware_download_cache_directory"`
}

// CredentialsConfig is `[credentials]`.
type CredentialsConfig struct {
	UfmSource             string                 `json:"ufm_source"`
	BmcSiteWideRootSource string                 `json:"bmc_site_wide_root_source"`
	File                  *CredentialsFileConfig `json:"file"`
}

// CredentialsFileConfig is `[credentials.file]`.
type CredentialsFileConfig struct {
	Path         string    `json:"path"`
	PollInterval *Duration `json:"poll_interval"`
}

// SecretsConfig is `[secrets]`.
type SecretsConfig struct {
	Backends   []string          `json:"backends"`
	Writer     string            `json:"writer"`
	ImportFrom string            `json:"import_from"`
	Routing    map[string]string `json:"routing"`
	Kms        struct {
		Active    string `json:"active"`
		Providers map[string]struct {
			Type string                       `json:"type"`
			Keys map[string]secrets.KeySource `json:"keys"`
		} `json:"providers"`
	} `json:"kms"`
}

// LoadConfig reads a config file. An empty path is the empty config: every
// setting at Core's default.
func LoadConfig(path string) (*Config, error) {
	cfg := &Config{}
	if path == "" {
		return cfg, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(cfg); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if dec.More() {
		return nil, fmt.Errorf("%s: trailing data after the config object", path)
	}
	return cfg, nil
}

func parseAddrs(key string, values []string) ([]netip.Addr, error) {
	out := make([]netip.Addr, 0, len(values))
	for _, v := range values {
		a, err := netip.ParseAddr(v)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
		out = append(out, a)
	}
	return out, nil
}

func parsePrefixes(key string, values []string) ([]netip.Prefix, error) {
	out := make([]netip.Prefix, 0, len(values))
	for _, v := range values {
		p, err := netip.ParsePrefix(v)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
		out = append(out, p)
	}
	return out, nil
}

func parseOptAddr(key string, value *string) (*netip.Addr, error) {
	if value == nil {
		return nil, nil
	}
	a, err := netip.ParseAddr(*value)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	return &a, nil
}

func (c *Config) rackProfiles() map[string]struct{} {
	out := map[string]struct{}{}
	if c.RackProfiles == nil {
		for _, id := range core.DefaultRackProfileIDs {
			out[id] = struct{}{}
		}
		return out
	}
	for id := range c.RackProfiles {
		out[id] = struct{}{}
	}
	return out
}

func (c *Config) dpfEnabled() bool { return c.Dpf != nil && c.Dpf.IsEnabled() }
func (c *Config) adminFnnEnabled() bool {
	return c.Fnn != nil && c.Fnn.AdminVpc != nil && c.Fnn.AdminVpc.Enabled != nil && *c.Fnn.AdminVpc.Enabled
}
func (c *Config) listen() string              { return deref(c.Listen, "[::]:1079") }
func (c *Config) maxDatabaseConnections() int { return deref(c.MaxDatabaseConnections, 1000) }

func deref[T any](p *T, fallback T) T {
	if p == nil {
		return fallback
	}
	return *p
}

// coreConfig builds the Forge server's config. version is the build version.
func (c *Config) coreConfig(version string) (core.Config, error) {
	out := core.Config{
		RackProfiles:                c.rackProfiles(),
		RetainedBootInterfaceWindow: c.RetainedBootIfaceWin.std(),
		AdminLockAdmissionPermits:   c.AdminLockAdmission,
		HostNamingStrategy:          c.HostNamingStrategy,
		ExternalAPIURL:              c.ExternalAPIURL,
		ExternalPxeURL:              c.ExternalPxeURL,
		ExternalStaticPxeURL:        c.ExternalStaticPxeURL,
	}
	var err error
	if out.NtpServers, err = parseAddrs("ntp_servers", c.NtpServers); err != nil {
		return out, err
	}
	createMachines := c.SiteExplorer == nil || deref(c.SiteExplorer.CreateMachines, true)
	out.Discovery = core.DiscoveryConfig{
		AllowInsecureDiscovery:              c.AllowInsecureDiscovery,
		SiteExplorerCreateMachines:          &createMachines,
		AttestationEnabled:                  c.AttestationEnabled,
		TpmRequired:                         c.TpmRequired,
		BomValidationEnabled:                c.BomValidation != nil && c.BomValidation.Enabled,
		NvlinkEnabled:                       c.NvlinkConfig != nil && c.NvlinkConfig.Enabled,
		FnnAdminVpcEnabled:                  c.adminFnnEnabled(),
		ScoutBootInterfaceCorrectionEnabled: c.ScoutBootIfaceCorrect,
	}
	if c.MachineValidation != nil && c.MachineValidation.MaxFindByIDs != nil {
		out.MachineValidation.MaxFindByIDs = *c.MachineValidation.MaxFindByIDs
	}
	out.DpuNetwork = core.DpuNetworkConfig{
		BuildVersion:       version,
		Asn:                c.Asn,
		EnableRouteServers: c.EnableRouteServers,
		DatacenterAsn:      c.DatacenterAsn,
	}
	if nsg := c.NetworkSecurityGroup; nsg != nil {
		out.DpuNetwork.StatefulAclsEnabled = nsg.StatefulAclsEnabled
	}
	// `[fnn]` (config_fnn.go).
	out.DpuNetwork.SiteFabricNullRoutesSet = c.SiteFabricNullRoutes != nil
	if out.DpuNetwork.Fnn, err = c.fnnCoreConfig(); err != nil {
		return out, err
	}
	if out.DpuNetwork.DhcpServers, err = parseAddrs("dhcp_servers", c.DhcpServers); err != nil {
		return out, err
	}
	if out.DpuNetwork.DenyPrefixes, err = parsePrefixes("deny_prefixes", c.DenyPrefixes); err != nil {
		return out, err
	}
	if out.DpuNetwork.SiteFabricPrefixes, err = parsePrefixes("site_fabric_prefixes", c.SiteFabricPrefixes); err != nil {
		return out, err
	}
	if out.DpuNetwork.AnycastSitePrefixes, err = parsePrefixes("anycast_site_prefixes", c.AnycastSitePrefixes); err != nil {
		return out, err
	}
	return out, nil
}

// initialNetworkConfig builds the startup seeding input.
func (c *Config) initialNetworkConfig() (core.InitialNetworkConfig, error) {
	out := core.InitialNetworkConfig{
		InitialDomainName:          c.InitialDomainName,
		Networks:                   map[string]core.NetworkDefinition{},
		Pools:                      map[string]core.SeedResourcePoolDef{},
		AdminFnnEnabled:            c.adminFnnEnabled(),
		TenantPrefixOverlapEnabled: c.TenantPrefixOverlap,
		SiteFabricNullRoutes:       c.SiteFabricNullRoutes != nil,
	}
	for name, n := range c.Networks {
		key := "networks." + name
		def := core.NetworkDefinition{
			Type:                     n.Type,
			MTU:                      n.MTU,
			ReserveFirst:             n.ReserveFirst,
			AllocationStrategy:       n.AllocationStrategy,
			InferSlaacEui64Addresses: n.InferSlaacEui64Addresses,
			VpcName:                  n.VpcName,
		}
		var err error
		if def.Prefix, err = netip.ParsePrefix(n.Prefix); err != nil {
			return out, fmt.Errorf("%s.prefix: %w", key, err)
		}
		if n.PrefixV6 != nil {
			p, err := netip.ParsePrefix(*n.PrefixV6)
			if err != nil {
				return out, fmt.Errorf("%s.prefix_v6: %w", key, err)
			}
			def.PrefixV6 = &p
		}
		if def.Gateway, err = parseOptAddr(key+".gateway", n.Gateway); err != nil {
			return out, err
		}
		if def.DHCPv6LinkAddress, err = parseOptAddr(key+".dhcpv6_link_address", n.DHCPv6LinkAddress); err != nil {
			return out, err
		}
		out.Networks[name] = def
	}
	for name, p := range c.Pools {
		def := core.SeedResourcePoolDef{Type: p.Type, Prefix: p.Prefix, DelegatePrefixLen: p.DelegatePrefixLen,
			Backend: p.Backend, RemotePool: p.RemotePool}
		for _, r := range p.Ranges {
			def.Ranges = append(def.Ranges, core.SeedResourcePoolRange{Start: r.Start, End: r.End, AutoAssign: r.AutoAssign})
		}
		out.Pools[name] = def
	}
	return out, nil
}

// siteExplorerConfig builds the site explorer's config and the settings the
// machine-creation steps read from the same section.
func (c *Config) siteExplorerConfig() (*siteexplorer.Config, *machinecreator.HostDpuPolicy, error) {
	out := siteexplorer.DefaultConfig()
	out.RetainedBootInterfaceWindow = c.RetainedBootIfaceWin.std()
	out.AdminFnnEnabled = c.adminFnnEnabled()
	s := c.SiteExplorer
	if s == nil {
		return out, nil, out.Validate()
	}
	out.Enabled.Store(deref(s.Enabled, true))
	out.CreateMachines.Store(deref(s.CreateMachines, true))
	setDuration := func(dst *time.Duration, src *Duration) {
		if src != nil {
			*dst = time.Duration(*src)
		}
	}
	setDuration(&out.RunInterval, s.RunInterval)
	setDuration(&out.SwitchAndPowerShelfPassInterval, s.SwitchAndPowerShelfPassInterval)
	setDuration(&out.MachineCreationTimeout, s.MachineCreationTimeout)
	setDuration(&out.ResetRateLimit, s.ResetRateLimit)
	out.ConcurrentExplorations = deref(s.ConcurrentExplorations, out.ConcurrentExplorations)
	out.ExplorationsPerRun = deref(s.ExplorationsPerRun, out.ExplorationsPerRun)
	out.ExplorationTimeoutsBeforePreventAllocations = deref(s.ExplorationTimeoutsBeforePreventAllocations, out.ExplorationTimeoutsBeforePreventAllocations)
	out.MachinesCreatedPerRun = deref(s.MachinesCreatedPerRun, out.MachinesCreatedPerRun)
	out.MachineCreationConcurrency = deref(s.MachineCreationConcurrency, out.MachineCreationConcurrency)
	out.RotateSwitchNvosCredentials = deref(s.RotateSwitchNvosCredentials, out.RotateSwitchNvosCredentials)
	out.OverrideTargetIP = s.OverrideTargetIP
	out.OverrideTargetPort = s.OverrideTargetPort
	out.AllowChangingBmcProxy = s.AllowChangingBmcProxy
	out.AdminSegmentTypeNonDpu = deref(s.AdminSegmentTypeNonDpu, out.AdminSegmentTypeNonDpu)
	out.CreatePowerShelves = deref(s.CreatePowerShelves, out.CreatePowerShelves)
	out.PowerShelvesCreatedPerRun = deref(s.PowerShelvesCreatedPerRun, out.PowerShelvesCreatedPerRun)
	out.CreateSwitches = deref(s.CreateSwitches, out.CreateSwitches)
	out.SwitchesCreatedPerRun = deref(s.SwitchesCreatedPerRun, out.SwitchesCreatedPerRun)
	out.ExploreDriveFirmware = deref(s.ExploreDriveFirmware, out.ExploreDriveFirmware)
	if s.BmcProxy != nil {
		proxy, err := bmcexplorer.ParseHostPortPair(*s.BmcProxy)
		if err != nil {
			return nil, nil, fmt.Errorf("site_explorer.bmc_proxy: %w", err)
		}
		out.BmcProxy = proxy
	}
	var policy *machinecreator.HostDpuPolicy
	if s.DpuPolicy != nil {
		p, ok := machinecreator.HostDpuPolicyFromDB(*s.DpuPolicy)
		if !ok {
			return nil, nil, fmt.Errorf("site_explorer.dpu_policy: unknown value %q, expected dpu_mode, nic_mode or no_dpu", *s.DpuPolicy)
		}
		policy = &p
	}
	return out, policy, out.Validate()
}

// preingestionConfig builds the preingestion manager's config.
func (c *Config) preingestionConfig() preingestion.Config {
	out := preingestion.DefaultConfig()
	f := c.FirmwareGlobal
	if f == nil {
		return out
	}
	out.Autoupdate = deref(f.Autoupdate, out.Autoupdate)
	out.NoResetRetries = deref(f.NoResetRetries, out.NoResetRetries)
	out.ConcurrencyLimit = deref(f.ConcurrencyLimit, out.ConcurrencyLimit)
	out.MaxConcurrentBfbCopies = deref(f.MaxConcurrentBfbCopies, out.MaxConcurrentBfbCopies)
	out.FirmwareDownloadCacheDirectory = deref(f.FirmwareDownloadCacheDirectory, out.FirmwareDownloadCacheDirectory)
	if f.RunInterval != nil {
		out.RunInterval = time.Duration(*f.RunInterval)
	}
	if f.HgxBmcGpuRebootDelay != nil {
		out.HgxBmcGpuRebootDelay = time.Duration(*f.HgxBmcGpuRebootDelay)
	}
	return out
}

// secretsConfig builds the credential manager's config.
func (c *Config) secretsConfig() (secrets.Config, error) {
	store := deref(c.CredentialStore, "memory")
	out := secrets.Config{CredentialStore: &store}
	if cr := c.Credentials; cr != nil {
		out.UfmSource = secrets.UfmCredentialSource(cr.UfmSource)
		out.BmcSiteWideRootSource = secrets.BmcSiteWideRootSource(cr.BmcSiteWideRootSource)
		if cr.File != nil {
			if cr.File.Path == "" {
				return out, errors.New("credentials.file.path is required")
			}
			out.CredentialsFile = &secrets.CredentialFileSource{Path: cr.File.Path,
				PollInterval: time.Duration(deref(cr.File.PollInterval, Duration(60*time.Second)))}
		}
	}
	if s := c.Secrets; s != nil {
		sc := &secrets.SecretsConfig{Writer: secrets.CredentialBackend(s.Writer), ImportFrom: s.ImportFrom, Routing: s.Routing}
		if s.Backends != nil {
			sc.Backends = []secrets.CredentialBackend{}
			for _, b := range s.Backends {
				sc.Backends = append(sc.Backends, secrets.CredentialBackend(b))
			}
		}
		sc.Kms.Active = s.Kms.Active
		sc.Kms.Providers = map[string]secrets.KmsProviderConfig{}
		for name, p := range s.Kms.Providers {
			sc.Kms.Providers[name] = secrets.KmsProviderConfig{Type: p.Type, Keys: p.Keys}
		}
		out.Secrets = sc
	}
	return out, nil
}
