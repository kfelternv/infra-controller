package server

import (
	"context"
	"database/sql"
	"net/netip"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/core"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinecreator"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/preingestion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
	"github.com/NVIDIA/infra-controller/nico-go/internal/siteexplorer"
)

// --- siteexplorer.Preallocator ----------------------------------------------

// preallocator implements siteexplorer.Preallocator on the Forge server's
// machine-interface port, so the site explorer and the DHCP handler write
// Fixed reservations through the same code. The retained boot interface
// window is the server's own (`retained_boot_interface_window`), the value
// the site explorer is configured with.
type preallocator struct{ core *core.Server }

var _ siteexplorer.Preallocator = preallocator{}

// TryPreallocateOne implements siteexplorer.Preallocator.
func (p preallocator) TryPreallocateOne(ctx context.Context, mac nettype.MAC, ip netip.Addr, interfaceType, kind string, _ *time.Duration) {
	p.core.TryPreallocateOne(ctx, mac, ip, interfaceType, kind)
}

var ipAllocationNames = map[siteexplorer.IPAllocation]string{
	siteexplorer.AllocUnset:    "",
	siteexplorer.AllocDynamic:  "dynamic",
	siteexplorer.AllocFixed:    "fixed",
	siteexplorer.AllocRetained: "retained",
}

// TryApplyExpectedInterface implements siteexplorer.Preallocator.
func (p preallocator) TryApplyExpectedInterface(ctx context.Context, machine *siteexplorer.ExpectedMachine, iface *siteexplorer.ExpectedInterface, _ *time.Duration) {
	p.core.TryApplyExpectedInterface(ctx, machine.ID, machine.BmcMacAddress, &core.ExpectedInterface{
		MacAddress:         iface.MacAddress,
		PhysicalIfname:     iface.PhysicalIfname,
		LogicalIfname:      iface.LogicalIfname,
		Role:               iface.Role.String(),
		IPAllocation:       ipAllocationNames[iface.IPAllocation],
		NetworkSegmentType: iface.NetworkSegmentType,
		NicType:            iface.NicType,
		FixedIP:            iface.FixedIP,
		FixedMask:          iface.FixedMask,
		FixedGateway:       iface.FixedGateway,
		Primary:            iface.Primary,
	})
}

// --- machinecreator.AdminAddressReconciler ----------------------------------

// adminAddresses implements machinecreator.AdminAddressReconciler with the
// Forge server's `reconcile_admin_addresses_after_commit`.
type adminAddresses struct{ core *core.Server }

func (a adminAddresses) ReconcileAdminAddressesAfterCommit(ctx context.Context, hostMachineID machinemodel.HostMachineID) error {
	_, err := a.core.ReconcileAdminAddressesAfterCommit(ctx, hostMachineID.String())
	return err
}

// --- machinecreator.BmcActions ----------------------------------------------

// bmcActions implements machinecreator.BmcActions: the Redfish actions
// `configure_host_dpus` issues, with the BMC root credentials stored for the
// interface's MAC (`BmcEndpointExplorer::set_nic_mode` and
// `redfish_power_control`).
type bmcActions struct {
	pool   *bmcexplorer.ActionsPool
	client *siteexplorer.ActionsBmcClient
}

var _ machinecreator.BmcActions = (*bmcActions)(nil)

// explorationError returns nil, not a typed nil, for no error.
func explorationError(err *explorermodel.EndpointExplorationError) error {
	if err == nil {
		return nil
	}
	return err
}

// SetNicMode implements machinecreator.BmcActions.
func (b *bmcActions) SetNicMode(ctx context.Context, target netip.AddrPort, interfaceMac nettype.MAC, _ *explorermodel.EndpointExplorationReport, mode explorermodel.BlueFieldOperatingMode) error {
	creds, credErr := b.pool.RootCredentials(ctx, interfaceMac)
	if credErr != nil {
		return credErr
	}
	client, err := b.pool.ClientWithCredentials(ctx, target, creds)
	if err != nil {
		return err
	}
	nicMode := bmcexplorer.NicModeDpu
	if mode == explorermodel.BlueFieldModeNic {
		nicMode = bmcexplorer.NicModeNic
	}
	return client.SetNicMode(ctx, nicMode)
}

// PowerCycle implements machinecreator.BmcActions.
func (b *bmcActions) PowerCycle(ctx context.Context, target netip.AddrPort, interfaceMac nettype.MAC, report *explorermodel.EndpointExplorationReport) error {
	return explorationError(b.client.RedfishPowerControl(ctx, target, &siteexplorer.MachineInterface{MacAddress: interfaceMac}, report, siteexplorer.ResetPowerCycle))
}

// FullPowerCycle implements machinecreator.BmcActions.
func (b *bmcActions) FullPowerCycle(ctx context.Context, target netip.AddrPort, interfaceMac nettype.MAC, report *explorermodel.EndpointExplorationReport) error {
	return explorationError(b.client.RedfishPowerControl(ctx, target, &siteexplorer.MachineInterface{MacAddress: interfaceMac}, report, siteexplorer.ResetFullPowerCycle))
}

// --- machinecreator.BmcRootCredentialSource ---------------------------------

// bmcRootCredentials implements machinecreator.BmcRootCredentialSource on
// the credential manager.
type bmcRootCredentials struct{ reader secrets.CredentialReader }

func (c bmcRootCredentials) BmcRootCredentials(ctx context.Context, bmcMac nettype.MAC) (*machinecreator.BmcCredentials, error) {
	creds, err := c.reader.GetCredentials(ctx, secrets.BmcCredentials{CredentialType: secrets.BmcRoot{BmcMacAddress: bmcMac}})
	if err != nil || creds == nil {
		return nil, err
	}
	return &machinecreator.BmcCredentials{Username: creds.Username, Password: creds.Password}, nil
}

// --- siteexplorer.FirmwareConfig --------------------------------------------

// firmwareConfig implements siteexplorer.FirmwareConfig on the configured
// firmware (`EndpointExplorationService::firmware_config_snapshot`): the
// static firmware config with the `host_firmware_config` rows merged in.
type firmwareConfig struct {
	pool     *sql.DB
	firmware *preingestion.FirmwareConfig
}

var _ siteexplorer.FirmwareConfig = (*firmwareConfig)(nil)

// Snapshot implements siteexplorer.FirmwareConfig.
func (f *firmwareConfig) Snapshot(ctx context.Context) (siteexplorer.FirmwareSnapshot, error) {
	overrides, err := preingestion.ListHostFirmwareConfigs(ctx, f.pool)
	if err != nil {
		return nil, err
	}
	return firmwareSnapshot{f.firmware.CreateSnapshotWithOverrides(overrides)}, nil
}

type firmwareSnapshot struct {
	snapshot *preingestion.FirmwareConfigSnapshot
}

// ParseVersions implements siteexplorer.FirmwareSnapshot:
// `find_fw_info_for_host_report` (crates/firmware/src/config.rs:94), then
// `EndpointExplorationReport::parse_versions`
// (crates/api-model/src/site_explorer/mod.rs:1575).
func (s firmwareSnapshot) ParseVersions(report *explorermodel.EndpointExplorationReport) (bool, []explorermodel.FirmwareComponentType) {
	// find_fw_info_for_host and find_version read only the report of the
	// endpoint they are given.
	endpoint := &explorermodel.ExploredEndpoint{Report: *report}
	fwInfo := s.snapshot.FindFwInfoForHost(endpoint)
	if fwInfo == nil {
		return false, nil
	}
	var notFound []explorermodel.FirmwareComponentType
	for fwType := range fwInfo.Components {
		if current := preingestion.FindVersion(endpoint, fwInfo, fwType); current != nil {
			if report.Versions == nil {
				report.Versions = map[explorermodel.FirmwareComponentType]string{}
			}
			report.Versions[fwType] = *current
		} else {
			notFound = append(notFound, fwType)
		}
	}
	return true, notFound
}
