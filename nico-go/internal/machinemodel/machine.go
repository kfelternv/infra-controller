package machinemodel

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// This file ports the machine row Core reads through the machine_snapshots
// query: MachineSnapshotPgJson and its conversion to a Machine
// (crates/api-model/src/machine/json.rs), plus the column types the machine
// database layer writes.
//
// Sub-objects the machine state model does not look into are kept as raw
// JSON (json.RawMessage) and are therefore NOT validated the way Core's
// serde validates them. They are listed on the Machine struct.

// ---------------------------------------------------------------------------
// Leaf types

// IPAddr is std::net::IpAddr.
type IPAddr struct{ netip.Addr }

func (a IPAddr) serdeEncode() ([]byte, error) { return json.Marshal(a.Addr.String()) }
func (a *IPAddr) serdeDecode(raw []byte) error {
	s, err := decodeString(raw, "")
	if err != nil {
		return err
	}
	addr, err := netip.ParseAddr(s)
	if err != nil || addr.Zone() != "" {
		return fmt.Errorf("invalid IP address syntax: %q", s)
	}
	a.Addr = addr
	return nil
}
func (a IPAddr) rustDebug() (string, error) { return a.Addr.String(), nil }
func (a IPAddr) rustCompare(o any) int      { return a.Addr.Compare(o.(IPAddr).Addr) }

// IPv6Addr is std::net::Ipv6Addr: an IPv4 address is rejected.
type IPv6Addr struct{ netip.Addr }

func (a IPv6Addr) serdeEncode() ([]byte, error) { return json.Marshal(a.Addr.String()) }
func (a *IPv6Addr) serdeDecode(raw []byte) error {
	s, err := decodeString(raw, "")
	if err != nil {
		return err
	}
	addr, err := netip.ParseAddr(s)
	if err != nil || addr.Zone() != "" || !addr.Is6() {
		return fmt.Errorf("invalid IPv6 address syntax: %q", s)
	}
	a.Addr = addr
	return nil
}
func (a IPv6Addr) rustDebug() (string, error) { return a.Addr.String(), nil }
func (a IPv6Addr) rustCompare(o any) int      { return a.Addr.Compare(o.(IPv6Addr).Addr) }

// ---------------------------------------------------------------------------
// Network config (crates/api-model/src/machine/network.rs)

// ManagedHostNetworkConfig (:174). Every field is always written.
type ManagedHostNetworkConfig struct {
	LoopbackIP             *IPAddr                     `serde:"loopback_ip"`
	LoopbackIPv6           *IPv6Addr                   `serde:"loopback_ip_v6"`
	UseAdminNetwork        *bool                       `serde:"use_admin_network"`
	QuarantineState        *ManagedHostQuarantineState `serde:"quarantine_state"`
	UseAdminNetworkChanged *bool                       `serde:"use_admin_network_changed"`
}

// DefaultManagedHostNetworkConfig is ManagedHostNetworkConfig::default():
// use_admin_network is Some(true).
func DefaultManagedHostNetworkConfig() ManagedHostNetworkConfig {
	t := true
	return ManagedHostNetworkConfig{UseAdminNetwork: &t}
}

type ManagedHostQuarantineState struct {
	Reason *string                   `serde:"reason"`
	Mode   ManagedHostQuarantineMode `serde:"mode"`
}

type ManagedHostQuarantineMode string

const ManagedHostQuarantineModeBlockAllTraffic ManagedHostQuarantineMode = "BlockAllTraffic"

var _ = registerUnitEnum("ManagedHostQuarantineMode", renameNone, ManagedHostQuarantineModeBlockAllTraffic)

// MachineNetworkStatusObservation (:70). The instance, service VPC and
// fabric interface observations are kept as raw JSON.
type MachineNetworkStatusObservation struct {
	MachineID                       DpuMachineID                 `serde:"machine_id"`
	AgentVersion                    *string                      `serde:"agent_version"`
	ObservedAt                      time.Time                    `serde:"observed_at"`
	NetworkConfigVersion            *configversion.ConfigVersion `serde:"network_config_version"`
	ClientCertificateExpiry         *int64                       `serde:"client_certificate_expiry"`
	AgentVersionSupersededAt        *time.Time                   `serde:"agent_version_superseded_at"`
	InstanceNetworkObservation      json.RawMessage              `serde:"instance_network_observation,option"`
	ServiceVpcNetworkObservation    json.RawMessage              `serde:"service_vpc_network_observation,default,skipnone,option"`
	FabricInterfaces                []json.RawMessage            `serde:"fabric_interfaces,default"`
	AcceptedLldpSnapshotFingerprint *[]uint8                     `serde:"accepted_lldp_snapshot_fingerprint,default,skipnone"`
}

// ---------------------------------------------------------------------------
// Health (crates/health-report/src/lib.rs, crates/api-model/src/health.rs)

type HealthReport struct {
	Source      string               `serde:"source"`
	TriggeredBy *string              `serde:"triggered_by,skipnone"`
	ObservedAt  *time.Time           `serde:"observed_at"`
	Successes   []HealthProbeSuccess `serde:"successes"`
	Alerts      []HealthProbeAlert   `serde:"alerts"`
}

type HealthProbeSuccess struct {
	ID     string  `serde:"id"`
	Target *string `serde:"target,default,skipnone"`
}

type HealthProbeAlert struct {
	ID              string     `serde:"id"`
	Target          *string    `serde:"target,default,skipnone"`
	InAlertSince    *time.Time `serde:"in_alert_since,default,skipnone"`
	Message         string     `serde:"message"`
	TenantMessage   *string    `serde:"tenant_message,default,skipnone"`
	Classifications []string   `serde:"classifications"`
}

// HealthReportSources (health.rs:41)
type HealthReportSources struct {
	Replace *HealthReport           `serde:"replace"`
	Merges  map[string]HealthReport `serde:"merges"`
}

// MaintenanceOverride is HealthReportSources::maintenance_override
// (health_override.rs:32): the legacy maintenance-mode fields.
func (s HealthReportSources) MaintenanceOverride() (reference string, start *time.Time, ok bool) {
	ovr, found := s.Merges["maintenance"]
	if !found {
		return "", nil, false
	}
	for _, a := range ovr.Alerts {
		if a.ID == "Maintenance" {
			return a.Message, a.InAlertSince, true
		}
	}
	return "", nil, false
}

// ---------------------------------------------------------------------------
// Small column types (mod.rs)

// MachineLastRebootRequestedMode (:1006), no rename
type MachineLastRebootRequestedMode string

const (
	MachineLastRebootRequestedModeReboot           MachineLastRebootRequestedMode = "Reboot"
	MachineLastRebootRequestedModePowerOff         MachineLastRebootRequestedMode = "PowerOff"
	MachineLastRebootRequestedModePowerOn          MachineLastRebootRequestedMode = "PowerOn"
	MachineLastRebootRequestedModeGracefulShutdown MachineLastRebootRequestedMode = "GracefulShutdown"
)

var _ = registerUnitEnum("MachineLastRebootRequestedMode", renameNone,
	MachineLastRebootRequestedModeReboot, MachineLastRebootRequestedModePowerOff,
	MachineLastRebootRequestedModePowerOn, MachineLastRebootRequestedModeGracefulShutdown)

// MachineLastRebootRequested (:1020)
type MachineLastRebootRequested struct {
	Time                 time.Time                      `serde:"time"`
	Mode                 MachineLastRebootRequestedMode `serde:"mode"`
	RestartVerified      *bool                          `serde:"restart_verified"`
	VerificationAttempts *int32                         `serde:"verification_attempts"`
}

// Dpf (:1276)
type Dpf struct {
	Enabled          bool `serde:"enabled"`
	UsedForIngestion bool `serde:"used_for_ingestion"`
}

// HostProfile (:1287)
type HostProfile struct {
	DisableLockdown       bool `serde:"disable_lockdown"`
	RetainHbnConfigOnBoot bool `serde:"retain_hbn_config_on_boot,default"`
}

// Metadata (crates/api-model/src/metadata.rs)
type Metadata struct {
	Name        string
	Description string
	Labels      map[string]string
}

// BmcInfo (crates/api-model/src/bmc_info.rs:31)
type BmcInfo struct {
	MachineInterfaceID *UUID   `serde:"machine_interface_id"`
	IP                 *IPAddr `serde:"ip"`
	Port               *uint16 `serde:"port"`
	Mac                *MAC    `serde:"mac"`
	Version            *string `serde:"version"`
	FirmwareVersion    *string `serde:"firmware_version"`
}

// SupportsBfbInstall is BmcInfo::supports_bfb_install: firmware >= 24.10
// after dropping the "bf4-"/"bf-" generation prefix. Core compares with the
// version_compare crate; this port compares dotted decimal versions only
// and returns an UnportedError for any other version text.
func (b BmcInfo) SupportsBfbInstall() (bool, error) {
	if b.FirmwareVersion == nil {
		return false, nil
	}
	v := strings.ToLower(*b.FirmwareVersion)
	v = strings.ReplaceAll(v, "bf4-", "")
	v = strings.ReplaceAll(v, "bf-", "")
	want := []uint64{24, 10}
	parts := strings.Split(v, ".")
	for i := 0; i < len(parts) || i < len(want); i++ {
		var have, need uint64
		if i < len(parts) {
			n, err := strconv.ParseUint(parts[i], 10, 64)
			if err != nil {
				return false, errUnported(fmt.Sprintf("version_compare of non dotted-decimal BMC firmware version %q", *b.FirmwareVersion))
			}
			have = n
		}
		if i < len(want) {
			need = want[i]
		}
		if have != need {
			return have > need, nil
		}
	}
	return true, nil
}

// power_manager::PowerState (crates/api-model/src/power_manager.rs:32),
// snake_case; the Postgres enum host_power_state_t uses the same names.
type HostPowerState string

const (
	HostPowerStateOn                   HostPowerState = "On"
	HostPowerStateOff                  HostPowerState = "Off"
	HostPowerStatePowerManagerDisabled HostPowerState = "PowerManagerDisabled"
)

var hostPowerStateSpec = registerUnitEnum("power_manager::PowerState", renameSnake,
	HostPowerStateOn, HostPowerStateOff, HostPowerStatePowerManagerDisabled)

// DBValue is the host_power_state_t label.
func (p HostPowerState) DBValue() (string, error) {
	i, ok := hostPowerStateSpec.byName[string(p)]
	if !ok {
		return "", fmt.Errorf("machinemodel: %q is not a host power state", string(p))
	}
	return hostPowerStateSpec.json[i], nil
}

// HostPowerStateFromDB reads a host_power_state_t label.
func HostPowerStateFromDB(s string) (HostPowerState, error) {
	i, ok := hostPowerStateSpec.byJSON[s]
	if !ok {
		return "", fmt.Errorf("machinemodel: unknown host_power_state_t %q", s)
	}
	return HostPowerState(hostPowerStateSpec.names[i]), nil
}

// PowerOptions (power_manager.rs:70)
type PowerOptions struct {
	HostID                                       HostMachineID               `serde:"host_id"`
	LastFetchedUpdatedAt                         time.Time                   `serde:"last_fetched_updated_at"`
	LastFetchedNextTryAt                         time.Time                   `serde:"last_fetched_next_try_at"`
	LastFetchedPowerState                        HostPowerState              `serde:"last_fetched_power_state"`
	LastFetchedOffCounter                        int32                       `serde:"last_fetched_off_counter"`
	DesiredPowerStateVersion                     configversion.ConfigVersion `serde:"desired_power_state_version"`
	DesiredPowerState                            HostPowerState              `serde:"desired_power_state"`
	WaitUntilTimeBeforePerformingNextPowerAction time.Time                   `serde:"wait_until_time_before_performing_next_power_action"`
	TriedTriggeringOnAt                          *time.Time                  `serde:"tried_triggering_on_at"`
	TriedTriggeringOnCounter                     int32                       `serde:"tried_triggering_on_counter"`
}

// StateHistoryRecord (crates/api-model/src/state_history.rs:26)
type StateHistoryRecord struct {
	State        string                      `serde:"state"`
	StateVersion configversion.ConfigVersion `serde:"state_version"`
	Time         *time.Time                  `serde:"time,default,alias=timestamp"`
}

// ---------------------------------------------------------------------------
// Interfaces and topology

// InterfaceType (machine_interface.rs:22), no rename
type InterfaceType string

const (
	InterfaceTypeData InterfaceType = "Data"
	InterfaceTypeBmc  InterfaceType = "Bmc"
)

var _ = registerUnitEnum("InterfaceType", renameNone, InterfaceTypeData, InterfaceTypeBmc)

// NetworkSegmentType (network_segment/mod.rs:299), snake_case
type NetworkSegmentType string

const (
	NetworkSegmentTypeTenant     NetworkSegmentType = "Tenant"
	NetworkSegmentTypeAdmin      NetworkSegmentType = "Admin"
	NetworkSegmentTypeUnderlay   NetworkSegmentType = "Underlay"
	NetworkSegmentTypeHostInband NetworkSegmentType = "HostInband"
)

var _ = registerUnitEnum("NetworkSegmentType", renameSnake,
	NetworkSegmentTypeTenant, NetworkSegmentTypeAdmin, NetworkSegmentTypeUnderlay, NetworkSegmentTypeHostInband)

// InterfaceAssociationType (machine_interface_address.rs:23), no rename
type InterfaceAssociationType string

const (
	InterfaceAssociationTypeNone       InterfaceAssociationType = "None"
	InterfaceAssociationTypeMachine    InterfaceAssociationType = "Machine"
	InterfaceAssociationTypeSwitch     InterfaceAssociationType = "Switch"
	InterfaceAssociationTypePowerShelf InterfaceAssociationType = "PowerShelf"
)

var _ = registerUnitEnum("InterfaceAssociationType", renameNone,
	InterfaceAssociationTypeNone, InterfaceAssociationTypeMachine,
	InterfaceAssociationTypeSwitch, InterfaceAssociationTypePowerShelf)

// MachineInterfaceSnapshot (mod.rs:3587). power_shelf_id and switch_id are
// kept as their JSON strings.
type MachineInterfaceSnapshot struct {
	ID                   UUID                      `serde:"id"`
	Hostname             string                    `serde:"hostname"`
	InterfaceType        InterfaceType             `serde:"interface_type"`
	PrimaryInterface     bool                      `serde:"primary_interface"`
	MacAddress           MAC                       `serde:"mac_address"`
	BootInterfaceID      *string                   `serde:"boot_interface_id"`
	AttachedDpuMachineID *DpuMachineID             `serde:"attached_dpu_machine_id"`
	DomainID             *UUID                     `serde:"domain_id"`
	MachineID            *MachineID                `serde:"machine_id"`
	SegmentID            UUID                      `serde:"segment_id"`
	Vendors              []string                  `serde:"vendors"`
	Created              time.Time                 `serde:"created"`
	LastDhcp             *time.Time                `serde:"last_dhcp"`
	Addresses            []IPAddr                  `serde:"addresses"`
	NetworkSegmentType   *NetworkSegmentType       `serde:"network_segment_type"`
	PowerShelfID         *string                   `serde:"power_shelf_id"`
	SwitchID             *string                   `serde:"switch_id"`
	AssociationType      *InterfaceAssociationType `serde:"association_type"`
}

// BootInterface is MachineInterfaceSnapshot::boot_interface.
func (i MachineInterfaceSnapshot) BootInterface() (MachineBootInterface, bool) {
	if i.BootInterfaceID == nil || *i.BootInterfaceID == "" {
		return MachineBootInterface{}, false
	}
	return MachineBootInterface{MacAddress: i.MacAddress, InterfaceID: *i.BootInterfaceID}, true
}

// MachineTopology (crates/api-model/src/machine/topology.rs:28)
type MachineTopology struct {
	MachineID            MachineID    `serde:"machine_id"`
	Topology             TopologyData `serde:"topology"`
	Created              time.Time    `serde:"created"`
	Updated              time.Time    `serde:"updated"`
	TopologyUpdateNeeded bool         `serde:"topology_update_needed"`
}

// TopologyData (:71)
type TopologyData struct {
	DiscoveryData DiscoveryData `serde:"discovery_data"`
	BmcInfo       BmcInfo       `serde:"bmc_info"`
}

// DiscoveryData (:56). Info is Core's HardwareInfo, kept as raw JSON.
type DiscoveryData struct {
	Info json.RawMessage `serde:"Info"`
}

// hardwareInfoView is the part of HardwareInfo the snapshot logic reads.
type hardwareInfoView struct {
	NetworkInterfaces []struct {
		MacAddress    string `json:"mac_address"`
		PciProperties *struct {
			Slot *string `json:"slot"`
		} `json:"pci_properties"`
	} `json:"network_interfaces"`
	DpuInfo *struct {
		PartNumber        string `json:"part_number"`
		FactoryMacAddress string `json:"factory_mac_address"`
	} `json:"dpu_info"`
}

// ---------------------------------------------------------------------------
// Boot interface selection (crates/api-model/src/machine_boot_interface.rs)

// BootInterfaceSelectionSource (:37), snake_case
type BootInterfaceSelectionSource string

const (
	BootInterfaceSelectionSourceExpectedMachine     BootInterfaceSelectionSource = "ExpectedMachine"
	BootInterfaceSelectionSourceOperator            BootInterfaceSelectionSource = "Operator"
	BootInterfaceSelectionSourceRedfishUefiPci      BootInterfaceSelectionSource = "RedfishUefiPci"
	BootInterfaceSelectionSourceRedfishChassisID    BootInterfaceSelectionSource = "RedfishChassisId"
	BootInterfaceSelectionSourceRedfishSerialNumber BootInterfaceSelectionSource = "RedfishSerialNumber"
	BootInterfaceSelectionSourceScoutReportPci      BootInterfaceSelectionSource = "ScoutReportPci"
	BootInterfaceSelectionSourceLegacyUnknown       BootInterfaceSelectionSource = "LegacyUnknown"
)

var _ = registerUnitEnum("BootInterfaceSelectionSource", renameSnake,
	BootInterfaceSelectionSourceExpectedMachine, BootInterfaceSelectionSourceOperator,
	BootInterfaceSelectionSourceRedfishUefiPci, BootInterfaceSelectionSourceRedfishChassisID,
	BootInterfaceSelectionSourceRedfishSerialNumber, BootInterfaceSelectionSourceScoutReportPci,
	BootInterfaceSelectionSourceLegacyUnknown)

type BootInterfaceSelection struct {
	Source    BootInterfaceSelectionSource
	UpdatedAt *time.Time
}

type BootInterfaceStatusObservation struct {
	ConfigVersion configversion.ConfigVersion
	ObservedAt    time.Time
	Assumed       bool
}

// CanonicalRedfishBootInterfaceID is canonical_redfish_boot_interface_id
// (:87): the id without surrounding ASCII whitespace; ok is false if empty.
func CanonicalRedfishBootInterfaceID(id string) (string, bool) {
	id = strings.Trim(id, " \t\n\x0b\x0c\r")
	return id, id != ""
}

// MachineBootInterfaceTargetFromParts is MachineBootInterfaceTarget::from_parts
// with the MAC present: an empty or missing id gives MacOnly.
func MachineBootInterfaceTargetFromParts(mac MAC, interfaceID *string) MachineBootInterfaceTarget {
	if interfaceID == nil || *interfaceID == "" {
		return MachineBootInterfaceTargetMacOnly{MacAddress: mac}
	}
	return MachineBootInterfaceTargetPair{Interface: MachineBootInterface{MacAddress: mac, InterfaceID: *interfaceID}}
}

// ---------------------------------------------------------------------------
// The machine row

// MachineSnapshotPgJson (json.rs:62) is one row of the machine_snapshots
// query as Postgres renders it with row_to_json. Field order and defaults
// follow the Rust struct.
//
// Kept as raw JSON, not validated: hardware_dispatch,
// agent_reported_inventory, infiniband/nvlink/spx status observations,
// spx_multiplane_status, mlx_device_observation,
// extension_service_status_observations, spx_multiplane,
// nic_firmware_card_selections, hw_sku_status, nvlink_info, rack_fw_details
// and topology[].topology.discovery_data.Info.
type MachineSnapshotPgJson struct {
	HardwareDispatch                       json.RawMessage                  `serde:"hardware_dispatch,default,option"`
	ID                                     MachineID                        `serde:"id"`
	RackID                                 *string                          `serde:"rack_id"`
	Created                                time.Time                        `serde:"created"`
	Updated                                time.Time                        `serde:"updated"`
	Deployed                               *time.Time                       `serde:"deployed"`
	AgentReportedInventory                 json.RawMessage                  `serde:"agent_reported_inventory,option"`
	NetworkConfigVersion                   string                           `serde:"network_config_version"`
	NetworkConfig                          ManagedHostNetworkConfig         `serde:"network_config"`
	NetworkStatusObservation               *MachineNetworkStatusObservation `serde:"network_status_observation"`
	InfinibandStatusObservation            json.RawMessage                  `serde:"infiniband_status_observation,option"`
	NvlinkStatusObservation                json.RawMessage                  `serde:"nvlink_status_observation,option"`
	SpxStatusObservation                   json.RawMessage                  `serde:"spx_status_observation,option"`
	SpxMultiplaneStatus                    json.RawMessage                  `serde:"spx_multiplane_status,default,option"`
	MlxDeviceObservation                   json.RawMessage                  `serde:"mlx_device_observation,option"`
	ExtensionServiceStatusObservations     json.RawMessage                  `serde:"extension_service_status_observations,default,option"`
	ControllerStateVersion                 string                           `serde:"controller_state_version"`
	ControllerState                        ManagedHostState                 `serde:"controller_state"`
	LastDiscoveryTime                      *time.Time                       `serde:"last_discovery_time"`
	LastScoutContactTime                   *time.Time                       `serde:"last_scout_contact_time"`
	LastScoutObservedVersion               *string                          `serde:"last_scout_observed_version"`
	LastRebootTime                         *time.Time                       `serde:"last_reboot_time"`
	LastRebootRequested                    *MachineLastRebootRequested      `serde:"last_reboot_requested"`
	LastCleanupTime                        *time.Time                       `serde:"last_cleanup_time"`
	FailureDetails                         FailureDetails                   `serde:"failure_details"`
	ReprovisioningRequested                *ReprovisionRequest              `serde:"reprovisioning_requested"`
	HostReprovisioningRequested            *HostReprovisionRequest          `serde:"host_reprovisioning_requested"`
	ResetRequested                         *ResetRequest                    `serde:"reset_requested"`
	ForceDeleteRequiresAdminAck            *bool                            `serde:"force_delete_requires_admin_ack,default"`
	MachineMaintenanceRequested            *MachineMaintenanceRequest       `serde:"machine_maintenance_requested"`
	SpxMultiplane                          json.RawMessage                  `serde:"spx_multiplane,default,option"`
	MaintenanceActionID                    *UUID                            `serde:"maintenance_action_id,default"`
	DecommissionRequested                  bool                             `serde:"decommission_requested,default"`
	BmcCredentialRotationRequested         bool                             `serde:"bmc_credential_rotation_requested,default"`
	UefiCredentialRotationRequested        bool                             `serde:"uefi_credential_rotation_requested,default"`
	LockdownIkmCredentialRotationRequested bool                             `serde:"lockdown_ikm_credential_rotation_requested,default"`
	ManualFirmwareUpgradeCompleted         *time.Time                       `serde:"manual_firmware_upgrade_completed"`
	BiosPasswordSetTime                    *time.Time                       `serde:"bios_password_set_time"`
	LastMachineValidationTime              *time.Time                       `serde:"last_machine_validation_time"`
	DiscoveryMachineValidationID           *MachineValidationID             `serde:"discovery_machine_validation_id"`
	CleanupMachineValidationID             *MachineValidationID             `serde:"cleanup_machine_validation_id"`
	DpuAgentUpgradeRequested               *UpgradeDecision                 `serde:"dpu_agent_upgrade_requested"`
	FirmwareAutoupdate                     *bool                            `serde:"firmware_autoupdate"`
	NicFirmwareProfileID                   *string                          `serde:"nic_firmware_profile_id"`
	NicFirmwareCardSelections              []json.RawMessage                `serde:"nic_firmware_card_selections,default"`
	HealthReports                          *HealthReportSources             `serde:"health_reports"`
	OnDemandMachineValidationID            *MachineValidationID             `serde:"on_demand_machine_validation_id"`
	OnDemandMachineValidationRequest       *bool                            `serde:"on_demand_machine_validation_request"`
	Asn                                    *uint32                          `serde:"asn"`
	ControllerStateOutcome                 json.RawMessage                  `serde:"controller_state_outcome,option"`
	CurrentMachineValidationID             *MachineValidationID             `serde:"current_machine_validation_id"`
	MachineStateModelVersion               int32                            `serde:"machine_state_model_version"`
	InstanceTypeID                         *string                          `serde:"instance_type_id"`
	Interfaces                             []MachineInterfaceSnapshot       `serde:"interfaces"`
	Topology                               []MachineTopology                `serde:"topology"`
	BmcInfo                                BmcInfo                          `serde:"bmc_info"`
	Labels                                 map[string]string                `serde:"labels"`
	Name                                   string                           `serde:"name"`
	Description                            string                           `serde:"description"`
	History                                []StateHistoryRecord             `serde:"history,default"`
	Version                                string                           `serde:"version"`
	HwSku                                  *string                          `serde:"hw_sku"`
	DesiredBootInterfaceMac                *MAC                             `serde:"desired_boot_interface_mac"`
	DesiredBootInterfaceID                 *string                          `serde:"desired_boot_interface_id"`
	DesiredBootInterfaceVersion            *string                          `serde:"desired_boot_interface_version"`
	BootInterfaceSelectionSource           *BootInterfaceSelectionSource    `serde:"boot_interface_selection_source"`
	BootInterfaceSelectionUpdatedAt        *time.Time                       `serde:"boot_interface_selection_updated_at"`
	BootInterfaceVerifiedVersion           *string                          `serde:"boot_interface_verified_version"`
	BootInterfaceObservedAt                *time.Time                       `serde:"boot_interface_observed_at"`
	BootInterfaceObservationAssumed        bool                             `serde:"boot_interface_observation_assumed,default"`
	HwSkuStatus                            json.RawMessage                  `serde:"hw_sku_status,option"`
	PowerOptions                           *PowerOptions                    `serde:"power_options,default"`
	HwSkuDeviceType                        *string                          `serde:"hw_sku_device_type"`
	UpdateComplete                         bool                             `serde:"update_complete"`
	NvlinkInfo                             json.RawMessage                  `serde:"nvlink_info,option"`
	Dpf                                    Dpf                              `serde:"dpf"`
	HostProfile                            HostProfile                      `serde:"host_profile,default"`
	RackFwDetails                          json.RawMessage                  `serde:"rack_fw_details,default,option"`
	SlotNumber                             *int32                           `serde:"slot_number,default"`
	TrayIndex                              *int32                           `serde:"tray_index,default"`
}

// ColumnDecodeError is sqlx::Error::ColumnDecode: a row whose columns
// disagree with each other or do not parse.
type ColumnDecodeError struct {
	Index string
	Err   error
}

func (e *ColumnDecodeError) Error() string {
	return fmt.Sprintf("error occurred while decoding column %s: %v", e.Index, e.Err)
}
func (e *ColumnDecodeError) Unwrap() error { return e.Err }

func columnErr(index string, err error) error { return &ColumnDecodeError{Index: index, Err: err} }

// Machine is Core's AnyMachine (mod.rs): the decoded machine row. The Rust
// type nests config and status structs; this keeps the row (Row) and adds
// the fields `TryFrom<MachineSnapshotPgJson>` derives.
type Machine struct {
	Row MachineSnapshotPgJson

	ID            MachineID
	State         configversion.Versioned[ManagedHostState]
	NetworkConfig configversion.Versioned[ManagedHostNetworkConfig]
	Version       configversion.ConfigVersion
	Metadata      Metadata
	// History is sorted by the state version's timestamp.
	History []StateHistoryRecord
	// HardwareInfo is the first topology's discovery_data.Info, nil
	// without a topology row.
	HardwareInfo                   json.RawMessage
	DesiredBootInterface           *configversion.Versioned[MachineBootInterfaceTarget]
	BootInterfaceSelection         *BootInterfaceSelection
	BootInterfaceStatusObservation *BootInterfaceStatusObservation
	// HealthReports is the health_reports column, or the empty default.
	HealthReports        HealthReportSources
	MaintenanceReference *string
	MaintenanceStartTime *time.Time
	// MachineMaintenanceRequested carries maintenance_action_id as its
	// action_id.
	MachineMaintenanceRequested *MachineMaintenanceRequest
	ControllerStateOutcome      *statecontroller.PersistentStateHandlerOutcome
}

// CurrentVersion is Machine::current_version: the controller state version.
func (m *Machine) CurrentVersion() configversion.ConfigVersion { return m.State.Version }

// IsDpu reports whether the machine id is a DPU id.
func (m *Machine) IsDpu() bool { return m.ID.IsDpu() }

// DecodeMachine decodes one machine_snapshots row (row_to_json text).
func DecodeMachine(data []byte) (*Machine, error) {
	var row MachineSnapshotPgJson
	if err := Unmarshal(data, &row); err != nil {
		return nil, err
	}
	return MachineFromRow(row)
}

// MachineFromRow is `TryFrom<MachineSnapshotPgJson> for AnyMachine`
// (json.rs:278).
func MachineFromRow(row MachineSnapshotPgJson) (*Machine, error) {
	m := &Machine{Row: row, ID: row.ID}

	if row.MachineMaintenanceRequested != nil {
		pending := *row.MachineMaintenanceRequested
		pending.ActionID = row.MaintenanceActionID
		m.MachineMaintenanceRequested = &pending
	}
	if len(row.Topology) > 0 {
		m.HardwareInfo = row.Topology[0].Topology.DiscoveryData.Info
	}
	m.Metadata = Metadata{Name: row.Name, Description: row.Description, Labels: row.Labels}

	var err error
	if m.DesiredBootInterface, err = decodeDesiredBootInterface(row.DesiredBootInterfaceMac, row.DesiredBootInterfaceID, row.DesiredBootInterfaceVersion); err != nil {
		return nil, err
	}
	if m.BootInterfaceSelection, err = decodeBootInterfaceSelection(m.DesiredBootInterface != nil, row.BootInterfaceSelectionSource, row.BootInterfaceSelectionUpdatedAt); err != nil {
		return nil, err
	}
	if m.BootInterfaceStatusObservation, err = decodeBootInterfaceStatusObservation(row.BootInterfaceVerifiedVersion, row.BootInterfaceObservedAt, row.BootInterfaceObservationAssumed); err != nil {
		return nil, err
	}

	if m.Version, err = configversion.Parse(row.Version); err != nil {
		return nil, columnErr("version", err)
	}

	m.History = append([]StateHistoryRecord(nil), row.History...)
	sort.SliceStable(m.History, func(i, j int) bool {
		return m.History[i].StateVersion.Timestamp().Before(m.History[j].StateVersion.Timestamp())
	})

	if row.HealthReports != nil {
		m.HealthReports = *row.HealthReports
	} else {
		m.HealthReports = HealthReportSources{Merges: map[string]HealthReport{}}
	}
	if ref, start, ok := m.HealthReports.MaintenanceOverride(); ok {
		m.MaintenanceReference, m.MaintenanceStartTime = &ref, start
	}

	stateVersion, err := configversion.Parse(row.ControllerStateVersion)
	if err != nil {
		return nil, columnErr("controller_state_version", err)
	}
	m.State = configversion.Versioned[ManagedHostState]{Value: row.ControllerState, Version: stateVersion}

	networkVersion, err := configversion.Parse(row.NetworkConfigVersion)
	if err != nil {
		return nil, columnErr("network_config_version", err)
	}
	m.NetworkConfig = configversion.Versioned[ManagedHostNetworkConfig]{Value: row.NetworkConfig, Version: networkVersion}

	if len(row.ControllerStateOutcome) > 0 {
		var outcome statecontroller.PersistentStateHandlerOutcome
		dec := json.NewDecoder(bytes.NewReader(row.ControllerStateOutcome))
		if err := dec.Decode(&outcome); err != nil {
			return nil, derr("controller_state_outcome", "%v", err)
		}
		m.ControllerStateOutcome = &outcome
	}
	return m, nil
}

func decodeDesiredBootInterface(mac *MAC, id, version *string) (*configversion.Versioned[MachineBootInterfaceTarget], error) {
	const index = "desired_boot_interface_(mac,id,version)"
	switch {
	case mac == nil && id == nil && version == nil:
		return nil, nil
	case mac != nil && version != nil:
		if id != nil {
			if canonical, ok := CanonicalRedfishBootInterfaceID(*id); !ok || canonical != *id {
				return nil, columnErr(index, fmt.Errorf("desired boot interface id is empty or noncanonical"))
			}
		}
		v, err := configversion.Parse(*version)
		if err != nil {
			return nil, columnErr("desired_boot_interface_version", err)
		}
		return &configversion.Versioned[MachineBootInterfaceTarget]{
			Value:   MachineBootInterfaceTargetFromParts(*mac, id),
			Version: v,
		}, nil
	}
	return nil, columnErr(index, fmt.Errorf("desired boot interface MAC and version must both be set or both be null, and an id requires a MAC"))
}

func decodeBootInterfaceSelection(desiredSet bool, source *BootInterfaceSelectionSource, updatedAt *time.Time) (*BootInterfaceSelection, error) {
	switch {
	case !desiredSet && source == nil && updatedAt == nil:
		return nil, nil
	case desiredSet && source != nil && *source == BootInterfaceSelectionSourceLegacyUnknown:
		return &BootInterfaceSelection{Source: *source, UpdatedAt: updatedAt}, nil
	case desiredSet && source != nil && updatedAt != nil:
		return &BootInterfaceSelection{Source: *source, UpdatedAt: updatedAt}, nil
	}
	return nil, columnErr("boot_interface_selection_(source,updated_at)",
		fmt.Errorf("boot interface selection source must be set exactly when a desired boot interface exists, and attributed selections require a selection time"))
}

func decodeBootInterfaceStatusObservation(version *string, observedAt *time.Time, assumed bool) (*BootInterfaceStatusObservation, error) {
	switch {
	case version == nil && observedAt == nil && !assumed:
		return nil, nil
	case version != nil && observedAt != nil:
		v, err := configversion.Parse(*version)
		if err != nil {
			return nil, columnErr("boot_interface_verified_version", err)
		}
		return &BootInterfaceStatusObservation{ConfigVersion: v, ObservedAt: *observedAt, Assumed: assumed}, nil
	}
	return nil, columnErr("boot_interface_(verified_version,observed_at,assumed)",
		fmt.Errorf("boot interface verified version and observation time must both be set or both be null, and assumed requires an observation"))
}
