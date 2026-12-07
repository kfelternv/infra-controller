package machinemodel

import (
	"bytes"
	"encoding/json"
)

// Additions the Ready arm of the machine state handler needs
// (crates/machine-controller/src/handler.rs:1384).

// HwSkuStatus is `status.hw_sku`: the decoded hw_sku_status column, nil when
// the column is NULL.
func (m *Machine) HwSkuStatus() (*SkuStatus, error) {
	raw := m.Row.HwSkuStatus
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, nil
	}
	var status SkuStatus
	if err := json.Unmarshal(raw, &status); err != nil {
		return nil, columnErr("hw_sku_status", err)
	}
	return &status, nil
}

// Health report sources and ids of the host update reports
// (machine_update_module.rs:22-29).
const (
	HostUpdateHealthProbeID          = "HostUpdateInProgress"
	HostUpdateHealthReportSource     = "host-update"
	HostFwUpdateHealthReportSource   = "host-fw-update"
	DpuFirmwareUpdateTarget          = "DpuFirmware"
	AutomaticFirmwareUpdateReference = "AutomaticDpuFirmwareUpdate"
	// SkuValidationHealthProbeID is HealthProbeId::sku_validation().
	SkuValidationHealthProbeID = "SkuValidation"
)
