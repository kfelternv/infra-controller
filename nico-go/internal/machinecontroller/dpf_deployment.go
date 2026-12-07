package machinecontroller

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"strings"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/dpf"
	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// Selecting the DPF deployment of a host: crates/machine-controller/src/dpf/deployment.rs.
//
// Not ported: validate_reprovision_compatibility (dpf/deployment.rs:119),
// whose callers (DPU reprovisioning through DPF) are not ported.

// The only deployment migration Core supports: generic BF3 becomes GB200 BF3
// (DEPLOYMENT_MIGRATION_SOURCE, DEPLOYMENT_MIGRATION_TARGET;
// dpf/deployment.rs:38).
const (
	dpfDeploymentMigrationSource = dpf.DeploymentBf3
	dpfDeploymentMigrationTarget = dpf.DeploymentBf3Gb200
)

// dpfReprovisionCompatibilityTimeout is REPROVISION_COMPATIBILITY_TIMEOUT
// (dpf/deployment.rs:43), the statement cap of a deployment read.
const dpfReprovisionCompatibilityTimeout = 30 * time.Second

// dpfDeploymentReadTxn is DeploymentReadConnection::acquire + begin
// (dpf/deployment.rs:53): a transaction on its own connection with the
// transaction-local statement cap.
//
// Core detaches the connection from the pool when a read fails, so a
// cancelled query cannot hold a pool slot. database/sql closes a connection
// whose transaction was rolled back after a context cancellation itself, so
// there is no separate detach here.
func dpfDeploymentReadTxn(ctx context.Context, pool *sql.DB) (*sql.Tx, error) {
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		return nil, dbErr(err)
	}
	if err := machinedb.DpfSetDeploymentReadTimeout(ctx, tx, dpfReprovisionCompatibilityTimeout); err != nil {
		_ = tx.Rollback()
		return nil, dbErr(err)
	}
	return tx, nil
}

// dpfExpectedMachineForHost is expected_machine_for_host
// (dpf/deployment.rs:212), which get_expected_machine_for_mh
// (handler.rs:3258) forwards to: the host's expected machine by its BMC MAC,
// nil when it has none.
func dpfExpectedMachineForHost(ctx context.Context, snap *Snapshot, hctx *HandlerContext) (*machinedb.DpfExpectedMachine, error) {
	bmcMac := snap.HostSnapshot.Row.BmcInfo.Mac
	if bmcMac == nil {
		slog.Error("Cannot look up expected inventory without the host BMC MAC address",
			"machine_id", snap.HostSnapshot.ID.String())
		return nil, statecontroller.MissingData(snap.HostSnapshot.ID.String(), "bmc_mac_address")
	}
	tx, err := dpfDeploymentReadTxn(ctx, hctx.Services.DB)
	if err != nil {
		return nil, err
	}
	expected, err := machinedb.DpfExpectedMachineByBmcMac(ctx, tx, *bmcMac)
	if err != nil {
		_ = tx.Rollback()
		slog.Error("Failed to look up expected inventory",
			"machine_id", snap.HostSnapshot.ID.String(), "bmc_mac_address", bmcMac.String(), "error", err)
		return nil, statecontroller.DBError(err)
	}
	if err := tx.Commit(); err != nil {
		return nil, dbErr(err)
	}
	return expected, nil
}

// dpfHostProductFamily is host_product_family (dpf/deployment.rs:251): the
// product family Site Explorer reported, or the one of the configured rack
// profile when that report does not name a known family. ok is false when
// neither names one.
func (h *Handler) dpfHostProductFamily(ctx context.Context, snap *Snapshot, hctx *HandlerContext) (family machinemodel.RackProductFamily, ok bool, err error) {
	tx, err := dpfDeploymentReadTxn(ctx, hctx.Services.DB)
	if err != nil {
		return "", false, err
	}
	rollback := func(err error) (machinemodel.RackProductFamily, bool, error) {
		_ = tx.Rollback()
		return "", false, dbErr(err)
	}

	if ip := snap.HostSnapshot.Row.BmcInfo.IP; ip != nil {
		endpoints, err := exploredb.FindByIPs(ctx, tx, []netip.Addr{ip.Addr})
		if err != nil {
			return rollback(err)
		}
		if len(endpoints) > 0 {
			if model, ok := endpoints[0].Report.ModelName(); ok {
				if family, ok := machinemodel.RackProductFamilyFromHardwareModel(model); ok {
					if err := tx.Commit(); err != nil {
						return "", false, dbErr(err)
					}
					return family, true, nil
				}
			}
		}
	}

	rackID := snap.HostSnapshot.Row.RackID
	if rackID == nil {
		if err := tx.Commit(); err != nil {
			return "", false, dbErr(err)
		}
		return "", false, nil
	}
	profileID, found, err := machinedb.DpfRackProfileID(ctx, tx, *rackID)
	if err != nil {
		return rollback(err)
	}
	if err := tx.Commit(); err != nil {
		return "", false, dbErr(err)
	}
	if !found || profileID == nil {
		return "", false, nil
	}
	productFamily, ok := h.site.RackProfileProductFamilies[*profileID]
	if !ok {
		return "", false, nil
	}
	// A profile without a product_family is in the map with an empty value.
	if productFamily == "" {
		return "", false, nil
	}
	return machinemodel.RackProductFamily(productFamily), true, nil
}

// dpfDeploymentTypesForHost is deployment_types_for_host
// (dpf/deployment.rs:306): one deployment type per entry of
// snap.DpuSnapshots, in their order. Expected CX9 inventory selects Astra
// for BF4 before discovered DPA interfaces are available.
func (h *Handler) dpfDeploymentTypesForHost(ctx context.Context, snap *Snapshot, hctx *HandlerContext, sdk DpfOperations, expected *machinedb.DpfExpectedMachine) ([]dpf.DeploymentType, error) {
	family, hasFamily, err := h.dpfHostProductFamily(ctx, snap, hctx)
	if err != nil {
		return nil, err
	}
	astraNics := false
	if expected != nil {
		for _, nicType := range expected.NicTypes {
			if nicType != nil && *nicType == "CX9" {
				astraNics = true
				break
			}
		}
	}
	types := make([]dpf.DeploymentType, 0, len(snap.DpuSnapshots))
	for _, dpu := range snap.DpuSnapshots {
		base, err := sdk.DeploymentTypeForDpu(dpu, astraNics)
		if err != nil {
			return nil, dpfError(err)
		}
		partNumber, hasPartNumber, err := dpfDpuPartNumber(dpu)
		if err != nil {
			return nil, err
		}
		types = append(types, dpfDeploymentTypeForDpuProfile(base, family, hasFamily, partNumber, hasPartNumber))
	}
	return types, nil
}

// dpfDpuPartNumber is `hardware_info?.dpu_info.as_ref()?.part_number` of
// select_dpu_nvconfig_profile (rack_type.rs:109).
func dpfDpuPartNumber(dpu *machinemodel.Machine) (partNumber string, ok bool, err error) {
	if len(dpu.HardwareInfo) == 0 || string(dpu.HardwareInfo) == "null" {
		return "", false, nil
	}
	var info struct {
		DpuInfo *struct {
			PartNumber string `json:"part_number"`
		} `json:"dpu_info"`
	}
	if err := json.Unmarshal(dpu.HardwareInfo, &info); err != nil {
		return "", false, statecontroller.GenericError(fmt.Errorf("hardware info of %s: %w", dpu.ID, err))
	}
	if info.DpuInfo == nil {
		return "", false, nil
	}
	return info.DpuInfo.PartNumber, true, nil
}

// dpfGb200B3240PartNumbers is GB200_B3240_PART_NUMBERS
// (crates/libmlx-model/src/nvconfig.rs:59).
var dpfGb200B3240PartNumbers = [...]string{
	"900-9D3B6-00CN-AB0",
	"900-9D3B6-00CN-PA0",
	"900-9D3B6-00SN-AB0",
	"900-9D3B6-00CN-PN0",
	"900-9D3B6-00CN-P_Ax",
}

// dpfIsGb200B3240PartNumber is
// DpuNvConfigProfile::for_gb200_b3240_part_number (nvconfig.rs:82): whether
// the part number selects the Gb200B3240V1 profile, the only profile.
func dpfIsGb200B3240PartNumber(partNumber string) bool {
	// str::trim
	partNumber = strings.TrimSpace(partNumber)
	for _, supported := range dpfGb200B3240PartNumbers {
		// eq_ignore_ascii_case
		if len(supported) == len(partNumber) && strings.EqualFold(supported, partNumber) {
			return true
		}
	}
	return false
}

// dpfDeploymentTypeForDpuProfile is deployment_type_for_dpu_profile
// (dpf/deployment.rs:346) over select_dpu_nvconfig_profile
// (rack_type.rs:101): a generic BF3 in a GB200 rack whose part number has
// the GB200 B3240 NVConfig profile uses the GB200 deployment.
func dpfDeploymentTypeForDpuProfile(base dpf.DeploymentType, family machinemodel.RackProductFamily, hasFamily bool, partNumber string, hasPartNumber bool) dpf.DeploymentType {
	profile := hasFamily && family == machinemodel.RackProductFamilyGb200 &&
		hasPartNumber && dpfIsGb200B3240PartNumber(partNumber)
	if profile && base == dpf.DeploymentBf3 {
		return dpf.DeploymentBf3Gb200
	}
	return base
}

// dpfConsistentDeploymentType is consistent_deployment_type
// (dpf/deployment.rs:358). The error text is Core's.
func dpfConsistentDeploymentType(types []dpf.DeploymentType) (dpf.DeploymentType, error) {
	if len(types) == 0 {
		return 0, errors.New("cannot determine DPF deployment type for a host without attached DPUs")
	}
	first := types[0]
	for _, candidate := range types {
		if candidate != first {
			return 0, errors.New("host has mixed DPF deployment types across attached DPUs")
		}
	}
	return first, nil
}
