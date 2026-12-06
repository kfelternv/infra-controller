// Package machinecreator is the Go port of the part of NICo Core's site
// explorer that turns explored BMC endpoints into inventory: steps 5-10 of
// `explore_site` (crates/site-explorer/src/lib.rs). It matches hosts with
// their DPUs, applies the DPU operating mode, identifies managed hosts,
// persists `explored_managed_hosts` and boot interfaces, and creates machines,
// switches, power shelves and racks with Core's SQL on Core's schema.
//
// The package does not import the site explorer loop or the explored-endpoint
// model and SQL layer. Its inputs are the small types in this file; each
// field names the Rust field it carries.
package machinecreator

import (
	"context"
	"net/netip"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// Querier is what *sql.DB, *sql.Tx and *sql.Conn have in common.
type Querier = machinedb.Querier

// Endpoint is the part of Rust's `ExploredEndpoint` this package reads.
type Endpoint struct {
	// Address is `ExploredEndpoint.address`.
	Address netip.Addr
	// Report is `ExploredEndpoint.report`. Machine creation writes the
	// predicted host id into a host report (`generate_machine_id(true)`).
	Report *explorermodel.EndpointExplorationReport
	// LastRedfishPowercycle is `ExploredEndpoint.last_redfish_powercycle`.
	LastRedfishPowercycle *time.Time
	// HostPfMacAddress is `ExploredEndpointExt::get_host_pf_mac_address()`
	// of the endpoint (explored_endpoint_ext.rs:122): the MAC a DPU exposes
	// to its host. Only read on DPU endpoints.
	HostPfMacAddress *nettype.MAC
}

// HostDpuPolicy is `model::expected_machine::HostDpuPolicy`.
type HostDpuPolicy int

const (
	// PolicyManage is `Manage` (Postgres `dpu_mode`).
	PolicyManage HostDpuPolicy = iota
	// PolicyNic is `Nic` (Postgres `nic_mode`).
	PolicyNic
	// PolicyIgnore is `Ignore` (Postgres `no_dpu`).
	PolicyIgnore
)

// HostDpuPolicyFromDB maps the stored `dpu_mode_t` value.
func HostDpuPolicyFromDB(s string) (HostDpuPolicy, bool) {
	switch s {
	case "dpu_mode":
		return PolicyManage, true
	case "nic_mode":
		return PolicyNic, true
	case "no_dpu":
		return PolicyIgnore, true
	}
	return PolicyManage, false
}

// String is Rust's `Debug` name of the variant.
func (p HostDpuPolicy) String() string { return [...]string{"Manage", "Nic", "Ignore"}[p] }

// ResolveHostDpuPolicy is `HostDpuPolicy::resolve`: per-host Nic and Ignore
// override the site; per-host Manage or no declaration inherits the site; no
// site declaration is Manage.
func ResolveHostDpuPolicy(perHost, site *HostDpuPolicy) HostDpuPolicy {
	if perHost != nil && (*perHost == PolicyNic || *perHost == PolicyIgnore) {
		return *perHost
	}
	if site != nil {
		return *site
	}
	return PolicyManage
}

// ExpectsManagedDpus is `HostDpuPolicy::expects_managed_dpus`.
func (p HostDpuPolicy) ExpectsManagedDpus() bool { return p == PolicyManage }

// ExpectedInterface is the part of `model::expected_machine::ExpectedInterface`
// this package reads.
type ExpectedInterface struct {
	// MacAddress is `mac_address`.
	MacAddress *nettype.MAC
	// IsHost is `role.is_host()`.
	IsHost bool
	// Primary is `primary`.
	Primary *bool
}

// ExpectedMachine is the part of `ExpectedMachine` (with its
// `ExpectedMachineData`) this package reads.
type ExpectedMachine struct {
	// BmcMacAddress is `bmc_mac_address`.
	BmcMacAddress nettype.MAC
	// DpuPolicy is `data.dpu_policy`.
	DpuPolicy HostDpuPolicy
	// FallbackDpuSerialNumbers is `data.fallback_dpu_serial_numbers`.
	FallbackDpuSerialNumbers []string
	// Interfaces is `data.interfaces`, in declaration order.
	Interfaces []ExpectedInterface
	// Data is what `db::machine::create` reads of `data`: metadata, rack_id,
	// sku_id, dpf_enabled, host_lifecycle_profile and the interfaces' NIC
	// type and logical name.
	Data machinedb.ExpectedMachineData
}

// DeclaredPrimaryMac is `ExpectedMachineData::declared_primary_mac`: the MAC
// of the first Host-role interface declared `primary = true`.
func (m *ExpectedMachine) DeclaredPrimaryMac() *nettype.MAC {
	for i := range m.Interfaces {
		if m.Interfaces[i].IsHost && m.Interfaces[i].Primary != nil && *m.Interfaces[i].Primary {
			return m.Interfaces[i].MacAddress
		}
	}
	return nil
}

// ExpectedSwitch is the part of `ExpectedSwitch` switch creation reads.
type ExpectedSwitch struct {
	// ExpectedSwitchID is `expected_switch_id`.
	ExpectedSwitchID *string
	// BmcMacAddress is `bmc_mac_address`.
	BmcMacAddress nettype.MAC
	// SerialNumber is `serial_number`.
	SerialNumber string
	// Metadata is `metadata`.
	Metadata Metadata
	// RackID is `rack_id`.
	RackID *string
	// NvosMacAddresses is `nvos_mac_addresses()`.
	NvosMacAddresses []nettype.MAC
	// BmcRetainCredentials is `bmc_retain_credentials`.
	BmcRetainCredentials *bool
}

// ExpectedPowerShelf is the part of `ExpectedPowerShelf` power shelf
// creation reads.
type ExpectedPowerShelf struct {
	// ExpectedPowerShelfID is `expected_power_shelf_id`.
	ExpectedPowerShelfID *string
	// BmcMacAddress is `bmc_mac_address`.
	BmcMacAddress nettype.MAC
	// SerialNumber is `serial_number`.
	SerialNumber string
	// Metadata is `metadata`.
	Metadata Metadata
	// RackID is `rack_id`.
	RackID *string
}

// Metadata is `model::metadata::Metadata`.
type Metadata struct {
	Name        string
	Description string
	Labels      map[string]string
}

// ExpectedIndex is the part of Rust's `ExploredEndpointIndex` this package
// reads.
type ExpectedIndex interface {
	// MatchedExpectedMachine is `matched_expected_machine(&bmc_ip)`.
	MatchedExpectedMachine(bmcIP netip.Addr) *ExpectedMachine
	// MatchedExpectedSwitch is `matched_expected_switch(&bmc_ip)`.
	MatchedExpectedSwitch(bmcIP netip.Addr) *ExpectedSwitch
	// MatchedExpectedPowerShelf is `matched_expected_power_shelf(&bmc_ip)`.
	MatchedExpectedPowerShelf(bmcIP netip.Addr) *ExpectedPowerShelf
	// UnderlayInterfaceMac is `underlay_interface(&bmc_ip)` reduced to its
	// `mac_address`.
	UnderlayInterfaceMac(bmcIP netip.Addr) (nettype.MAC, bool)
	// UnderlayInterfaceHasMachine is
	// `underlay_interface(&bmc_ip).is_some_and(|i| i.machine_id.is_some())`.
	UnderlayInterfaceHasMachine(bmcIP netip.Addr) bool
	// ExpectedHostsPerRack is `expected_hosts_per_rack()`.
	ExpectedHostsPerRack() map[string]int
}

// BmcActions are the Redfish actions `configure_host_dpus` issues (Rust
// `AuthenticatedBmc::set_nic_mode` and `redfish_power_control`). interfaceMac
// is the MAC of the machine interface holding the BMC address: it keys the
// stored BMC credentials.
type BmcActions interface {
	// SetNicMode is `set_nic_mode(target, interface, Some(report), mode)`.
	SetNicMode(ctx context.Context, target netip.AddrPort, interfaceMac nettype.MAC, report *explorermodel.EndpointExplorationReport, mode explorermodel.BlueFieldOperatingMode) error
	// PowerCycle is `redfish_power_control(.., ResetType::PowerCycle)`.
	PowerCycle(ctx context.Context, target netip.AddrPort, interfaceMac nettype.MAC, report *explorermodel.EndpointExplorationReport) error
	// FullPowerCycle is `redfish_power_control(.., ResetType::FullPowerCycle)`
	// (libredfish `ACPowercycle`).
	FullPowerCycle(ctx context.Context, target netip.AddrPort, interfaceMac nettype.MAC, report *explorermodel.EndpointExplorationReport) error
}

// Pairing blocker reasons (`PairingBlockerReason` labels).
const (
	BlockerManualPowerCycleRequired = "manual_power_cycle_required"
	BlockerBootInterfaceMacMismatch = "boot_interface_mac_mismatch"
	BlockerNoDpuReportedByHost      = "no_dpu_reported_by_host"
)

// DPU migration signals (`DpuMigrationSignal` labels).
const (
	SignalModeMismatchFound       = "mode_mismatch_found"
	SignalSetNicModeIssued        = "set_nic_mode_issued"
	SignalResetRequested          = "reset_requested"
	SignalRegisteredZeroDpuForNic = "registered_zero_dpu_for_nic_mode"
)

// RackHostFill is Rust's `RackHostFill`.
type RackHostFill struct {
	Expected           int
	AllHostsIngested   int
	CompletableThisRun int
}

// NamedDuration is one `record_phase_latency` call.
type NamedDuration struct {
	Name     string
	Duration time.Duration
}

// Metrics are the `SiteExplorationMetrics` fields steps 5-10 write.
type Metrics struct {
	// HostDpuPairingBlockers counts `increment_host_dpu_pairing_blocker`.
	HostDpuPairingBlockers map[string]int
	// DpuMigrationSignals counts `increment_dpu_migration_signal`.
	DpuMigrationSignals map[string]int
	// PhaseLatency are the `record_phase_latency` calls, in order.
	PhaseLatency []NamedDuration
	// ExplorationIdentifiedManagedHosts is `exploration_identified_managed_hosts`.
	ExplorationIdentifiedManagedHosts int
	// CreatedMachines is `created_machines`.
	CreatedMachines int
	// CreateMachinesLatency is `create_machines_latency`.
	CreateMachinesLatency *time.Duration
	// RackHostFill is `rack_host_fill`.
	RackHostFill *RackHostFill
	// CreatedPowerShelvesCount is `created_power_shelves_count`.
	CreatedPowerShelvesCount int
	// CreatedSwitchesCount is `created_switches_count`.
	CreatedSwitchesCount int
	// CreatePowerShelvesLatency is `create_power_shelves_latency`.
	CreatePowerShelvesLatency *time.Duration
	// CreateSwitchesLatency is `create_switches_latency`.
	CreateSwitchesLatency *time.Duration
}

// NewMetrics returns empty metrics.
func NewMetrics() *Metrics {
	return &Metrics{HostDpuPairingBlockers: map[string]int{}, DpuMigrationSignals: map[string]int{}}
}

func (m *Metrics) blocker(reason string) { m.HostDpuPairingBlockers[reason]++ }
func (m *Metrics) signal(signal string)  { m.DpuMigrationSignals[signal]++ }
func (m *Metrics) phase(name string, d time.Duration) {
	m.PhaseLatency = append(m.PhaseLatency, NamedDuration{name, d})
}
