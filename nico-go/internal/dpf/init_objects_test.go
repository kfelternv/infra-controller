package dpf

// The expected values in this file are those of the Rust tests named above
// each test, in crates/dpf/src/sdk.rs, crates/dpf/src/flavor.rs and
// crates/api-core/src/cfg/file.rs.

import (
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

// initInterfaceCounts is the Rust test helper interface_counts (sdk.rs):
// VFs, interfaces, and HBN, DHCP and FMDS endpoints.
func initInterfaceCounts(interfaces []initDpuInterface) [5]int {
	var counts [5]int
	counts[1] = len(interfaces)
	for _, iface := range interfaces {
		if iface.ifaceType == initInterfaceVf {
			counts[0]++
		}
		for _, chain := range iface.chained {
			switch chain.service {
			case "doca-hbn":
				counts[2]++
			case "carbide-dhcp-server":
				counts[3]++
			case "carbide-fmds":
				counts[4]++
			}
		}
	}
	return counts
}

// Rust: effective_static_inventory_follows_provisioned_vf_count.
func TestInitEffectiveInventoryFollowsProvisionedVfCount(t *testing.T) {
	for numOfVfs, want := range map[uint32][5]int{
		0:   {0, 4, 4, 1, 1},
		16:  {14, 18, 18, 9, 1},
		126: {14, 18, 18, 9, 1},
	} {
		if got := initInterfaceCounts(buildEffectiveDpuInterfaces(numOfVfs)); got != want {
			t.Errorf("num_of_vfs %d: counts %v, want %v", numOfVfs, got, want)
		}
	}
}

// Rust: default_platform_inventory_matches_host_pf_exposure, for the two
// BF3 deployment types: no pf1hpf interface and no pf1hpf service chain,
// but p1 stays.
func TestInitBf3InventoryHidesPf1HostRepresentor(t *testing.T) {
	interfaces := buildDeploymentDpuInterfaces(16)
	names := map[string]bool{}
	for _, iface := range interfaces {
		names[iface.name] = true
	}
	if names["pf1hpf"] || !names["p1"] {
		t.Fatalf("BF3 inventory %v: want p1 and no pf1hpf", names)
	}
	for _, deploymentType := range []DeploymentType{DeploymentBf3, DeploymentBf3Gb200} {
		deployment := buildDeployment(
			[]initServiceDefinition{{name: "doca-hbn", helmRepoURL: "repo", helmChart: "chart", helmVersion: "1"}},
			"deployment", "bfb", "flavor", "ns", interfaces, map[string]string{}, deploymentType)
		switches := deployment["spec"].(map[string]any)["serviceChains"].(map[string]any)["switches"].([]any)
		for _, entry := range switches {
			for _, port := range entry.(map[string]any)["ports"].([]any) {
				if iface, ok := port.(map[string]any)["serviceInterface"].(map[string]any); ok &&
					iface["matchLabels"].(map[string]any)["interface"] == "pf1hpf" {
					t.Errorf("%s: a switch selects pf1hpf", deploymentType)
				}
				if service, ok := port.(map[string]any)["service"].(map[string]any); ok && service["interface"] == "pf1hpf_if" {
					t.Errorf("%s: a switch chains pf1hpf_if", deploymentType)
				}
			}
		}
	}
}

// Rust: legacy_pf_total_sf_rejects_endpoint_overcommit. The 18-interface
// effective inventory has 28 endpoints; the default reserve is 30.
func TestInitLegacyPfTotalSfRejectsEndpointOvercommit(t *testing.T) {
	interfaces := buildEffectiveDpuInterfaces(16)
	total, err := calculatePfTotalSf(interfaces, 30, 2)
	if err != nil || total != 30 {
		t.Errorf("additional 2: total %d, err %v; want 30", total, err)
	}
	_, err = calculatePfTotalSf(interfaces, 30, 3)
	want := "configuration error: configured DPF managed SFs (31) exceed the legacy dpf.pf_total_sf_reserved pool (30)"
	if err == nil || err.Error() != want {
		t.Errorf("additional 3: err %v, want %s", err, want)
	}
}

// Rust: topology_rejects_more_than_thirty_two_hbn_interfaces, with a
// hand-built inventory in place of an intercept topology.
func TestInitRejectsMoreThanThirtyTwoHbnInterfaces(t *testing.T) {
	var interfaces []initDpuInterface
	for i := 0; i < 33; i++ {
		interfaces = append(interfaces, initDpuInterface{name: "x", chained: []initChain{{"doca-hbn", "x_if"}}})
	}
	_, err := calculatePfTotalSf(interfaces, 1000, 0)
	want := "configuration error: configured DPF topology requires 33 HBN interfaces, exceeding the supported maximum of 32"
	if err == nil || err.Error() != want {
		t.Errorf("err %v, want %s", err, want)
	}
}

// Rust: service_interface_suffixes_cover_all_deployment_types,
// service_cr_names_suffix_only_non_bf3 and
// deployment_type_controls_cr_suffix_and_astra_enablement.
func TestInitCRSuffixesByDeploymentType(t *testing.T) {
	for _, row := range []struct {
		deploymentType             DeploymentType
		serviceSuffix, ifaceSuffix string
		serviceCR                  string
	}{
		{DeploymentBf3, "", "bf3", "doca-hbn"},
		{DeploymentBf3Gb200, "bf3gb200", "bf3gb200", "doca-hbn-bf3gb200"},
		{DeploymentBf4Generic, "bf4generic", "bf4", "doca-hbn-bf4generic"},
		{DeploymentBf4Astra, "bf4astra", "astra", "doca-hbn-bf4astra"},
	} {
		if got := deploymentCRSuffix(row.deploymentType); got != row.serviceSuffix {
			t.Errorf("%s: deployment CR suffix %q, want %q", row.deploymentType, got, row.serviceSuffix)
		}
		if got := serviceInterfaceCRSuffix(row.deploymentType); got != row.ifaceSuffix {
			t.Errorf("%s: service interface CR suffix %q, want %q", row.deploymentType, got, row.ifaceSuffix)
		}
		if got := serviceCRName("doca-hbn", deploymentCRSuffix(row.deploymentType)); got != row.serviceCR {
			t.Errorf("%s: service CR name %q, want %q", row.deploymentType, got, row.serviceCR)
		}
	}
}

// Rust: default_nvconfig_shape.
func TestInitDefaultNvconfigShape(t *testing.T) {
	nvconfig := getBf3Nvconfig(16, 30, DeploymentBf3, false, false)
	if nvconfig.Device != "*" || len(nvconfig.Parameters) != 16 {
		t.Fatalf("device %q with %d parameters, want * with 16", nvconfig.Device, len(nvconfig.Parameters))
	}
	for _, want := range []string{"SRIOV_EN=1", "NUM_OF_VFS=16", "PF_TOTAL_SF=30"} {
		found := false
		for _, parameter := range nvconfig.Parameters {
			found = found || parameter == want
		}
		if !found {
			t.Errorf("nvconfig lacks %s", want)
		}
	}
}

// Rust: gb200_bf3_nvconfig_appends_the_bounded_profile_in_order.
func TestInitGb200NvconfigAppendsTheBoundedProfileInOrder(t *testing.T) {
	bf3 := getBf3Nvconfig(16, 30, DeploymentBf3, true, false).Parameters
	gb200 := getBf3Nvconfig(16, 30, DeploymentBf3Gb200, true, false).Parameters
	if len(bf3) != 17 || len(gb200) != 33 {
		t.Fatalf("%d BF3 and %d GB200 parameters, want 17 and 33", len(bf3), len(gb200))
	}
	for i, parameter := range bf3 {
		want := parameter
		if parameter == "PF_TOTAL_SF=30" {
			want = "PF_TOTAL_SF=128"
		}
		if gb200[i] != want {
			t.Errorf("GB200 parameter %d is %q, want %q", i, gb200[i], want)
		}
	}
	wantTail := []string{
		"OFF_BOARD_SERIALIZER=1",
		"PCI_BUS00_HIERARCHY_TYPE=1", "PCI_BUS00_SPEED=5", "PCI_BUS00_WIDTH=5",
		"PCI_BUS10_HIERARCHY_TYPE=1", "PCI_BUS10_SPEED=4", "PCI_BUS10_WIDTH=3",
		"PCI_BUS12_HIERARCHY_TYPE=1", "PCI_BUS12_SPEED=4", "PCI_BUS12_WIDTH=3",
		"PCI_BUS14_HIERARCHY_TYPE=1", "PCI_BUS14_SPEED=4", "PCI_BUS14_WIDTH=3",
		"PCI_BUS16_HIERARCHY_TYPE=1", "PCI_BUS16_SPEED=4", "PCI_BUS16_WIDTH=3",
	}
	if !reflect.DeepEqual(gb200[17:], wantTail) {
		t.Errorf("GB200 tail %v, want %v", gb200[17:], wantTail)
	}
}

func initTestFlavor(t *testing.T, proxy *InitProxyDetails) *initFlavor {
	t.Helper()
	flavor, err := defaultFlavorWithTopology(initFlavorInputs{
		namespace: "ns", proxy: proxy, deploymentType: DeploymentBf3, numOfVfs: 16, pfTotalSf: 30,
	})
	if err != nil {
		t.Fatalf("defaultFlavorWithTopology: %v", err)
	}
	return flavor
}

func initTestProxy(httpsProxy string, noProxy ...string) *InitProxyDetails {
	return &InitProxyDetails{HTTPSProxy: &httpsProxy, NoProxy: noProxy}
}

// Rust: config_file_count_depends_on_proxy, base_config_file_paths_are_present,
// lldp_config_file_contents_are_fixed, default_flavor_metadata_name_is_always_none
// and default_flavor_namespace_is_passed_through.
func TestInitFlavorConfigFiles(t *testing.T) {
	flavor := initTestFlavor(t, nil)
	if flavor.Metadata.Name != "" || flavor.Metadata.Namespace != "ns" {
		t.Errorf("metadata %+v, want no name and namespace ns", flavor.Metadata)
	}
	if got := len(flavor.Spec.ConfigFiles); got != 11 {
		t.Errorf("%d config files without a proxy, want 11", got)
	}
	for _, proxy := range []*InitProxyDetails{
		initTestProxy("http://proxy:3128"),
		initTestProxy("http://proxy:3128", "10.0.0.0/8", "localhost"),
	} {
		if got := len(initTestFlavor(t, proxy).Spec.ConfigFiles); got != 12 {
			t.Errorf("%d config files with a proxy, want 12", got)
		}
	}
	raw := map[string]string{}
	for _, file := range flavor.Spec.ConfigFiles {
		if file.Raw == nil || file.Operation != "override" {
			t.Errorf("%s: operation %q, raw %v", file.Path, file.Operation, file.Raw)
			continue
		}
		raw[file.Path] = *file.Raw
	}
	for _, path := range []string{
		"/var/lib/hbn/etc/supervisor/conf.d/acltool.conf",
		"/var/lib/hbn/etc/cumulus/acl/policy.d/10-dhcp.rules",
		"/etc/lldpd.d/lldp-interfaces.conf",
		"/etc/default/lldpd",
		"/etc/mellanox/mlnx-bf.conf",
		"/etc/mellanox/mlnx-ovs.conf",
		"/etc/mellanox/mlnx-sf.conf",
	} {
		if _, ok := raw[path]; !ok {
			t.Errorf("no config file %s", path)
		}
	}
	if got := raw["/etc/lldpd.d/lldp-interfaces.conf"]; got != "configure system interface pattern *\n" {
		t.Errorf("lldp-interfaces.conf = %q", got)
	}
	if got := raw["/etc/default/lldpd"]; got != "DAEMON_ARGS=\"-M 1\"\n" {
		t.Errorf("/etc/default/lldpd = %q", got)
	}
	// Rust: ovn_encap_oneshot_has_required_systemd_ordering.
	unit := raw["/etc/systemd/system/nico-ovn-encap-ip.service"]
	for _, want := range []string{
		"After=network-online.target openvswitch-switch.service openvswitch.service",
		"ExecStart=/usr/local/sbin/nico-configure-ovn-encap-ip",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("the OVN unit lacks %q", want)
		}
	}
	if want := []initFlavorSystemdService{{Name: "nico-ovn-encap-ip.service", Operation: "EnableAndStart"}}; !reflect.DeepEqual(flavor.Spec.SystemdServices, want) {
		t.Errorf("systemdServices %v, want %v", flavor.Spec.SystemdServices, want)
	}
}

// Rust: dhcp_acl_rules_shape.
func TestInitDhcpACLRulesShape(t *testing.T) {
	rules := legacyDhcpACLRules()
	if !strings.HasPrefix(rules, "[iptables]\n") {
		t.Errorf("rules do not start with the iptables header")
	}
	for _, want := range []string{"--physdev-in pf0hpf_if ", "--physdev-in pf0vf0_if ", "--physdev-in pf0vf15_if "} {
		if !strings.Contains(rules, want) {
			t.Errorf("rules lack %q", want)
		}
	}
	if strings.Contains(rules, "pf0vf16_if") {
		t.Errorf("rules run over to vf16")
	}
	if got := strings.Count(rules, "\n"); got != 18 {
		t.Errorf("%d lines, want 18", got)
	}
	if got := strings.Count(rules, "-d 255.255.255.255"); got != 17 {
		t.Errorf("%d broadcast drops, want 17", got)
	}
}

// Rust: ovs_defaults_contains_key_lines and
// ovs_bootstrap_ends_with_ovn_encap_ip_configuration.
func TestInitOvsBootstrap(t *testing.T) {
	script := getDefaultOvsDefaults()
	for _, want := range []string{
		"other_config:doca-init=true",
		"other_config:hw-offload=true",
		"add-br br-sfc",
		"datapath_type=netdev",
		"type=dpdk",
		"mtu_request=9216",
		"_ovs-vsctl --if-exists del-br br-hbn\n_ovs-vsctl --may-exist add-br br-hbn",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("the OVS bootstrap lacks %q", want)
		}
	}
	if !strings.HasSuffix(script, "(\n"+ovnEncapIPCommands+") || true\n") {
		t.Errorf("the OVS bootstrap does not end with the best-effort OVN encapsulation block")
	}
}

// Rust: ovn_encap_script_requires_one_global_ipv4_address. It runs the
// installed script under bash with stand-ins for ip and ovs-vsctl.
func TestInitOvnEncapScriptRequiresOneGlobalIPv4Address(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not installed")
	}
	var raw string
	for _, file := range initTestFlavor(t, nil).Spec.ConfigFiles {
		if file.Path == "/usr/local/sbin/nico-configure-ovn-encap-ip" {
			raw = *file.Raw
			if file.Permissions != "0755" {
				t.Errorf("the script's permissions are %q, want 0755", file.Permissions)
			}
		}
	}
	for _, scenario := range []struct {
		addresses  []string
		succeeds   bool
		wantOutput string
	}{
		{nil, false, ""},
		{[]string{"10.0.0.4"}, true, "--timeout 15 set Open_vSwitch . external_ids:ovn-encap-ip=10.0.0.4\n"},
		{[]string{"10.0.0.4", "10.0.0.5"}, false, ""},
	} {
		var lines []string
		for i, address := range scenario.addresses {
			lines = append(lines, string(rune('1'+i))+": oob_net0 inet "+address+"/24 brd 10.0.0.255 scope global oob_net0")
		}
		script := "ip() { printf '%b' '" + strings.Join(lines, `\n`) + "'; }\n" +
			"ovs-vsctl() { printf '%s\\n' \"$*\"; }\n" + raw
		output, err := exec.Command(bash, "-c", script).Output()
		if (err == nil) != scenario.succeeds || string(output) != scenario.wantOutput {
			t.Errorf("addresses %v: err %v, output %q; want success %t, output %q",
				scenario.addresses, err, output, scenario.succeeds, scenario.wantOutput)
		}
	}
}

// Rust: proxy_raw_contains_expected_tokens, proxy_raw_no_proxy_handling,
// proxy_raw_omits_no_proxy_when_effectively_empty and proxy_file_fields_are_fixed.
func TestInitProxyConfigFile(t *testing.T) {
	proxyRaw := func(httpsProxy string, noProxy ...string) string {
		t.Helper()
		files := initTestFlavor(t, initTestProxy(httpsProxy, noProxy...)).Spec.ConfigFiles
		file := files[len(files)-1]
		if file.Path != "/etc/systemd/system/containerd.service.d/socks-proxy.conf" ||
			file.Operation != "override" || file.Permissions != "0644" {
			t.Fatalf("proxy file %+v", file)
		}
		return *file.Raw
	}
	for _, row := range []struct {
		raw    string
		tokens []string
	}{
		{proxyRaw("http://proxy.example.com:3128"),
			[]string{"[Service]", "HTTPS_PROXY=http://proxy.example.com:3128", "https_proxy=http://proxy.example.com:3128"}},
		{proxyRaw("http://proxy:3128", "localhost", "10.0.0.0/8", "10.0.0.0/8"),
			[]string{"NO_PROXY=10.0.0.0/8,localhost", "no_proxy=10.0.0.0/8,localhost"}},
		{proxyRaw("http://proxy:3128", "10.0.0.0/8"), []string{"NO_PROXY=10.0.0.0/8", "no_proxy=10.0.0.0/8"}},
		{proxyRaw("http://proxy:3128", "  localhost  ", " 10.0.0.0/8 "), []string{"NO_PROXY=10.0.0.0/8,localhost"}},
	} {
		for _, token := range row.tokens {
			if !strings.Contains(row.raw, token) {
				t.Errorf("proxy file %q lacks %q", row.raw, token)
			}
		}
	}
	for _, raw := range []string{proxyRaw("http://proxy:3128"), proxyRaw("http://proxy:3128", "", "   ", "\t")} {
		if strings.Contains(raw, "NO_PROXY") || strings.Contains(raw, "no_proxy") {
			t.Errorf("proxy file %q has NO_PROXY lines for an effectively empty list", raw)
		}
	}
}

// Rust: validate_proxy_string_accepts_and_rejects,
// validate_proxy_string_error_names_the_field and
// default_flavor_accepts_or_rejects_proxy.
func TestInitProxyStringValidation(t *testing.T) {
	for _, ok := range []string{
		"http://proxy.corp.example.com:3128", "", "10.0.0.0/8", "localhost", ".svc.cluster.local",
		"host~name", "has space", "~",
	} {
		if err := validateProxyString(ok, "field"); err != nil {
			t.Errorf("%q rejected: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"http://proxy:3128/\"evil", "http://proxy:3128\nEvil: injected", "http://proxy:3128\rinjected",
		"http://proxy:3128\tx", "10.0.0.0/8\x00bad", "10.0.0.0/8\x01bad", "x\x1fy", "x\x7fy",
	} {
		if err := validateProxyString(bad, "field"); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	_, err := defaultFlavorWithTopology(initFlavorInputs{
		namespace: "ns", proxy: initTestProxy("http://proxy:3128", "bad\"entry"), deploymentType: DeploymentBf3,
	})
	want := "configuration error: proxy no_proxy entry contains characters that are not allowed in a systemd " +
		"Environment= value (quotes, newlines, or control characters)"
	if err == nil || err.Error() != want {
		t.Errorf("err %v, want %s", err, want)
	}
}

// Rust: unique_name_has_expected_format, unique_name_equality_across_specs,
// unique_name_prefix_changes_the_output and
// extra_bfcfg_parameters_change_the_flavor_name.
func TestInitFlavorUniqueName(t *testing.T) {
	name := func(prefix string, extra ...string) string {
		t.Helper()
		flavor, err := defaultFlavorWithTopology(initFlavorInputs{
			namespace: "ns", deploymentType: DeploymentBf3, numOfVfs: 16, pfTotalSf: 30, extraBfcfgParameters: extra,
		})
		if err != nil {
			t.Fatal(err)
		}
		unique, err := flavor.uniqueName(prefix)
		if err != nil {
			t.Fatal(err)
		}
		return unique
	}
	base := name("carbide-dpu-flavor")
	if match := initFlavorNamePattern.FindStringSubmatch(base); match == nil || match[1] != "carbide-dpu-flavor" {
		t.Errorf("name %q is not carbide-dpu-flavor-<16 hex digits>", base)
	}
	if again := name("carbide-dpu-flavor"); again != base {
		t.Errorf("equal specs hash to %q and %q", base, again)
	}
	if other := name("other"); strings.TrimPrefix(other, "other-") != strings.TrimPrefix(base, "carbide-dpu-flavor-") {
		t.Errorf("the prefix changed the hash: %q and %q", base, other)
	}
	if changed := name("carbide-dpu-flavor", "X=1"); changed == base {
		t.Errorf("an extra bf.cfg parameter did not change the flavor name")
	}
}

// Rust: default_flavor_spec_invariants, with the values of
// default_flavor_with_topology (flavor.rs:1224) and get_default_grub
// (flavor.rs:1292) written out.
func TestInitFlavorSpecInvariants(t *testing.T) {
	spec := initTestFlavor(t, nil).Spec
	if len(spec.Nvconfig) != 1 || spec.Ovs == nil || spec.Ovs.RawConfigScript == "" {
		t.Errorf("want exactly one nvconfig entry and an OVS raw config script")
	}
	if spec.DpuMode != "zero-trust" {
		t.Errorf("dpuMode %q, want zero-trust", spec.DpuMode)
	}
	if want := []string{"UPDATE_ATF_UEFI=yes", "UPDATE_DPU_OS=yes", "WITH_NIC_FW_UPDATE=yes"}; !reflect.DeepEqual(spec.BfcfgParameters, want) {
		t.Errorf("bfcfgParameters %v, want %v", spec.BfcfgParameters, want)
	}
	if spec.ServiceReadiness != nil {
		t.Errorf("serviceReadiness is set without enable_delay_host_init")
	}
	if want := []string{
		"console=hvc0", "console=ttyAMA0", "earlycon=pl011,0x13010000", "fixrttc", "net.ifnames=0",
		"biosdevname=0", "iommu.passthrough=1", "cgroup_no_v1=net_prio,net_cls", "hugepagesz=2048kB", "hugepages=3072",
	}; !reflect.DeepEqual(spec.Grub.KernelParameters, want) {
		t.Errorf("kernel parameters %v, want %v", spec.Grub.KernelParameters, want)
	}
}

// Rust: gb200_bf3_deployment_derives_distinct_identifiers and
// gb200_bf3_derived_identifiers_stay_within_kubernetes_limits
// (cfg/file.rs).
func TestInitGb200DerivedIdentifiers(t *testing.T) {
	gb200 := initDeployment{
		flavorName: "site-bf3-flavor", deploymentName: "site-bf3-deploy", nodeLabelKey: "carbide.nvidia.com/site-bf3",
	}.bf3Gb200()
	if gb200.flavorName != "site-bf3-flavor-gb200" || gb200.deploymentName != "site-bf3-deploy-g" ||
		gb200.nodeLabelKey != "carbide.nvidia.com/site-bf3-gb200" {
		t.Errorf("derived %q, %q, %q", gb200.flavorName, gb200.deploymentName, gb200.nodeLabelKey)
	}

	// Identifiers at their limits: 253-17 flavor bytes, 20 deployment
	// bytes, a 63-byte label name.
	bf3 := initDeployment{
		flavorName:     strings.Repeat("f", 253-17),
		deploymentName: strings.Repeat("d", 20),
		nodeLabelKey:   "carbide.nvidia.com/" + strings.Repeat("n", 63),
	}
	gb200 = bf3.bf3Gb200()
	labelName := gb200.nodeLabelKey[strings.LastIndex(gb200.nodeLabelKey, "/")+1:]
	if len(gb200.deploymentName) != 20 || len(gb200.flavorName)+17 != 253 || len(labelName) != 63 {
		t.Errorf("derived lengths %d, %d, %d; want 20, 236, 63", len(gb200.deploymentName), len(gb200.flavorName), len(labelName))
	}
	if !isValidKubernetesLabelKey(gb200.nodeLabelKey) {
		t.Errorf("derived label key %q is not a valid label key", gb200.nodeLabelKey)
	}
	if err := validateUniqueIdentifiers(bf3); err != nil {
		t.Errorf("validateUniqueIdentifiers: %v", err)
	}
}

// Rust: build_deployment_type_labels (setup.rs:1476) for a site without a
// BF4 deployment, and CarbideDPFLabeler's node label key.
func TestInitBuildDeploymentTypeLabelsDefault(t *testing.T) {
	cfg := DefaultInitSiteConfig()
	want := map[DeploymentType]map[string]string{
		DeploymentBf3: {
			"feature.node.kubernetes.io/dpu-enabled": "true",
			"carbide.nvidia.com/controlled.node.v2":  "true",
		},
		DeploymentBf3Gb200: {
			"feature.node.kubernetes.io/dpu-enabled":      "true",
			"carbide.nvidia.com/controlled.node.v2-gb200": "true",
		},
	}
	if got := BuildDeploymentTypeLabels(cfg); !reflect.DeepEqual(got, want) {
		t.Errorf("labels %v, want %v", got, want)
	}
	if got := cfg.Bf3NodeLabelKey(); got != "carbide.nvidia.com/controlled.node.v2" {
		t.Errorf("BF3 node label key %q", got)
	}
}
