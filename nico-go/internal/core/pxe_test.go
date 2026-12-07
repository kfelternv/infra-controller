package core

import (
	"context"
	"strings"
	"testing"

	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// GetPxeInstructions tests. They use 10.82.0.0/16 and MACs 0A:82:xx.

func pxeGet(s *Server, arch pb.MachineArchitecture, clientIP string, product *string) (*pb.PxeInstructions, error) {
	return s.GetPxeInstructions(context.Background(), &pb.PxeInstructionRequest{Arch: arch, ClientIp: &clientIP, Product: product})
}

func pxeScript(t *testing.T, s *Server, arch pb.MachineArchitecture, clientIP string, product *string) string {
	t.Helper()
	out, err := pxeGet(s, arch, clientIP, product)
	if err != nil {
		t.Fatalf("GetPxeInstructions(%s, %s): %v", arch, clientIP, err)
	}
	return out.PxeScript
}

func pxeTestExec(t *testing.T, s *Server, query string, args ...any) {
	t.Helper()
	if _, err := s.db.ExecContext(context.Background(), query, args...); err != nil {
		t.Fatal(err)
	}
}

// pxeTestInterface inserts an interface with one address. machineID "" leaves
// it unassociated.
func pxeTestInterface(t *testing.T, s *Server, seg dhcpTestSegment, macAddr, ip, machineID string) string {
	t.Helper()
	var machine any
	association := "None"
	if machineID != "" {
		machine, association = machineID, "Machine"
	}
	var id string
	if err := s.db.QueryRowContext(context.Background(),
		`INSERT INTO machine_interfaces (segment_id, mac_address, hostname, domain_id, primary_interface, machine_id, association_type)
		 VALUES ($1, $2::macaddr, $3, $4, true, $5, $6::association_type) RETURNING id`,
		seg.ID, macAddr, strings.ReplaceAll(ip, ".", "-"), seg.DomainID, machine, association).Scan(&id); err != nil {
		t.Fatal(err)
	}
	pxeTestExec(t, s, `INSERT INTO machine_interface_addresses (interface_id, address) VALUES ($1, $2::inet)`, id, ip)
	return id
}

func pxeTestSetState(t *testing.T, s *Server, machineID, state string) {
	t.Helper()
	pxeTestExec(t, s, `UPDATE machines SET controller_state = $2::jsonb WHERE id = $1`, machineID, state)
}

const pxeTestScoutPrefix = "set nico-service-url [pxe_url]\n" +
	"isset ${nico-discovered-pxe-url} && set nico-service-url ${nico-discovered-pxe-url} ||\n"

func pxeTestScout(arch, macAddr, console, interfaceID string) string {
	return pxeTestScoutPrefix + "\nkernel ${base-url}/internal/" + arch + "/scout.efi mac=" + macAddr +
		" console=tty0 console=" + console + ",115200 pci=realloc=off iommu=off cli_cmd=auto-detect machine_id=" + interfaceID +
		" server_uri=[api_url] pxe_uri=${nico-service-url} ds=nocloud;s=${scout-cloudinit-url} ||\nboot ||\n"
}

func pxeTestDpuScript(interfaceID string) string {
	return "\nkernel ${base-url}/internal/aarch64/carbide.efi initrd=initrd.img console=tty0 console=ttyS0,115200 " +
		"console=ttyAMA0 console=hvc0 ip=dhcp cli_cmd=auto-detect bfnet=oob_net0:dhcp bfks=${dpu-cloudinit-url}/user-data " +
		"machine_id=" + interfaceID + " server_uri=[api_url] pxe_uri=[pxe_url] ||\n" +
		"imgfetch --name initrd.img ${base-url}/internal/aarch64/carbide.root ||\nboot ||\n"
}

const pxeTestExitNotice = "echo This state assumes an OS is provisioned and will exit into the OS in 5 seconds. " +
	"To re-run iPXE instructions and OS installation, trigger a reboot request with flag " +
	"rebootWithCustomIpxe/boot_with_custom_ipxe set. ||\nsleep 5 ||\n"

func pxeTestHeader(machineID, interfaceID, state string) string {
	return "\necho Machine ID: " + machineID + "\necho Interface ID: " + interfaceID + "\necho Current state: " + state + "\n"
}

func pxeTestError(machineID, interfaceID, state string) string {
	return pxeTestHeader(machineID, interfaceID, state) +
		"echo Could not continue boot due to invalid state ||\nsleep 5 ||\nifclose ||\nexit ||\n"
}

func pxeTestExit(machineID, interfaceID, state string) string {
	return pxeTestHeader(machineID, interfaceID, state) + pxeTestExitNotice + "ifclose ||\nexit ||\n"
}

func pxeTestExitDpu(machineID, interfaceID, state string) string {
	return pxeTestHeader(machineID, interfaceID, state) + pxeTestExitNotice +
		"sanboot --no-describe --drive 0x80 ||\nsanboot --no-describe --drive 0x81 ||\nifclose ||\nexit ||\n"
}

func pxeWant(t *testing.T, what, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s:\n got %q\nwant %q", what, got, want)
	}
}

func TestPxeRequestValidation(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()

	_, err := s.GetPxeInstructions(ctx, &pb.PxeInstructionRequest{Arch: 7, ClientIp: ptr("10.82.250.1")})
	wantStatus(t, err, codes.InvalidArgument, "argument is invalid: Unknown arch received.")

	_, err = s.GetPxeInstructions(ctx, &pb.PxeInstructionRequest{Arch: pb.MachineArchitecture_X86})
	wantStatus(t, err, codes.InvalidArgument, "argument client_ip is missing")

	_, err = pxeGet(s, pb.MachineArchitecture_X86, "10.82.250", nil)
	wantStatus(t, err, codes.InvalidArgument, "argument is invalid: Failed parsing client_ip '10.82.250': invalid IP address syntax")

	// An address nothing owns.
	_, err = pxeGet(s, pb.MachineArchitecture_X86, "10.82.250.1", nil)
	wantStatus(t, err, codes.NotFound, "Client not found: 10.82.250.1")
}

func TestPxeUnassociatedInterface(t *testing.T) {
	s := newTestServer(t)
	seg := newDhcpTestSegment(t, s, "pxetest-unassociated", "underlay", "10.82.1.0/24", "10.82.1.1", "dynamic")
	x86, arm := pb.MachineArchitecture_X86, pb.MachineArchitecture_ARM
	const unknown = "\necho this is an unknown host interface, not PXE booting ||\nsleep 5 ||\nifclose ||\nexit ||\n        "

	// No exploration report names the MAC.
	const macA = "0A:82:01:00:00:0A"
	idA := pxeTestInterface(t, s, seg, macA, "10.82.1.10", "")
	out, err := pxeGet(s, x86, "10.82.1.10", nil)
	if err != nil {
		t.Fatal(err)
	}
	pxeWant(t, "unknown interface", out.PxeScript, unknown)
	if out.ApiUrlOverride != nil || out.PxeUrlOverride != nil || out.StaticPxeUrlOverride != nil {
		t.Errorf("unexpected URL overrides: %v", out)
	}
	pxeWant(t, "unknown interface on ARM", pxeScript(t, s, arm, "10.82.1.10", ptr("Some Server")), unknown)

	// A BlueField product string boots the DPU image on ARM without a report,
	// and is ignored on X86.
	pxeWant(t, "bluefield product on ARM", pxeScript(t, s, arm, "10.82.1.10", ptr("NVIDIA BlueField-3 DPU")), pxeTestDpuScript(idA))
	pxeWant(t, "bluefield product on X86", pxeScript(t, s, x86, "10.82.1.10", ptr("BLUEFIELD")), unknown)

	// The MAC appears in a host endpoint's report.
	const macB = "0A:82:01:00:00:0B"
	idB := pxeTestInterface(t, s, seg, macB, "10.82.1.11", "")
	pxeTestExec(t, s, `INSERT INTO explored_endpoints (address, exploration_report, version) VALUES ('10.82.200.11', $1::jsonb, 'V1-T1666644937952268')`,
		`{"EndpointType":"Bmc","Systems":[{"Id":"System.Embedded.1","EthernetInterfaces":[{"MACAddress":"`+macB+`"}]}],"Managers":[],"Chassis":[]}`)
	pxeWant(t, "explored host on X86", pxeScript(t, s, x86, "10.82.1.11", nil), pxeTestScout("x86_64", macB, "ttyS0", idB))
	pxeWant(t, "explored host on ARM", pxeScript(t, s, arm, "10.82.1.11", nil), pxeTestScout("aarch64", macB, "ttyAMA0", idB))

	// The MAC appears in a DPU BMC's report (chassis network adapter ports).
	const macC = "0A:82:01:00:00:0C"
	idC := pxeTestInterface(t, s, seg, macC, "10.82.1.12", "")
	pxeTestExec(t, s, `INSERT INTO explored_endpoints (address, exploration_report, version) VALUES ('10.82.200.12', $1::jsonb, 'V1-T1666644937952268')`,
		`{"EndpointType":"Bmc","Systems":[{"Id":"Bluefield"}],"Managers":[],"Chassis":[{"Id":"Card1","NetworkAdapters":[{"Id":"a","PortMacAddresses":["`+macC+`"]}]}]}`)
	pxeWant(t, "explored DPU on ARM", pxeScript(t, s, arm, "10.82.1.12", nil), pxeTestDpuScript(idC))
	pxeWant(t, "explored DPU on X86", pxeScript(t, s, x86, "10.82.1.12", nil), pxeTestScout("x86_64", macC, "ttyS0", idC))
}

func TestPxeBootOverride(t *testing.T) {
	s := newTestServer(t)
	seg := newDhcpTestSegment(t, s, "pxetest-override", "underlay", "10.82.2.0/24", "10.82.2.1", "dynamic")
	id := pxeTestInterface(t, s, seg, "0A:82:02:00:00:01", "10.82.2.10", "")

	// A row without custom_pxe changes nothing.
	pxeTestExec(t, s, `INSERT INTO machine_boot_override (machine_interface_id, custom_user_data) VALUES ($1, 'user-data')`, id)
	if got := pxeScript(t, s, pb.MachineArchitecture_X86, "10.82.2.10", nil); !strings.Contains(got, "unknown host interface") {
		t.Errorf("override without custom_pxe: %q", got)
	}
	pxeTestExec(t, s, `UPDATE machine_boot_override SET custom_pxe = $2 WHERE machine_interface_id = $1`, id, "#!ipxe\nchain http://x/custom\n")
	pxeWant(t, "custom_pxe", pxeScript(t, s, pb.MachineArchitecture_X86, "10.82.2.10", nil), "#!ipxe\nchain http://x/custom\n")
}

func TestPxeHostStates(t *testing.T) {
	s := newTestServer(t)
	seg := newDhcpTestSegment(t, s, "pxetest-host", "admin", "10.82.3.0/24", "10.82.3.1", "dynamic")
	const macAddr = "0A:82:03:00:00:01"
	host := dhcpTestMachineID('h', "pxehoststates")
	dhcpTestInsertMachine(t, s, host)
	id := pxeTestInterface(t, s, seg, macAddr, "10.82.3.10", host)
	x86, arm := pb.MachineArchitecture_X86, pb.MachineArchitecture_ARM
	scout := pxeTestScout("x86_64", macAddr, "ttyS0", id)
	errorScript := func(state string) string { return pxeTestError(host, id, state) }

	for _, c := range []struct {
		state string
		want  string
	}{
		// The row default: a machine nothing has moved yet.
		{`{"state": "created"}`, errorScript("Created")},
		{`{"state": "ready"}`, scout},
		{`{"state": "hostinit", "machine_state": {"state": "waitingfordiscovery"}}`, scout},
		{`{"state": "hostinit", "machine_state": {"state": "uefisetup", "uefi_setup_info": {"uefi_setup_state": {"state": "unlockhost"}}}}`, scout},
		{`{"state": "waitingforcleanup", "cleanup_state": {"state": "hostcleanup"}}`, scout},
		{`{"state": "measuring", "measuring_state": "waitingformeasurements"}`, scout},
		{`{"state": "measuring", "measuring_state": "pendingbundle"}`, errorScript("Measuring/PendingBundle")},
		{`{"state": "failed", "details": {"cause": {"discovery": {"err": "x"}}, "failed_at": "2026-01-01T00:00:00Z", "source": "scout"}, "machine_id": "` + host + `"}`, scout},
		{`{"state": "failed", "details": {"cause": {"reprovisioning": {"err": "x"}}, "failed_at": "2026-01-01T00:00:00Z", "source": "scout"}, "machine_id": "` + host + `"}`,
			errorScript("Failed/Reprovisioning")},
		{`{"state": "failed", "details": {"cause": {"dpfprovisioning": {"err": "no dpu"}}, "failed_at": "2026-01-01T00:00:00Z", "source": "scout"}, "machine_id": "` + host + `"}`,
			errorScript("Failed/DpfProvisioning no dpu")},
		{`{"state": "failed", "details": {"cause": "noerror", "failed_at": "2026-01-01T00:00:00Z", "source": "noerror"}, "machine_id": "` + host + `"}`,
			errorScript("Failed/NoError")},
		{`{"state": "forcedeletion"}`, errorScript("ForceDeletion")},
		{`{"state": "dpuinit", "dpu_states": {"states": {}}}`, errorScript("DPUInitializing/Unknown")},
		{`{"state": "reset", "reset_state": "deletingcrs"}`, errorScript("Reset/DeletingCrs")},
		{`{"state": "maintenance", "operation": {"operation": "poweroff", "graceful": true}}`, errorScript("Maintenance(PowerOff { graceful: true })")},
		{`{"state": "preassignedmeasuring", "spdm_measuring_state": {"pollresult": "6f1c2a34-0000-4000-8000-000000000001"}}`,
			errorScript("PreAssignedMeasuring/PollResult(6f1c2a34-0000-4000-8000-000000000001)")},
		{`{"state": "assigned", "instance_state": {"state": "waitingfornetworkconfig"}}`, errorScript("Assigned/WaitingForNetworkConfig")},
		{`{"state": "assigned", "instance_state": {"state": "bootingwithdiscoveryimage"}}`, scout},
		{`{"state": "assigned", "instance_state": {"state": "hostreprovision", "reprovision_state": "checkingfirmware"}}`, scout},
		{`{"state": "assigned", "instance_state": {"state": "dpureprovision", "dpu_states": {"states": {"` + dhcpTestMachineID('d', "pxeotherdpu") + `": "waitingfornetworkinstall"}}}}`,
			errorScript("Assigned/Reprovision/WaitingForNetworkInstall")},
	} {
		pxeTestSetState(t, s, host, c.state)
		pxeWant(t, c.state, pxeScript(t, s, x86, "10.82.3.10", nil), c.want)
	}

	// A state whose Display needs Rust Debug text that is not ported.
	pxeTestSetState(t, s, host, `{"state": "assigned", "instance_state": {"state": "networkconfigupdate", "network_config_update_state": "waitingforconfigsynced"}}`)
	_, err := pxeGet(s, x86, "10.82.3.10", nil)
	wantStatus(t, err, codes.Unimplemented, "GetPxeInstructions: Rust Debug text of InstanceState::NetworkConfigUpdate is not ported")

	// A controller_state Core cannot decode.
	pxeTestSetState(t, s, host, `{"state": "nosuchstate"}`)
	_, err = pxeGet(s, x86, "10.82.3.10", nil)
	wantStatus(t, err, codes.InvalidArgument, "get machine failed, error: unknown variant `nosuchstate` of ManagedHostState")

	// Console selection: ARM hosts use ttyAMA0, Lenovo and Supermicro X86 hosts ttyS1.
	pxeTestSetState(t, s, host, `{"state": "ready"}`)
	pxeWant(t, "ARM host", pxeScript(t, s, arm, "10.82.3.10", nil), pxeTestScout("aarch64", macAddr, "ttyAMA0", id))
	pxeTestExec(t, s, `INSERT INTO machine_topologies (machine_id, topology) VALUES ($1, $2::jsonb)`, host,
		`{"discovery_data": {"Info": {"dmi_data": {"sys_vendor": "Dell Inc.", "product_name": "R760"}}}}`)
	pxeWant(t, "Dell host", pxeScript(t, s, x86, "10.82.3.10", nil), scout)
	for _, vendor := range []string{"Lenovo", "Supermicro"} {
		pxeTestExec(t, s, `UPDATE machine_topologies SET topology = jsonb_set(topology, '{discovery_data,Info,dmi_data,sys_vendor}', to_jsonb($2::text)) WHERE machine_id = $1`, host, vendor)
		pxeWant(t, vendor+" host", pxeScript(t, s, x86, "10.82.3.10", nil), pxeTestScout("x86_64", macAddr, "ttyS1", id))
		pxeWant(t, vendor+" host on ARM", pxeScript(t, s, arm, "10.82.3.10", nil), pxeTestScout("aarch64", macAddr, "ttyAMA0", id))
	}
}

func TestPxeDpuStates(t *testing.T) {
	s := newTestServer(t)
	seg := newDhcpTestSegment(t, s, "pxetest-dpu", "underlay", "10.82.4.0/24", "10.82.4.1", "dynamic")
	const macAddr = "0A:82:04:00:00:01"
	dpu, other := dhcpTestMachineID('d', "pxedpustates"), dhcpTestMachineID('d', "pxedpuother")
	dhcpTestInsertMachine(t, s, dpu)
	id := pxeTestInterface(t, s, seg, macAddr, "10.82.4.10", dpu)
	arm := pb.MachineArchitecture_ARM
	boot := pxeTestDpuScript(id)
	exit := func(state string) string { return pxeTestExitDpu(dpu, id, state) }

	for _, c := range []struct {
		state string
		want  string
	}{
		{`{"state": "created"}`, exit("Created")},
		{`{"state": "ready"}`, exit("Ready")},
		{`{"state": "dpuinit", "dpu_states": {"states": {"` + dpu + `": {"dpustate": "init"}}}}`, boot},
		{`{"state": "dpuinit", "dpu_states": {"states": {"` + dpu + `": {"dpustate": "waitingfornetworkconfig"}}}}`,
			exit("DPUInitializing/WaitingForNetworkConfig")},
		// Display prints the least advanced DPU of the host.
		{`{"state": "dpuinit", "dpu_states": {"states": {"` + dpu + `": {"dpustate": "waitingfornetworkconfig"}, "` + other + `": {"dpustate": "waitingforplatformpoweroff"}}}}`,
			exit("DPUInitializing/WaitingForPlatformPowerOff")},
		{`{"state": "dpudiscoveringstate", "dpu_states": {"states": {"` + dpu + `": {"dpudiscoverystate": "configuring"}}}}`,
			exit("DPUDiscovering/Configuring")},
		{`{"state": "dpureprovision", "dpu_states": {"states": {"` + dpu + `": "waitingfornetworkinstall"}}}`, boot},
		{`{"state": "dpureprovision", "dpu_states": {"states": {"` + dpu + `": "firmwareupgrade"}}}`, boot},
		{`{"state": "dpureprovision", "dpu_states": {"states": {"` + dpu + `": "poweringoffhost"}}}`, exit("Reprovisioning/PoweringOffHost")},
		{`{"state": "dpureprovision", "dpu_states": {"states": {"` + dpu + `": "notunderreprovision", "` + other + `": "waitingfornetworkinstall"}}}`,
			exit("Reprovisioning/WaitingForNetworkInstall")},
		{`{"state": "assigned", "instance_state": {"state": "dpureprovision", "dpu_states": {"states": {"` + dpu + `": "waitingfornetworkinstall"}}}}`, boot},
		{`{"state": "assigned", "instance_state": {"state": "ready"}}`, exit("Assigned/Ready")},
		{`{"state": "hostinit", "machine_state": {"state": "waitingfordiscovery"}}`, exit("HostInitializing/WaitingForDiscovery")},
		{`{"state": "hostinit", "machine_state": {"state": "waitingforplatformconfiguration"}}`,
			exit("HostInitializing/WaitingForPlatformConfiguration { retry_count: 0 }")},
		{`{"state": "hostinit", "machine_state": {"state": "pollingbiossetup", "retry_count": 3}}`,
			exit("HostInitializing/PollingBiosSetup { retry_count: 3 }")},
		{`{"state": "hostinit", "machine_state": {"state": "discovered", "skip_reboot_wait": true}}`,
			exit("HostInitializing/Discovered { skip_reboot_wait: true }")},
		{`{"state": "hostinit", "machine_state": {"state": "measuring", "measuring_state": "waitingformeasurements"}}`,
			exit("HostInitializing/Measuring { measuring_state: WaitingForMeasurements }")},
		{`{"state": "bootconfiguring", "desired_version": "V1-T1", "desired_boot_interface": {}, "boot_config_state": {"state": "setbootorder", "set_boot_order_info": {}}}`,
			exit("BootConfiguring/SetBootOrder")},
		{`{"state": "decommissioning", "decommissioning_state": {"state": "factoryresettingbmcs", "completed": []}}`,
			exit("Decommissioning/FactoryResettingBmcs")},
		{`{"state": "waitingforcleanup", "cleanup_state": {"state": "disablebiosbmclockdown"}}`, exit("WaitingForCleanup/DisableBIOSBMCLockdown")},
		{`{"state": "configureastra"}`, exit("ConfigureAstra/EnableNics")},
		{`{"state": "rotatinghostuefi", "uefi_setup_info": {"uefi_setup_state": {"state": "powercyclehost"}}}`, exit("RotatingHostUefi/PowercycleHost")},
		{`{"state": "nicfirmwareupdating", "operation": {"phase": {"Unlocking": {"target_index": 0}}}}`, exit("NicFirmwareUpdating/Unlocking")},
		{`{"state": "postassignedmeasuring", "attestation_mode": {"spdmattestation": {"spdm_measuring_state": "triggermeasurements"}}}`,
			exit("PostAssignedMeasuring/SpdmAttestation/TriggerMeasurements")},
	} {
		pxeTestSetState(t, s, dpu, c.state)
		pxeWant(t, c.state, pxeScript(t, s, arm, "10.82.4.10", nil), c.want)
	}

	// On X86 a DPU machine id still gets the scout script (X86 is always scout).
	pxeTestSetState(t, s, dpu, `{"state": "dpuinit", "dpu_states": {"states": {"`+dpu+`": {"dpustate": "init"}}}}`)
	pxeWant(t, "DPU id on X86", pxeScript(t, s, pb.MachineArchitecture_X86, "10.82.4.10", nil), pxeTestScout("x86_64", macAddr, "ttyS0", id))

	// DPUInit without this DPU in the map.
	pxeTestSetState(t, s, dpu, `{"state": "dpuinit", "dpu_states": {"states": {"`+other+`": {"dpustate": "init"}}}}`)
	_, err := pxeGet(s, arm, "10.82.4.10", nil)
	wantStatus(t, err, codes.Internal, "DPU "+dpu+" is missing from host snapshot")

	// Sub-states whose Display is Rust Debug text of a struct variant.
	for _, c := range []struct{ substate, want string }{
		{`{"dpustate": "installdpuos", "substate": {"installdpuosstate": "installingbfb"}}`, "DPUInitializing/InstallDpuOs { substate: InstallingBFB }"},
		{`{"dpustate": "installdpuos", "substate": {"installdpuosstate": "waitforinstallcomplete", "task_id": "t\"1", "progress": "50"}}`,
			`DPUInitializing/InstallDpuOs { substate: WaitForInstallComplete { task_id: "t\"1", progress: "50" } }`},
		{`{"dpustate": "waitingforplatformpowercycle", "substate": {"state": "off"}}`, "DPUInitializing/WaitingForPlatformPowercycle { substate: Off }"},
		{`{"dpustate": "waitingforplatformpowercycle", "substate": {"state": "on"}}`, "DPUInitializing/WaitingForPlatformPowercycle { substate: On }"},
	} {
		pxeTestSetState(t, s, dpu, `{"state": "dpuinit", "dpu_states": {"states": {"`+dpu+`": `+c.substate+`}}}`)
		pxeWant(t, c.substate, pxeScript(t, s, arm, "10.82.4.10", nil), exit(c.want))
	}
	pxeTestSetState(t, s, dpu, `{"state": "validation", "validation_state": {"validation_type": "machinevalidation", "machine_validation": {"reboothost": {"validation_id": "6f1c2a34-0000-4000-8000-000000000002"}}}}`)
	pxeWant(t, "validation/reboothost", pxeScript(t, s, arm, "10.82.4.10", nil),
		exit("MachineValidation { machine_validation: RebootHost { validation_id: MachineValidationId { uuid: 6f1c2a34-0000-4000-8000-000000000002 } } }"))
	// The remaining BomValidating and Validation states a DPU can PXE boot in.
	for _, c := range []struct{ state, want string }{
		{`{"state": "validation", "validation_state": {"validation_type": "machinevalidation", "machine_validation": {"machinevalidating": {"context": "Discovery", "id": "6f1c2a34-0000-4000-8000-000000000002", "completed": 1, "total": 1}}}}`,
			`MachineValidation { machine_validation: MachineValidating { context: "Discovery", id: MachineValidationId { uuid: 6f1c2a34-0000-4000-8000-000000000002 }, completed: 1, total: 1, is_enabled: true } }`},
		{`{"state": "validation", "validation_state": {"validation_type": "machinevalidation", "machine_validation": {"unlockforbootrepair": {"validation_id": "6f1c2a34-0000-4000-8000-000000000002", "unlock_host_state": {"state": "waitforuefiboot"}}}}}`,
			`MachineValidation { machine_validation: UnlockForBootRepair { validation_id: MachineValidationId { uuid: 6f1c2a34-0000-4000-8000-000000000002 }, unlock_host_state: WaitForUefiBoot } }`},
		{`{"state": "validation", "validation_state": {"validation_type": "machinevalidation", "machine_validation": {"configurebootbios": {"validation_id": "6f1c2a34-0000-4000-8000-000000000002"}}}}`,
			`MachineValidation { machine_validation: ConfigureBootBios { validation_id: MachineValidationId { uuid: 6f1c2a34-0000-4000-8000-000000000002 }, retry_count: 0 } }`},
		{`{"state": "bomvalidating", "bom_validating_state": {"MatchingSku": {"reboot_retry_count": null, "machine_validation_context": "Discovery"}}}`,
			`BomValidating/MatchingSku(BomValidatingContext { machine_validation_context: Some(Discovery), reboot_retry_count: None })`},
		{`{"state": "bomvalidating", "bom_validating_state": {"UpdatingInventory": {"reboot_retry_count": 2, "machine_validation_context": null}}}`,
			`BomValidating/UpdatingInventory(BomValidatingContext { machine_validation_context: None, reboot_retry_count: Some(2) })`},
	} {
		pxeTestSetState(t, s, dpu, c.state)
		pxeWant(t, c.state, pxeScript(t, s, arm, "10.82.4.10", nil), exit(c.want))
	}
	pxeTestSetState(t, s, dpu, `{"state": "validation", "validation_state": {"validation_type": "machinevalidation", "machine_validation": {"repairbootconfig": {"validation_id": "6f1c2a34-0000-4000-8000-000000000002", "set_boot_order_info": {"set_boot_order_state": {"state": "setbootorder"}}}}}}`)
	_, err = pxeGet(s, arm, "10.82.4.10", nil)
	wantStatus(t, err, codes.Unimplemented, "GetPxeInstructions: Rust Debug text of MachineValidatingState::RepairBootConfig is not ported")
}

func TestPxeAssignedReady(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	seg := newDhcpTestSegment(t, s, "pxetest-assigned", "admin", "10.82.5.0/24", "10.82.5.1", "dynamic")
	const macAddr, ip = "0A:82:05:00:00:01", "10.82.5.10"
	host := dhcpTestMachineID('h', "pxeassignedready")
	dhcpTestInsertMachine(t, s, host)
	id := pxeTestInterface(t, s, seg, macAddr, ip, host)
	pxeTestSetState(t, s, host, `{"state": "assigned", "instance_state": {"state": "ready"}}`)
	x86, arm := pb.MachineArchitecture_X86, pb.MachineArchitecture_ARM
	exit := pxeTestExit(host, id, "Assigned/Ready")

	// Assigned without an instance row.
	_, err := pxeGet(s, x86, ip, nil)
	wantStatus(t, err, codes.NotFound, "machine not found: "+host)

	var instanceID string
	if err := s.db.QueryRowContext(ctx, `INSERT INTO instances (machine_id, os_ipxe_script) VALUES ($1, $2) RETURNING id`,
		host, "#!ipxe\nkernel http://t/vmlinuz root=/dev/sda1 console=tty0 console=ttyS9,115200\nboot\n").Scan(&instanceID); err != nil {
		t.Fatal(err)
	}
	set := func(assignments string, args ...any) {
		t.Helper()
		pxeTestExec(t, s, `UPDATE instances SET `+assignments+` WHERE id = '`+instanceID+`'`, args...)
	}
	customFlag := func() bool {
		t.Helper()
		var flag bool
		if err := s.db.QueryRowContext(ctx, `SELECT use_custom_pxe_on_boot FROM instances WHERE id = $1`, instanceID).Scan(&flag); err != nil {
			t.Fatal(err)
		}
		return flag
	}

	// Neither flag: exit into the installed OS.
	pxeWant(t, "no provisioning flags", pxeScript(t, s, x86, ip, nil), exit)

	// Every boot: inline iPXE with the vendor console put before the first console=.
	set(`os_always_boot_with_ipxe = true`)
	pxeWant(t, "inline iPXE", pxeScript(t, s, x86, ip, nil),
		"#!ipxe\nkernel http://t/vmlinuz root=/dev/sda1 console=ttyS0 console=tty0 console=ttyS9,115200\nboot\n")
	pxeWant(t, "inline iPXE on ARM", pxeScript(t, s, arm, ip, nil),
		"#!ipxe\nkernel http://t/vmlinuz root=/dev/sda1 console=ttyAMA0 console=tty0 console=ttyS9,115200\nboot\n")
	// A script that already names the console, or has none, is left alone.
	set(`os_ipxe_script = $1`, "kernel k console=ttyS0,115200 console=tty0")
	pxeWant(t, "console already present", pxeScript(t, s, x86, ip, nil), "kernel k console=ttyS0,115200 console=tty0")
	set(`os_ipxe_script = $1`, "chain http://t/boot.ipxe")
	pxeWant(t, "no console argument", pxeScript(t, s, x86, ip, nil), "chain http://t/boot.ipxe")

	// One-time custom iPXE: served with the retry marker, and the flag is cleared.
	set(`os_always_boot_with_ipxe = false, use_custom_pxe_on_boot = true`)
	pxeWant(t, "custom pxe on boot", pxeScript(t, s, x86, ip, nil), "set nico-retry-provisioning 1\nchain http://t/boot.ipxe")
	if customFlag() {
		t.Error("use_custom_pxe_on_boot was not cleared")
	}
	pxeWant(t, "after the one-time boot", pxeScript(t, s, x86, ip, nil), exit)

	// A failed request rolls the flag change back.
	set(`use_custom_pxe_on_boot = true, os_image_id = '6f1c2a34-0000-4000-8000-0000000000ff', os_ipxe_script = ''`)
	_, err = pxeGet(s, x86, ip, nil)
	wantStatus(t, err, codes.Internal, "internal database error")
	if !customFlag() {
		t.Error("use_custom_pxe_on_boot was cleared by a failed request")
	}

	// OS image: the qcow imager line.
	pxeTestExec(t, s, `INSERT INTO os_images (id, source_url, digest, organization_id, capacity, auth_type, auth_token, rootfs_id, boot_disk, efifs_id)
		VALUES ('6f1c2a34-0000-4000-8000-0000000000a1', 'http://img/os.qcow2', 'sha256:abc', 'pxetestorg', 0, 'Bearer', 'tok', 'root-uuid', '/dev/nvme0n1', 'efi-uuid')`)
	set(`use_custom_pxe_on_boot = false, os_always_boot_with_ipxe = true, os_image_id = '6f1c2a34-0000-4000-8000-0000000000a1', os_user_data = 'cloud-config'`)
	pxeWant(t, "os image", pxeScript(t, s, x86, ip, nil),
		"chain ${base-url}/internal/x86_64/qcow-imager.efi loglevel=7 console=tty0 pci=realloc=off  console=ttyS0,115200 "+
			"image_url=http://img/os.qcow2 image_sha=sha256:abc image_auth_token=tok image_auth_type=Bearer rootfs_uuid=root-uuid "+
			"image_disk=/dev/nvme0n1 efifs_uuid=efi-uuid ds=nocloud-net;s=${tenant-cloudinit-url}\r\nboot")
	set(`os_user_data = NULL`)
	pxeTestExec(t, s, `UPDATE os_images SET auth_type = NULL, auth_token = NULL, rootfs_id = NULL, boot_disk = NULL, efifs_id = NULL, rootfs_label = 'root', bootfs_id = 'boot-uuid'
		WHERE id = '6f1c2a34-0000-4000-8000-0000000000a1'`)
	pxeWant(t, "os image on ARM", pxeScript(t, s, arm, ip, nil),
		"chain ${base-url}/internal/aarch64/qcow-imager.efi loglevel=7 console=tty0 pci=realloc=off  console=ttyAMA0,115200 "+
			"image_url=http://img/os.qcow2 image_sha=sha256:abc rootfs_label=root bootfs_uuid=boot-uuid\r\nboot")

	// operating_systems row of type iPXE: the instance script overrides the
	// row's when allowed and non-empty.
	const inlineOS = "6f1c2a34-0000-4000-8000-0000000000b1"
	pxeTestExec(t, s, `INSERT INTO operating_systems (id, name, org, type, ipxe_script, allow_override) VALUES ($1, 'pxetest-inline', 'pxetestorg', 'iPXE', 'chain http://os/row.ipxe', true)`, inlineOS)
	set(`os_image_id = NULL, operating_system_id = $1`, inlineOS)
	pxeWant(t, "OS row script", pxeScript(t, s, x86, ip, nil), "chain http://os/row.ipxe")
	set(`os_ipxe_script = 'chain http://instance/override.ipxe'`)
	pxeWant(t, "instance override", pxeScript(t, s, x86, ip, nil), "chain http://instance/override.ipxe")
	pxeTestExec(t, s, `UPDATE operating_systems SET allow_override = false WHERE id = $1`, inlineOS)
	pxeWant(t, "override not allowed", pxeScript(t, s, x86, ip, nil), "chain http://os/row.ipxe")

	// operating_systems row of type ipxe_os_definition: rendered from the template.
	const templatedOS, kernelOnly = "6f1c2a34-0000-4000-8000-0000000000b2", "5c7cfa88-6003-5ac0-b4c0-201eb5b28153"
	script := &ipxeScript{
		Name: "pxetest-templated", TenantID: ptr("pxetestorg"), TemplateID: kernelOnly,
		Parameters: []ipxeTemplateParameter{{"kernel_params", "quiet ip=dhcp"}, {"rd.debug", "1"}},
		Artifacts:  []ipxeTemplateArtifact{{Name: "kernel", URL: "http://os/vmlinuz", CacheStrategy: ipxeRemoteOnly}},
	}
	script.Hash = ipxeScriptHash(script)
	pxeTestExec(t, s, `INSERT INTO operating_systems (id, name, org, type, ipxe_template_id, ipxe_parameters, ipxe_artifacts, ipxe_definition_hash)
		VALUES ($1, 'pxetest-templated', 'pxetestorg', 'ipxe_os_definition', $2, $3::jsonb, $4::jsonb, $5)`, templatedOS, kernelOnly,
		`[{"name": "kernel_params", "value": "quiet ip=dhcp"}, {"name": "rd.debug", "value": "1"}, {"name": "dropped-no-value"}, "not-an-object"]`,
		`[{"name": "kernel", "url": "http://os/vmlinuz", "cache_strategy": 3}, {"url": "http://os/unnamed"}]`, script.Hash)
	set(`operating_system_id = $1`, templatedOS)
	want, err := ipxeRender(script, []ipxeTemplateParameter{{"base_url", "${base-url}"}, {"console", "ttyS0"}})
	if err != nil {
		t.Fatal(err)
	}
	got := pxeScript(t, s, x86, ip, nil)
	pxeWant(t, "templated OS", got, want)
	for _, line := range []string{"set base_url ${base-url}", "set console ttyS0", "kernel http://os/vmlinuz quiet ip=dhcp rd.debug=1"} {
		if !strings.Contains(got, line+"\n") {
			t.Errorf("templated OS script lacks %q:\n%s", line, got)
		}
	}
	if got := pxeScript(t, s, arm, ip, nil); !strings.Contains(got, "set console ttyAMA0\n") {
		t.Errorf("templated OS on ARM:\n%s", got)
	}

	// A render failure is an internal error carrying the renderer's text.
	pxeTestExec(t, s, `UPDATE operating_systems SET ipxe_artifacts = '[]'::jsonb WHERE id = $1`, templatedOS)
	_, err = pxeGet(s, x86, ip, nil)
	if st, _ := status.FromError(err); st.Code() != codes.Internal || !strings.HasPrefix(st.Message(), "internal error: failed to render iPXE script: ") {
		t.Errorf("render failure: %v", err)
	}

	// The OS row was soft-deleted: no join, and the lookup by id finds nothing.
	pxeTestExec(t, s, `UPDATE operating_systems SET deleted = now() WHERE id = $1`, templatedOS)
	_, err = pxeGet(s, x86, ip, nil)
	wantStatus(t, err, codes.Internal, "internal database error")

	// No OS reference and a blank script cannot be decoded.
	set(`operating_system_id = NULL, os_ipxe_script = '  '`)
	_, err = pxeGet(s, x86, ip, nil)
	wantStatus(t, err, codes.Internal, "internal error: instance snapshot try_from: error occurred while decoding column os_ipxe_script: "+
		"instance has no operating_system_id, no os_image_id, and no iPXE script")
}

func TestPxeOverlayOwners(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	admin := newDhcpTestSegment(t, s, "pxetest-overlay-admin", "admin", "10.82.6.0/24", "10.82.6.1", "dynamic")
	inband := newDhcpTestSegment(t, s, "pxetest-overlay-inband", "host_inband", "10.82.7.0/24", "10.82.7.1", "dynamic")
	hostA, hostB := dhcpTestMachineID('h', "pxeoverlaya"), dhcpTestMachineID('h', "pxeoverlayb")
	dhcpTestInsertMachine(t, s, hostA)
	dhcpTestInsertMachine(t, s, hostB)
	pxeTestSetState(t, s, hostA, `{"state": "ready"}`)
	pxeTestSetState(t, s, hostB, `{"state": "ready"}`)
	pxeTestInterface(t, s, admin, "0A:82:06:00:00:0A", "10.82.6.10", hostA)
	pxeTestExec(t, s, `UPDATE machine_interfaces SET primary_interface = false WHERE machine_id = $1`, hostA)
	inbandID := pxeTestInterface(t, s, inband, "0A:82:07:00:00:0A", "10.82.7.10", hostA)

	var vpcID, instanceA, instanceB string
	if err := s.db.QueryRowContext(ctx, `INSERT INTO vpcs (name, version) VALUES ('pxetest-overlay', 'V1-T1666644937952268') RETURNING id`).Scan(&vpcID); err != nil {
		t.Fatal(err)
	}
	for host, id := range map[string]*string{hostA: &instanceA, hostB: &instanceB} {
		if err := s.db.QueryRowContext(ctx, `INSERT INTO instances (machine_id, os_ipxe_script) VALUES ($1, 'chain http://t') RETURNING id`, host).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	own := func(instanceID, segmentID, ip string) {
		t.Helper()
		pxeTestExec(t, s, `INSERT INTO instance_addresses (instance_id, address, prefix, segment_id, vpc_id) VALUES ($1, $2::inet, $2::inet::cidr, $3, $4)`,
			instanceID, ip, segmentID, vpcID)
	}
	x86 := pb.MachineArchitecture_X86

	// The same HostInband interface seen from both sides resolves to the interface.
	own(instanceA, inband.ID, "10.82.7.10")
	pxeWant(t, "host inband", pxeScript(t, s, x86, "10.82.7.10", nil), pxeTestScout("x86_64", "0A:82:07:00:00:0A", "ttyS0", inbandID))

	// An admin interface address that another host's instance also holds.
	own(instanceB, inband.ID, "10.82.6.10")
	_, err := pxeGet(s, x86, "10.82.6.10", nil)
	wantStatus(t, err, codes.FailedPrecondition, "client IP 10.82.6.10 matches unrelated underlay and overlay owners")

	// Two instances hold the address.
	own(instanceB, admin.ID, "10.82.7.10")
	_, err = pxeGet(s, x86, "10.82.7.10", nil)
	wantStatus(t, err, codes.FailedPrecondition, "client IP 10.82.7.10 matches more than one overlay instance")

	// Only an instance holds the address: not ported.
	own(instanceA, inband.ID, "10.82.7.77")
	_, err = pxeGet(s, x86, "10.82.7.77", nil)
	wantStatus(t, err, codes.Unimplemented, "GetPxeInstructions for client IP 10.82.7.77 owned only by instance "+instanceA+
		" (resolution through instance network attachments) is not ported")
}

func TestPxeStaticAssignmentsOverrides(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	// The anchor segment may exist already (startup seeding in another test).
	var segmentID string
	err := s.db.QueryRowContext(ctx, `SELECT id FROM network_segments WHERE name = 'static-assignments'`).Scan(&segmentID)
	if err != nil {
		if err := s.db.QueryRowContext(ctx,
			`INSERT INTO network_segments (name, subdomain_id, version, network_segment_type, allocation_strategy, mtu)
			 VALUES ('static-assignments', $1, 'V1-T1666644937952268', 'underlay', 'reserved', 1500) RETURNING id`,
			dhcpTestDomainID(t, s)).Scan(&segmentID); err != nil {
			t.Fatal(err)
		}
	}
	seg := dhcpTestSegment{ID: segmentID, Name: "static-assignments", DomainID: dhcpTestDomainID(t, s)}
	pxeTestInterface(t, s, seg, "0A:82:08:00:00:01", "10.82.8.10", "")

	// A server configured like Core with external URLs, on the same database.
	cfg := DefaultConfig()
	cfg.ExternalAPIURL, cfg.ExternalPxeURL = ptr("https://api.external.example"), ptr("http://pxe.external.example")
	external := New(s.db, cfg)
	out, err := pxeGet(external, pb.MachineArchitecture_X86, "10.82.8.10", nil)
	if err != nil {
		t.Fatal(err)
	}
	if out.GetApiUrlOverride() != "https://api.external.example" || out.GetPxeUrlOverride() != "http://pxe.external.example" ||
		out.GetStaticPxeUrlOverride() != "http://pxe.external.example" {
		t.Errorf("overrides = %v", out)
	}
	cfg.ExternalStaticPxeURL = ptr("http://static.external.example")
	out, err = pxeGet(New(s.db, cfg), pb.MachineArchitecture_X86, "10.82.8.10", nil)
	if err != nil {
		t.Fatal(err)
	}
	if out.GetStaticPxeUrlOverride() != "http://static.external.example" {
		t.Errorf("static override = %v", out)
	}

	// No external URLs configured: the overrides stay unset.
	out, err = pxeGet(s, pb.MachineArchitecture_X86, "10.82.8.10", nil)
	if err != nil {
		t.Fatal(err)
	}
	if out.ApiUrlOverride != nil || out.PxeUrlOverride != nil || out.StaticPxeUrlOverride != nil {
		t.Errorf("overrides without config = %v", out)
	}
}

// TestPxeAfterDhcp follows a machine from its first DHCP to PXE:
// the interface DiscoverDhcp creates is the one GetPxeInstructions resolves.
func TestPxeAfterDhcp(t *testing.T) {
	s := newTestServer(t)
	newDhcpTestSegment(t, s, "pxetest-afterdhcp", "underlay", "10.82.9.0/24", "10.82.9.1", "dynamic")
	const macAddr = "0A:82:09:00:00:01"
	rec, err := dhcpDiscover(s, macAddr, "10.82.9.1")
	if err != nil {
		t.Fatal(err)
	}
	pxeWant(t, "after first DHCP", pxeScript(t, s, pb.MachineArchitecture_X86, rec.Address, nil),
		"\necho this is an unknown host interface, not PXE booting ||\nsleep 5 ||\nifclose ||\nexit ||\n        ")
	pxeWant(t, "BlueField after first DHCP", pxeScript(t, s, pb.MachineArchitecture_ARM, rec.Address, ptr("BlueField-3")),
		pxeTestDpuScript(rec.MachineInterfaceId.GetValue()))
}
