package dpf

// init_flavor.go is the port of crates/dpf/src/flavor.rs for the BF3 and
// BF3 GB200 DPUFlavor without an intercept-bridging topology, service-VPC
// slots or registry mirrors. The BF4 generic flavor and the BF4 Astra
// DPUFlavorTemplate are not ported.
//
// A flavor's name ends in a hash of its spec, so the spec must serialize to
// the bytes serde_json writes for the kopium-generated DpuFlavorSpec: fields
// in the alphabetical order of their JSON names, unset options omitted, no
// HTML escaping. The struct types below keep that order; do not reorder
// their fields.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

const (
	// delayHostOsInitParameter is DELAY_HOST_OS_INIT_PARAMETER
	// (flavor.rs:53).
	delayHostOsInitParameter = "DELAY_HOST_OS_INIT=0x3"
	// ovnEncapServiceName is OVN_ENCAP_SERVICE_NAME (flavor.rs:54).
	ovnEncapServiceName = "nico-ovn-encap-ip.service"
	// ovnEncapScriptPath is OVN_ENCAP_SCRIPT_PATH (flavor.rs:55).
	ovnEncapScriptPath = "/usr/local/sbin/nico-configure-ovn-encap-ip"
)

// initFlavorSpec is DpuFlavorSpec (the DPUFlavor CRD's spec) with the
// fields the BF3 flavors set. Every other field of the CRD is None in
// default_flavor_with_topology and so absent from the JSON.
type initFlavorSpec struct {
	BfcfgParameters  []string                    `json:"bfcfgParameters,omitempty"`
	ConfigFiles      []initFlavorConfigFile      `json:"configFiles,omitempty"`
	DpuMode          string                      `json:"dpuMode,omitempty"`
	Grub             *initFlavorGrub             `json:"grub,omitempty"`
	Nvconfig         []initFlavorNvconfig        `json:"nvconfig,omitempty"`
	Ovs              *initFlavorOvs              `json:"ovs,omitempty"`
	ServiceReadiness *initFlavorServiceReadiness `json:"serviceReadiness,omitempty"`
	SystemdServices  []initFlavorSystemdService  `json:"systemdServices,omitempty"`
}

// initFlavorConfigFile is DpuFlavorConfigFiles. Raw is a pointer because
// Some("") is written as "raw":"" (mlnx-sf.conf).
type initFlavorConfigFile struct {
	Operation   string  `json:"operation,omitempty"`
	Path        string  `json:"path"`
	Permissions string  `json:"permissions,omitempty"`
	Raw         *string `json:"raw,omitempty"`
}

// initFlavorGrub is DpuFlavorGrub.
type initFlavorGrub struct {
	KernelParameters []string `json:"kernelParameters,omitempty"`
}

// initFlavorNvconfig is DpuFlavorNvconfig.
type initFlavorNvconfig struct {
	Device     string   `json:"device,omitempty"`
	Parameters []string `json:"parameters,omitempty"`
}

// initFlavorOvs is DpuFlavorOvs.
type initFlavorOvs struct {
	RawConfigScript string `json:"rawConfigScript,omitempty"`
}

// initFlavorServiceReadiness is DpuFlavorServiceReadiness.
type initFlavorServiceReadiness struct {
	Gate string `json:"gate,omitempty"`
}

// initFlavorSystemdService is DpuFlavorSystemdServices.
type initFlavorSystemdService struct {
	Name      string `json:"name"`
	Operation string `json:"operation"`
}

// initFlavor is the DPUFlavor CR as it is created.
type initFlavor struct {
	APIVersion string         `json:"apiVersion"`
	Kind       string         `json:"kind"`
	Metadata   ObjectMeta     `json:"metadata"`
	Spec       initFlavorSpec `json:"spec"`
}

// specJSON is serde_json::to_string(&flavor.spec).
func (f *initFlavor) specJSON() ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	// serde_json writes <, > and & as they are.
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(&f.Spec); err != nil {
		return nil, &Error{Kind: KindSerialization, Cause: err}
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}

// uniqueName is DPUFlavor::unique_name (flavor.rs:67):
// "{default_flavor_name}-{hash}", the hash being the first 8 bytes of the
// SHA-256 of the spec's JSON as 16 hexadecimal digits.
func (f *initFlavor) uniqueName(defaultFlavorName string) (string, error) {
	spec, err := f.specJSON()
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(spec)
	return defaultFlavorName + "-" + hex.EncodeToString(digest[:8]), nil
}

// initFlavorInputs are the arguments of default_flavor_with_topology that
// this port varies. The intercept topology, its DHCP ACL inventory, the
// service-VPC slots and the registry mirrors are always absent.
type initFlavorInputs struct {
	namespace                string
	proxy                    *InitProxyDetails
	deploymentType           DeploymentType
	numOfVfs                 uint32
	pfTotalSf                uint32
	extraBfcfgParameters     []string
	enableDelayHostInit      bool
	enablePciSwitchEmulation bool
}

// defaultFlavorWithTopology is default_flavor_with_topology
// (flavor.rs:1224) for BF3 and BF3 GB200. metadata.name is left empty; the
// caller sets it from uniqueName.
func defaultFlavorWithTopology(in initFlavorInputs) (*initFlavor, error) {
	if err := rejectTemplateDelimiters(in.extraBfcfgParameters); err != nil {
		return nil, err
	}
	bfcfgParameters := []string{
		"UPDATE_ATF_UEFI=yes",
		"UPDATE_DPU_OS=yes",
		"WITH_NIC_FW_UPDATE=yes",
	}
	bfcfgParameters = append(bfcfgParameters, in.extraBfcfgParameters...)
	configFiles, err := getConfigFiles(in.proxy)
	if err != nil {
		return nil, err
	}
	spec := initFlavorSpec{
		DpuMode:         "zero-trust",
		BfcfgParameters: bfcfgParameters,
		ConfigFiles:     configFiles,
		Grub:            getDefaultGrub(),
		Nvconfig: []initFlavorNvconfig{getBf3Nvconfig(
			in.numOfVfs, in.pfTotalSf, in.deploymentType, in.enableDelayHostInit, in.enablePciSwitchEmulation)},
		Ovs:             &initFlavorOvs{RawConfigScript: getDefaultOvsDefaults()},
		SystemdServices: []initFlavorSystemdService{{Name: ovnEncapServiceName, Operation: "EnableAndStart"}},
	}
	if in.enableDelayHostInit {
		// host_service_readiness (flavor.rs:57).
		spec.ServiceReadiness = &initFlavorServiceReadiness{Gate: "DPUServiceCriticalPodsReady"}
	}
	return &initFlavor{
		APIVersion: ResourceDPUFlavor.APIVersion(),
		Kind:       ResourceDPUFlavor.Kind,
		Metadata:   ObjectMeta{Namespace: in.namespace},
		Spec:       spec,
	}, nil
}

// rejectTemplateDelimiters is reject_template_delimiters (flavor.rs:499).
func rejectTemplateDelimiters(parameters []string) error {
	for index, parameter := range parameters {
		if strings.Contains(parameter, "{{") {
			return ConfigError(fmt.Sprintf(
				"resolved bf.cfg parameter %d contains the Go template delimiter `{{`, which "+
					"cannot reach bf.cfg verbatim: BF4 Astra renders its DPUFlavorTemplate body as a Go "+
					"template, so the value would be interpreted instead", index))
		}
	}
	return nil
}

// validateProxyString is validate_proxy_string (flavor.rs:518).
func validateProxyString(value, field string) error {
	for _, char := range value {
		if char == '"' || char < 0x20 || char == 0x7f {
			return ConfigError(fmt.Sprintf(
				"proxy %s contains characters that are not allowed in a systemd "+
					"Environment= value (quotes, newlines, or control characters)", field))
		}
	}
	return nil
}

// getDefaultGrub is get_default_grub (flavor.rs:1292).
func getDefaultGrub() *initFlavorGrub {
	return &initFlavorGrub{KernelParameters: []string{
		"console=hvc0",
		"console=ttyAMA0",
		"earlycon=pl011,0x13010000",
		"fixrttc",
		"net.ifnames=0",
		"biosdevname=0",
		"iommu.passthrough=1",
		"cgroup_no_v1=net_prio,net_cls",
		"hugepagesz=2048kB",
		"hugepages=3072",
	}}
}

// overrideFile is a DpuFlavorConfigFiles with operation "override" and a
// raw body, the only shape the BF3 flavors use.
func overrideFile(path, permissions, raw string) initFlavorConfigFile {
	return initFlavorConfigFile{Path: path, Operation: "override", Permissions: permissions, Raw: &raw}
}

// getConfigFiles is get_config_files (flavor.rs:1355) for BF3 and BF3
// GB200 without registry mirrors: the base files, HBN's AppArmor
// extensions (hbn_apparmor_config_files, flavor.rs:1319), the OVN
// encapsulation files (ovn_encap_config_files, flavor.rs:1518) and, with a
// proxy, the containerd proxy drop-in.
func getConfigFiles(proxy *InitProxyDetails) ([]initFlavorConfigFile, error) {
	configFiles := []initFlavorConfigFile{
		overrideFile("/var/lib/hbn/etc/supervisor/conf.d/acltool.conf", "0644",
			"[program: cl-acltool]\n"+
				"command = bash -c \"sleep 5 && "+
				"/usr/cumulus/bin/cl-acltool -i\"\n"+
				"startsecs = 0\n"+
				"autorestart = false\n"+
				"priority = 200\n"),
		overrideFile("/var/lib/hbn/etc/cumulus/acl/policy.d/10-dhcp.rules", "0644", legacyDhcpACLRules()),
		overrideFile("/etc/lldpd.d/lldp-interfaces.conf", "0644", "configure system interface pattern *\n"),
		overrideFile("/etc/default/lldpd", "0644", "DAEMON_ARGS=\"-M 1\"\n"),
		overrideFile("/etc/mellanox/mlnx-bf.conf", "0644",
			"ALLOW_SHARED_RQ=\"no\"\n"+
				"IPSEC_FULL_OFFLOAD=\"no\"\n"+
				"ENABLE_ESWITCH_MULTIPORT=\"yes\"\n"),
		overrideFile("/etc/mellanox/mlnx-ovs.conf", "0644", "CREATE_OVS_BRIDGES=\"no\"\n"+"OVS_DOCA=\"yes\"\n"),
		overrideFile("/etc/mellanox/mlnx-sf.conf", "0644", ""),

		// hbn_apparmor_config_files.
		overrideFile("/etc/apparmor.d/local/usr.sbin.rsyslogd", "0644",
			"signal (receive) peer=runc,\n"+
				"capability chown,\n"+
				"/usr/{bin,sbin}/* ixr,\n"+
				"/etc/logrotate.d/* rk,\n"+
				"/var/lib/logrotate/{,**} rwk,\n"),
		overrideFile("/etc/apparmor.d/local/usr.bin.tcpdump", "0644", "signal (receive) peer=runc,\n"),

		// ovn_encap_config_files.
		overrideFile(ovnEncapScriptPath, "0755", "#!/bin/bash\nset -euo pipefail\n"+ovnEncapIPCommands),
		overrideFile("/etc/systemd/system/"+ovnEncapServiceName, "0644",
			"[Unit]\n"+
				"Description=Configure OVN tunnel encapsulation address\n"+
				"Wants=network-online.target\n"+
				"After=network-online.target openvswitch-switch.service openvswitch.service\n"+
				"\n"+
				"[Service]\n"+
				"Type=oneshot\n"+
				"ExecStart="+ovnEncapScriptPath+"\n"+
				"RemainAfterExit=yes\n"+
				"\n"+
				"[Install]\n"+
				"WantedBy=multi-user.target\n"),
	}

	if proxy != nil {
		httpsProxy := ""
		if proxy.HTTPSProxy != nil {
			httpsProxy = *proxy.HTTPSProxy
		}
		if err := validateProxyString(httpsProxy, "https_proxy"); err != nil {
			return nil, err
		}
		raw := fmt.Sprintf("[Service]\nEnvironment=\"HTTPS_PROXY=%[1]s\"\nEnvironment=\"https_proxy=%[1]s\"\n", httpsProxy)
		var entries []string
		for _, entry := range proxy.NoProxy {
			if entry = strings.TrimSpace(entry); entry != "" {
				entries = append(entries, entry)
			}
		}
		if len(entries) > 0 {
			for _, entry := range entries {
				if err := validateProxyString(entry, "no_proxy entry"); err != nil {
					return nil, err
				}
			}
			sort.Strings(entries)
			deduplicated := entries[:1]
			for _, entry := range entries[1:] {
				if entry != deduplicated[len(deduplicated)-1] {
					deduplicated = append(deduplicated, entry)
				}
			}
			noProxy := strings.Join(deduplicated, ",")
			raw += fmt.Sprintf("Environment=\"NO_PROXY=%[1]s\"\nEnvironment=\"no_proxy=%[1]s\"\n", noProxy)
		}
		configFiles = append(configFiles,
			overrideFile("/etc/systemd/system/containerd.service.d/socks-proxy.conf", "0644", raw))
	}
	return configFiles, nil
}

// ovnEncapIPCommands is ovn_encap_ip_commands (flavor.rs:1560): the shell
// commands the provisioning-time OVS bootstrap and the systemd oneshot
// share.
const ovnEncapIPCommands = "mapfile -t oob_ipv4_addresses < <(\n" +
	"    ip -4 -o address show dev oob_net0 scope global |\n" +
	"        awk '{sub(/\\/.*/, \"\", $4); if (NF) print $4}'\n" +
	")\n" +
	"if (( ${#oob_ipv4_addresses[@]} != 1 )); then\n" +
	"    echo \"expected exactly one global IPv4 address on oob_net0; found ${#oob_ipv4_addresses[@]}\" >&2\n" +
	"    exit 1\n" +
	"fi\n" +
	"ovs-vsctl --timeout 15 set Open_vSwitch . \"external_ids:ovn-encap-ip=${oob_ipv4_addresses[0]}\"\n"

// defaultOvsDefaultsBase is get_default_ovs_defaults_base (flavor.rs:111).
const defaultOvsDefaultsBase = "_ovs-vsctl() {\n" +
	"ovs-vsctl --timeout 15 \"$@\"\n" +
	"}\n" +
	"# Remove default OVS configuration on the DPU and ensure no leftovers on the OVS kernel side\n" +
	"_ovs-vsctl --if-exists del-br ovsbr1\n" +
	"_ovs-vsctl --if-exists del-br ovsbr2\n" +
	"ovs-appctl --timeout 15 dpctl/del-dp system@ovs-system || true\n" +
	"_ovs-vsctl set Open_vSwitch . other_config:doca-init=true\n" +
	"_ovs-vsctl set Open_vSwitch . other_config:dpdk-max-memzones=50000\n" +
	"_ovs-vsctl set Open_vSwitch . other_config:hw-offload=true\n" +
	"_ovs-vsctl set Open_vSwitch . other_config:pmd-quiet-idle=true\n" +
	"_ovs-vsctl set Open_vSwitch . other_config:max-idle=20000\n" +
	"_ovs-vsctl set Open_vSwitch . other_config:max-revalidator=5000\n" +
	"_ovs-vsctl remove Open_vSwitch . other_config default-datapath-type || true\n" +
	"if systemctl list-unit-files openvswitch-switch.service &>/dev/null; then\n" +
	"systemctl restart openvswitch-switch\n" +
	"elif systemctl list-unit-files openvswitch.service &>/dev/null; then\n" +
	"systemctl restart openvswitch\n" +
	"fi\n" +
	"_ovs-vsctl --may-exist add-br br-sfc\n" +
	"_ovs-vsctl set bridge br-sfc datapath_type=netdev\n" +
	"_ovs-vsctl set bridge br-sfc fail_mode=secure\n" +
	"_ovs-vsctl --may-exist add-port br-sfc p0 -- set Interface p0 type=dpdk mtu_request=9216\n" +
	"_ovs-vsctl set Port p0 external_ids:dpf-type=physical\n" +
	"_ovs-vsctl --if-exists del-br br-hbn\n" +
	"_ovs-vsctl --may-exist add-br br-hbn\n" +
	"_ovs-vsctl set bridge br-hbn datapath_type=netdev\n" +
	"_ovs-vsctl set bridge br-hbn fail_mode=secure\n"

// emsignG3Distrust is the text append_emsign_g3_distrust (flavor.rs:261)
// appends.
const emsignG3Distrust = "# Distrust emSign ECC Root CA - G3 (CVE-2026-111943) in the DPU OS trust store.\n" +
	"if grep -qx 'mozilla/emSign_ECC_Root_CA_-_G3.crt' /etc/ca-certificates.conf 2>/dev/null; then\n" +
	"    (sed -i 's|^mozilla/emSign_ECC_Root_CA_-_G3\\.crt$|!&|' /etc/ca-certificates.conf &&\n" +
	"        update-ca-certificates) || echo 'failed to distrust emSign ECC Root CA - G3' >&2\n" +
	"fi\n"

// getDefaultOvsDefaults is get_default_ovs_defaults_with_topology
// (flavor.rs:201) without a topology and without service-VPC slots: the BF3
// base, the emSign distrust and append_ovn_encap_ip_bootstrap
// (flavor.rs:274).
func getDefaultOvsDefaults() string {
	return defaultOvsDefaultsBase +
		emsignG3Distrust +
		"# Configure the per-DPU OVN encapsulation address during OVS provisioning.\n" +
		"(\n" +
		ovnEncapIPCommands +
		") || true\n"
}

// gb200B3240V1Parameters is GB200_B3240_V1_PARAMETERS
// (libmlx-model/src/nvconfig.rs:28), DpuNvConfigProfile::Gb200B3240V1's
// assignments.
var gb200B3240V1Parameters = []string{
	"PF_NUM_PF_MSIX_VALID=1",
	"PER_PF_NUM_SF=1",
	"NUM_PF_MSIX_VALID=0",
	"PF_BAR2_ENABLE=0",
	"LINK_TYPE_P1=2",
	"LINK_TYPE_P2=2",
	"OFF_BOARD_SERIALIZER=1",
	"PCI_BUS00_HIERARCHY_TYPE=1",
	"PCI_BUS00_SPEED=5",
	"PCI_BUS00_WIDTH=5",
	"PCI_BUS10_HIERARCHY_TYPE=1",
	"PCI_BUS10_SPEED=4",
	"PCI_BUS10_WIDTH=3",
	"PCI_BUS12_HIERARCHY_TYPE=1",
	"PCI_BUS12_SPEED=4",
	"PCI_BUS12_WIDTH=3",
	"PCI_BUS14_HIERARCHY_TYPE=1",
	"PCI_BUS14_SPEED=4",
	"PCI_BUS14_WIDTH=3",
	"PCI_BUS16_HIERARCHY_TYPE=1",
	"PCI_BUS16_SPEED=4",
	"PCI_BUS16_WIDTH=3",
	"PF_TOTAL_SF=128",
	"PF_SF_BAR_SIZE=10",
	"PF_NUM_PF_MSIX=228",
	"LAG_RESOURCE_ALLOCATION=1",
	"PCI_SWITCH0_UPSTREAM_PORT_BUS=0",
	"PCI_SWITCH0_UPSTREAM_PORT_PEX=0",
}

// nvconfigParameterName is nvconfig_parameter_name (flavor.rs:1906).
func nvconfigParameterName(parameter string) string {
	name, _, _ := strings.Cut(parameter, "=")
	return name
}

// getBf3Nvconfig is get_bf3_nvconfig (flavor.rs:1838). GB200 replaces the
// validated SF capacity with its platform-fixed PF_TOTAL_SF=128 and appends
// the assignments of its profile that the BF3 base does not already set.
func getBf3Nvconfig(numOfVfs, pfTotalSf uint32, deploymentType DeploymentType, enableDelayHostInit, enablePciSwitchEmulation bool) initFlavorNvconfig {
	if deploymentType == DeploymentBf3Gb200 {
		pfTotalSf = gb200B3240V1PfTotalSf
	}
	parameters := []string{
		"PF_BAR2_ENABLE=0",
		"PER_PF_NUM_SF=1",
		fmt.Sprintf("PF_TOTAL_SF=%d", pfTotalSf),
		"PF_SF_BAR_SIZE=10",
		"NUM_PF_MSIX_VALID=0",
		"PF_NUM_PF_MSIX_VALID=1",
		"PF_NUM_PF_MSIX=228",
		"INTERNAL_CPU_MODEL=1",
		"INTERNAL_CPU_OFFLOAD_ENGINE=0",
		"SRIOV_EN=1",
		"LAG_RESOURCE_ALLOCATION=1",
		fmt.Sprintf("NUM_OF_VFS=%d", numOfVfs),
		"HIDE_PORT2_PF=True",
		"NUM_OF_PF=1",
		"LINK_TYPE_P1=ETH",
		"LINK_TYPE_P2=ETH",
	}
	if enableDelayHostInit {
		parameters = append(parameters, delayHostOsInitParameter)
	}
	if enablePciSwitchEmulation {
		parameters = append(parameters, "PCI_SWITCH_EMULATION_ENABLE=1")
	}
	if deploymentType == DeploymentBf3Gb200 {
		configured := map[string]bool{}
		for _, parameter := range parameters {
			configured[nvconfigParameterName(parameter)] = true
		}
		for _, parameter := range gb200B3240V1Parameters {
			// The two PCI_SWITCH0 assignments only restate firmware
			// defaults.
			if configured[nvconfigParameterName(parameter)] ||
				parameter == "PCI_SWITCH0_UPSTREAM_PORT_BUS=0" ||
				parameter == "PCI_SWITCH0_UPSTREAM_PORT_PEX=0" {
				continue
			}
			parameters = append(parameters, parameter)
		}
	}
	// DPF accepts no wildcard but "*" (DpuFlavorNvconfigDevice::KopiumVariant0).
	return initFlavorNvconfig{Device: "*", Parameters: parameters}
}

// legacyDhcpACLRules is dhcp_acl_rules(None) (flavor.rs:1953): the DHCP
// broadcast drops of an inventory-free flavor, for the host PF and VF0
// through VF15.
func legacyDhcpACLRules() string {
	var rules strings.Builder
	rules.WriteString("[iptables]\n")
	appendRule := func(interfaceName string) {
		rules.WriteString("-t filter -A FORWARD -p udp -d 255.255.255.255 " +
			"--dport 67 -m physdev --physdev-in " + interfaceName + " " +
			"-m comment --comment 'offload:0' -j DROP\n")
	}
	appendRule("pf0hpf_if")
	for vfID := 0; vfID <= 15; vfID++ {
		appendRule(fmt.Sprintf("pf0vf%d_if", vfID))
	}
	return rules.String()
}
