// Package fleet drives a Forge API the way machine-a-tron and the scale-test
// runner do: the runner's expected-inventory writes, then each simulated
// DPU and host's DHCP, PXE, discovery and agent calls, in the same order and
// with the fields those tools send. Tests use it to prove a fleet reaches
// Ready, and the benchmarks use it to measure the calls a scale test makes.
package fleet

import (
	"context"
	"fmt"
	"strings"

	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
	"google.golang.org/protobuf/proto"
)

// HostsPerRack is the number of hosts in a simulated rack, as in the 556- and
// 1,112-rack fleets (18 hosts, each with two DPUs).
const HostsPerRack = 18

// Host is one simulated host and its two DPUs.
type Host struct {
	Index  int
	RackID string
	Serial string
	BMCMac string
	DPUs   [2]DPU

	MachineID string
}

// DPU is one simulated DPU.
type DPU struct {
	Serial  string
	BMCMac  string
	OOBMac  string
	HostMac string // the MAC the DPU presents to its host

	MachineID string
	AdminIP   string
}

func mac(kind byte, n int) string {
	return fmt.Sprintf("02:%02x:%02x:%02x:%02x:%02x", kind, byte(n>>24), byte(n>>16), byte(n>>8), byte(n))
}

// NewHost returns the nth host of the fleet.
func NewHost(n int) *Host {
	h := &Host{
		Index:  n,
		RackID: fmt.Sprintf("rack-%05d", n/HostsPerRack),
		Serial: fmt.Sprintf("MAT-HOST-%07d", n),
		BMCMac: mac(0x01, n),
	}
	for i := range h.DPUs {
		k := n*2 + i
		h.DPUs[i] = DPU{Serial: fmt.Sprintf("MAT-DPU-%08d", k), BMCMac: mac(0x02, k), OOBMac: mac(0x03, k), HostMac: mac(0x04, k)}
	}
	return h
}

// RegisterRack sends the runner's rack group and rack writes for rack n.
func RegisterRack(ctx context.Context, c pb.ForgeClient, n int) error {
	rackID := fmt.Sprintf("rack-%05d", n)
	members := make([]*pb.ExpectedRackGroupMember, HostsPerRack)
	for i := range members {
		members[i] = &pb.ExpectedRackGroupMember{
			Type: "Compute", Manufacturer: "NVIDIA", Id: fmt.Sprintf("MAT-HOST-%07d", n*HostsPerRack+i), Position: proto.Uint32(uint32(i + 1)),
		}
	}
	if _, err := c.AddExpectedRackGroup(ctx, &pb.ExpectedRackGroup{
		RackGroupId: &pb.RackGroupId{Id: "group-" + rackID}, Topology: "gb200", Protocol: "nvlink",
		Racks: []*pb.ExpectedRackGroupRack{{RackId: &pb.RackId{Id: rackID}, Members: members}},
	}); err != nil {
		return err
	}
	_, err := c.AddExpectedRack(ctx, &pb.ExpectedRack{
		RackId: &pb.RackId{Id: rackID}, RackProfileId: &pb.RackProfileId{Id: "GB200_NVIDIA_NO_POWERSHELF"},
	})
	return err
}

// Register sends the runner's expected-machine write for h.
func (h *Host) Register(ctx context.Context, c pb.ForgeClient) error {
	_, err := c.AddExpectedMachine(ctx, &pb.ExpectedMachine{
		BmcMacAddress: h.BMCMac, BmcUsername: "root", BmcPassword: "factory_password",
		ChassisSerialNumber: h.Serial, RackId: &pb.RackId{Id: h.RackID},
		DpfEnabled: true, IsDpfEnabled: proto.Bool(true),
	})
	return err
}

func dhcp(ctx context.Context, c pb.ForgeClient, mac, vendor string) (string, error) {
	req := &pb.DhcpDiscovery{MacAddress: mac, RelayAddress: "10.0.0.1"}
	if vendor != "" {
		req.VendorString = &vendor
	}
	rec, err := c.DiscoverDhcp(ctx, req)
	if err != nil {
		return "", err
	}
	return rec.GetAddress(), nil
}

// BMCDHCP sends the BMC DHCP requests of the host and both DPUs.
func (h *Host) BMCDHCP(ctx context.Context, c pb.ForgeClient) error {
	if _, err := dhcp(ctx, c, h.BMCMac, ""); err != nil {
		return err
	}
	for i := range h.DPUs {
		if _, err := dhcp(ctx, c, h.DPUs[i].BMCMac, "NVIDIA/BF/BMC"); err != nil {
			return err
		}
	}
	return nil
}

// interfaceID reads the machine interface id out of a PXE script the way
// machine-a-tron does.
func interfaceID(script string) (string, error) {
	for _, field := range strings.Fields(script) {
		if id, ok := strings.CutPrefix(field, "machine_id="); ok {
			return id, nil
		}
	}
	return "", fmt.Errorf("PXE script has no machine_id: %q", script)
}

func pxe(ctx context.Context, c pb.ForgeClient, ip string, arch pb.MachineArchitecture, product, kernel string) (string, error) {
	resp, err := c.GetPxeInstructions(ctx, &pb.PxeInstructionRequest{Arch: arch, Product: &product, ClientIp: &ip})
	if err != nil {
		return "", err
	}
	script := resp.GetPxeScript()
	if strings.Contains(script, "exit") || !strings.Contains(script, kernel) {
		return "", fmt.Errorf("PXE script does not boot %s: %q", kernel, script)
	}
	return interfaceID(script)
}

// BootDPU takes DPU i from power-on to its first network observation.
func (h *Host) BootDPU(ctx context.Context, c pb.ForgeClient, i int) error {
	d := &h.DPUs[i]
	ip, err := dhcp(ctx, c, d.OOBMac, "NVIDIA/BF/OOB")
	if err != nil {
		return err
	}
	iface, err := pxe(ctx, c, ip, pb.MachineArchitecture_ARM, "Machine-A-Tron Bluefield", "/carbide.efi")
	if err != nil {
		return err
	}
	res, err := c.DiscoverMachine(ctx, &pb.MachineDiscoveryInfo{
		MachineInterfaceId: &pb.MachineInterfaceId{Value: iface}, CreateMachine: true,
		DiscoveryReporter: pb.MachineDiscoveryReporter_MACHINE_DISCOVERY_REPORTER_DPU_AGENT,
		DiscoveryData: &pb.MachineDiscoveryInfo_Info{Info: &pb.DiscoveryInfo{
			MachineType: "aarch64",
			DmiData: &pb.DmiData{
				ProductSerial: d.Serial, BoardSerial: "Unspecified Base Board Serial Number",
				ChassisSerial: "Unspecified Chassis Board Serial Number", ProductName: "BlueField-3 DPU", SysVendor: "Nvidia",
			},
			DpuInfo: &pb.DpuData{PartNumber: "900-9D3B6-00CV-AA0", FactoryMacAddress: d.HostMac, FirmwareVersion: "32.43.1014"},
		}},
	})
	if err != nil {
		return err
	}
	d.MachineID = res.GetMachineId().GetId()
	control, err := c.ForgeAgentControl(ctx, &pb.ForgeAgentControlRequest{MachineId: res.GetMachineId()})
	if err != nil {
		return err
	}
	if control.GetDiscovery() != nil {
		if _, err := c.DiscoveryCompleted(ctx, &pb.MachineDiscoveryCompletedRequest{MachineId: res.GetMachineId()}); err != nil {
			return err
		}
	}
	return h.DPUCycle(ctx, c, i, false)
}

// DPUCycle is the DPU agent's periodic loop body: agent control (unless it
// was just done), network config, network status.
func (h *Host) DPUCycle(ctx context.Context, c pb.ForgeClient, i int, control bool) error {
	d := &h.DPUs[i]
	id := &pb.MachineId{Id: d.MachineID}
	if control {
		if _, err := c.ForgeAgentControl(ctx, &pb.ForgeAgentControlRequest{MachineId: id}); err != nil {
			return err
		}
	}
	cfg, err := c.GetManagedHostNetworkConfig(ctx, &pb.ManagedHostNetworkConfigRequest{DpuMachineId: id})
	if err != nil {
		return err
	}
	if !cfg.GetUseAdminNetwork() || cfg.GetAdminInterface().GetIp() == "" {
		return fmt.Errorf("DPU %s got no admin interface", d.MachineID)
	}
	d.AdminIP = cfg.GetAdminInterface().GetIp()
	version := cfg.GetManagedHostConfigVersion()
	_, err = c.RecordDpuNetworkStatus(ctx, &pb.DpuNetworkStatus{
		DpuMachineId: id, NetworkConfigVersion: &version, DpuAgentVersion: proto.String("mat-1.0"),
		DpuHealth: &pb.HealthReport{Source: "forge-dpu-agent"},
	})
	return err
}

// BootHost takes the host from PXE through Scout discovery and validation.
// Both DPUs must have booted. It returns once Core has no more work for
// Scout.
func (h *Host) BootHost(ctx context.Context, c pb.ForgeClient) error {
	iface, err := pxe(ctx, c, h.DPUs[0].AdminIP, pb.MachineArchitecture_X86, "Machine-A-Tron X86 Host", "/scout.efi")
	if err != nil {
		return err
	}
	res, err := c.DiscoverMachine(ctx, &pb.MachineDiscoveryInfo{
		MachineInterfaceId: &pb.MachineInterfaceId{Value: iface}, CreateMachine: true,
		DiscoveryReporter: pb.MachineDiscoveryReporter_MACHINE_DISCOVERY_REPORTER_SCOUT,
		DiscoveryData: &pb.MachineDiscoveryInfo_Info{Info: &pb.DiscoveryInfo{
			MachineType:      "x86_64",
			TpmEkCertificate: proto.String("bWF0LXRwbS1law=="),
			NetworkInterfaces: []*pb.NetworkInterface{
				{MacAddress: h.DPUs[0].HostMac}, {MacAddress: h.DPUs[1].HostMac},
			},
			DmiData: &pb.DmiData{
				ProductSerial: h.Serial, BoardSerial: h.Serial, ChassisSerial: h.Serial,
				ProductName: "GB200 NVL", SysVendor: "NVIDIA", BiosVersion: "1.0.0",
			},
		}},
	})
	if err != nil {
		return err
	}
	h.MachineID = res.GetMachineId().GetId()
	if _, err := c.RebootCompleted(ctx, &pb.MachineRebootCompletedRequest{MachineId: res.GetMachineId()}); err != nil {
		return err
	}
	// Scout polls until Core has nothing left for it. Each poll below is one
	// 60-second Scout interval in a real run.
	for range 8 {
		done, err := h.ScoutCycle(ctx, c)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
	}
	return fmt.Errorf("host %s still has Scout work after 8 polls", h.MachineID)
}

// ScoutCycle is one Scout poll: agent control, then whatever it asked for.
// It reports true when Core answered Noop.
func (h *Host) ScoutCycle(ctx context.Context, c pb.ForgeClient) (bool, error) {
	id := &pb.MachineId{Id: h.MachineID}
	control, err := c.ForgeAgentControl(ctx, &pb.ForgeAgentControlRequest{MachineId: id})
	if err != nil {
		return false, err
	}
	switch {
	case control.GetDiscovery() != nil:
		_, err = c.DiscoveryCompleted(ctx, &pb.MachineDiscoveryCompletedRequest{MachineId: id})
	case control.GetMachineValidation() != nil:
		_, err = c.MachineValidationCompleted(ctx, &pb.MachineValidationCompletedRequest{
			MachineId: id, ValidationId: control.GetMachineValidation().GetValidationId(),
		})
	case control.GetReset_() != nil:
		_, err = c.CleanupMachineCompleted(ctx, &pb.MachineCleanupInfo{MachineId: id})
	default:
		return true, nil
	}
	return false, err
}

// BringUp runs every step for one host: expected record, BMC DHCP, both
// DPUs, then the host.
func (h *Host) BringUp(ctx context.Context, c pb.ForgeClient) error {
	if err := h.Register(ctx, c); err != nil {
		return err
	}
	if err := h.BMCDHCP(ctx, c); err != nil {
		return err
	}
	for i := range h.DPUs {
		if err := h.BootDPU(ctx, c, i); err != nil {
			return err
		}
	}
	return h.BootHost(ctx, c)
}
