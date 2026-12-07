package machinemodel

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
)

// Methods of Machine and ManagedHostStateSnapshot the machine state handler
// calls (crates/api-model/src/machine/mod.rs). Plain field reads of the Rust
// model are fields of Machine.Row here and have no method:
//
//	status.last_reboot_requested          Row.LastRebootRequested
//	status.last_reboot_time               Row.LastRebootTime
//	status.last_discovery_time            Row.LastDiscoveryTime
//	status.last_cleanup_time              Row.LastCleanupTime
//	status.last_scout_contact_time        Row.LastScoutContactTime
//	status.failure_details                Row.FailureDetails
//	status.bmc_info                       Row.BmcInfo
//	status.interfaces                     Row.Interfaces
//	status.hw_sku_device_type             Row.HwSkuDeviceType
//	status.hardware_dispatch              Row.HardwareDispatch (raw JSON)
//	reprovision_requested                 Row.ReprovisioningRequested
//	host_reprovision_requested            Row.HostReprovisioningRequested
//	reset_requested                       Row.ResetRequested
//	force_delete_requires_admin_ack       Row.ForceDeleteRequiresAdminAck
//	decommission_requested                Row.DecommissionRequested
//	machine_maintenance_requested         Machine.MachineMaintenanceRequested
//	host_profile.disable_lockdown         Row.HostProfile.DisableLockdown
//	config.dpf.used_for_ingestion         Row.Dpf.UsedForIngestion
//	config.hw_sku                         Row.HwSku
//	on_demand_machine_validation_request  Row.OnDemandMachineValidationRequest
//	last_machine_validation_time          Row.LastMachineValidationTime
//	bios_password_set_time                Row.BiosPasswordSetTime
//	network_status_observation            Row.NetworkStatusObservation
//	network_config                        Machine.NetworkConfig
//	health_reports                        Machine.HealthReports

// ---------------------------------------------------------------------------
// BMC vendor (crates/bmc-vendor/src/lib.rs)

// BMCVendor is bmc_vendor::BMCVendor.
type BMCVendor string

const (
	BMCVendorLenovo        BMCVendor = "Lenovo"
	BMCVendorLenovoAMI     BMCVendor = "LenovoAMI"
	BMCVendorGigaComputing BMCVendor = "GigaComputing"
	BMCVendorDell          BMCVendor = "Dell"
	BMCVendorSupermicro    BMCVendor = "Supermicro"
	BMCVendorHpe           BMCVendor = "Hpe"
	BMCVendorNvidia        BMCVendor = "Nvidia"
	BMCVendorLiteon        BMCVendor = "Liteon"
	BMCVendorDelta         BMCVendor = "Delta"
	BMCVendorSushy         BMCVendor = "Sushy"
	BMCVendorUnknown       BMCVendor = "Unknown"
)

// BMCVendorFromUdevDmi is BMCVendor::from_udev_dmi (lib.rs:172): the vendor
// for a DMI sys_vendor string.
func BMCVendorFromUdevDmi(sysVendor string) BMCVendor {
	switch sysVendor {
	case "Lenovo":
		return BMCVendorLenovo
	case "Dell Inc.":
		return BMCVendorDell
	case "https://www.mellanox.com", "NVIDIA":
		return BMCVendorNvidia
	case "Supermicro":
		return BMCVendorSupermicro
	case "Giga Computing":
		return BMCVendorGigaComputing
	case "HPE":
		return BMCVendorHpe
	}
	return BMCVendorUnknown
}

// String is the Display of BMCVendor (lib.rs:51): the lower-case name.
func (v BMCVendor) String() string { return strings.ToLower(v.ToPascalCase()) }

// ToPascalCase is BMCVendor::to_pascalcase (lib.rs:185).
func (v BMCVendor) ToPascalCase() string {
	if v == "" {
		return string(BMCVendorUnknown)
	}
	return string(v)
}

func (v BMCVendor) IsLenovo() bool     { return v == BMCVendorLenovo }
func (v BMCVendor) IsSupermicro() bool { return v == BMCVendorSupermicro }
func (v BMCVendor) IsNvidia() bool     { return v == BMCVendorNvidia }
func (v BMCVendor) IsDell() bool       { return v == BMCVendorDell }
func (v BMCVendor) IsSushy() bool      { return v == BMCVendorSushy }
func (v BMCVendor) IsUnknown() bool    { return v == BMCVendorUnknown || v == "" }

// hardwareInfoVendorView is the part of HardwareInfo bmc_vendor reads.
type hardwareInfoVendorView struct {
	DmiData *struct {
		SysVendor string `json:"sys_vendor"`
	} `json:"dmi_data"`
}

// BmcVendor is Machine::bmc_vendor (mod.rs:1345), which is
// HardwareInfo::bmc_vendor (hardware_info.rs:465): the vendor named by the
// DMI sys_vendor of the machine's discovered hardware; Unknown without
// hardware info or DMI data. An error means the stored hardware info JSON
// does not have the shape Core decodes.
func (m *Machine) BmcVendor() (BMCVendor, error) {
	if len(m.HardwareInfo) == 0 || bytes.Equal(bytes.TrimSpace(m.HardwareInfo), []byte("null")) {
		return BMCVendorUnknown, nil
	}
	var view hardwareInfoVendorView
	if err := json.Unmarshal(m.HardwareInfo, &view); err != nil {
		return BMCVendorUnknown, columnErr("topology", err)
	}
	if view.DmiData == nil {
		return BMCVendorUnknown, nil
	}
	return BMCVendorFromUdevDmi(view.DmiData.SysVendor), nil
}

// NeedsBmcUnlockForUefiSetup is Machine::needs_bmc_unlock_for_uefi_setup
// (mod.rs:1356): Dell and Lenovo.
func (m *Machine) NeedsBmcUnlockForUefiSetup() (bool, error) {
	vendor, err := m.BmcVendor()
	return vendor == BMCVendorDell || vendor == BMCVendorLenovo, err
}

// ---------------------------------------------------------------------------
// Machine (mod.rs:1338-1574)

// NeedsAgentUpgrade is Machine::needs_agent_upgrade (mod.rs:1364).
func (m *Machine) NeedsAgentUpgrade() bool {
	return m.Row.DpuAgentUpgradeRequested != nil && m.Row.DpuAgentUpgradeRequested.ShouldUpgrade
}

// CurrentState is Machine::current_state (mod.rs:1372).
func (m *Machine) CurrentState() ManagedHostState { return m.State.Value }

// DpuAgentHealthReport is Machine::dpu_agent_health_report (mod.rs:1401):
// the latest health report received from forge-dpu-agent.
func (m *Machine) DpuAgentHealthReport() (HealthReport, bool) {
	r, ok := m.HealthReports.Merges[HealthReportDpuAgentSource]
	return r, ok
}

// SkuValidationHealthReport is Machine::sku_validation_health_report
// (mod.rs:1422).
func (m *Machine) SkuValidationHealthReport() (HealthReport, bool) {
	r, ok := m.HealthReports.Merges[HealthReportSkuValidationSource]
	return r, ok
}

// SiteExplorerHealthReport is Machine::site_explorer_health_report
// (mod.rs:1429).
func (m *Machine) SiteExplorerHealthReport() (HealthReport, bool) {
	r, ok := m.HealthReports.Merges[HealthReportSiteExplorerSource]
	return r, ok
}

// DpfID is Machine::dpf_id (mod.rs:1439): the BMC MAC as lower-case octets
// joined by hyphens.
func (m *Machine) DpfID() (string, bool) {
	mac := m.Row.BmcInfo.Mac
	if mac == nil {
		return "", false
	}
	return fmt.Sprintf("%02x-%02x-%02x-%02x-%02x-%02x", mac[0], mac[1], mac[2], mac[3], mac[4], mac[5]), true
}

// LoopbackIP is Machine::loopback_ip (mod.rs:1446).
func (m *Machine) LoopbackIP() (netip.Addr, bool) {
	if ip := m.NetworkConfig.Value.LoopbackIP; ip != nil {
		return ip.Addr, true
	}
	return netip.Addr{}, false
}

// LoopbackIPv6 is Machine::loopback_ip_v6 (mod.rs:1452).
func (m *Machine) LoopbackIPv6() (netip.Addr, bool) {
	if ip := m.NetworkConfig.Value.LoopbackIPv6; ip != nil {
		return ip.Addr, true
	}
	return netip.Addr{}, false
}

// AssociatedDpuMachineIDs is Machine::associated_dpu_machine_ids
// (mod.rs:1457): the attached DPU of every interface of a host, in interface
// order and with repeats; nothing for a DPU.
func (m *Machine) AssociatedDpuMachineIDs() []DpuMachineID {
	if m.IsDpu() {
		return nil
	}
	var out []DpuMachineID
	for _, iface := range m.Row.Interfaces {
		if iface.AttachedDpuMachineID != nil {
			out = append(out, *iface.AttachedDpuMachineID)
		}
	}
	return out
}

// BmcAddr is Machine::bmc_addr (mod.rs:1469): the BMC IP with its port, 443
// if none is recorded.
func (m *Machine) BmcAddr() (netip.AddrPort, bool) {
	ip := m.Row.BmcInfo.IP
	if ip == nil {
		return netip.AddrPort{}, false
	}
	port := uint16(443)
	if m.Row.BmcInfo.Port != nil {
		port = *m.Row.BmcInfo.Port
	}
	return netip.AddrPortFrom(ip.Addr, port), true
}

// ManagedHostNetworkConfigVersionSynced is
// Machine::managed_host_network_config_version_synced (mod.rs:1480): whether
// this DPU's agent has reported hostVersion as the applied network config
// version.
func (m *Machine) ManagedHostNetworkConfigVersionSynced(hostVersion configversion.ConfigVersion) bool {
	obs := m.Row.NetworkStatusObservation
	if obs == nil || obs.NetworkConfigVersion == nil {
		return false
	}
	return hostVersion == *obs.NetworkConfigVersion
}

// PrimaryAttachedDpuMachineID is Machine::primary_attached_dpu_machine_id
// (mod.rs:1530): the DPU attached to the first primary interface.
func (m *Machine) PrimaryAttachedDpuMachineID() (DpuMachineID, bool) {
	for _, iface := range m.Row.Interfaces {
		if iface.PrimaryInterface {
			if iface.AttachedDpuMachineID == nil {
				return DpuMachineID{}, false
			}
			return *iface.AttachedDpuMachineID, true
		}
	}
	return DpuMachineID{}, false
}

// ---------------------------------------------------------------------------
// Boot interface selection (mod.rs:378-417)

// PickBootInterface is pick_boot_interface (mod.rs:378): the first primary
// interface, else PickDefaultBootInterface.
func PickBootInterface(interfaces []MachineInterfaceSnapshot) (MachineInterfaceSnapshot, bool) {
	for _, iface := range interfaces {
		if iface.PrimaryInterface {
			return iface, true
		}
	}
	return PickDefaultBootInterface(interfaces)
}

// PickDefaultBootInterface is pick_default_boot_interface (mod.rs:395): the
// interface with the lowest MAC among those not on an underlay segment (the
// first of equals).
func PickDefaultBootInterface(interfaces []MachineInterfaceSnapshot) (MachineInterfaceSnapshot, bool) {
	var (
		best  MachineInterfaceSnapshot
		found bool
	)
	for _, iface := range interfaces {
		if iface.NetworkSegmentType != nil && *iface.NetworkSegmentType == NetworkSegmentTypeUnderlay {
			continue
		}
		if !found || bytes.Compare(iface.MacAddress[:], best.MacAddress[:]) < 0 {
			best, found = iface, true
		}
	}
	return best, found
}

// ---------------------------------------------------------------------------
// ManagedHostStateSnapshot (mod.rs:451-920)

// HasManagedDpus is ManagedHostStateSnapshot::has_managed_dpus (mod.rs:479).
func (s *ManagedHostStateSnapshot) HasManagedDpus() bool { return len(s.DpuSnapshots) > 0 }

// UseAdminNetwork is ManagedHostStateSnapshot::use_admin_network
// (mod.rs:490): true unless the host network config says otherwise.
func (s *ManagedHostStateSnapshot) UseAdminNetwork() bool {
	v := s.HostSnapshot.NetworkConfig.Value.UseAdminNetwork
	return v == nil || *v
}

// BootInterfaceMac is ManagedHostStateSnapshot::boot_interface_mac
// (mod.rs:545).
func (s *ManagedHostStateSnapshot) BootInterfaceMac() (MAC, bool) {
	iface, ok := PickBootInterface(s.HostSnapshot.Row.Interfaces)
	return iface.MacAddress, ok
}

// BootInterface is ManagedHostStateSnapshot::boot_interface (mod.rs:558):
// the MAC and Redfish interface id of the picked interface; ok is false
// when that interface has no interface id yet.
func (s *ManagedHostStateSnapshot) BootInterface() (MachineBootInterface, bool) {
	iface, ok := PickBootInterface(s.HostSnapshot.Row.Interfaces)
	if !ok {
		return MachineBootInterface{}, false
	}
	return iface.BootInterface()
}

// ManagedHostNetworkConfigVersionSynced is
// ManagedHostStateSnapshot::managed_host_network_config_version_synced
// (mod.rs:828): every DPU of the host topology has a loaded snapshot whose
// agent reported the host's current network config version. A host without
// topology DPUs is synced.
func (s *ManagedHostStateSnapshot) ManagedHostNetworkConfigVersionSynced() bool {
	hostVersion := s.HostSnapshot.NetworkConfig.Version
	for _, id := range s.HostSnapshot.AssociatedDpuMachineIDs() {
		synced := false
		for _, dpu := range s.DpuSnapshots {
			if dpu.ID == id.MachineID {
				synced = dpu.ManagedHostNetworkConfigVersionSynced(hostVersion)
				break
			}
		}
		if !synced {
			return false
		}
	}
	return true
}

// NotAllocatableReason (mod.rs:295) is why a host cannot be used as an
// instance.
type NotAllocatableReason struct {
	// Code is NotAllocatableReason::code (mod.rs:322).
	Code string
	// State is set for invalid_state.
	State ManagedHostState
	// Alert is set for health_alert.
	Alert *HealthProbeAlert
}

// NotAllocatableReason codes (mod.rs:322).
const (
	NotAllocatableInvalidState             = "invalid_state"
	NotAllocatablePendingInstanceCreation  = "pending_instance_creation"
	NotAllocatablePendingDecommission      = "pending_decommission"
	NotAllocatablePendingForceDeletion     = "pending_force_deletion"
	NotAllocatablePendingBootConfiguration = "pending_boot_configuration"
	NotAllocatableDpuReprovisioningStarted = "dpu_reprovisioning_started"
	NotAllocatableNoDpuSnapshots           = "no_dpu_snapshots"
	NotAllocatableMaintenanceMode          = "maintenance_mode"
	NotAllocatableHealthAlert              = "health_alert"
)

// Error is the Display of NotAllocatableReason. The invalid_state and
// health_alert texts end in Rust's `{:?}` of the state or alert; when that
// Debug text is not ported (DebugString fails) the Go error is named instead.
func (r *NotAllocatableReason) Error() string {
	debug := func(v any) string {
		s, err := DebugString(v)
		if err != nil {
			return "<" + err.Error() + ">"
		}
		return s
	}
	switch r.Code {
	case NotAllocatableInvalidState:
		return "the machine is in a state other than `ready`: " + debug(r.State)
	case NotAllocatablePendingInstanceCreation:
		return "the machine has a pending instance creation request, that has not yet been processed by the state handler"
	case NotAllocatablePendingDecommission:
		return "the machine has a pending decommission request"
	case NotAllocatablePendingForceDeletion:
		return "the machine has a pending force-delete request"
	case NotAllocatablePendingBootConfiguration:
		return "the machine has a pending boot configuration"
	case NotAllocatableDpuReprovisioningStarted:
		return "the machine has a started DPU reprovision request"
	case NotAllocatableNoDpuSnapshots:
		return "there are no dpu_snapshots, but associated_dpu_machine_ids is non-empty"
	case NotAllocatableMaintenanceMode:
		return "the machine is in maintenance mode"
	case NotAllocatableHealthAlert:
		return "A health alert prevents the machine from being allocated: " + debug(*r.Alert)
	}
	return "not allocatable: " + r.Code
}

// IsUsableAsInstance is ManagedHostStateSnapshot::is_usable_as_instance
// (mod.rs:620): nil if the host can be allocated, else the first reason it
// cannot. The snapshot must have been loaded with instance data and have its
// aggregate health derived; a nil AggregateHealth is read as Core's initial
// empty report.
func (s *ManagedHostStateSnapshot) IsUsableAsInstance(allowUnhealthy bool) *NotAllocatableReason {
	if _, ok := s.ManagedState.(ManagedHostStateReady); !ok {
		return &NotAllocatableReason{Code: NotAllocatableInvalidState, State: s.ManagedState}
	}
	if s.Instance != nil {
		return &NotAllocatableReason{Code: NotAllocatablePendingInstanceCreation}
	}
	host := s.HostSnapshot
	if host.Row.ForceDeleteRequiresAdminAck != nil {
		return &NotAllocatableReason{Code: NotAllocatablePendingForceDeletion}
	}
	if host.Row.DecommissionRequested {
		return &NotAllocatableReason{Code: NotAllocatablePendingDecommission}
	}
	if _, _, ok := host.HealthReports.MaintenanceOverride(); ok || host.MachineMaintenanceRequested != nil {
		return &NotAllocatableReason{Code: NotAllocatableMaintenanceMode}
	}
	if _, pending := host.PendingBootInterfaceConfigVersion(); pending {
		return &NotAllocatableReason{Code: NotAllocatablePendingBootConfiguration}
	}
	if len(s.DpuSnapshots) == 0 && len(host.AssociatedDpuMachineIDs()) > 0 {
		return &NotAllocatableReason{Code: NotAllocatableNoDpuSnapshots}
	}
	for _, dpu := range s.DpuSnapshots {
		if r := dpu.Row.ReprovisioningRequested; r != nil && r.StartedAt != nil {
			return &NotAllocatableReason{Code: NotAllocatableDpuReprovisioningStarted}
		}
	}
	if !allowUnhealthy {
		if alert, ok := s.AggregateHealth.FindAlertByClassification(HealthAlertClassificationPreventAllocations); ok {
			return &NotAllocatableReason{Code: NotAllocatableHealthAlert, Alert: &alert}
		}
	}
	return nil
}
