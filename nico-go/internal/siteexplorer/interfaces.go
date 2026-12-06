package siteexplorer

import (
	"context"
	"net/netip"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/worklock"
)

// EndpointExplorer is Rust's `EndpointExplorer` trait: the Redfish crawl of
// one BMC. *bmcexplorer.Explorer implements it.
type EndpointExplorer interface {
	// LoadSiteWideBmcPassword is `load_sitewide_bmc_password`.
	LoadSiteWideBmcPassword(ctx context.Context) (bmcexplorer.SiteWideBmcPassword, *explorermodel.EndpointExplorationError)
	// ExploreEndpoint is `explore_endpoint`.
	ExploreEndpoint(ctx context.Context, req bmcexplorer.Request) (*explorermodel.EndpointExplorationReport, *explorermodel.EndpointExplorationError)
}

// ResetType is the Redfish reset action the loop asks of a BMC (Rust
// `libredfish::SystemPowerControl` as `ResetType`).
type ResetType string

const (
	ResetOn             ResetType = "On"
	ResetForceRestart   ResetType = "ForceRestart"
	ResetPowerCycle     ResetType = "PowerCycle"
	ResetFullPowerCycle ResetType = "FullPowerCycle"
)

// BmcClient is the part of Rust's `AuthenticatedBmc` trait the site explorer
// loop calls: authenticated actions on one BMC. target is the BMC's Redfish
// address, iface the machine interface holding it (its MAC keys the stored
// credentials) and report the endpoint's last exploration report, nil when
// there is none.
type BmcClient interface {
	// HaveCredentials is `have_credentials`: whether BMC root credentials
	// are stored for the interface's MAC.
	HaveCredentials(ctx context.Context, iface *MachineInterface) bool
	// RedfishResetBmc is `redfish_reset_bmc(target, iface, report, None)`.
	RedfishResetBmc(ctx context.Context, target netip.AddrPort, iface *MachineInterface, report *explorermodel.EndpointExplorationReport) *explorermodel.EndpointExplorationError
	// IpmitoolResetBmc is `ipmitool_reset_bmc`: a cold reset through IPMI.
	IpmitoolResetBmc(ctx context.Context, target netip.AddrPort, iface *MachineInterface) *explorermodel.EndpointExplorationError
	// RedfishGetPowerState is `redfish_get_power_state`. A nil state with a
	// nil error is a state NICo does not classify (Rust `Ok(None)` and a
	// `BmcPowerState` without a model equivalent).
	RedfishGetPowerState(ctx context.Context, target netip.AddrPort, iface *MachineInterface, report *explorermodel.EndpointExplorationReport) (*explorermodel.PowerState, *explorermodel.EndpointExplorationError)
	// RedfishPowerControl is `redfish_power_control`.
	RedfishPowerControl(ctx context.Context, target netip.AddrPort, iface *MachineInterface, report *explorermodel.EndpointExplorationReport, action ResetType) *explorermodel.EndpointExplorationError
	// IsViking is `is_viking`.
	IsViking(ctx context.Context, target netip.AddrPort, iface *MachineInterface) (bool, *explorermodel.EndpointExplorationError)
	// ClearNvram is `clear_nvram`.
	ClearNvram(ctx context.Context, target netip.AddrPort, iface *MachineInterface, report *explorermodel.EndpointExplorationReport) *explorermodel.EndpointExplorationError
	// MachineSetup is `machine_setup(target, iface, report, None)`.
	MachineSetup(ctx context.Context, target netip.AddrPort, iface *MachineInterface, report *explorermodel.EndpointExplorationReport) *explorermodel.EndpointExplorationError
}

// FirmwareConfig yields the firmware configuration the reports of one
// iteration are enriched with (Rust
// `EndpointExplorationService::firmware_config_snapshot`: the static
// firmware config with the `host_firmware_configs` overrides).
type FirmwareConfig interface {
	Snapshot(ctx context.Context) (FirmwareSnapshot, error)
}

// FirmwareSnapshot is Rust's `FirmwareConfigSnapshot` as report enrichment
// uses it.
type FirmwareSnapshot interface {
	// ParseVersions is `find_fw_info_for_host_report` followed, when a
	// firmware entry matches the report, by `report.parse_versions`: it
	// fills report.Versions and returns the components whose version is
	// missing. found is false when no entry matches; the report must then be
	// left untouched (the caller clears its versions).
	ParseVersions(report *explorermodel.EndpointExplorationReport) (found bool, componentsWithoutVersion []explorermodel.FirmwareComponentType)
}

// NoFirmwareConfig is a firmware configuration without any entry: no report
// matches, so every explored host's versions are cleared, exactly as Core
// behaves when its firmware configuration is empty.
type NoFirmwareConfig struct{}

// Snapshot implements FirmwareConfig.
func (NoFirmwareConfig) Snapshot(context.Context) (FirmwareSnapshot, error) {
	return NoFirmwareConfig{}, nil
}

// ParseVersions implements FirmwareSnapshot.
func (NoFirmwareConfig) ParseVersions(*explorermodel.EndpointExplorationReport) (bool, []explorermodel.FirmwareComponentType) {
	return false, nil
}

// Preallocator creates the Fixed address reservations the site explorer
// declares before it scans (Rust `try_preallocate_one` and
// `try_apply_expected_interface` in machine_interfaces.rs). Every failure is
// the implementation's to log: Rust only warns and carries on.
type Preallocator interface {
	// TryPreallocateOne is `try_preallocate_one`: in its own transaction,
	// `preallocate_bmc_machine_interface` for InterfaceTypeBmc or
	// `preallocate_machine_interface` for InterfaceTypeData. kind names the
	// declaration in logs ("expected_switch BMC", "expected_switch NVOS",
	// "expected_power_shelf BMC").
	TryPreallocateOne(ctx context.Context, mac nettype.MAC, ip netip.Addr, interfaceType string, kind string, retainedBootInterfaceWindow *time.Duration)
	// TryApplyExpectedInterface is `try_apply_expected_interface` after its
	// two early returns (the interface has a MAC and resolves to a Fixed
	// allocation): in its own transaction, lock the expected machine
	// (`expected_machine::find_for_update`), roll back unless the declaration
	// is still current (iface is the machine's effective Host BMC when its
	// MAC is the BMC MAC, else one of its interfaces, and the BMC MAC is
	// unchanged), then `preallocate_expected_machine_interface`.
	TryApplyExpectedInterface(ctx context.Context, machine *ExpectedMachine, iface *ExpectedInterface, retainedBootInterfaceWindow *time.Duration)
}

// IdentifiedHost is Rust's `IdentifiedManagedHost` as `explore_site` returns
// it: an explored managed host and the host BMC's report.
type IdentifiedHost struct {
	ExploredHost explorermodel.ExploredManagedHost
	Report       explorermodel.EndpointExplorationReport
}

// MachineCreatorInput is everything `explore_site` has in hand after
// `identify_machines_to_ingest`.
type MachineCreatorInput struct {
	// Metrics is the iteration's metrics. The hook records what its steps
	// record in Rust: the "identify_managed_hosts" and "reconcile_hosts"
	// phase latencies, ExplorationIdentifiedManagedHosts, CreatedMachines,
	// CreateMachinesLatency, RackHostFill, the switch and power shelf
	// counters and latencies, pairing blockers and DPU migration signals.
	Metrics *Metrics
	// ExploredDpus are the DPU endpoints that passed can_ingest_dpu_endpoint,
	// by BMC address.
	ExploredDpus map[netip.Addr]*explorermodel.ExploredEndpoint
	// ExploredHosts are the host endpoints that passed
	// can_ingest_host_endpoint, by BMC address.
	ExploredHosts map[netip.Addr]*explorermodel.ExploredEndpoint
	// AlreadyIngestedBmcIPs are the BMC addresses that already belong to an
	// ingested machine, read once at the start of identify_machines_to_ingest.
	AlreadyIngestedBmcIPs map[netip.Addr]struct{}
	// Index matches expected machines, switches and power shelves to the
	// scannable interfaces and holds the endpoints loaded at the start of
	// the iteration.
	Index *ExploredEndpointIndex
	// SuppressedBmcMacs are the BMC MACs suppressed for the site explorer.
	SuppressedBmcMacs map[nettype.MAC]struct{}
	// DpfProvisioningBmcMacs are the BMC MACs suppressed by DPF provisioning.
	DpfProvisioningBmcMacs map[nettype.MAC]struct{}
	// ExploredThisRun are the addresses probed in this iteration.
	ExploredThisRun map[netip.Addr]struct{}
	// RefreshedThisRun are the addresses whose report the database accepted
	// in this iteration.
	RefreshedThisRun map[netip.Addr]struct{}
}

// MachineCreator is the hook for `explore_site` steps 5-10, called once per
// iteration right after `identify_machines_to_ingest`: match hosts and DPUs
// (`NicBootInterfaces`, `HostDpuMatches`, `configure_host_dpus`),
// `MachineCreator::identify_managed_hosts`, persist the identified managed
// hosts and boot interfaces in one transaction,
// `InventoryCreator::create_hosts`, `HostReconciler::run_single_iteration`
// (its error is only logged) and
// `InventoryCreator::create_switches_and_power_shelves`.
//
// It returns the identified managed hosts, which the audit counts and the
// iteration returns. An error is the one Rust propagates with `?` from these
// steps and fails the iteration.
type MachineCreator interface {
	IdentifyAndCreate(ctx context.Context, in *MachineCreatorInput) ([]IdentifiedHost, error)
}

// MachineLocationReconciler is Rust's
// `MachineLocationReconciler::reconcile_machine_locations`: reconciles the
// RMS location of the identified hosts. Its error is only logged.
type MachineLocationReconciler interface {
	ReconcileMachineLocations(ctx context.Context, hostBmcIPs []netip.Addr) error
}

// WorkLocker is the work lock manager the iteration lock is taken from.
// *worklock.Handle implements it.
type WorkLocker interface {
	TryAcquireLock(ctx context.Context, workKey string) (*worklock.WorkLock, error)
}
