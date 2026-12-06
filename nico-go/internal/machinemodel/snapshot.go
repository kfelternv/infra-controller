package machinemodel

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// ManagedHostStateSnapshot (mod.rs:156) is one row of the managed host
// snapshot query: the host, its DPUs and the rack's health overrides.
//
// Not ported: the instance snapshot is kept as the raw `instance` column
// (Core decodes it to InstanceSnapshot and aggregates the DPUs' instance
// network and extension service observations into it), dpa interface
// snapshots, and aggregate_health, which Core derives from a
// HostHealthConfig after loading. AggregateHealth stays nil until a caller
// sets it.
type ManagedHostStateSnapshot struct {
	HostSnapshot *Machine
	DpuSnapshots []*Machine
	// Instance is the raw `instance` column; nil if the query did not
	// select one or the host has no instance.
	Instance json.RawMessage
	// ServiceVpcChainSelectors is the raw `service_vpc_chain_selectors`
	// column, selected together with `instance`.
	ServiceVpcChainSelectors json.RawMessage
	ManagedState             ManagedHostState
	AggregateHealth          *HealthReport
	RackHealthOverrides      *HealthReportSources
}

// MissingPrimaryDpuError is ManagedHostStateSnapshotError::MissingPrimaryDpu.
type MissingPrimaryDpuError struct {
	HostID MachineID
	DpuID  DpuMachineID
}

func (e *MissingPrimaryDpuError) Error() string {
	return fmt.Sprintf("host %s primary interface references DPU %s, which is not among its DPU snapshots", e.HostID, e.DpuID)
}

// PrimaryInterfaceMissingError is
// ManagedHostStateSnapshotError::PrimaryInterfaceMissing.
type PrimaryInterfaceMissingError struct{ HostID MachineID }

func (e *PrimaryInterfaceMissingError) Error() string {
	return fmt.Sprintf("host %s has managed DPUs but no primary interface", e.HostID)
}

// DecodeManagedHostStateSnapshot is `FromRow for ManagedHostStateSnapshot`
// (mod.rs:176). hostSnapshot, dpuSnapshots and rackHealthOverrides are the
// JSON text of the columns of the same name; instance and selectors are the
// optional `instance` and `service_vpc_chain_selectors` columns.
func DecodeManagedHostStateSnapshot(hostSnapshot, dpuSnapshots, rackHealthOverrides, instance, selectors []byte) (*ManagedHostStateSnapshot, error) {
	host, err := DecodeMachine(hostSnapshot)
	if err != nil {
		return nil, columnErr("host_snapshot", err)
	}
	if host.ID.IsDpu() {
		// try_into_subtype::<HostMachine>
		return nil, columnErr("id", &InvalidMachineTypeError{Expected: "host", Actual: host.ID})
	}

	// Vec<Option<MachineSnapshotPgJson>>: the LEFT JOIN yields [null] for a
	// host without DPUs.
	var dpuRows []*MachineSnapshotPgJson
	if err := Unmarshal(dpuSnapshots, &dpuRows); err != nil {
		return nil, columnErr("dpu_snapshots", err)
	}
	snap := &ManagedHostStateSnapshot{HostSnapshot: host, ManagedState: host.State.Value}
	for _, row := range dpuRows {
		if row == nil {
			continue
		}
		dpu, err := MachineFromRow(*row)
		if err != nil {
			return nil, err
		}
		if !dpu.ID.IsDpu() {
			return nil, columnErr("id", &InvalidMachineTypeError{Expected: "dpu", Actual: dpu.ID})
		}
		snap.DpuSnapshots = append(snap.DpuSnapshots, dpu)
	}

	var overrides []*rackHealthOverridesRow
	if err := Unmarshal(rackHealthOverrides, &overrides); err != nil {
		return nil, columnErr("rack_health_overrides", err)
	}
	if len(overrides) > 0 && overrides[0] != nil {
		o := overrides[0].JSON
		if o.Replace != nil || len(o.Merges) > 0 {
			snap.RackHealthOverrides = &o
		}
	}

	if len(instance) > 0 && string(instance) != "null" {
		snap.Instance = append(json.RawMessage(nil), instance...)
		snap.ServiceVpcChainSelectors = append(json.RawMessage(nil), selectors...)
	}

	if err := snap.sortDpuSnapshots(); err != nil {
		return nil, err
	}
	return snap, nil
}

type rackHealthOverridesRow struct {
	JSON HealthReportSources `serde:"json"`
}

// sortDpuSnapshots is ManagedHostStateSnapshot::sort_dpu_snapshots
// (mod.rs:921): by the host PCI slot of each DPU's factory MAC, DPUs
// without a slot next, DPUs without a factory MAC last; then the primary
// DPU first.
func (s *ManagedHostStateSnapshot) sortDpuSnapshots() error {
	macPci := map[nettype.MAC]*string{}
	if len(s.HostSnapshot.HardwareInfo) > 0 {
		var hi hardwareInfoView
		if err := json.Unmarshal(s.HostSnapshot.HardwareInfo, &hi); err != nil {
			return columnErr("host_snapshot", err)
		}
		for _, ni := range hi.NetworkInterfaces {
			mac, err := nettype.ParseMAC(ni.MacAddress)
			if err != nil {
				// Core reads this with carbide_network::deserialize_mlx_mac,
				// which is not ported; an address this parser does not
				// accept is left out of the slot map.
				continue
			}
			var slot *string
			if ni.PciProperties != nil {
				slot = ni.PciProperties.Slot
			}
			macPci[mac] = slot
		}
	}

	type key struct {
		noMac, noSlot bool
		slot          string
	}
	keys := make(map[*Machine]key, len(s.DpuSnapshots))
	for _, dpu := range s.DpuSnapshots {
		k := key{noMac: true, noSlot: true}
		if len(dpu.HardwareInfo) > 0 {
			var hi hardwareInfoView
			if err := json.Unmarshal(dpu.HardwareInfo, &hi); err != nil {
				return columnErr("dpu_snapshots", err)
			}
			if hi.DpuInfo != nil {
				if mac, err := nettype.ParseMAC(hi.DpuInfo.FactoryMacAddress); err == nil {
					k.noMac = false
					if slot := macPci[mac]; slot != nil {
						k.noSlot, k.slot = false, *slot
					}
				}
			}
		}
		keys[dpu] = k
	}
	sort.SliceStable(s.DpuSnapshots, func(i, j int) bool {
		a, b := keys[s.DpuSnapshots[i]], keys[s.DpuSnapshots[j]]
		if a.noMac != b.noMac {
			return !a.noMac
		}
		if a.noSlot != b.noSlot {
			return !a.noSlot
		}
		return a.slot < b.slot
	})

	var primary *MachineInterfaceSnapshot
	for i := range s.HostSnapshot.Row.Interfaces {
		if s.HostSnapshot.Row.Interfaces[i].PrimaryInterface {
			primary = &s.HostSnapshot.Row.Interfaces[i]
			break
		}
	}
	switch {
	case primary != nil && primary.AttachedDpuMachineID != nil:
		id := *primary.AttachedDpuMachineID
		index := -1
		for i, dpu := range s.DpuSnapshots {
			if dpu.ID == id.MachineID {
				index = i
				break
			}
		}
		if index < 0 {
			return &MissingPrimaryDpuError{HostID: s.HostSnapshot.ID, DpuID: id}
		}
		if index != 0 {
			dpu := s.DpuSnapshots[index]
			copy(s.DpuSnapshots[1:index+1], s.DpuSnapshots[:index])
			s.DpuSnapshots[0] = dpu
		}
	case primary == nil && len(s.DpuSnapshots) > 0:
		return &PrimaryInterfaceMissingError{HostID: s.HostSnapshot.ID}
	}
	return nil
}

// IsBf2DpuPartNumber is site_explorer::is_bf2_dpu_part_number.
func IsBf2DpuPartNumber(partNumber string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(partNumber)), "mbf2")
}
