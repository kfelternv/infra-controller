package dpf

// init_objects.go is the port of the pure half of DPF initialization in
// crates/dpf/src/sdk.rs: the static interface inventory, the SF capacity
// check, and the builders of the DPUServiceInterface, DPUServiceTemplate,
// DPUServiceConfiguration, DPUServiceNAD and DPUDeployment objects, for the
// BF3 and BF3 GB200 deployments without an intercept-bridging topology and
// without service-VPC slots.
//
// The builders return the JSON object the kopium-generated Rust struct
// serializes to: the same keys, a key absent where the Rust field is None.
// Key order differs (encoding/json writes map keys sorted), which a
// server-side apply does not see.

import (
	"fmt"
	"strings"
)

// initDpuInterfaceType is DpuServiceInterfaceTemplateType (types.rs)
// without its Patch variant, which only an intercept topology, service-VPC
// slots and BF4 Astra produce.
type initDpuInterfaceType int

const (
	initInterfacePhysical initDpuInterfaceType = iota
	initInterfacePf
	initInterfaceVf
)

// initChain is one (service name, service interface name) entry of
// chained_svc_if.
type initChain struct {
	service string
	iface   string
}

// initDpuInterface is DpuServiceInterfaceTemplateDefinition (types.rs).
// chained is chained_svc_if, which is Some for every static interface.
type initDpuInterface struct {
	name      string
	ifaceType initDpuInterfaceType
	pfID      int64
	vfID      int64
	chained   []initChain
}

// buildDpuInterfacesVec is build_dpu_interfaces_vec (sdk.rs:1321): the
// static platform inventory. The host PF is chained to HBN, DHCP and FMDS,
// VF0 through VF7 to HBN and DHCP, VF8 through VF13 to HBN only.
func buildDpuInterfacesVec() []initDpuInterface {
	interfaces := []initDpuInterface{
		{name: "p0", ifaceType: initInterfacePhysical, chained: []initChain{{docaHbnServiceName, "p0_if"}}},
		{name: "pf0hpf", ifaceType: initInterfacePf, chained: []initChain{
			{docaHbnServiceName, "pf0hpf_if"},
			{dhcpServerServiceName, "d_pf0hpf_if"},
			{fmdsServiceName, "f_pf0hpf_if"},
		}},
	}
	for vfID := int64(0); vfID <= 13; vfID++ {
		name := fmt.Sprintf("pf0vf%d", vfID)
		chained := []initChain{{docaHbnServiceName, name + "_if"}}
		if vfID <= 7 {
			chained = append(chained, initChain{dhcpServerServiceName, "d_" + name + "_if"})
		}
		interfaces = append(interfaces, initDpuInterface{name: name, ifaceType: initInterfaceVf, vfID: vfID, chained: chained})
	}
	return append(interfaces,
		initDpuInterface{name: "p1", ifaceType: initInterfacePhysical, pfID: 1, chained: []initChain{{docaHbnServiceName, "p1_if"}}},
		initDpuInterface{name: "pf1hpf", ifaceType: initInterfacePf, pfID: 1, chained: []initChain{{docaHbnServiceName, "pf1hpf_if"}}},
	)
}

// buildEffectiveDpuInterfaces is build_effective_dpu_interfaces
// (sdk.rs:1483) without intercept bridging: the static inventory without
// the VFs whose ID is not below numOfVfs.
func buildEffectiveDpuInterfaces(numOfVfs uint32) []initDpuInterface {
	var interfaces []initDpuInterface
	for _, iface := range buildDpuInterfacesVec() {
		if iface.ifaceType == initInterfaceVf && iface.vfID >= int64(numOfVfs) {
			continue
		}
		interfaces = append(interfaces, iface)
	}
	return interfaces
}

// buildDeploymentDpuInterfaces is build_deployment_dpu_interfaces
// (sdk.rs:1558) for Bf3 and Bf3Gb200 without intercept bridging: the
// effective inventory without pf1hpf, because the BF3 flavor hides port 2's
// PF.
func buildDeploymentDpuInterfaces(numOfVfs uint32) []initDpuInterface {
	var interfaces []initDpuInterface
	for _, iface := range buildEffectiveDpuInterfaces(numOfVfs) {
		if iface.name != "pf1hpf" {
			interfaces = append(interfaces, iface)
		}
	}
	return interfaces
}

// calculatePfSfCapacity is calculate_pf_sf_capacity (sdk.rs:1685) without
// intercept bridging: the managed SF commitment and the pool it must fit
// in, which is the configured reserve.
func calculatePfSfCapacity(interfaces []initDpuInterface, reserved, additionalManagedSf uint32) (managed, total uint32, err error) {
	hbnInterfaces := 0
	managedEndpoints := uint64(0)
	for _, iface := range interfaces {
		for _, chain := range iface.chained {
			if chain.service == docaHbnServiceName {
				hbnInterfaces++
			}
		}
		managedEndpoints += uint64(len(iface.chained))
	}
	if hbnInterfaces > maxHbnServiceInterfaces {
		return 0, 0, ConfigError(fmt.Sprintf(
			"configured DPF topology requires %d HBN interfaces, exceeding the supported maximum of %d",
			hbnInterfaces, maxHbnServiceInterfaces))
	}
	if managedEndpoints > maxUint32 {
		return 0, 0, ConfigError("DPF service endpoint count exceeds u32")
	}
	managedSfCount := managedEndpoints + uint64(additionalManagedSf)
	if managedSfCount > maxUint32 {
		return 0, 0, ConfigError("DPF managed SF count exceeds u32")
	}
	if managedSfCount > uint64(reserved) {
		return 0, 0, ConfigError(fmt.Sprintf(
			"configured DPF managed SFs (%d) exceed the legacy dpf.pf_total_sf_reserved pool (%d)",
			managedSfCount, reserved))
	}
	return uint32(managedSfCount), reserved, nil
}

const maxUint32 = uint64(^uint32(0))

// calculatePfTotalSf is calculate_pf_total_sf (sdk.rs:1668) without
// intercept bridging.
func calculatePfTotalSf(interfaces []initDpuInterface, reserved, additionalManagedSf uint32) (uint32, error) {
	_, total, err := calculatePfSfCapacity(interfaces, reserved, additionalManagedSf)
	return total, err
}

// initResourcesConfig is InitDpfResourcesConfig (types.rs:109) with the
// fields this port varies. intercept_bridging is always None, service-VPC
// slots and registry_mirrors always empty, bluefield_software always None,
// deployment_scoped_service_interfaces always false.
type initResourcesConfig struct {
	// displayName is the name Core's startup uses for the deployment in
	// its error texts: "bf3" or "bf3 GB200".
	displayName                         string
	deploymentType                      DeploymentType
	bfbURL                              string
	flavorName                          string
	deploymentName                      string
	services                            []initServiceDefinition
	interfaces                          []initDpuInterface
	numOfVfs                            uint32
	pfTotalSfReserved                   uint32
	additionalManagedSf                 uint32
	maxActiveServiceVpcInterfacesPerDpu uint32
	maxSfPerPf                          uint32
	proxy                               *InitProxyDetails
	extraBfcfgParameters                []string
	enableDelayHostInit                 bool
	enablePciSwitchEmulation            bool
}

// initResolved is ResolvedInitialization (sdk.rs): the interface inventory
// and PF_TOTAL_SF every initialization object is built from.
type initResolved struct {
	interfaces []initDpuInterface
	pfTotalSf  uint32
}

// resolveInitializationInventory is resolve_initialization_inventory
// (sdk.rs:1810) for Bf3 and Bf3Gb200 without intercept bridging and
// without service-VPC slots. namespace is the SDK's namespace, or empty for
// the namespace-independent check InitDpfResourcesConfigBuilder::build
// runs.
func resolveInitializationInventory(config *initResourcesConfig, namespace string) (initResolved, error) {
	if config.deploymentType != DeploymentBf3 && config.deploymentType != DeploymentBf3Gb200 {
		return initResolved{}, initNotPortedError(
			fmt.Sprintf("DPF initialization of a %s deployment", config.deploymentType),
			"sdk.rs resolve_initialization_inventory")
	}
	if config.numOfVfs > maxBluefieldVfsPerPf {
		return initResolved{}, ConfigError(fmt.Sprintf("DPF num_of_vfs must be <= %d", maxBluefieldVfsPerPf))
	}
	// There are no service-VPC slots in this port.
	if config.maxActiveServiceVpcInterfacesPerDpu > 0 {
		return initResolved{}, ConfigError("max_active_service_vpc_interfaces_per_dpu requires service-VPC slots")
	}

	interfaces := config.interfaces
	if len(interfaces) == 0 {
		interfaces = buildDeploymentDpuInterfaces(config.numOfVfs)
	}

	// Direct-to-bridge SFs: service endpoints on an SF NAD of this
	// deployment that no service chain carries.
	suffix := deploymentCRSuffix(config.deploymentType)
	nadRename := serviceNADRenames(config.services, suffix)
	sfNetworks := map[string]bool{}
	for _, service := range config.services {
		for _, nad := range service.serviceNADs {
			if nad.resourceType == "sf" {
				sfNetworks[serviceCRName(nad.name, suffix)] = true
			}
		}
	}
	directSfEndpoints := uint64(0)
	for _, service := range config.services {
		for _, endpoint := range service.interfaces {
			network := endpoint.network
			if renamed, ok := nadRename[network]; ok {
				network = renamed
			}
			onSfNAD := false
			if networkNamespace, name, qualified := strings.Cut(network, "/"); qualified {
				onSfNAD = namespace != "" && networkNamespace == namespace && sfNetworks[name]
			} else {
				onSfNAD = sfNetworks[network]
			}
			if !onSfNAD {
				continue
			}
			chained := false
			for _, iface := range interfaces {
				for _, chain := range iface.chained {
					if chain.service == service.name && chain.iface == endpoint.name {
						chained = true
					}
				}
			}
			if !chained {
				directSfEndpoints++
			}
		}
	}
	additional := uint64(config.additionalManagedSf) + uint64(config.maxActiveServiceVpcInterfacesPerDpu) + directSfEndpoints
	if additional > maxUint32 {
		return initResolved{}, ConfigError("DPF managed SF reservation exceeds u32")
	}

	sfLimit := config.maxSfPerPf
	if config.deploymentType == DeploymentBf3Gb200 {
		sfLimit = gb200B3240V1PfTotalSf
	}
	managedSfCount, pfTotalSf, err := calculatePfSfCapacity(interfaces, config.pfTotalSfReserved, uint32(additional))
	if err != nil {
		return initResolved{}, err
	}

	// Without slots only GB200 is held to the ceiling, and without a
	// topology its requirement is the managed commitment.
	if config.deploymentType == DeploymentBf3Gb200 && managedSfCount > sfLimit {
		const sfBarKib = uint64(1) << 10
		return initResolved{}, ConfigError(fmt.Sprintf(
			"%s requires PF_TOTAL_SF=%d (%d KiB SF BAR per PF), exceeding the SF ceiling %d (%d KiB per PF); GB200 fixed profile (configured dpf.pf_total_sf_reserved=%d)",
			config.deploymentType, managedSfCount, uint64(managedSfCount)*sfBarKib,
			sfLimit, uint64(sfLimit)*sfBarKib, config.pfTotalSfReserved))
	}
	if config.deploymentType == DeploymentBf3Gb200 {
		pfTotalSf = sfLimit
	}
	return initResolved{interfaces: interfaces, pfTotalSf: pfTotalSf}, nil
}

// deploymentCRSuffix is deployment_cr_suffix (sdk.rs:839): the suffix of a
// deployment's service and NAD CR names.
func deploymentCRSuffix(deploymentType DeploymentType) string {
	switch deploymentType {
	case DeploymentBf3Gb200:
		return "bf3gb200"
	case DeploymentBf4Generic:
		return "bf4generic"
	case DeploymentBf4Astra:
		return "bf4astra"
	}
	return ""
}

// serviceInterfaceCRSuffix is service_interface_cr_suffix (sdk.rs:853): the
// suffix of a deployment-scoped DPUServiceInterface name. This port applies
// unscoped interfaces only; the suffixes are what Core's startup recognises
// an existing scoped interface by.
func serviceInterfaceCRSuffix(deploymentType DeploymentType) string {
	switch deploymentType {
	case DeploymentBf3Gb200:
		return "bf3gb200"
	case DeploymentBf4Generic:
		return "bf4"
	case DeploymentBf4Astra:
		return "astra"
	}
	return "bf3"
}

// serviceCRName is service_cr_name (sdk.rs:868).
func serviceCRName(logicalName, suffix string) string {
	if suffix == "" {
		return logicalName
	}
	return logicalName + "-" + suffix
}

// serviceNADRenames is service_nad_renames (sdk.rs:877).
func serviceNADRenames(services []initServiceDefinition, suffix string) map[string]string {
	renames := map[string]string{}
	for _, service := range services {
		for _, nad := range service.serviceNADs {
			renames[nad.name] = serviceCRName(nad.name, suffix)
		}
	}
	return renames
}

// initObjectMeta is the ObjectMeta the builders write: name and namespace.
func initObjectMeta(name, namespace string) map[string]any {
	return map[string]any{"name": name, "namespace": namespace}
}

// buildServiceInterface is build_service_interface (sdk.rs:2187): the
// legacy unscoped DPUServiceInterface, with no node selector and no NIC
// selector.
func buildServiceInterface(iface initDpuInterface, namespace string) map[string]any {
	spec := map[string]any{}
	switch iface.ifaceType {
	case initInterfacePhysical:
		spec["interfaceType"] = "physical"
		spec["physical"] = map[string]any{"interfaceName": iface.name}
	case initInterfacePf:
		spec["interfaceType"] = "pf"
		spec["pf"] = map[string]any{"pfID": iface.pfID}
	case initInterfaceVf:
		parent := "p1"
		if iface.pfID == 0 {
			parent = "p0"
		}
		spec["interfaceType"] = "vf"
		spec["vf"] = map[string]any{"parentInterfaceRef": parent, "pfID": iface.pfID, "vfID": iface.vfID}
	}
	return map[string]any{
		"apiVersion": ResourceDPUServiceInterface.APIVersion(),
		"kind":       ResourceDPUServiceInterface.Kind,
		"metadata":   initObjectMeta(iface.name, namespace),
		"spec": map[string]any{
			"template": map[string]any{
				"spec": map[string]any{
					"template": map[string]any{
						"metadata": map[string]any{"labels": map[string]any{"interface": iface.name}},
						"spec":     spec,
					},
				},
			},
		},
	}
}

// buildServiceTemplate is build_service_template (sdk.rs:886).
func buildServiceTemplate(service initServiceDefinition, namespace, suffix string) map[string]any {
	helmChart := map[string]any{
		"source": map[string]any{
			"chart":   service.helmChart,
			"repoURL": service.helmRepoURL,
			"version": service.helmVersion,
		},
	}
	if service.helmValues != nil {
		helmChart["values"] = service.helmValues
	}
	return map[string]any{
		"apiVersion": ResourceDPUServiceTemplate.APIVersion(),
		"kind":       ResourceDPUServiceTemplate.Kind,
		"metadata":   initObjectMeta(serviceCRName(service.name, suffix), namespace),
		"spec": map[string]any{
			"deploymentServiceName": service.name,
			"helmChart":             helmChart,
		},
	}
}

// buildServiceConfiguration is build_service_configuration (sdk.rs:924).
// An interface whose network names a NAD of this deployment points at the
// NAD's suffixed CR name.
func buildServiceConfiguration(service initServiceDefinition, namespace, suffix string, nadRename map[string]string) map[string]any {
	daemonSet := map[string]any{
		"updateStrategy": map[string]any{
			"rollingUpdate": map[string]any{"maxUnavailable": "100%"},
			"type":          "RollingUpdate",
		},
	}
	if service.daemonSetAnnotations != nil {
		daemonSet["annotations"] = service.daemonSetAnnotations
	}
	serviceConfiguration := map[string]any{"serviceDaemonSet": daemonSet}
	if service.configValues != nil {
		serviceConfiguration["helmChart"] = map[string]any{"values": service.configValues}
	}
	if service.critical {
		serviceConfiguration["metadata"] = map[string]any{
			"labels": map[string]any{"svc.dpu.nvidia.com/critical": ""},
		}
	}
	applyNodeEffect := true
	if service.applyNodeEffect != nil {
		applyNodeEffect = *service.applyNodeEffect
	}
	spec := map[string]any{
		"deploymentServiceName": service.name,
		"serviceConfiguration":  serviceConfiguration,
		"upgradePolicy":         map[string]any{"applyNodeEffect": applyNodeEffect},
	}
	if len(service.interfaces) > 0 {
		interfaces := make([]any, 0, len(service.interfaces))
		for _, iface := range service.interfaces {
			network := iface.network
			if renamed, ok := nadRename[network]; ok {
				network = renamed
			}
			interfaces = append(interfaces, map[string]any{"name": iface.name, "network": network})
		}
		spec["interfaces"] = interfaces
	}
	return map[string]any{
		"apiVersion": ResourceDPUServiceConfiguration.APIVersion(),
		"kind":       ResourceDPUServiceConfiguration.Kind,
		"metadata":   initObjectMeta(serviceCRName(service.name, suffix), namespace),
		"spec":       spec,
	}
}

// buildServiceNAD is build_service_nad (sdk.rs:1042).
func buildServiceNAD(nad initServiceNAD, namespace, suffix string) map[string]any {
	return map[string]any{
		"apiVersion": ResourceDPUServiceNAD.APIVersion(),
		"kind":       ResourceDPUServiceNAD.Kind,
		"metadata":   initObjectMeta(serviceCRName(nad.name, suffix), namespace),
		"spec": map[string]any{
			"bridge":       nad.bridge,
			"ipam":         nad.ipam,
			"resourceType": nad.resourceType,
			"serviceMTU":   nad.mtu,
		},
	}
}

// buildDeployment is build_deployment (sdk.rs:1066) for a BFB-provisioned,
// non-Astra deployment: spec.dpus carries bfb and flavor, never
// blueFieldSoftware, flavorTemplate or astraEnabled.
func buildDeployment(
	services []initServiceDefinition,
	deploymentName, bfbName, flavorName, namespace string,
	interfaces []initDpuInterface,
	deploymentNodeLabels map[string]string,
	deploymentType DeploymentType,
) map[string]any {
	suffix := deploymentCRSuffix(deploymentType)
	dependsOn := func(names ...string) []any {
		out := make([]any, len(names))
		for i, name := range names {
			out[i] = map[string]any{"name": name}
		}
		return out
	}
	servicesMap := map[string]any{}
	for _, service := range services {
		entry := map[string]any{
			// The map key stays the logical name; the references point at
			// the deployment's own CRs.
			"serviceConfiguration": serviceCRName(service.name, suffix),
			"serviceTemplate":      serviceCRName(service.name, suffix),
		}
		switch service.name {
		case dpuAgentServiceName:
			entry["dependsOn"] = dependsOn(dhcpServerServiceName, fmdsServiceName, docaHbnServiceName)
		case otelCollectorServiceName:
			entry["dependsOn"] = dependsOn(dpuAgentServiceName, fmdsServiceName, dtsServiceName)
		}
		servicesMap[service.name] = entry
	}

	var switches []any
	for _, iface := range interfaces {
		if iface.chained == nil {
			continue
		}
		ports := []any{map[string]any{
			"serviceInterface": map[string]any{"matchLabels": map[string]any{"interface": iface.name}},
		}}
		for _, chain := range iface.chained {
			ports = append(ports, map[string]any{
				"service": map[string]any{"interface": chain.iface, "name": chain.service},
			})
		}
		switches = append(switches, map[string]any{"ports": ports})
	}

	nodeLabels := map[string]any{DpuEnabledNodeLabel: "true"}
	for key, value := range deploymentNodeLabels {
		nodeLabels[key] = value
	}

	spec := map[string]any{
		"dpus": map[string]any{
			"bfb":            bfbName,
			"dpuSetStrategy": map[string]any{"type": "OnDelete"},
			"dpuSets": []any{map[string]any{
				"dpuNodeSelector": map[string]any{"matchLabels": nodeLabels},
				"nameSuffix":      "default",
			}},
			"flavor":     flavorName,
			"nodeEffect": map[string]any{"force": false, "hold": true},
			"secureBoot": false,
		},
		"revisionHistoryLimit": 1000,
		"services":             servicesMap,
	}
	if len(switches) > 0 {
		spec["serviceChains"] = map[string]any{
			"switches":      switches,
			"upgradePolicy": map[string]any{"applyNodeEffect": true},
		}
	}
	metadata := initObjectMeta(deploymentName, namespace)
	metadata["annotations"] = map[string]any{"svc.dpu.nvidia.com/dpudeployment-skip-chain-requestor": ""}
	return map[string]any{
		"apiVersion": ResourceDPUDeployment.APIVersion(),
		"kind":       ResourceDPUDeployment.Kind,
		"metadata":   metadata,
		"spec":       spec,
	}
}
