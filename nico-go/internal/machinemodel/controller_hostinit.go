package machinemodel

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// Additions the HostInit states of the machine controller need.

// PredictedMachineInterface is model::predicted_machine_interface::
// PredictedMachineInterface (predicted_machine_interface.rs:27).
type PredictedMachineInterface struct {
	ID                         string
	MachineID                  string
	MacAddress                 MAC
	ExpectedNetworkSegmentType NetworkSegmentType
	BootInterfaceID            *string
	PrimaryInterface           bool
}

// BootInterface is PredictedMachineInterface::boot_interface
// (predicted_machine_interface.rs:48): the MAC with the recorded Redfish
// interface id; ok is false until the id has been captured.
func (p PredictedMachineInterface) BootInterface() (MachineBootInterface, bool) {
	if p.BootInterfaceID == nil || *p.BootInterfaceID == "" {
		return MachineBootInterface{}, false
	}
	return MachineBootInterface{MacAddress: p.MacAddress, InterfaceID: *p.BootInterfaceID}, true
}

// NetworkSegmentTypeFromDB decodes a `network_segment_type_t` label (sqlx
// rename_all = "snake_case", network_segment/mod.rs:294).
func NetworkSegmentTypeFromDB(label string) (NetworkSegmentType, error) {
	switch label {
	case "tenant":
		return NetworkSegmentTypeTenant, nil
	case "admin":
		return NetworkSegmentTypeAdmin, nil
	case "underlay":
		return NetworkSegmentTypeUnderlay, nil
	case "host_inband":
		return NetworkSegmentTypeHostInband, nil
	}
	return "", fmt.Errorf("invalid value %q for enum NetworkSegmentType", label)
}

// PickBootPrediction is pick_boot_prediction (machine/mod.rs:434): the
// declared primary prediction, else the sole non-underlay prediction.
func PickBootPrediction(predictions []PredictedMachineInterface) (PredictedMachineInterface, bool) {
	for _, p := range predictions {
		if p.PrimaryInterface {
			return p, true
		}
	}
	var (
		only  PredictedMachineInterface
		found bool
	)
	for _, p := range predictions {
		if p.ExpectedNetworkSegmentType == NetworkSegmentTypeUnderlay {
			continue
		}
		if found {
			return PredictedMachineInterface{}, false
		}
		only, found = p, true
	}
	return only, found
}

// hardwareInfoDmiView is the part of HardwareInfo is_dgx_h100 reads.
type hardwareInfoDmiView struct {
	DmiData *struct {
		SysVendor   string `json:"sys_vendor"`
		ProductName string `json:"product_name"`
	} `json:"dmi_data"`
}

// IsDgxH100 is `status.hardware_info.is_some_and(|hw| hw.is_dgx_h100())`
// (hardware_info.rs:488): the DMI data names an NVIDIA DGXH100. An error
// means the stored hardware info JSON does not have the shape Core decodes.
func (m *Machine) IsDgxH100() (bool, error) {
	if len(m.HardwareInfo) == 0 || bytes.Equal(bytes.TrimSpace(m.HardwareInfo), []byte("null")) {
		return false, nil
	}
	var view hardwareInfoDmiView
	if err := json.Unmarshal(m.HardwareInfo, &view); err != nil {
		return false, columnErr("topology", err)
	}
	return view.DmiData != nil && view.DmiData.SysVendor == "NVIDIA" && view.DmiData.ProductName == "DGXH100", nil
}

// RackProductFamily is the part of model::rack_type::RackProductFamily that
// from_hardware_model produces.
type RackProductFamily string

const (
	RackProductFamilyGb200 RackProductFamily = "gb200"
	RackProductFamilyGb300 RackProductFamily = "gb300"
)

// RackProductFamilyFromHardwareModel is
// RackProductFamily::from_hardware_model (rack_type.rs:120): the family a
// hardware model names with a whole token, when it names exactly one.
func RackProductFamilyFromHardwareModel(model string) (RackProductFamily, bool) {
	hasGb200, hasGb300 := false, false
	// split_ascii_whitespace
	for _, token := range strings.FieldsFunc(model, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == '\x0c' || r == '\r'
	}) {
		hasGb200 = hasGb200 || strings.EqualFold(token, "gb200")
		hasGb300 = hasGb300 || strings.EqualFold(token, "gb300")
	}
	switch {
	case hasGb200 && !hasGb300:
		return RackProductFamilyGb200, true
	case hasGb300 && !hasGb200:
		return RackProductFamilyGb300, true
	}
	return "", false
}
