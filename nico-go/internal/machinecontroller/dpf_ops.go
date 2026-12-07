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

	"github.com/NVIDIA/infra-controller/nico-go/internal/dpf"
	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// DpfSdkOps is DpfSdkOps (crates/machine-controller/src/dpf.rs:713): the
// DpfOperations implementation over the DPF SDK, with the DPU watcher whose
// callbacks wake the machine state controller.
type DpfSdkOps struct {
	sdk              *dpf.SDK
	credentialReader secrets.CredentialReader
	db               *sql.DB
}

var _ DpfOperations = (*DpfSdkOps)(nil)

// NewDpfSdkOps is DpfSdkOps::new (dpf.rs:723): it starts the DPU watcher,
// which runs until ctx is done, and returns the operations.
//
// Not ported: warn_if_phase_stuck (dpf.rs:958), the warning for a DPU that
// stays in one watched phase for 30 minutes; and the Astra route prefixes,
// which only the BF4 Astra registration uses.
func NewDpfSdkOps(ctx context.Context, sdk *dpf.SDK, db *sql.DB, credentialReader secrets.CredentialReader) *DpfSdkOps {
	ops := &DpfSdkOps{sdk: sdk, credentialReader: credentialReader, db: db}
	go sdk.RunWatcher(ctx, sdk.Labeler().DpuLabelSelector(), dpf.WatcherCallbacks{
		OnDpuEvent: func(_ context.Context, event dpf.DpuEvent) error {
			slog.Debug("DPF DPU event", "dpu_name", event.DpuName, "device_name", event.DeviceName,
				"node", event.NodeName, "phase", event.StatusPhase)
			return nil
		},
		OnRebootRequired: func(ctx context.Context, _, nodeName string, hostBmcIP netip.Addr) error {
			slog.Info("DPF reboot required", "node", nodeName, "host_bmc_ip_address", hostBmcIP.String())
			return dpfEnqueueHost(ctx, db, nodeName, "reboot", "")
		},
		OnDpuReady: func(ctx context.Context, dpuName, deviceName, nodeName string) error {
			slog.Info("DPF DPU ready", "dpu_name", dpuName, "device_name", deviceName, "node", nodeName)
			return dpfEnqueueHost(ctx, db, nodeName, "ready", "")
		},
		OnMaintenanceNeeded: func(ctx context.Context, _, nodeName string) error {
			slog.Info("DPF maintenance needed (NodeEffect phase)", "node", nodeName)
			// A DPUService change is one of the things that drives a DPU
			// here, and rolling it out needs NICo to release the hold once
			// the DPU is confirmed up to date.
			return dpfEnqueueHost(ctx, db, nodeName, "maintenance", machinedb.MachinePendingActionKindDpuServiceSync)
		},
		OnError: func(ctx context.Context, dpuName, deviceName, nodeName string) error {
			slog.Error("DPF DPU entered error phase", "dpu_name", dpuName, "device_name", deviceName, "node", nodeName)
			return dpfEnqueueHost(ctx, db, nodeName, "error", "")
		},
	})
	return ops
}

// dpfParseDeviceMac parses a dpf_id (a MAC with hyphens) back to the MAC.
func dpfParseDeviceMac(dpfID string) (nettype.MAC, error) {
	return nettype.ParseMAC(strings.ReplaceAll(dpfID, "-", ":"))
}

// dpfEnqueueHost is enqueue_host (dpf.rs:1018): it looks a host up by its
// DPUNode CR name (`node-{dpf_id}`, the host's BMC MAC with hyphens) and
// queues it for state handling. pendingAction, when not empty, is durable
// work the host owes, recorded before the host is queued.
func dpfEnqueueHost(ctx context.Context, db *sql.DB, nodeName, reason, pendingAction string) error {
	bmcMac, err := dpfParseDeviceMac(dpf.NodeIDFromDpuNodeCRName(nodeName))
	if err != nil {
		return dpf.InvalidState(fmt.Sprintf("Invalid BMC MAC in node name: %s", err))
	}
	hostMachineID, err := machinedb.DpfFindHostMachineIDByBmcMac(ctx, db, bmcMac)
	if err != nil {
		return dpf.InvalidState(fmt.Sprintf("DB error looking up host by BMC MAC: %s", err))
	}
	if hostMachineID == nil {
		slog.Warn("Could not find host for DPF node", "node", nodeName, "bmc_mac_address", bmcMac.String(), "reason", reason)
		return nil
	}

	// Written before the enqueue so a processor cannot reach the host's
	// handler while the marker is still missing.
	//
	// A failure here must not suppress the enqueue: this callback's wake-up
	// is what the DPF provisioning handler relies on to release a node's
	// hold. The error is carried past the enqueue and returned instead, so
	// the watcher retries this event rather than leaving the marker to the
	// next hourly resync.
	var markerError error
	if pendingAction != "" {
		requestedAt, err := machinedb.DpfRequestMachinePendingAction(ctx, db, hostMachineID.MachineID, pendingAction)
		if err == nil {
			slog.Info("Recorded pending DPF action for host",
				"node", nodeName, "machine_id", hostMachineID.String(), "requested_at", requestedAt)
		} else {
			markerError = dpf.InvalidState(fmt.Sprintf(
				"DB error recording pending action for machine %s: %s", hostMachineID, err))
			slog.Warn("Could not record pending DPF action; enqueueing the host before retrying",
				"node", nodeName, "machine_id", hostMachineID.String(), "error", markerError)
		}
	}

	if _, err := statecontroller.NewEnqueuer[machinemodel.HostMachineID](db, QueuedObjectsTableName).
		EnqueueObject(ctx, *hostMachineID); err != nil {
		return dpf.InvalidState(fmt.Sprintf("Failed to enqueue machine %s: %s", hostMachineID, err))
	}
	slog.Info("Enqueued host for DPF state handling", "node", nodeName, "machine_id", hostMachineID.String(), "reason", reason)
	return markerError
}

// dpfInitialDpuBmcCredential is initial_dpu_bmc_credential (dpf.rs:1095):
// the DPU's established BMC root password and its confirmed rotation
// version, nil when the DPU is not enrolled in rotation.
func dpfInitialDpuBmcCredential(ctx context.Context, credentialReader secrets.CredentialReader, db *sql.DB, bmcMac nettype.MAC) (version *uint32, password string, err error) {
	recovering, err := machinedb.DpfBmcRotationRecoveryExists(ctx, db, bmcMac)
	if err != nil {
		return nil, "", dpf.BmcPasswordSourceUnavailable("could not read DPU BMC credential recovery state")
	}
	if recovering {
		return nil, "", dpf.BmcPasswordSourceUnavailable("DPU BMC credential recovery must complete before registration")
	}
	state, err := machinedb.DpfGetDeviceRotationOperationState(ctx, db, machinedb.CredentialRotationTypeBmc, bmcMac)
	if err != nil {
		return nil, "", dpf.BmcPasswordSourceUnavailable("could not read the DPU's confirmed BMC credential version")
	}
	if state != nil && state.RotatingToVersion != nil {
		return nil, "", dpf.BmcPasswordSourceUnavailable("DPU BMC credential rotation is in progress")
	}
	// Missing enrollment provides no proven version; the stored per-BMC
	// credential is still authoritative for initial registration.
	if state != nil && state.CurrentVersion != nil {
		if *state.CurrentVersion < 0 {
			return nil, "", dpf.InvalidState("invalid confirmed BMC credential version")
		}
		v := uint32(*state.CurrentVersion)
		version = &v
	}
	credentials, err := credentialReader.GetCredentials(ctx, secrets.BmcCredentials{
		CredentialType: secrets.BmcRoot{BmcMacAddress: bmcMac},
	})
	if err != nil {
		return nil, "", dpf.BmcPasswordSourceUnavailable("could not read the DPU's established BMC credential")
	}
	if credentials == nil {
		return nil, "", dpf.BmcPasswordSourceUnavailable("DPU BMC credential is missing")
	}
	return version, credentials.Password, nil
}

// SupportsPerDpuBmcCredentials is
// DpfSdkOps::supports_per_dpu_bmc_credentials (dpf.rs:1160).
func (o *DpfSdkOps) SupportsPerDpuBmcCredentials() bool { return o.sdk.SupportsPerDpuBmcCredentials() }

// RegisterDpuDevice is DpfSdkOps::register_dpu_device (dpf.rs:1203).
//
// Not ported: the BF4 Astra registration, which pairs the expected machine
// with the site's Astra route prefixes to build the DPUDevice values.
func (o *DpfSdkOps) RegisterDpuDevice(ctx context.Context, info dpf.DpuDeviceInfo, _ *machinedb.DpfExpectedMachine, deploymentType dpf.DeploymentType) error {
	if deploymentType == dpf.DeploymentBf4Astra {
		return dpf.ErrAstraRegistrationNotPorted
	}
	if o.sdk.SupportsPerDpuBmcCredentials() {
		existing, err := o.sdk.GetDpuDevice(ctx, dpf.DpuDeviceCRName(info.DeviceID))
		if err != nil {
			return err
		}
		if existing == nil {
			bmcMac, err := dpfParseDeviceMac(info.DeviceID)
			if err != nil {
				return dpf.InvalidState("invalid DPU BMC MAC in device identity")
			}
			version, password, err := dpfInitialDpuBmcCredential(ctx, o.credentialReader, o.db, bmcMac)
			if err != nil {
				return err
			}
			secretName, err := o.sdk.EnsureBmcCredentialSecret(ctx, info.DeviceID, version, password)
			if err != nil {
				return err
			}
			return o.sdk.RegisterDpuDevice(ctx, info, nil, &secretName)
		}
	}
	return o.sdk.RegisterDpuDevice(ctx, info, nil, nil)
}

// RegisterDpuNode is DpfSdkOps::register_dpu_node (dpf.rs:1253).
func (o *DpfSdkOps) RegisterDpuNode(ctx context.Context, info dpf.DpuNodeInfo) error {
	return o.sdk.RegisterDpuNode(ctx, info)
}

// ReleaseMaintenanceHold is DpfSdkOps::release_maintenance_hold
// (dpf.rs:1257).
func (o *DpfSdkOps) ReleaseMaintenanceHold(ctx context.Context, nodeName string) error {
	return o.sdk.ReleaseMaintenanceHold(ctx, nodeName)
}

// GetDpuPhaseObservation is DpfSdkOps::get_dpu_phase_observation
// (dpf.rs:1308).
func (o *DpfSdkOps) GetDpuPhaseObservation(ctx context.Context, dpuDeviceName, nodeName string) (dpf.PhaseObservation, error) {
	return o.sdk.GetDpuPhaseObservation(ctx, dpuDeviceName, nodeName)
}

// GetDpuPhaseObservationsForDeploymentType is
// DpfSdkOps::get_dpu_phase_observations_for_deployment_type (dpf.rs:1318).
func (o *DpfSdkOps) GetDpuPhaseObservationsForDeploymentType(ctx context.Context, dpuDeviceNames []string, nodeName string, deploymentType dpf.DeploymentType) (map[string]dpf.PhaseObservation, error) {
	return o.sdk.GetDpuPhaseObservationsForDeploymentType(ctx, dpuDeviceNames, nodeName, deploymentType)
}

// IsRebootRequired is DpfSdkOps::is_reboot_required (dpf.rs:1346).
func (o *DpfSdkOps) IsRebootRequired(ctx context.Context, nodeName string) (bool, error) {
	return o.sdk.IsRebootRequired(ctx, nodeName)
}

// RebootComplete is DpfSdkOps::reboot_complete (dpf.rs:1350).
func (o *DpfSdkOps) RebootComplete(ctx context.Context, nodeName string) error {
	return o.sdk.RebootComplete(ctx, nodeName)
}

// DeploymentTypeForDpu is DpfSdkOps::deployment_type_for_dpu (dpf.rs:1354).
func (o *DpfSdkOps) DeploymentTypeForDpu(dpu *machinemodel.Machine, astraNics bool) (dpf.DeploymentType, error) {
	return dpfDeploymentTypeForDpu(dpu, astraNics)
}

// dpfDeploymentTypeForDpu is DpfSdkOps::deployment_type_for_dpu
// (dpf.rs:1354): the base deployment type from the DPU's DMI product name.
func dpfDeploymentTypeForDpu(dpu *machinemodel.Machine, astraNics bool) (dpf.DeploymentType, error) {
	productName := ""
	if len(dpu.HardwareInfo) != 0 && string(dpu.HardwareInfo) != "null" {
		var info struct {
			DmiData *struct {
				ProductName string `json:"product_name"`
			} `json:"dmi_data"`
		}
		if err := json.Unmarshal(dpu.HardwareInfo, &info); err != nil {
			return 0, dpf.InvalidState(fmt.Sprintf("hardware info of %s: %s", dpu.ID, err))
		}
		if info.DmiData != nil {
			productName = strings.TrimSpace(info.DmiData.ProductName)
		}
	}
	if productName == "" {
		return 0, dpf.InvalidState(fmt.Sprintf(
			"cannot determine DPU deployment type for machine %s: product name is absent", dpu.ID))
	}

	// Only a BF3 or BF4 DPU can reach here.
	deploymentType := dpf.DeploymentBf3
	if dpuIsBf4DmiProduct(productName) {
		deploymentType = dpf.DeploymentBf4Generic
		if astraNics {
			deploymentType = dpf.DeploymentBf4Astra
		}
	}
	slog.Info("selected base DPF deployment type for DPU", "machine_id", dpu.ID.String(),
		"product_name", productName, "astra_nics", astraNics, "deployment_type", deploymentType.String())
	return deploymentType, nil
}

// VerifyNodeLabels is DpfSdkOps::verify_node_labels (dpf.rs:1396).
func (o *DpfSdkOps) VerifyNodeLabels(ctx context.Context, nodeName string, deploymentType dpf.DeploymentType) (bool, error) {
	return o.sdk.VerifyNodeLabels(ctx, nodeName, deploymentType)
}

// IsDpuOutdated is DpfSdkOps::is_dpu_outdated (dpf.rs:1425).
func (o *DpfSdkOps) IsDpuOutdated(ctx context.Context, dpuName string) (bool, error) {
	return o.sdk.IsDpuOutdated(ctx, dpuName)
}

// DpfBmcPasswordProvider is CarbideBmcPasswordProvider (dpf.rs:574): the
// site-wide BMC root password at the live rotation version, for the DPF
// shared BMC Secret.
type DpfBmcPasswordProvider struct {
	credentialReader secrets.CredentialReader
	db               *sql.DB
	// localV0Authoritative is local_v0_authoritative: a local source owns
	// version 0 of the site-wide BMC root.
	localV0Authoritative bool
}

var _ dpf.BmcPasswordProvider = (*DpfBmcPasswordProvider)(nil)

// NewDpfBmcPasswordProvider is CarbideBmcPasswordProvider::new (dpf.rs:581).
func NewDpfBmcPasswordProvider(credentialReader secrets.CredentialReader, db *sql.DB, localV0Authoritative bool) *DpfBmcPasswordProvider {
	return &DpfBmcPasswordProvider{credentialReader: credentialReader, db: db, localV0Authoritative: localV0Authoritative}
}

// currentSitewideBmcVersion is
// CarbideBmcPasswordProvider::current_sitewide_bmc_version (dpf.rs:599).
func (p *DpfBmcPasswordProvider) currentSitewideBmcVersion(ctx context.Context) (uint32, error) {
	targetVersion, found, err := exploredb.CurrentTargetVersion(ctx, p.db, exploredb.RotationTypeBmc)
	if err != nil {
		return 0, dpf.InvalidState(fmt.Sprintf("Failed to read BMC rotation target: %s", err))
	}
	if !found {
		return 0, dpf.InvalidState("No site-wide BMC rotation target row exists; the backfill migration seeds one " +
			"for every active credential type, so a missing row indicates a broken or " +
			"unmigrated database")
	}
	if targetVersion < 0 {
		return 0, dpf.InvalidState(fmt.Sprintf(
			"site-wide BMC rotation target version %d is negative; the column "+
				"is constrained non-negative, so this indicates a corrupt database", targetVersion))
	}
	return uint32(targetVersion), nil
}

// dpfRequireNonemptyBmcPassword is require_nonempty_bmc_password
// (dpf.rs:626).
func dpfRequireNonemptyBmcPassword(password string, localV0Authoritative bool) (string, error) {
	if password == "" {
		message := "site-wide BMC root credential is empty"
		if localV0Authoritative {
			return "", dpf.LocalBmcPasswordSourceUnavailable(message)
		}
		return "", dpf.BmcPasswordSourceUnavailable(message)
	}
	return password, nil
}

// dpfIsV0ReadBlocked matches
// SecretsError::BmcSiteWideRootV0CredentialReadBlocked.
func dpfIsV0ReadBlocked(err error) bool {
	var secretsErr *secrets.Error
	return errors.As(err, &secretsErr) && secretsErr.Kind == secrets.BmcSiteWideRootV0CredentialReadBlocked
}

// classifyUnresolvedRotationTarget is classify_unresolved_rotation_target
// (dpf.rs:642).
func (p *DpfBmcPasswordProvider) classifyUnresolvedRotationTarget(ctx context.Context, targetErr error) error {
	if !p.localV0Authoritative {
		return targetErr
	}
	credentials, err := p.credentialReader.GetCredentials(ctx, secrets.BmcCredentials{CredentialType: secrets.SiteWideRoot{}})
	switch {
	case err == nil && credentials != nil && credentials.Password != "":
		return targetErr
	case err == nil, dpfIsV0ReadBlocked(err):
		return dpf.LocalBmcPasswordSourceUnavailable(fmt.Sprintf(
			"cannot resolve the current site-wide BMC root and authoritative local version 0 is unavailable: %s", targetErr))
	}
	return dpf.LocalBmcPasswordSourceUnavailable(fmt.Sprintf(
		"cannot resolve the current site-wide BMC root or verify authoritative local version 0: rotation target error: %s; local source error: %s",
		targetErr, err))
}

// GetBmcPassword is
// `impl BmcPasswordProvider for CarbideBmcPasswordProvider` (dpf.rs:671).
func (p *DpfBmcPasswordProvider) GetBmcPassword(ctx context.Context) (string, error) {
	version, err := p.currentSitewideBmcVersion(ctx)
	if err != nil {
		return "", p.classifyUnresolvedRotationTarget(ctx, err)
	}
	credentials, err := p.credentialReader.GetCredentials(ctx, secrets.BmcCredentials{
		CredentialType: secrets.SiteWideRootForVersion(version),
	})
	switch {
	case err == nil && credentials != nil:
		return dpfRequireNonemptyBmcPassword(credentials.Password, version == 0 && p.localV0Authoritative)
	case err == nil:
		return "", dpf.BmcPasswordSourceUnavailable(
			"site-wide BMC root credential is not available from the configured sources")
	case dpfIsV0ReadBlocked(err):
		return "", dpf.LocalBmcPasswordSourceUnavailable("local site-wide BMC root version 0 is not available")
	case version == 0 && p.localV0Authoritative:
		return "", dpf.LocalBmcPasswordSourceUnavailable(fmt.Sprintf(
			"failed to read authoritative local site-wide BMC root version 0: %s", err))
	}
	return "", dpf.InvalidState(fmt.Sprintf("Failed to read BMC credentials: %s", err))
}
