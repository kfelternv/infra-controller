package siteexplorer

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// FindHostPfMacAddress is `ExploredEndpointExt::find_host_pf_mac_address`
// (explored_endpoint_ext.rs): the MAC of the pf0 interface a DPU exposes to
// its host. It tries the system's base MAC, then the DPU_SYS_IMAGE firmware
// inventory version, then (BlueField-3 only) the BMC eth0 MAC minus a fixed
// offset.
func FindHostPfMacAddress(endpoint *explorermodel.ExploredEndpoint) (nettype.MAC, error) {
	report := &endpoint.Report
	if len(report.Systems) > 0 && report.Systems[0].BaseMac != nil {
		return report.Systems[0].BaseMac.MAC(), nil
	}

	slog.Warn("ComputerSystem doesn't have base_mac, trying DPU_SYS_IMAGE method")
	mac, legacyErr := hostPfMacFromSysImage(report.Service)
	if legacyErr == nil {
		return mac, nil
	}

	if isBf4DpuReport(report) {
		slog.Warn("DPU_SYS_IMAGE derivation failed for BF4; expected PF0 base MAC from NDF0-patched systems[].base_mac, skipping BMC eth0 offset fallback")
		return nettype.MAC{}, legacyErr
	}

	if derived, ok := deriveBaseMacFromBmcEth0(report); ok {
		return derived, nil
	}
	return nettype.MAC{}, legacyErr
}

// GetHostPfMacAddress is `get_host_pf_mac_address`: the MAC, or nil with the
// failure logged.
func GetHostPfMacAddress(endpoint *explorermodel.ExploredEndpoint) *nettype.MAC {
	mac, err := FindHostPfMacAddress(endpoint)
	if err != nil {
		slog.Error("Failed to find base mac address for DPU", "error", err, "dpu_bmc_ip_address", endpoint.Address.String())
		return nil
	}
	return &mac
}

func hostPfMacFromSysImage(services []explorermodel.Service) (nettype.MAC, error) {
	version, err := getSysImageVersion(services)
	if err != nil {
		return nettype.MAC{}, err
	}
	legacyMac, err := getBaseMacFromSysImageVersion(version)
	if err != nil {
		return nettype.MAC{}, err
	}
	mac, err := explorermodel.SanitizedMAC(legacyMac)
	if err != nil {
		return nettype.MAC{}, fmt.Errorf("Failed to build sanitized MAC from legacy/service MAC: %v (source_mac: %s)", err, legacyMac)
	}
	return mac, nil
}

// getSysImageVersion is `get_sys_image_version`.
func getSysImageVersion(services []explorermodel.Service) (string, error) {
	var service *explorermodel.Service
	for i := range services {
		if services[i].ID == "FirmwareInventory" {
			service = &services[i]
			break
		}
	}
	if service == nil {
		return "", errors.New("Missing FirmwareInventory")
	}
	var image *explorermodel.Inventory
	for i := range service.Inventories {
		if service.Inventories[i].ID == "DPU_SYS_IMAGE" {
			image = &service.Inventories[i]
			break
		}
	}
	if image == nil {
		return "", errors.New("Missing DPU_SYS_IMAGE")
	}
	if image.Version == nil {
		return "", errors.New("Missing DPU_SYS_IMAGE version")
	}
	return *image.Version, nil
}

// getBaseMacFromSysImageVersion is `get_base_mac_from_sys_image_version`: a
// 19-byte `xxxx:xxxx:xxxx:xxxx` GUID whose middle four hex digits are
// dropped.
func getBaseMacFromSysImageVersion(sysImageVersion string) (string, error) {
	if len(sysImageVersion) != 19 {
		return "", fmt.Errorf("Invalid sys_image_version length: %d (%s)", len(sysImageVersion), sysImageVersion)
	}
	baseMac := strings.ReplaceAll(sysImageVersion, ":", "")
	if len(baseMac) != 16 {
		return "", fmt.Errorf("Invalid base_mac length from sys_image_version after removing ':': %d", len(baseMac))
	}
	return baseMac[:6] + baseMac[10:], nil
}

// isBf4DpuReport is `is_bf4_dpu_report`.
func isBf4DpuReport(report *explorermodel.EndpointExplorationReport) bool {
	if len(report.Systems) == 0 || !explorermodel.IsBluefieldSystem(&report.Systems[0]) {
		return false
	}
	hasBf4ChassisAndNic := false
	for i := range report.Chassis {
		chassis := &report.Chassis[i]
		if chassis.ID != "BlueField_0" {
			continue
		}
		for j := range chassis.NetworkAdapters {
			if chassis.NetworkAdapters[j].ID == "BlueField_NIC_0" {
				hasBf4ChassisAndNic = true
			}
		}
	}
	hasBf4BmcManagerID := false
	for i := range report.Managers {
		if report.Managers[i].ID == "BlueField_BMC_0" {
			hasBf4BmcManagerID = true
		}
	}
	return hasBf4ChassisAndNic && hasBf4BmcManagerID
}

// bf3Eth0ToBaseMacOffset is BF3_ETH0_TO_BASE_MAC_OFFSET, measured on
// BlueField-3.
const bf3Eth0ToBaseMacOffset uint64 = 0x25

// deriveBaseMacFromBmcEth0 is `derive_base_mac_from_bmc_eth0`.
func deriveBaseMacFromBmcEth0(report *explorermodel.EndpointExplorationReport) (nettype.MAC, bool) {
	// `bmc_eth0_to_base_mac_offset`: only BlueField-3 has a measured offset.
	model, ok := report.IdentifyDpu()
	if !ok || model != explorermodel.DpuModelBlueField3 {
		return nettype.MAC{}, false
	}

	var bmcEth0 *nettype.MAC
find:
	for i := range report.Managers {
		for j := range report.Managers[i].EthernetInterfaces {
			e := &report.Managers[i].EthernetInterfaces[j]
			if e.ID != nil && strings.EqualFold(*e.ID, "eth0") {
				// Rust takes the first eth0 and then its MAC.
				bmcEth0 = e.MACAddress
				break find
			}
		}
	}
	if bmcEth0 == nil {
		return nettype.MAC{}, false
	}

	if isLocallyAdministeredMac(*bmcEth0) {
		slog.Warn("BMC eth0 MAC is locally-administered (pre-sync?); skipping offset derivation",
			"bmc_eth0", bmcEth0.String())
		return nettype.MAC{}, false
	}

	value := macToU64(*bmcEth0)
	if value < bf3Eth0ToBaseMacOffset {
		return nettype.MAC{}, false
	}
	mac := u64ToMac(value - bf3Eth0ToBaseMacOffset)
	slog.Warn("derived DPU base MAC from BMC eth0 via offset fallback",
		"bmc_eth0", bmcEth0.String(), "derived", mac.String())
	return mac, true
}

// isLocallyAdministeredMac is `carbide_network::is_locally_administered_mac`.
func isLocallyAdministeredMac(mac nettype.MAC) bool { return mac[0]&0x02 != 0 }

// macToU64 is `mac_to_u64`.
func macToU64(mac nettype.MAC) uint64 {
	var v uint64
	for _, b := range mac {
		v = v<<8 | uint64(b)
	}
	return v
}

// u64ToMac is `u64_to_mac`: the low six bytes.
func u64ToMac(value uint64) nettype.MAC {
	return nettype.MAC{byte(value >> 40), byte(value >> 32), byte(value >> 24), byte(value >> 16), byte(value >> 8), byte(value)}
}
