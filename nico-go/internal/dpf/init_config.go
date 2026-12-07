package dpf

// init_config.go is the configuration side of Core's DPF startup
// initialization: the `[dpf]` table of crates/api-core/src/cfg/file.rs
// (DpfConfig and the types under it), its defaults, the derived BF3 GB200
// deployment and the startup validations of setup.rs that need no
// Kubernetes call.
//
// What this port does not build returns an InitNotPortedError instead of
// being skipped; see initNotPorted.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// Defaults of the `[dpf]` table and of the `[dpu_config]` keys DPF
// initialization reads.
const (
	// DefaultDpuNumOfVfs is DEFAULT_DPU_NUM_OF_VFS (dpf/src/types.rs:92),
	// the default of dpu_config.num_of_vfs.
	DefaultDpuNumOfVfs uint32 = 16
	// DefaultPfTotalSfReserved is DEFAULT_PF_TOTAL_SF_RESERVED
	// (types.rs:97), the default of dpf.pf_total_sf_reserved.
	DefaultPfTotalSfReserved uint32 = 30
	// DefaultMaxSfPerPf is DEFAULT_MAX_SF_PER_PF (types.rs:99), the default
	// of dpf.deployments.<name>.max_sf_per_pf.
	DefaultMaxSfPerPf uint32 = 126
	// DefaultDpfBfbURL is default_dpf_bfb_url (cfg/file.rs:2355).
	DefaultDpfBfbURL = "https://content.mellanox.com/BlueField/BFBs/Ubuntu24.04/bf-bundle-3.6.0-86_26.10_ubuntu-24.04_64k_prod.bfb"
	// DefaultDpfDeploymentName is default_dpf_deployment_name
	// (cfg/file.rs:2359).
	DefaultDpfDeploymentName = "nico-deployment-v2"
	// DefaultDpfFlavorName is default_dpf_flavor_name (cfg/file.rs:2363).
	DefaultDpfFlavorName = "carbide-dpu-flavor"
	// DefaultDpfNodeLabelKey is default_dpf_node_label_key
	// (cfg/file.rs:2367).
	DefaultDpfNodeLabelKey = "carbide.nvidia.com/controlled.node.v2"
	// DefaultDpfBootstrapCaKey is default_dpf_bootstrap_ca_key
	// (cfg/file.rs:2114).
	DefaultDpfBootstrapCaKey = "ca.crt"

	// maxBluefieldVfsPerPf is MAX_BLUEFIELD_VFS_PER_PF (types.rs:102).
	maxBluefieldVfsPerPf uint32 = 126
	// maxHbnServiceInterfaces is MAX_HBN_SERVICE_INTERFACES
	// (service_vpc_slot.rs:92).
	maxHbnServiceInterfaces = 32
	// gb200B3240V1PfTotalSf is GB200_B3240_V1_PF_TOTAL_SF
	// (libmlx-model/src/nvconfig.rs:26).
	gb200B3240V1PfTotalSf uint32 = 128

	// The identifier limits and GB200 suffixes of cfg/file.rs:102-108 and
	// :2058.
	dpfDeploymentNameMaxLength      = 20
	dpfFlavorHashSuffixLength       = 17
	kubernetesLabelNameMaxLength    = 63
	kubernetesDNSSubdomainMaxLength = 253
	gb200ResourceSuffix             = "-gb200"
	gb200DeploymentSuffix           = "-g"
)

// InitSiteConfig is what Core's DPF initialization (setup.rs
// initialize_dpf_resources) reads from the site configuration: the whole
// `[dpf]` table and a few values from outside it.
//
// The fields outside Dpf are plain values the caller fills from its own
// configuration; they have no zero-value default here, because zero is a
// legal setting for each of them. DefaultInitSiteConfig returns Core's
// defaults.
type InitSiteConfig struct {
	// Dpf is the `[dpf]` table.
	Dpf InitDpfConfig

	// NumOfVfs is dpu_config.num_of_vfs (default DefaultDpuNumOfVfs, at
	// most 126).
	NumOfVfs uint32
	// AdditionalManagedSf is dpu_config.additional_managed_sf (default 0).
	AdditionalManagedSf uint32
	// ServiceVpcSlotCount is dpu_config.service_vpc_slot_count (default 0).
	// A value above zero is not ported.
	ServiceVpcSlotCount uint32
	// MaxActiveServiceVpcInterfacesPerDpu is
	// dpu_config.max_active_service_vpc_interfaces_per_dpu (default 0).
	MaxActiveServiceVpcInterfacesPerDpu uint32
	// VmaasConfigPresent says the site configuration has a `[vmaas_config]`
	// table. Core then replaces the static PF/VF inventory with the
	// intercept-bridging topology (setup.rs normalize_dpf_intercept_bridging),
	// which is not ported.
	VmaasConfigPresent bool
	// FmdsUseNodeTokens is NodeAuthConfig::fmds_use_node_tokens
	// (cfg/file.rs:3234): node_auth.fmds_use_node_tokens when set, otherwise
	// node_auth.enabled (default false).
	FmdsUseNodeTokens bool
	// BuildHelmVersion is COMPILE_TIME_HELM_VERSION (dpf_services.rs:142),
	// the CARBIDE_BUILD_HELM_VERSION the Core binary was built with; empty
	// when the build had none. It is the default helm_version of the
	// dpu_agent, dhcp_server, fmds and otel services.
	BuildHelmVersion string
	// BuildImageTag is COMPILE_TIME_IMAGE_TAG (dpf_services.rs:148), the
	// CARBIDE_BUILD_GIT_TAG the Core binary was built with; empty when the
	// build had none. It is the default docker_image_tag of the same four
	// services.
	BuildImageTag string
}

// DefaultInitSiteConfig is the configuration of a site whose file has no
// `[dpf]`, `[dpu_config]`, `[vmaas_config]` or `[node_auth]` table, built by
// a Core binary without a build version.
func DefaultInitSiteConfig() *InitSiteConfig {
	return &InitSiteConfig{NumOfVfs: DefaultDpuNumOfVfs}
}

// InitDpfConfig is DpfConfig (cfg/file.rs:2125), the `[dpf]` table. JSON
// keys are Core's key names. A nil pointer or absent key takes Core's
// default; the accessor methods apply it.
type InitDpfConfig struct {
	// Enabled is `enabled`, default true.
	Enabled *bool `json:"enabled"`
	// MultiClusterSupport is `multiClusterSupport`, default false.
	MultiClusterSupport bool `json:"multiClusterSupport"`
	// EnablePciSwitchEmulation is `enable_pci_switch_emulation`, default
	// false.
	EnablePciSwitchEmulation bool `json:"enable_pci_switch_emulation"`
	// DeploymentScopedServiceInterfaces is
	// `deployment_scoped_service_interfaces`, default false. True is not
	// ported.
	DeploymentScopedServiceInterfaces bool `json:"deployment_scoped_service_interfaces"`
	// PfTotalSfReserved is `pf_total_sf_reserved`, default 30.
	PfTotalSfReserved *uint32 `json:"pf_total_sf_reserved"`
	// DpuServiceSyncEnabled is `dpu_service_sync_enabled`, default true.
	// Initialization does not read it; the machine controller does.
	DpuServiceSyncEnabled *bool `json:"dpu_service_sync_enabled"`
	// DockerImagePullSecret is `docker_image_pull_secret`, default unset.
	DockerImagePullSecret *string `json:"docker_image_pull_secret"`
	// DpuAgentBootstrapCa is `dpu_agent_bootstrap_ca`, default
	// {source = "legacy_download"}.
	DpuAgentBootstrapCa *InitBootstrapCa `json:"dpu_agent_bootstrap_ca"`
	// Services is `services`, the mandatory Helm services.
	Services *InitMandatoryServicesConfig `json:"services"`
	// ExtraServices is `extra_services`. Core adds these services to BF4
	// Astra only, so they never reach a BF3 deployment.
	ExtraServices *InitExtraServicesConfig `json:"extra_services"`
	// Proxy is `proxy`, default unset.
	Proxy *InitProxyDetails `json:"proxy"`
	// RegistryMirrors is `registry_mirrors`, default empty. A non-empty
	// list is not ported.
	RegistryMirrors []InitRegistryMirror `json:"registry_mirrors"`
	// ExtraBfcfgParameters is `extra_bfcfg_parameters`, default empty.
	ExtraBfcfgParameters []string `json:"extra_bfcfg_parameters"`
	// Deployments is `deployments`.
	Deployments *InitDeploymentsConfig `json:"deployments"`
}

// IsEnabled is `dpf.enabled` with its default of true.
func (c *InitDpfConfig) IsEnabled() bool { return c.Enabled == nil || *c.Enabled }

// IsDpuServiceSyncEnabled is `dpf.dpu_service_sync_enabled` with its default
// of true.
func (c *InitDpfConfig) IsDpuServiceSyncEnabled() bool {
	return c.DpuServiceSyncEnabled == nil || *c.DpuServiceSyncEnabled
}

// ResolvedPfTotalSfReserved is `dpf.pf_total_sf_reserved` with its default.
func (c *InitDpfConfig) ResolvedPfTotalSfReserved() uint32 {
	if c.PfTotalSfReserved == nil {
		return DefaultPfTotalSfReserved
	}
	return *c.PfTotalSfReserved
}

// InitBootstrapCa is DpfDpuAgentBootstrapCa (cfg/file.rs:2003), an enum
// tagged by `source`. For "legacy_download" only `url` may be set; for
// "mounted" `object_kind` and `name` are required and `key` defaults to
// "ca.crt". Validate checks the combination.
type InitBootstrapCa struct {
	// Source is "legacy_download" or "mounted".
	Source string `json:"source"`
	// URL is the legacy_download endpoint override. Setting it is not
	// ported.
	URL *string `json:"url"`
	// ObjectKind is "secret" or "config_map".
	ObjectKind *string `json:"object_kind"`
	Name       *string `json:"name"`
	Key        *string `json:"key"`
}

// InitServiceConfig is DpfServiceConfig (cfg/file.rs:2581) as an operator
// writes it under `[dpf.services.<name>]`: every key is optional and
// replaces the built-in value of the same key (the Figment merge of
// DpfMandatoryServicesConfig's Deserialize, cfg/file.rs:2386).
type InitServiceConfig struct {
	Name                  *string `json:"name"`
	HelmRepoURL           *string `json:"helm_repo_url"`
	HelmChart             *string `json:"helm_chart"`
	HelmVersion           *string `json:"helm_version"`
	DockerRepoURL         *string `json:"docker_repo_url"`
	DockerImageTag        *string `json:"docker_image_tag"`
	DockerImagePullSecret *string `json:"docker_image_pull_secret"`
	// ExtraHelmValues is `extra_helm_values`, a JSON object deep-merged over
	// the generated Helm values. It is kept as written so numbers pass
	// through unchanged.
	ExtraHelmValues json.RawMessage `json:"extra_helm_values"`
}

// InitMandatoryServicesConfig is DpfMandatoryServicesConfig
// (cfg/file.rs:2377).
type InitMandatoryServicesConfig struct {
	Dts        *InitServiceConfig `json:"dts"`
	DocaHbn    *InitServiceConfig `json:"doca_hbn"`
	DpuAgent   *InitServiceConfig `json:"dpu_agent"`
	DhcpServer *InitServiceConfig `json:"dhcp_server"`
	Fmds       *InitServiceConfig `json:"fmds"`
	Otel       *InitServiceConfig `json:"otel"`
}

// InitExtraServicesConfig is DpfExtraServicesConfig (cfg/file.rs:2496).
// DpfConfig::resolved_services_for selects these for BF4 Astra only
// (extra_service_types, cfg/file.rs:2466), so the BF3 deployments this port
// builds never read them, exactly as in Core.
type InitExtraServicesConfig struct {
	DocaWeaveDhcpAgent      *InitServiceConfig `json:"doca_weave_dhcp_agent"`
	DocaWeaveFlowController *InitServiceConfig `json:"doca_weave_flow_controller"`
	DocaXplane              *InitServiceConfig `json:"doca_xplane"`
}

// InitProxyDetails is DpfProxyDetails (dpf/src/types.rs:284).
type InitProxyDetails struct {
	HTTPSProxy *string  `json:"https_proxy"`
	NoProxy    []string `json:"no_proxy"`
}

// InitRegistryMirror is DpfRegistryMirror (dpf/src/types.rs:297). The keys
// are accepted so the file decodes; a configured mirror is not ported.
type InitRegistryMirror struct {
	Upstream     *string `json:"upstream"`
	Mirror       *string `json:"mirror"`
	OverridePath bool    `json:"override_path"`
	Server       *string `json:"server"`
	CaPem        *string `json:"ca_pem"`
	DialTimeout  *string `json:"dial_timeout"`
}

// InitBlueFieldSoftwareConfig is DpfBlueFieldSoftwareConfig
// (cfg/file.rs:2877).
type InitBlueFieldSoftwareConfig struct {
	OsIso        *string           `json:"os_iso"`
	PldmFwBundle map[string]string `json:"pldm_fw_bundle"`
}

// InitDeploymentConfig is DpfDeploymentConfig (cfg/file.rs:2735), one
// `[dpf.deployments.<name>]` block. A written block must set flavor_name,
// deployment_name and node_label_key; the BF3 defaults apply only when the
// whole block is absent.
type InitDeploymentConfig struct {
	// BfbURL is `bfb_url`. A written BF3 block must set it.
	BfbURL *string `json:"bfb_url"`
	// BluefieldSoftware is `bluefield_software` (BF4 only).
	BluefieldSoftware *InitBlueFieldSoftwareConfig `json:"bluefield_software"`
	FlavorName        *string                      `json:"flavor_name"`
	DeploymentName    *string                      `json:"deployment_name"`
	NodeLabelKey      *string                      `json:"node_label_key"`
	// MaxSfPerPf is `max_sf_per_pf`, default 126.
	MaxSfPerPf *uint32 `json:"max_sf_per_pf"`
	// ServiceVpcEnabledAddressFamilies is
	// `service_vpc_enabled_address_families`: "ipv4" and "ipv6", no
	// duplicates, default empty.
	ServiceVpcEnabledAddressFamilies []string `json:"service_vpc_enabled_address_families"`
	// Services is `services`, which replaces the top-level `[dpf.services]`
	// for this deployment.
	Services *InitMandatoryServicesConfig `json:"services"`
	// ExtraServices is `extra_services`, keyed by doca_weave_dhcp_agent,
	// doca_weave_flow_controller or doca_xplane. Core applies it to BF4
	// Astra only.
	ExtraServices map[string]InitServiceConfig `json:"extra_services"`
	// ExtraBfcfgParameters is `extra_bfcfg_parameters`, appended to the
	// site-wide list.
	ExtraBfcfgParameters []string `json:"extra_bfcfg_parameters"`
	// EnableDelayHostInit is `enable_delay_host_init`, default false.
	EnableDelayHostInit bool `json:"enable_delay_host_init"`
}

// InitDeploymentsConfig is DpfDeploymentsConfig (cfg/file.rs:2891).
type InitDeploymentsConfig struct {
	Bf3        *InitDeploymentConfig `json:"bf3"`
	Bf4Generic *InitDeploymentConfig `json:"bf4_generic"`
	Bf4Astra   *InitDeploymentConfig `json:"bf4_astra"`
}

// InitNotPortedError reports a configuration that asks for a part of Core's
// DPF initialization this port does not build.
type InitNotPortedError struct {
	// What names the unported behaviour and the setting that asks for it.
	What string
	// RustFunction names where Core implements it.
	RustFunction string
}

func (e *InitNotPortedError) Error() string {
	return fmt.Sprintf("not ported to nico-go: %s (%s)", e.What, e.RustFunction)
}

// IsInitNotPorted reports whether err is an InitNotPortedError.
func IsInitNotPorted(err error) bool {
	var notPorted *InitNotPortedError
	return errors.As(err, &notPorted)
}

func initNotPortedError(what, rustFunction string) error {
	return &InitNotPortedError{What: what, RustFunction: rustFunction}
}

// initDeployment is a DpfDeploymentConfig with its defaults applied.
type initDeployment struct {
	bfbURL               *string
	bluefieldSoftware    *InitBlueFieldSoftwareConfig
	flavorName           string
	deploymentName       string
	nodeLabelKey         string
	maxSfPerPf           uint32
	addressFamilies      []string
	services             *InitMandatoryServicesConfig
	extraBfcfgParameters []string
	enableDelayHostInit  bool
}

// bf3Deployment is `dpf.deployments.bf3`: DpfDeploymentConfig::default
// (cfg/file.rs:2796) when the block is absent, the written block otherwise.
// A written block without one of its required keys is an error, as serde's
// "missing field" is when Core parses the file; the text here is this
// port's, not Figment's.
func (c *InitDpfConfig) bf3Deployment() (initDeployment, error) {
	var written *InitDeploymentConfig
	if c.Deployments != nil {
		written = c.Deployments.Bf3
	}
	if written == nil {
		bfbURL := DefaultDpfBfbURL
		return initDeployment{
			bfbURL:         &bfbURL,
			flavorName:     DefaultDpfFlavorName,
			deploymentName: DefaultDpfDeploymentName,
			nodeLabelKey:   DefaultDpfNodeLabelKey,
			maxSfPerPf:     DefaultMaxSfPerPf,
		}, nil
	}
	for _, required := range []struct {
		key   string
		value *string
	}{
		{"flavor_name", written.FlavorName},
		{"deployment_name", written.DeploymentName},
		{"node_label_key", written.NodeLabelKey},
	} {
		if required.value == nil {
			return initDeployment{}, fmt.Errorf("dpf.deployments.bf3: missing field `%s`", required.key)
		}
	}
	deployment := initDeployment{
		bfbURL:               written.BfbURL,
		bluefieldSoftware:    written.BluefieldSoftware,
		flavorName:           *written.FlavorName,
		deploymentName:       *written.DeploymentName,
		nodeLabelKey:         *written.NodeLabelKey,
		maxSfPerPf:           DefaultMaxSfPerPf,
		addressFamilies:      written.ServiceVpcEnabledAddressFamilies,
		services:             written.Services,
		extraBfcfgParameters: written.ExtraBfcfgParameters,
		enableDelayHostInit:  written.EnableDelayHostInit,
	}
	if written.MaxSfPerPf != nil {
		deployment.maxSfPerPf = *written.MaxSfPerPf
	}
	return deployment, nil
}

// bf3Gb200 is DpfDeploymentConfig::bf3_gb200 (cfg/file.rs:2816): the GB200
// BF3 deployment, derived from the BF3 one with its own flavor name,
// deployment name and node label key.
func (d initDeployment) bf3Gb200() initDeployment {
	gb200 := d
	gb200.flavorName = appendBoundedIdentifierSuffix(d.flavorName, gb200ResourceSuffix,
		kubernetesDNSSubdomainMaxLength-dpfFlavorHashSuffixLength)
	gb200.deploymentName = appendBoundedIdentifierSuffix(d.deploymentName, gb200DeploymentSuffix,
		dpfDeploymentNameMaxLength)
	gb200.nodeLabelKey = appendGb200LabelSuffix(d.nodeLabelKey)
	return gb200
}

// appendBoundedIdentifierSuffix is append_bounded_identifier_suffix
// (cfg/file.rs:2839): value cut to leave room for suffix inside maxLen, with
// a trailing separator removed, then suffix.
func appendBoundedIdentifierSuffix(value, suffix string, maxLen int) string {
	maxPrefixLen := maxLen - len(suffix)
	if maxPrefixLen < 0 {
		maxPrefixLen = 0
	}
	// Keep whole characters whose end is within maxPrefixLen bytes.
	end := 0
	for end < len(value) {
		_, size := utf8.DecodeRuneInString(value[end:])
		if end+size > maxPrefixLen {
			break
		}
		end += size
	}
	prefix := strings.TrimRight(value[:end], "-._")
	return prefix + suffix
}

// appendGb200LabelSuffix is append_gb200_label_suffix (cfg/file.rs:2852).
func appendGb200LabelSuffix(labelKey string) string {
	slash := strings.LastIndex(labelKey, "/")
	if slash < 0 {
		return appendBoundedIdentifierSuffix(labelKey, gb200ResourceSuffix, kubernetesLabelNameMaxLength)
	}
	name := appendBoundedIdentifierSuffix(labelKey[slash+1:], gb200ResourceSuffix, kubernetesLabelNameMaxLength)
	return labelKey[:slash] + "/" + name
}

// Bf3NodeLabelKey is `dpf.deployments.bf3.node_label_key` with its default:
// the key Core builds CarbideDPFLabeler with (setup.rs:1413). It is empty
// when a written BF3 block omits the key, which Validate rejects.
func (cfg *InitSiteConfig) Bf3NodeLabelKey() string {
	bf3, err := cfg.Dpf.bf3Deployment()
	if err != nil {
		return ""
	}
	return bf3.nodeLabelKey
}

// BuildDeploymentTypeLabels is build_deployment_type_labels (setup.rs:1476):
// the DPUNode selector labels of every configured deployment. Each
// deployment gets the shared dpu-enabled marker and its own node label key.
// Both BF3 variants are always present; a BF4 variant is present when
// configured.
func BuildDeploymentTypeLabels(cfg *InitSiteConfig) map[DeploymentType]map[string]string {
	makeLabels := func(key string) map[string]string {
		return map[string]string{DpuEnabledNodeLabel: "true", key: "true"}
	}
	labels := map[DeploymentType]map[string]string{}
	if bf3, err := cfg.Dpf.bf3Deployment(); err == nil {
		labels[DeploymentBf3] = makeLabels(bf3.nodeLabelKey)
		labels[DeploymentBf3Gb200] = makeLabels(bf3.bf3Gb200().nodeLabelKey)
	}
	if deployments := cfg.Dpf.Deployments; deployments != nil {
		if bf4 := deployments.Bf4Generic; bf4 != nil && bf4.NodeLabelKey != nil {
			labels[DeploymentBf4Generic] = makeLabels(*bf4.NodeLabelKey)
		}
		if astra := deployments.Bf4Astra; astra != nil && astra.NodeLabelKey != nil {
			labels[DeploymentBf4Astra] = makeLabels(*astra.NodeLabelKey)
		}
	}
	return labels
}

// initNotPorted names the first setting that asks for something this port
// does not build. Core accepts each of them.
func (cfg *InitSiteConfig) initNotPorted() error {
	dpf := &cfg.Dpf
	if deployments := dpf.Deployments; deployments != nil {
		if deployments.Bf4Generic != nil {
			return initNotPortedError(
				"the BF4 generic deployment ([dpf.deployments.bf4_generic]): BlueFieldSoftware, the BF4 DPUFlavor and its extra-script ConfigMaps",
				"setup.rs initialize_dpf_resources; sdk.rs create_bluefield_software, create_extra_script_configmaps; flavor.rs flavor_bf4_with_topology")
		}
		if deployments.Bf4Astra != nil {
			return initNotPortedError(
				"the BF4 Astra deployment ([dpf.deployments.bf4_astra]): BlueFieldSoftware, the DPUFlavorTemplate, the Weave and Xplane extra services and the Astra patch interfaces",
				"setup.rs initialize_dpf_resources; sdk.rs create_dpu_flavor_template, build_astra_dpu_interfaces_vec; flavor.rs flavor_bf4_astra_with_topology")
		}
	}
	if dpf.DeploymentScopedServiceInterfaces {
		return initNotPortedError(
			"deployment-scoped DPUServiceInterfaces (dpf.deployment_scoped_service_interfaces = true): scoped names, node selectors and the removal of the unscoped interfaces",
			"sdk.rs build_service_interface_with_scope, delete_stale_unscoped_legacy_service_interfaces")
	}
	if cfg.VmaasConfigPresent {
		return initNotPortedError(
			"the VMaaS intercept-bridging topology ([vmaas_config]): Patch interfaces, peer bridges in the flavor and the topology-derived DHCP rules",
			"setup.rs normalize_dpf_intercept_bridging; sdk.rs build_effective_dpu_interfaces; flavor.rs append_peer_bridge_bootstrap")
	}
	if cfg.ServiceVpcSlotCount > 0 {
		return initNotPortedError(
			"service-VPC slots (dpu_config.service_vpc_slot_count > 0): slot interfaces, bridges, NADs and SF accounting",
			"service_vpc_slot.rs ServiceVpcSlots::apply, append_hbn_interfaces, append_dhcp_interfaces, append_ovs_bridges")
	}
	if len(dpf.RegistryMirrors) > 0 {
		return initNotPortedError(
			"containerd registry mirrors ([[dpf.registry_mirrors]]): the hosts.toml and CA files of the flavor",
			"flavor.rs registry_mirror_config_files")
	}
	if ca := dpf.DpuAgentBootstrapCa; ca != nil && ca.Source == "legacy_download" && ca.URL != nil {
		return initNotPortedError(
			"a DPU-agent bootstrap CA download URL (dpf.dpu_agent_bootstrap_ca.url): Core writes the url crate's normalized form of it into the DPU agent's Helm values",
			"dpf_services.rs dpu_agent_helm_values")
	}
	return nil
}

// Validate runs every startup check of Core's DPF initialization that needs
// no Kubernetes call, in Core's order, and reports a setting this port does
// not build. Core runs these before it builds the SDK, so before the shared
// BMC Secret is written; a caller that wants that order calls Validate
// before Build. InitializeResources runs the same checks again.
func (cfg *InitSiteConfig) Validate() error {
	if err := cfg.validateBeforeRepository(); err != nil {
		return err
	}
	_, err := cfg.validateAfterRepository()
	return err
}

// validateBeforeRepository is the part of Core's startup validation that
// comes before it builds a Kubernetes repository: initialize_dpf_sdk
// (setup.rs:1218) up to the resource initialization, then
// initialize_dpf_resources (setup.rs:1267) up to KubeRepository::new.
func (cfg *InitSiteConfig) validateBeforeRepository() error {
	if err := cfg.validateShape(); err != nil {
		return err
	}
	if err := cfg.initNotPorted(); err != nil {
		return err
	}
	// CarbideConfig::validate_service_vpc_slots (cfg/file.rs:3953). The two
	// checks that only apply with a slot count above zero
	// (tenant_prefix_overlap_enabled, site_global_vpc_vni) are behind the
	// not-ported error above.
	if err := validateServiceVpcSlotCount(cfg.ServiceVpcSlotCount); err != nil {
		return fmt.Errorf("invalid service-VPC slot inventory: %w", err)
	}
	if cfg.MaxActiveServiceVpcInterfacesPerDpu != 0 && cfg.ServiceVpcSlotCount == 0 {
		return errors.New("dpu_config.max_active_service_vpc_interfaces_per_dpu requires service_vpc_slot_count > 0")
	}
	bf3, err := cfg.Dpf.bf3Deployment()
	if err != nil {
		return err
	}
	if len(bf3.addressFamilies) > 0 && cfg.ServiceVpcSlotCount == 0 {
		return errors.New("dpf deployment service_vpc_enabled_address_families requires service_vpc_slot_count > 0")
	}

	// dpf_services::platform_service_vpc_ipv4 (dpf_services.rs:691), on the
	// top-level DHCP service.
	services, err := cfg.resolvedMandatoryServices(cfg.Dpf.Services)
	if err != nil {
		return err
	}
	managed, err := platformServiceVpcIPv4Requested(services.dhcpServer, cfg.BuildHelmVersion)
	if err != nil {
		return fmt.Errorf("invalid IPv4 service-VPC platform release configuration: %w", err)
	}
	if managed {
		return initNotPortedError(
			"the IPv4 service-VPC platform release (dpf.services.dhcp_server.extra_helm_values.serviceVpcNetworks.ipv4.enabled is set): the detached nico-service-vpc DPUService",
			"dpf_services.rs platform_service_vpc_ipv4, reconcile_platform_service_vpc_ipv4")
	}

	// DpfDpuAgentBootstrapCa::validate (cfg/file.rs:2031).
	if message := cfg.Dpf.DpuAgentBootstrapCa.validate(); message != "" {
		return fmt.Errorf("invalid DPF bootstrap CA configuration: %s", message)
	}
	return nil
}

// validateShape rejects what Core's TOML parser rejects but a JSON decoder
// with these types accepts: enum values, enum-keyed maps and required keys.
// The texts are this port's.
func (cfg *InitSiteConfig) validateShape() error {
	dpf := &cfg.Dpf
	if ca := dpf.DpuAgentBootstrapCa; ca != nil {
		switch ca.Source {
		case "legacy_download":
			if ca.ObjectKind != nil || ca.Name != nil || ca.Key != nil {
				return errors.New("dpf.dpu_agent_bootstrap_ca: source \"legacy_download\" accepts only `url`")
			}
		case "mounted":
			if ca.URL != nil {
				return errors.New("dpf.dpu_agent_bootstrap_ca: source \"mounted\" does not accept `url`")
			}
			if ca.ObjectKind == nil {
				return errors.New("dpf.dpu_agent_bootstrap_ca: missing field `object_kind`")
			}
			if *ca.ObjectKind != "secret" && *ca.ObjectKind != "config_map" {
				return fmt.Errorf("dpf.dpu_agent_bootstrap_ca.object_kind: unknown variant %q, expected `secret` or `config_map`", *ca.ObjectKind)
			}
			if ca.Name == nil {
				return errors.New("dpf.dpu_agent_bootstrap_ca: missing field `name`")
			}
		default:
			return fmt.Errorf("dpf.dpu_agent_bootstrap_ca.source: unknown variant %q, expected `legacy_download` or `mounted`", ca.Source)
		}
	}
	if proxy := dpf.Proxy; proxy != nil && proxy.HTTPSProxy == nil {
		return errors.New("dpf.proxy: missing field `https_proxy`")
	}
	for index, mirror := range dpf.RegistryMirrors {
		if mirror.Upstream == nil {
			return fmt.Errorf("dpf.registry_mirrors[%d]: missing field `upstream`", index)
		}
		if mirror.Mirror == nil {
			return fmt.Errorf("dpf.registry_mirrors[%d]: missing field `mirror`", index)
		}
	}
	if dpf.Deployments == nil {
		return nil
	}
	for _, block := range []struct {
		name       string
		deployment *InitDeploymentConfig
	}{
		{"bf3", dpf.Deployments.Bf3},
		{"bf4_generic", dpf.Deployments.Bf4Generic},
		{"bf4_astra", dpf.Deployments.Bf4Astra},
	} {
		if block.deployment == nil {
			continue
		}
		seen := map[string]bool{}
		for _, family := range block.deployment.ServiceVpcEnabledAddressFamilies {
			if family != "ipv4" && family != "ipv6" {
				return fmt.Errorf("dpf.deployments.%s.service_vpc_enabled_address_families: unknown variant %q, expected `ipv4` or `ipv6`", block.name, family)
			}
			if seen[family] {
				// ServiceVpcEnabledAddressFamilies's Deserialize
				// (cfg/file.rs:2700).
				return fmt.Errorf("dpf.deployments.%s.service_vpc_enabled_address_families: duplicate service-VPC address family %s", block.name, family)
			}
			seen[family] = true
		}
		for key := range block.deployment.ExtraServices {
			switch key {
			case "doca_weave_dhcp_agent", "doca_weave_flow_controller", "doca_xplane":
			default:
				return fmt.Errorf("dpf.deployments.%s.extra_services: unknown variant %q, expected one of `doca_weave_dhcp_agent`, `doca_weave_flow_controller`, `doca_xplane`", block.name, key)
			}
		}
		if software := block.deployment.BluefieldSoftware; software != nil && software.OsIso == nil {
			return fmt.Errorf("dpf.deployments.%s.bluefield_software: missing field `os_iso`", block.name)
		}
	}
	return nil
}

// validateServiceVpcSlotCount is ServiceVpcSlots::new
// (service_vpc_slot.rs:105).
func validateServiceVpcSlotCount(count uint32) error {
	if count > maxHbnServiceInterfaces {
		return ConfigError(fmt.Sprintf(
			"service-VPC slot count %d exceeds the supported HBN interface maximum of %d", count, maxHbnServiceInterfaces))
	}
	return nil
}

// validate is DpfDpuAgentBootstrapCa::validate (cfg/file.rs:2031). It
// returns Core's message, or "" when the setting is valid. The http/https
// check of a legacy_download URL is not here: a configured URL is not
// ported and is reported before this runs.
func (ca *InitBootstrapCa) validate() string {
	if ca == nil || ca.Source != "mounted" {
		return ""
	}
	name, key := ca.mountedName(), ca.mountedKey()
	switch {
	case strings.TrimSpace(name) == "":
		return "dpf.dpu_agent_bootstrap_ca.name must not be empty for mounted sources"
	case !isValidKubernetesObjectName(name):
		return "dpf.dpu_agent_bootstrap_ca.name must be a valid Kubernetes DNS subdomain for mounted sources"
	case strings.TrimSpace(key) == "":
		return "dpf.dpu_agent_bootstrap_ca.key must not be empty for mounted sources"
	case !isValidKubernetesDataKey(key):
		return "dpf.dpu_agent_bootstrap_ca.key must be a valid Kubernetes Secret or ConfigMap data key for mounted sources"
	}
	return ""
}

func (ca *InitBootstrapCa) mountedName() string {
	if ca.Name == nil {
		return ""
	}
	return *ca.Name
}

func (ca *InitBootstrapCa) mountedKey() string {
	if ca.Key == nil {
		return DefaultDpfBootstrapCaKey
	}
	return *ca.Key
}

// isValidKubernetesObjectName is is_valid_kubernetes_object_name
// (cfg/file.rs:2061): a DNS-1123 subdomain.
func isValidKubernetesObjectName(value string) bool {
	if value == "" || len(value) > kubernetesDNSSubdomainMaxLength {
		return false
	}
	for _, label := range strings.Split(value, ".") {
		if label == "" || !isDNS1123Alphanumeric(label[0]) || !isDNS1123Alphanumeric(label[len(label)-1]) {
			return false
		}
		for i := 0; i < len(label); i++ {
			if !isDNS1123Alphanumeric(label[i]) && label[i] != '-' {
				return false
			}
		}
	}
	return true
}

// isDNS1123Alphanumeric is is_dns_1123_alphanumeric (cfg/file.rs:2078).
func isDNS1123Alphanumeric(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
}

func isASCIIAlphanumeric(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// isValidKubernetesDataKey is is_valid_kubernetes_data_key
// (cfg/file.rs:2083).
func isValidKubernetesDataKey(value string) bool {
	if value == "" || len(value) > kubernetesDNSSubdomainMaxLength || value == "." || strings.HasPrefix(value, "..") {
		return false
	}
	for i := 0; i < len(value); i++ {
		if b := value[i]; !isASCIIAlphanumeric(b) && b != '-' && b != '_' && b != '.' {
			return false
		}
	}
	return true
}

// isValidKubernetesLabelKey is is_valid_kubernetes_label_key
// (cfg/file.rs:2093).
func isValidKubernetesLabelKey(value string) bool {
	name := value
	if prefix, rest, found := strings.Cut(value, "/"); found {
		if !isValidKubernetesObjectName(prefix) {
			return false
		}
		name = rest
	}
	return name != "" &&
		len(name) <= kubernetesLabelNameMaxLength &&
		isASCIIAlphanumeric(name[0]) &&
		isASCIIAlphanumeric(name[len(name)-1]) &&
		isValidKubernetesDataKey(name)
}

// namedDeployment is one entry of the lists DpfDeploymentsConfig's
// validations walk.
type namedDeployment struct {
	name       string
	deployment initDeployment
}

// validateUniqueIdentifiers is DpfDeploymentsConfig::validate_unique_identifiers
// (cfg/file.rs:2966) over the deployments this port builds: bf3 and the
// derived bf3_gb200. Names are quoted with %q where Rust uses {:?}.
func validateUniqueIdentifiers(bf3 initDeployment) error {
	deployments := []namedDeployment{{"bf3", bf3}, {"bf3_gb200", bf3.bf3Gb200()}}
	var problems []string

	for _, check := range []struct {
		field string
		value func(initDeployment) string
	}{
		{"deployment_name", func(d initDeployment) string { return d.deploymentName }},
		{"flavor_name", func(d initDeployment) string { return d.flavorName }},
		{"node_label_key", func(d initDeployment) string { return d.nodeLabelKey }},
	} {
		seen := map[string]string{}
		for _, entry := range deployments {
			value := check.value(entry.deployment)
			if previous, ok := seen[value]; ok {
				problems = append(problems, fmt.Sprintf("%s %q is shared by deployments %q and %q",
					check.field, value, previous, entry.name))
			}
			seen[value] = entry.name
		}
	}
	for _, entry := range deployments {
		name := entry.deployment.deploymentName
		if len(name) > dpfDeploymentNameMaxLength || !isValidKubernetesObjectName(name) {
			problems = append(problems, fmt.Sprintf(
				"deployment_name %q for deployment %q is not a valid DPUDeployment name", name, entry.name))
		}
	}
	for _, entry := range deployments {
		name := entry.deployment.flavorName
		if len(name)+dpfFlavorHashSuffixLength > kubernetesDNSSubdomainMaxLength || !isValidKubernetesObjectName(name) {
			problems = append(problems, fmt.Sprintf(
				"flavor_name %q for deployment %q cannot form a valid hash-suffixed DPUFlavor name", name, entry.name))
		}
	}
	// RESERVED_DPF_DEPLOYMENT_NODE_LABELS (cfg/file.rs:91).
	reserved := []struct{ key, purpose string }{
		{DpuEnabledNodeLabel, "the shared DPF-enabled node marker"},
		{HostBmcIPLabel, "the per-node host BMC address"},
	}
	for _, entry := range deployments {
		labelKey := entry.deployment.nodeLabelKey
		if !isValidKubernetesLabelKey(labelKey) {
			problems = append(problems, fmt.Sprintf(
				"node_label_key %q for deployment %q is not a valid Kubernetes label key", labelKey, entry.name))
		}
		for _, label := range reserved {
			if labelKey == label.key {
				problems = append(problems, fmt.Sprintf(
					"node_label_key %q for deployment %q is reserved for %s", labelKey, entry.name, label.purpose))
				break
			}
		}
	}
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("DPF deployment configuration has invalid identifiers:\n  - %s", strings.Join(problems, "\n  - "))
}

// validateProvisioningSources is
// DpfDeploymentsConfig::validate_provisioning_sources (cfg/file.rs:3055)
// for the BF3 deployment, the only one this port builds.
func validateProvisioningSources(bf3 initDeployment) error {
	var problems []string
	if bf3.bluefieldSoftware != nil {
		problems = append(problems, "deployment \"bf3\" must not set bluefield_software; BF3 uses bfb_url only")
	}
	switch {
	case bf3.bfbURL != nil && bf3.bluefieldSoftware != nil:
		problems = append(problems, "deployment \"bf3\" sets both bfb_url and bluefield_software; set exactly one")
	case bf3.bfbURL == nil && bf3.bluefieldSoftware == nil:
		problems = append(problems, "deployment \"bf3\" sets neither bfb_url nor bluefield_software; set exactly one")
	case bf3.bfbURL == nil && len(bf3.bluefieldSoftware.PldmFwBundle) == 0:
		problems = append(problems, "deployment \"bf3\" bluefield_software.pldm_fw_bundle must have at least one PSID → PLDM bundle URL entry.")
	}
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("DPF deployment configuration has invalid provisioning sources:\n  - %s", strings.Join(problems, "\n  - "))
}

// decodeHelmValues decodes an `extra_helm_values` object. Numbers stay
// json.Number so they are written back exactly as configured. An absent or
// null value is nil.
func decodeHelmValues(raw json.RawMessage, path string) (map[string]any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s: must be a table", path)
	}
	return object, nil
}
