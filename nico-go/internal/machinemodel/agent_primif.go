package machinemodel

import "github.com/NVIDIA/infra-controller/nico-go/internal/configversion"

// Additions the scout primary-interface path needs
// (crates/api-core/src/handlers/primary_interface.rs).

// PendingBootInterfaceConfigVersion is
// Machine::pending_boot_interface_config_version (machine/mod.rs:1387): the
// desired boot-interface version whose persisted convergence status is not
// current. ok is false when there is no desired target or it is verified.
func (m *Machine) PendingBootInterfaceConfigVersion() (version configversion.ConfigVersion, ok bool) {
	if m.DesiredBootInterface == nil {
		return configversion.ConfigVersion{}, false
	}
	desired := m.DesiredBootInterface.Version
	if m.BootInterfaceStatusObservation != nil && m.BootInterfaceStatusObservation.ConfigVersion == desired {
		return configversion.ConfigVersion{}, false
	}
	return desired, true
}

// BootInterfaceTargetMacAddress is MachineBootInterfaceTarget::mac_address
// (machine_boot_interface.rs:197).
func BootInterfaceTargetMacAddress(target MachineBootInterfaceTarget) MAC {
	switch t := target.(type) {
	case MachineBootInterfaceTargetPair:
		return t.Interface.MacAddress
	case MachineBootInterfaceTargetMacOnly:
		return t.MacAddress
	}
	return MAC{}
}

// BootInterfaceTargetInterfaceID is MachineBootInterfaceTarget::interface_id
// (machine_boot_interface.rs:205): the Redfish interface id of a Pair.
func BootInterfaceTargetInterfaceID(target MachineBootInterfaceTarget) (id string, ok bool) {
	if t, isPair := target.(MachineBootInterfaceTargetPair); isPair {
		return t.Interface.InterfaceID, true
	}
	return "", false
}
