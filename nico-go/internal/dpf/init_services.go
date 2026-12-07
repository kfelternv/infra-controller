package dpf

// init_services.go is the port of crates/api-core/src/dpf_services.rs for
// the six mandatory DPU services (DTS, HBN, DHCP server, DPU agent, FMDS,
// OTel collector) and of the parts of cfg/file.rs that resolve their
// settings. The BF4 Astra extra services (Weave DHCP agent, Weave flow
// controller, Xplane) and the detached IPv4 service-VPC platform release are
// not ported.

import (
	"fmt"
	"log/slog"
	"reflect"
	"strings"
)

// Registries, chart names and image names of dpf_services.rs:48-106.
const (
	initDocaHelmRegistry     = "https://helm.ngc.nvidia.com/nvidia/doca"
	initCarbideHelmRegistry  = "https://helm.ngc.nvidia.com/0837451325059433/carbide-dev"
	initDocaImageRegistry    = "nvcr.io/nvidia/doca"
	initCarbideImageRegistry = "nvcr.io/0837451325059433/carbide-dev"

	docaHbnServiceHelmName    = "doca-hbn"
	docaHbnServiceHelmVersion = "3.6.0"
	docaHbnServiceImageName   = "doca_hbn"
	docaHbnServiceImageTag    = "3.6.0-doca3.6.0"

	dhcpServerServiceHelmName  = "nico-dhcp-server"
	dhcpServerServiceNADName   = "mybrsfc-dhcp"
	dhcpServerServiceMTU       = 1500
	dhcpServerServiceImageName = "forge-dhcp-server"

	dtsServiceHelmName    = "doca-telemetry"
	dtsServiceHelmVersion = "1.27.8"

	dpuAgentServiceHelmName  = "nico-dpu-agent"
	dpuAgentServiceImageName = "forge-dpu-agent"

	fmdsServiceHelmName  = "nico-fmds"
	fmdsServiceImageName = "carbide-fmds"
	fmdsServiceNADName   = "mybrsfc-fmds"
	fmdsServiceMTU       = 1500

	otelCollectorServiceHelmName  = "nico-otelcol"
	otelCollectorServiceImageName = "otelcol-contrib"
)

// Logical service names and the HBN network of dpf/src/types.rs:75-83.
const (
	docaHbnServiceName       = "doca-hbn"
	docaHbnServiceNetwork    = "mybrhbn"
	dhcpServerServiceName    = "carbide-dhcp-server"
	fmdsServiceName          = "carbide-fmds"
	dpuAgentServiceName      = "carbide-dpu-agent"
	otelCollectorServiceName = "carbide-otelcol"
	dtsServiceName           = "dts"
)

// initServiceSettings is a DpfServiceConfig (cfg/file.rs:2581) with every
// field resolved.
type initServiceSettings struct {
	name           string
	helmRepoURL    string
	helmChart      string
	helmVersion    string
	dockerRepoURL  string
	dockerImageTag string
	// dockerImagePullSecret is nil when the service pulls from a public
	// registry.
	dockerImagePullSecret *string
	// extraHelmValues is nil when unset.
	extraHelmValues map[string]any
}

// initMandatoryServices is a resolved DpfMandatoryServicesConfig.
type initMandatoryServices struct {
	dts        initServiceSettings
	docaHbn    initServiceSettings
	dpuAgent   initServiceSettings
	dhcpServer initServiceSettings
	fmds       initServiceSettings
	otel       initServiceSettings
}

// defaultMandatoryServices is DpfMandatoryServicesConfig::default
// (cfg/file.rs:2430): default_dts_service, default_doca_hbn_service,
// default_dpu_agent_service, default_dhcp_server_service,
// default_fmds_service and default_otelcol_service (dpf_services.rs:224-304).
func (cfg *InitSiteConfig) defaultMandatoryServices() initMandatoryServices {
	carbide := func(name, chart, image string) initServiceSettings {
		return initServiceSettings{
			name:           name,
			helmRepoURL:    initCarbideHelmRegistry,
			helmChart:      chart,
			helmVersion:    cfg.BuildHelmVersion,
			dockerRepoURL:  initCarbideImageRegistry + "/" + image,
			dockerImageTag: cfg.BuildImageTag,
		}
	}
	return initMandatoryServices{
		dts: initServiceSettings{
			name:        dtsServiceName,
			helmRepoURL: initDocaHelmRegistry,
			helmChart:   dtsServiceHelmName,
			helmVersion: dtsServiceHelmVersion,
		},
		docaHbn: initServiceSettings{
			name:           docaHbnServiceName,
			helmRepoURL:    initDocaHelmRegistry,
			helmChart:      docaHbnServiceHelmName,
			helmVersion:    docaHbnServiceHelmVersion,
			dockerRepoURL:  initDocaImageRegistry + "/" + docaHbnServiceImageName,
			dockerImageTag: docaHbnServiceImageTag,
		},
		dpuAgent:   carbide(dpuAgentServiceName, dpuAgentServiceHelmName, dpuAgentServiceImageName),
		dhcpServer: carbide(dhcpServerServiceName, dhcpServerServiceHelmName, dhcpServerServiceImageName),
		fmds:       carbide(fmdsServiceName, fmdsServiceHelmName, fmdsServiceImageName),
		otel:       carbide(otelCollectorServiceName, otelCollectorServiceHelmName, otelCollectorServiceImageName),
	}
}

// overlay replaces the fields of s that written sets
// (DpfMandatoryServicesConfig's Deserialize, cfg/file.rs:2386).
func (s *initServiceSettings) overlay(written *InitServiceConfig, path string) error {
	if written == nil {
		return nil
	}
	for _, field := range []struct {
		target *string
		value  *string
	}{
		{&s.name, written.Name},
		{&s.helmRepoURL, written.HelmRepoURL},
		{&s.helmChart, written.HelmChart},
		{&s.helmVersion, written.HelmVersion},
		{&s.dockerRepoURL, written.DockerRepoURL},
		{&s.dockerImageTag, written.DockerImageTag},
	} {
		if field.value != nil {
			*field.target = *field.value
		}
	}
	if written.DockerImagePullSecret != nil {
		secret := *written.DockerImagePullSecret
		s.dockerImagePullSecret = &secret
	}
	values, err := decodeHelmValues(written.ExtraHelmValues, path+".extra_helm_values")
	if err != nil {
		return err
	}
	if values != nil {
		s.extraHelmValues = values
	}
	return nil
}

// resolvedMandatoryServices is DpfConfig::resolved_mandatory_services
// (cfg/file.rs:2273) for the top-level `[dpf.services]`, and the mandatory
// half of DpfConfig::resolved_services_for (cfg/file.rs:2287) for a
// deployment's own `services`: the built-in definitions, the written keys
// over them, then the top-level docker_image_pull_secret on every service
// except dts and doca_hbn (apply_pull_secret_override, cfg/file.rs:2327).
func (cfg *InitSiteConfig) resolvedMandatoryServices(written *InitMandatoryServicesConfig) (initMandatoryServices, error) {
	services := cfg.defaultMandatoryServices()
	if written != nil {
		for _, entry := range []struct {
			key      string
			settings *initServiceSettings
			written  *InitServiceConfig
		}{
			{"dts", &services.dts, written.Dts},
			{"doca_hbn", &services.docaHbn, written.DocaHbn},
			{"dpu_agent", &services.dpuAgent, written.DpuAgent},
			{"dhcp_server", &services.dhcpServer, written.DhcpServer},
			{"fmds", &services.fmds, written.Fmds},
			{"otel", &services.otel, written.Otel},
		} {
			if err := entry.settings.overlay(entry.written, "dpf.services."+entry.key); err != nil {
				return services, err
			}
		}
	}
	if secret := cfg.Dpf.DockerImagePullSecret; secret != nil {
		for _, settings := range []*initServiceSettings{&services.dpuAgent, &services.dhcpServer, &services.fmds, &services.otel} {
			value := *secret
			settings.dockerImagePullSecret = &value
		}
	}
	return services, nil
}

// initServiceInterface is ServiceInterface (dpf/src/types.rs:792).
type initServiceInterface struct {
	name    string
	network string
}

// initServiceNAD is ServiceNAD (types.rs:401). Every NAD Core's mandatory
// services declare sets all of its optional fields, so they are plain
// values here.
type initServiceNAD struct {
	name         string
	bridge       string
	ipam         bool
	resourceType string
	mtu          int64
}

// initServiceDefinition is ServiceDefinition (types.rs:418) with the fields
// the mandatory services set. config_ports, config_ports_service_type,
// service_chain_switches and service_daemon_set_resources are None or empty
// for all six and are left out.
type initServiceDefinition struct {
	name     string
	critical bool
	// applyNodeEffect is nil for all six services, which
	// build_service_configuration renders as true.
	applyNodeEffect *bool
	helmRepoURL     string
	helmChart       string
	helmVersion     string
	// helmValues is never nil for the mandatory services.
	helmValues map[string]any
	interfaces []initServiceInterface
	// configValues is nil when the service has none.
	configValues map[string]any
	// daemonSetAnnotations is nil for None and an empty, non-nil map for
	// Some(BTreeMap::new()).
	daemonSetAnnotations map[string]string
	serviceNADs          []initServiceNAD
}

// newInitServiceDefinition is ServiceDefinition::new (types.rs:812).
func newInitServiceDefinition(cfg initServiceSettings) initServiceDefinition {
	return initServiceDefinition{
		name:        cfg.name,
		helmRepoURL: cfg.helmRepoURL,
		helmChart:   cfg.helmChart,
		helmVersion: cfg.helmVersion,
	}
}

// dpuServiceInterfaces is dpu_service_interfaces (dpf_services.rs:178): the
// endpoints the effective interface inventory declares for serviceName.
func dpuServiceInterfaces(interfaces []initDpuInterface, serviceName, network string) []initServiceInterface {
	var out []initServiceInterface
	for _, iface := range interfaces {
		for _, chain := range iface.chained {
			if chain.service == serviceName {
				out = append(out, initServiceInterface{name: chain.iface, network: network})
				break
			}
		}
	}
	return out
}

// docaHbnStartupYAML is doca_hbn_startup_yaml (dpf_services.rs:201).
func docaHbnStartupYAML(interfaces []initServiceInterface) string {
	var b strings.Builder
	b.WriteString("- header:\n" +
		"    model: BLUEFIELD\n" +
		"    nvue-api-version: nvue_v1\n" +
		"    rev-id: 1.0\n" +
		"    version: HBN 2.4.0\n" +
		"- set:\n" +
		"    system:\n" +
		"      api:\n" +
		"        listening-address:\n" +
		"          0.0.0.0: {}\n" +
		"    interface:\n")
	for _, iface := range interfaces {
		b.WriteString("      " + iface.name + ":\n")
		b.WriteString("        type: swp\n")
	}
	return b.String()
}

// cloneHelmValue copies a decoded JSON value, so a Helm overlay shared by
// two deployments is never edited through one of them.
func cloneHelmValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			out[key] = cloneHelmValue(item)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = cloneHelmValue(item)
		}
		return out
	}
	return value
}

// mergeHelmValues is merge_helm_values (dpf_services.rs:367): tables merge
// recursively; anything else replaces the base value.
func mergeHelmValues(base, overlay map[string]any) {
	for key, value := range overlay {
		baseTable, baseIsTable := base[key].(map[string]any)
		overlayTable, overlayIsTable := value.(map[string]any)
		if baseIsTable && overlayIsTable {
			mergeHelmValues(baseTable, overlayTable)
			continue
		}
		base[key] = cloneHelmValue(value)
	}
}

// applyHelmValues is apply_helm_values (dpf_services.rs:383):
// apply_image_pull_secrets (dpf_services.rs:354), then the operator's
// extra_helm_values.
func applyHelmValues(helmValues map[string]any, cfg initServiceSettings) {
	if secret := cfg.dockerImagePullSecret; secret != nil {
		helmValues["imagePullSecrets"] = []any{map[string]any{"name": *secret}}
	}
	if cfg.extraHelmValues != nil {
		mergeHelmValues(helmValues, cfg.extraHelmValues)
	}
}

// setHbnSfCount is set_hbn_sf_count (dpf_services.rs:396): the HBN SF
// request follows the topology whatever an operator overlay wrote.
func setHbnSfCount(helmValues map[string]any, sfCount int) {
	if resources, ok := helmValues["resources"].(map[string]any); ok {
		resources["nvidia.com/bf_sf"] = sfCount
		return
	}
	helmValues["resources"] = map[string]any{"nvidia.com/bf_sf": sfCount}
}

// reassertAPIOwnedValue is reassert_api_owned_value (dpf_services.rs:425):
// it restores a value the API owns after the operator overlay was merged.
func reassertAPIOwnedValue(helmValues map[string]any, service string, path []string, authoritative any) {
	node := helmValues
	for _, key := range path[:len(path)-1] {
		child, ok := node[key].(map[string]any)
		if !ok {
			child = map[string]any{}
			node[key] = child
		}
		node = child
	}
	last := path[len(path)-1]
	if existing, ok := node[last]; ok && !reflect.DeepEqual(existing, authoritative) {
		slog.Warn("node-auth: ignoring an extra_helm_values override of a value the API owns; it is validated at startup and both ends must agree",
			"service", service, "setting", strings.Join(path, "."), "overridden", existing, "authoritative", authoritative)
	}
	node[last] = authoritative
}

func imageHelmValues(cfg initServiceSettings) map[string]any {
	return map[string]any{"repository": cfg.dockerRepoURL, "tag": cfg.dockerImageTag}
}

// docaHbnService is doca_hbn_service (dpf_services.rs:468) without
// service-VPC slots.
func docaHbnService(cfg initServiceSettings, dpuInterfaces []initDpuInterface) initServiceDefinition {
	interfaces := dpuServiceInterfaces(dpuInterfaces, docaHbnServiceName, docaHbnServiceNetwork)
	helmValues := map[string]any{
		"image": imageHelmValues(cfg),
		"resources": map[string]any{
			"memory":           "6Gi",
			"nvidia.com/bf_sf": len(interfaces),
		},
		"configuration": map[string]any{
			"user": map[string]any{
				"create":   true,
				"username": "carbide",
				"password": map[string]any{
					"secretName": "hbn-user-password",
					"secretKey":  "password",
				},
			},
		},
	}
	applyHelmValues(helmValues, cfg)
	setHbnSfCount(helmValues, len(interfaces))

	service := newInitServiceDefinition(cfg)
	service.critical = true
	service.helmValues = helmValues
	service.configValues = map[string]any{
		"configuration": map[string]any{"startupYAMLJ2": docaHbnStartupYAML(interfaces)},
	}
	service.daemonSetAnnotations = map[string]string{}
	service.interfaces = interfaces
	return service
}

// dtsService is dts_service (dpf_services.rs:522).
func dtsService(cfg initServiceSettings) initServiceDefinition {
	helmValues := map[string]any{
		"exposedPorts": map[string]any{"ports": map[string]any{"httpserverport": true}},
	}
	if cfg.dockerRepoURL != "" || cfg.dockerImageTag != "" {
		image := map[string]any{}
		if cfg.dockerRepoURL != "" {
			image["repository"] = cfg.dockerRepoURL
		}
		if cfg.dockerImageTag != "" {
			image["tag"] = cfg.dockerImageTag
		}
		helmValues["image"] = image
	}
	applyHelmValues(helmValues, cfg)

	service := newInitServiceDefinition(cfg)
	service.helmValues = helmValues
	return service
}

// dpuAgentHelmValues is dpu_agent_helm_values (dpf_services.rs:553). A
// legacy_download URL is not ported and never reaches here.
func dpuAgentHelmValues(cfg initServiceSettings, bootstrapCa *InitBootstrapCa) map[string]any {
	values := map[string]any{
		"image": imageHelmValues(cfg),
		"hbn": map[string]any{
			"nvue_https_address":           "nvue",
			"nvue_credentials_secret_name": "hbn-user-password",
			"nvue_password_key":            "password",
		},
	}
	if bootstrapCa != nil && bootstrapCa.Source == "mounted" {
		kind := "Secret"
		if bootstrapCa.ObjectKind != nil && *bootstrapCa.ObjectKind == "config_map" {
			kind = "ConfigMap"
		}
		values["bootstrapCa"] = map[string]any{
			"source": "mounted",
			"object": map[string]any{
				"kind": kind,
				"name": bootstrapCa.mountedName(),
				"key":  bootstrapCa.mountedKey(),
			},
		}
	}
	applyHelmValues(values, cfg)
	return values
}

// dpuAgentService is dpu_agent_service (dpf_services.rs:603).
func dpuAgentService(cfg initServiceSettings, bootstrapCa *InitBootstrapCa) initServiceDefinition {
	service := newInitServiceDefinition(cfg)
	service.critical = true
	service.helmValues = dpuAgentHelmValues(cfg, bootstrapCa)
	service.daemonSetAnnotations = map[string]string{}
	service.configValues = map[string]any{
		"dhcp_server": map[string]any{
			"service_name":      "{{ (index .Services \"carbide-dhcp-server\").Name }}",
			"interface_prepend": "d_",
		},
		"fmds": map[string]any{
			"service_name": "{{ (index .Services \"carbide-fmds\").Name }}",
		},
		"hbn": map[string]any{
			"nvue_https_address": "{{ (index .Services \"doca-hbn\").Name }}",
		},
	}
	return service
}

// dhcpServerHelmValues is dhcp_server_helm_values (dpf_services.rs:636).
func dhcpServerHelmValues(cfg initServiceSettings) map[string]any {
	helmValues := map[string]any{"image": imageHelmValues(cfg)}
	applyHelmValues(helmValues, cfg)
	return helmValues
}

// dhcpServerService is dhcp_server_service (dpf_services.rs:649).
func dhcpServerService(cfg initServiceSettings, dpuInterfaces []initDpuInterface) initServiceDefinition {
	helmValues := dhcpServerHelmValues(cfg)
	// An explicit serviceVpcNetworks.ipv4.enabled becomes false so a
	// DPUDeployment release cannot render the fixed IPv4 NAD; an omitted one
	// stays omitted.
	if networks, ok := helmValues["serviceVpcNetworks"].(map[string]any); ok {
		if ipv4, ok := networks["ipv4"].(map[string]any); ok {
			if _, ok := ipv4["enabled"]; ok {
				ipv4["enabled"] = false
			}
		}
	}
	service := newInitServiceDefinition(cfg)
	service.helmValues = helmValues
	service.interfaces = dpuServiceInterfaces(dpuInterfaces, dhcpServerServiceName, dhcpServerServiceNADName)
	service.daemonSetAnnotations = map[string]string{}
	service.serviceNADs = []initServiceNAD{{
		name:         dhcpServerServiceNADName,
		bridge:       "br-sfc",
		resourceType: "sf",
		ipam:         false,
		mtu:          dhcpServerServiceMTU,
	}}
	return service
}

// platformServiceVpcIPv4Requested is the decision of
// platform_service_vpc_ipv4 (dpf_services.rs:691): whether the DHCP
// service's extra_helm_values ask Core to manage the IPv4 service-VPC
// platform release. Core's ConfigErrors for a malformed request are
// returned as they are; building the release is not ported.
func platformServiceVpcIPv4Requested(dhcp initServiceSettings, platformHelmVersion string) (bool, error) {
	networksValue, ok := dhcp.extraHelmValues["serviceVpcNetworks"]
	if !ok {
		return false, nil
	}
	networks, ok := networksValue.(map[string]any)
	if !ok {
		return false, ConfigError("dpf.services.dhcp_server.extra_helm_values.serviceVpcNetworks must be an object")
	}
	ipv4Value, ok := networks["ipv4"]
	if !ok {
		return false, nil
	}
	ipv4, ok := ipv4Value.(map[string]any)
	if !ok {
		return false, ConfigError("dpf.services.dhcp_server.extra_helm_values.serviceVpcNetworks.ipv4 must be an object")
	}
	enabled, ok := ipv4["enabled"]
	if !ok {
		return false, nil
	}
	if _, isBool := enabled.(bool); !isBool {
		return false, ConfigError("dpf.services.dhcp_server.extra_helm_values.serviceVpcNetworks.ipv4.enabled must be a Boolean")
	}
	if strings.TrimSpace(platformHelmVersion) == "" {
		return false, ConfigError("the Core build has no Helm chart version for the IPv4 service-VPC platform release")
	}
	return true, nil
}

// fmdsService is fmds_service (dpf_services.rs:950).
func fmdsService(cfg initServiceSettings, dpuInterfaces []initDpuInterface, useNodeTokens bool) initServiceDefinition {
	helmValues := map[string]any{
		"image":         imageHelmValues(cfg),
		"useNodeTokens": useNodeTokens,
	}
	applyHelmValues(helmValues, cfg)
	reassertAPIOwnedValue(helmValues, fmdsServiceName, []string{"useNodeTokens"}, useNodeTokens)

	service := newInitServiceDefinition(cfg)
	service.helmValues = helmValues
	service.interfaces = dpuServiceInterfaces(dpuInterfaces, fmdsServiceName, fmdsServiceNADName)
	service.daemonSetAnnotations = map[string]string{}
	service.serviceNADs = []initServiceNAD{{
		name:         fmdsServiceNADName,
		bridge:       "br-sfc",
		resourceType: "sf",
		ipam:         false,
		mtu:          fmdsServiceMTU,
	}}
	return service
}

// otelcolService is otelcol_service (dpf_services.rs:994).
func otelcolService(cfg initServiceSettings) initServiceDefinition {
	helmValues := map[string]any{"image": imageHelmValues(cfg)}
	applyHelmValues(helmValues, cfg)

	service := newInitServiceDefinition(cfg)
	service.helmValues = helmValues
	service.daemonSetAnnotations = map[string]string{}
	service.configValues = map[string]any{
		"nico_dpu_agent": "{{ (index .Services \"carbide-dpu-agent\").Name }}",
		"nico_fmds":      "{{ (index .Services \"carbide-fmds\").Name }}",
		"nico_dts":       "{{ (index .Services \"dts\").Name }}",
	}
	return service
}

// mandatoryServices is mandatory_services (dpf_services.rs:1186) for a
// deployment without extra services and without service-VPC slots: the six
// definitions in Core's order, with the site's naming mode applied after the
// operator overlays.
func mandatoryServices(
	resolved initMandatoryServices,
	bootstrapCa *InitBootstrapCa,
	interfaces []initDpuInterface,
	fmdsUseNodeTokens bool,
	multiClusterSupport bool,
) []initServiceDefinition {
	dhcp := dhcpServerService(resolved.dhcpServer, interfaces)
	agent := dpuAgentService(resolved.dpuAgent, bootstrapCa)
	fmds := fmdsService(resolved.fmds, interfaces, fmdsUseNodeTokens)
	otel := otelcolService(resolved.otel)
	for _, service := range []*initServiceDefinition{&dhcp, &agent, &fmds, &otel} {
		mergeHelmValues(service.helmValues, map[string]any{"multiClusterSupport": multiClusterSupport})
	}

	hbn := docaHbnService(resolved.docaHbn, interfaces)
	dts := dtsService(resolved.dts)
	nameSource := "release"
	if multiClusterSupport {
		nameSource = "dpuService"
	}
	for _, service := range []*initServiceDefinition{&hbn, &dts} {
		mergeHelmValues(service.helmValues, map[string]any{"service": map[string]any{"nameSource": nameSource}})
	}
	return []initServiceDefinition{dts, hbn, dhcp, agent, fmds, otel}
}

// initFmtQuoted renders a list the way Rust's {:?} renders a Vec<String>.
func initFmtQuoted(values []string) string {
	quoted := make([]string, len(values))
	for i, value := range values {
		quoted[i] = fmt.Sprintf("%q", value)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}
