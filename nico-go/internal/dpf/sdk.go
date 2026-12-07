package dpf

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"
)

// BmcPasswordProvider is the BmcPasswordProvider trait: the source of the
// site-wide BMC password the shared DPF Secret carries.
type BmcPasswordProvider interface {
	GetBmcPassword(ctx context.Context) (string, error)
}

// StaticBmcPassword is the String implementation of BmcPasswordProvider.
type StaticBmcPassword string

// GetBmcPassword returns the password.
func (p StaticBmcPassword) GetBmcPassword(context.Context) (string, error) { return string(p), nil }

// SDK is DpfSdk<KubeRepository, CarbideDPFLabeler> (sdk.rs:214).
type SDK struct {
	client          *Client
	namespace       string
	labeler         *Labeler
	operatorVersion Version
	// sharedBmcPasswordReady is shared_bmc_password_ready: whether the
	// shared BMC Secret has been published.
	sharedBmcPasswordReady atomic.Bool
}

// Client is the Kubernetes client (DpfSdk::repo).
func (s *SDK) Client() *Client { return s.client }

// Namespace is DpfSdk::namespace.
func (s *SDK) Namespace() string { return s.namespace }

// Labeler is the SDK's resource labeler.
func (s *SDK) Labeler() *Labeler { return s.labeler }

// OperatorVersion is DpfSdk::operator_version (sdk/version.rs:57).
func (s *SDK) OperatorVersion() Version { return s.operatorVersion }

// SupportsPerDpuBmcCredentials is
// DpfSdk::supports_per_dpu_bmc_credentials (sdk/version.rs:64).
func (s *SDK) SupportsPerDpuBmcCredentials() bool {
	return s.operatorVersion.ComparePrecedence(minPerDpuBmcCredentialsVersion) >= 0
}

// BuildOptions are the settings of DpfSdkBuilder.
type BuildOptions struct {
	Client *Client
	// Namespace is the DPF namespace; empty means Namespace.
	Namespace string
	Labeler   *Labeler
	// PasswordProvider supplies the shared BMC password.
	PasswordProvider BmcPasswordProvider
	// BmcSecretRetryInterval is with_bmc_secret_retry_interval. Zero: an
	// unavailable password fails the build.
	BmcSecretRetryInterval time.Duration
}

// Build is DpfSdkBuilder::build_without_resources ->
// init_secret_and_task (sdk.rs:310): it reads and checks the installed
// operator version, publishes the shared BMC Secret, and, when the password
// is not available yet and a retry interval is set, starts a task that
// retries until the Secret exists. The task stops when ctx is done.
func Build(ctx context.Context, opts BuildOptions) (*SDK, error) {
	namespace := opts.Namespace
	if namespace == "" {
		namespace = Namespace
	}
	labeler := opts.Labeler
	if labeler == nil {
		labeler = &Labeler{}
	}
	operatorVersion, err := readOperatorVersion(ctx, opts.Client, namespace)
	if err != nil {
		return nil, err
	}
	if err := checkOperatorVersion(operatorVersion); err != nil {
		return nil, err
	}
	sdk := &SDK{client: opts.Client, namespace: namespace, labeler: labeler, operatorVersion: operatorVersion}

	ready := false
	password, err := opts.PasswordProvider.GetBmcPassword(ctx)
	switch {
	case err == nil:
		if err := sdk.writeBmcSecret(ctx, password); err != nil {
			return nil, err
		}
		ready = true
	case opts.BmcSecretRetryInterval > 0:
		if IsLocalBmcPasswordSourceUnavailable(err) {
			return nil, err
		}
		slog.Warn("BMC password unavailable; waiting to create the shared DPF Secret",
			"error", err, "secret", SharedBmcSecretName)
	default:
		return nil, err
	}
	sdk.sharedBmcPasswordReady.Store(ready)

	if opts.BmcSecretRetryInterval > 0 && !ready {
		go sdk.bmcSecretBootstrap(ctx, opts.PasswordProvider, opts.BmcSecretRetryInterval)
	}
	return sdk, nil
}

// writeBmcSecret is write_bmc_secret (sdk.rs:398) over
// KubeRepository::create_secret_if_absent (repository/kube.rs:864).
func (s *SDK) writeBmcSecret(ctx context.Context, password string) error {
	secret := &Secret{
		APIVersion: "v1",
		Kind:       "Secret",
		Metadata:   ObjectMeta{Name: SharedBmcSecretName, Namespace: s.namespace},
		Data:       map[string][]byte{"password": []byte(password)},
	}
	err := s.client.Create(ctx, ResourceSecret, s.namespace, secret, nil)
	if apiErr, ok := asAPIError(err); ok && apiErr.Reason == "AlreadyExists" {
		return nil
	}
	return KubeError(err)
}

// bmcSecretBootstrap is the task of spawn_bmc_secret_bootstrap (sdk.rs:409).
func (s *SDK) bmcSecretBootstrap(ctx context.Context, provider BmcPasswordProvider, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		password, err := provider.GetBmcPassword(ctx)
		if err == nil {
			err = s.writeBmcSecret(ctx, password)
		}
		if err == nil {
			s.sharedBmcPasswordReady.Store(true)
			return
		}
		slog.Warn("Waiting to create the shared DPF BMC Secret", "error", err)
	}
}

func (s *SDK) getDevice(ctx context.Context, name string) (*DPUDevice, error) {
	device := &DPUDevice{}
	found, err := s.client.Get(ctx, ResourceDPUDevice, s.namespace, name, device)
	if err != nil || !found {
		return nil, KubeError(err)
	}
	return device, nil
}

func (s *SDK) getNode(ctx context.Context, name string) (*DPUNode, error) {
	node := &DPUNode{}
	found, err := s.client.Get(ctx, ResourceDPUNode, s.namespace, name, node)
	if err != nil || !found {
		return nil, KubeError(err)
	}
	return node, nil
}

func (s *SDK) getDpu(ctx context.Context, name string) (*DPU, error) {
	dpu := &DPU{}
	found, err := s.client.Get(ctx, ResourceDPU, s.namespace, name, dpu)
	if err != nil || !found {
		return nil, KubeError(err)
	}
	return dpu, nil
}

// GetDpuDevice is DpuDeviceRepository::get for a DPUDevice CR name. nil
// means the device does not exist.
func (s *SDK) GetDpuDevice(ctx context.Context, crName string) (*DPUDevice, error) {
	return s.getDevice(ctx, crName)
}

// ErrAstraRegistrationNotPorted is returned for a BF4 Astra DPUDevice
// registration, whose underlay values (astra_underlay_configuration,
// sdk.rs:3559) are not ported.
var ErrAstraRegistrationNotPorted = errors.New("not ported to nico-go: BF4 Astra DPUDevice registration (DpfSdk::register_dpu_device_internal with astra_provisioning_inputs, astra_underlay_configuration)")

// RegisterDpuDevice is DpfSdk::register_dpu_device (sdk.rs:3365) and
// register_dpu_device_with_credential (sdk.rs:3379), both over
// register_dpu_device_internal (sdk.rs:3394). credentialSecretName is nil
// for the shared credential. serverName is the expected machine's
// server_name, when there is an expected machine that has one.
//
// Not ported: the Astra underlay values (astra_provisioning_inputs); the
// caller returns ErrAstraRegistrationNotPorted for a BF4 Astra deployment.
func (s *SDK) RegisterDpuDevice(ctx context.Context, info DpuDeviceInfo, serverName *string, credentialSecretName *string) error {
	if credentialSecretName != nil {
		if err := validatePerDeviceSecretName(*credentialSecretName); err != nil {
			return err
		}
	}
	crName := DpuDeviceCRName(info.DeviceID)

	// Values are supplied only on creation.
	existing, err := s.getDevice(ctx, crName)
	if err != nil {
		return err
	}
	if existing != nil {
		if err := checkRegistrationCredential(existing, credentialSecretName); err != nil {
			return err
		}
		if existing.Metadata.DeletionTimestamp != nil {
			return InvalidState(fmt.Sprintf("DPUDevice %s is being deleted (has deletionTimestamp); "+
				"cannot re-register until the old resource is fully removed", crName))
		}
		slog.Debug("DPU device already exists", "device_name", crName)
		return nil
	}

	if credentialSecretName == nil && !s.sharedBmcPasswordReady.Load() {
		return BmcPasswordSourceUnavailable(
			"cannot register a DPUDevice until the shared BMC credential has been accepted and published")
	}

	var values map[string]jsonRaw
	if serverName != nil {
		values = map[string]jsonRaw{"server_name": mustJSON(*serverName)}
	}

	slog.Info("Registering DPU device", "device_name", crName)

	bmcIP := info.DpuBmcIP.String()
	bmcPort := int32(443)
	numberOfPFs := int32(1)
	// NICo owns BMC initialization and decommissioning. Resetting again here
	// can discard NICo-managed network and credential state and trip the BMC
	// authentication lockout protection.
	resetPolicy := "Never"
	device := &DPUDevice{
		APIVersion: ResourceDPUDevice.APIVersion(),
		Kind:       ResourceDPUDevice.Kind,
		Metadata: ObjectMeta{
			Name:      crName,
			Namespace: s.namespace,
			Labels:    s.labeler.DeviceLabels(info),
		},
		Spec: DPUDeviceSpec{
			BmcIP:                   &bmcIP,
			BmcPort:                 &bmcPort,
			NumberOfPFs:             &numberOfPFs,
			SerialNumber:            info.SerialNumber,
			BmcCredentialSecretName: credentialSecretName,
			// DPF propagates spec.cluster.nodeLabels to the remote Node;
			// metadata labels alone cannot satisfy the chain selector's DPU
			// identity requirement.
			Cluster: &DPUDeviceCluster{
				NodeLabels: map[string]string{DpuMachineIDLabel: info.DpuMachineID},
			},
			Values:                values,
			BmcFactoryResetPolicy: &resetPolicy,
		},
	}

	err = s.client.Create(ctx, ResourceDPUDevice, s.namespace, device, nil)
	if err == nil {
		slog.Info("Created DPU device", "device_name", crName)
		return nil
	}
	if apiErr, ok := asAPIError(err); ok && (apiErr.IsAlreadyExists() || apiErr.IsConflict()) {
		existing, err := s.getDevice(ctx, crName)
		if err != nil {
			return err
		}
		if existing != nil {
			if err := checkRegistrationCredential(existing, credentialSecretName); err != nil {
				return err
			}
		} else if credentialSecretName != nil {
			return NotFound("DPUDevice", crName)
		}
		if existing != nil && existing.Metadata.DeletionTimestamp != nil {
			return InvalidState(fmt.Sprintf("DPUDevice %s is being deleted (has deletionTimestamp); "+
				"cannot re-register until the old resource is fully removed", crName))
		}
		slog.Debug("DPU device already exists (concurrent create)", "device_name", crName)
		return nil
	}
	return KubeError(err)
}

// RegisterDpuNode is DpfSdk::register_dpu_node (sdk.rs:3660).
func (s *SDK) RegisterDpuNode(ctx context.Context, info DpuNodeInfo) error {
	nodeName := DpuNodeCRName(info.NodeID)
	labels, err := s.labeler.NodeLabelsForDeploymentType(info.DeploymentType)
	if err != nil {
		return err
	}
	for k, v := range s.labeler.NodeContextLabels(info) {
		labels[k] = v
	}
	dpus := make([]DPUNodeDpu, 0, len(info.DeviceIDs))
	for _, id := range info.DeviceIDs {
		dpus = append(dpus, DPUNodeDpu{Name: DpuDeviceCRName(id)})
	}
	node := &DPUNode{
		APIVersion: ResourceDPUNode.APIVersion(),
		Kind:       ResourceDPUNode.Kind,
		Metadata:   ObjectMeta{Name: nodeName, Namespace: s.namespace, Labels: labels},
		Spec: DPUNodeSpec{
			Dpus:             dpus,
			NodeRebootMethod: &DPUNodeNodeRebootMethod{External: &struct{}{}},
		},
	}
	err = s.client.Create(ctx, ResourceDPUNode, s.namespace, node, nil)
	if err == nil {
		slog.Info("Created DPU node", "node", nodeName)
		return nil
	}
	if apiErr, ok := asAPIError(err); ok && (apiErr.IsAlreadyExists() || apiErr.IsConflict()) {
		existing, err := s.getNode(ctx, nodeName)
		if err != nil {
			return err
		}
		if existing != nil && existing.Metadata.DeletionTimestamp != nil {
			return InvalidState(fmt.Sprintf("DPUNode %s is being deleted (has deletionTimestamp); "+
				"cannot re-register until the old resource is fully removed", nodeName))
		}
		slog.Debug("DPU node already exists (concurrent create)", "node", nodeName)
		return nil
	}
	return KubeError(err)
}

// VerifyNodeLabels is DpfSdk::verify_node_labels (sdk.rs:3734).
func (s *SDK) VerifyNodeLabels(ctx context.Context, nodeName string, deploymentType DeploymentType) (bool, error) {
	node, err := s.getNode(ctx, nodeName)
	if err != nil {
		return false, err
	}
	if node == nil {
		return true, nil
	}
	required, err := s.labeler.NodeLabelsForDeploymentType(deploymentType)
	if err != nil {
		return false, err
	}
	for key, requiredValue := range required {
		actual, ok := node.Metadata.Labels[key]
		if !ok || actual != requiredValue {
			slog.Debug("DPUNode label does not match deployment selector",
				"node", nodeName, "deployment_type", deploymentType.String(), "label", key, "expected", requiredValue)
			return false, nil
		}
	}
	return true, nil
}

// IsRebootRequired is DpfSdk::is_reboot_required (sdk.rs:3852).
func (s *SDK) IsRebootRequired(ctx context.Context, nodeName string) (bool, error) {
	node, err := s.getNode(ctx, nodeName)
	if err != nil {
		return false, err
	}
	if node == nil {
		return false, NotFound("DPUNode", nodeName)
	}
	_, present := node.Metadata.Annotations[RestartAnnotation]
	return present, nil
}

// RebootComplete is DpfSdk::reboot_complete (sdk.rs:3867).
func (s *SDK) RebootComplete(ctx context.Context, nodeName string) error {
	patch := map[string]any{
		"metadata": map[string]any{
			"annotations": map[string]any{RestartAnnotation: nil},
		},
	}
	return KubeError(s.client.MergePatch(ctx, ResourceDPUNode, s.namespace, nodeName, patch))
}

// ReleaseMaintenanceHold is DpfSdk::release_maintenance_hold (sdk.rs:4519).
func (s *SDK) ReleaseMaintenanceHold(ctx context.Context, nodeName string) error {
	maintenanceName := nodeName + "-hold"
	patch := map[string]any{
		"metadata": map[string]any{
			"annotations": map[string]any{HoldAnnotation: "false"},
		},
	}
	err := s.client.MergePatch(ctx, ResourceDPUNodeMaintenance, s.namespace, maintenanceName, patch)
	if apiErr, ok := asAPIError(err); ok && apiErr.Code == 404 {
		slog.Debug("DpuNodeMaintenance not found, hold already released", "maintenance", maintenanceName)
		return nil
	}
	return KubeError(err)
}

// ReprovisionDpu is DpfSdk::reprovision_dpu (sdk.rs:3983).
func (s *SDK) ReprovisionDpu(ctx context.Context, dpuDeviceName, nodeName string) error {
	crName := DpuCRName(dpuDeviceName, NodeIDFromDpuNodeCRName(nodeName))
	err := KubeError(s.client.Delete(ctx, ResourceDPU, s.namespace, crName, nil))
	if err != nil && IsNotFound(err) {
		return nil
	}
	return err
}

// DpuNodeSummary is DpuNodeSummary.
type DpuNodeSummary struct {
	Name          string
	Labels        map[string]string
	Annotations   map[string]string
	DpuDeviceRefs []string
}

// DpuDeviceSummary is DpuDeviceSummary.
type DpuDeviceSummary struct {
	Name         string
	Labels       map[string]string
	BmcIP        *string
	BmcPort      *int32
	SerialNumber string
}

// DpuSummary is the part of DpuSummary this port fills.
type DpuSummary struct {
	Name              string
	Labels            map[string]string
	SpecBfb           string
	SpecDpuFlavor     string
	SpecDpuDeviceName string
	SpecDpuNodeName   string
	StatusPhase       *string
	StatusBfbFile     *string
}

// HostDpfSnapshot is HostDpfSnapshot.
type HostDpfSnapshot struct {
	DpuNode    *DpuNodeSummary
	DpuDevices []DpuDeviceSummary
	Dpus       []DpuSummary
}

// SnapshotHost is DpfSdk::snapshot_host (sdk.rs:4686). nodeName is the full
// DPUNode CR name.
func (s *SDK) SnapshotHost(ctx context.Context, nodeName string) (*HostDpfSnapshot, error) {
	node, err := s.getNode(ctx, nodeName)
	if err != nil {
		return nil, err
	}
	snapshot := &HostDpfSnapshot{}
	var deviceRefs []string
	if node != nil {
		for _, d := range node.Spec.Dpus {
			deviceRefs = append(deviceRefs, d.Name)
		}
		snapshot.DpuNode = &DpuNodeSummary{
			Name:          node.Metadata.Name,
			Labels:        node.Metadata.Labels,
			Annotations:   node.Metadata.Annotations,
			DpuDeviceRefs: deviceRefs,
		}
	}
	dpfID := NodeIDFromDpuNodeCRName(nodeName)
	for _, deviceRef := range deviceRefs {
		device, err := s.getDevice(ctx, deviceRef)
		if err != nil {
			return nil, err
		}
		if device != nil {
			snapshot.DpuDevices = append(snapshot.DpuDevices, DpuDeviceSummary{
				Name:         device.Metadata.Name,
				Labels:       device.Metadata.Labels,
				BmcIP:        device.Spec.BmcIP,
				BmcPort:      device.Spec.BmcPort,
				SerialNumber: device.Spec.SerialNumber,
			})
		}
		// device_ref on DPUNode.spec.dpus has the `device-` prefix the
		// operator uses; strip it to recover the raw device_id.
		rawDeviceID := deviceRef
		if len(deviceRef) > len("device-") && deviceRef[:len("device-")] == "device-" {
			rawDeviceID = deviceRef[len("device-"):]
		}
		dpu, err := s.getDpu(ctx, DpuCRName(rawDeviceID, dpfID))
		if err != nil {
			return nil, err
		}
		if dpu != nil {
			summary := DpuSummary{
				Name:              dpu.Metadata.Name,
				Labels:            dpu.Metadata.Labels,
				SpecDpuFlavor:     dpu.Spec.DpuFlavor,
				SpecDpuDeviceName: dpu.Spec.DpuDeviceName,
				SpecDpuNodeName:   dpu.Spec.DpuNodeName,
			}
			if dpu.Spec.Bfb != nil {
				summary.SpecBfb = *dpu.Spec.Bfb
			}
			if status, ok := dpu.status(); ok {
				summary.StatusPhase = status.Phase
				summary.StatusBfbFile = status.BfbFile
			}
			snapshot.Dpus = append(snapshot.Dpus, summary)
		}
	}
	return snapshot, nil
}
