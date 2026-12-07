// Package dpfsim is a fake DPF operator for tests. It does, against any
// Kubernetes API the dpf.Client can reach, what the simulated operator of
// the scale test does: dev/k8s/dpf-sim-controller. Each function names the
// file and line of the dpf-sim-controller source it follows.
//
// Differences from dpf-sim-controller, all in how it is driven and none in
// what it writes:
//
//   - It polls: every Tick it lists the DPUDevices and reconciles each one,
//     where the simulator is a controller-runtime reconciler woken by
//     DPUDevice and DPU events and by its own requeues.
//   - Its timestamps are RFC 3339 with nanoseconds, where the simulator
//     writes whole seconds, so a dwell shorter than a second still orders
//     "entered Rebooting" before "reboot completed".
//   - It does not set an ownerReference on the DPU (the fake API server has
//     no garbage collector) and has no Redfish OS install
//     (os_install.go); OS Installing only dwells, as it does in the
//     simulator when OSInstall is not configured.
package dpfsim

import (
	"context"
	"fmt"
	"log/slog"
	"net/netip"
	"strings"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/dpf"
)

// The annotations the simulator keeps its own bookkeeping in
// (dev/k8s/dpf-sim-controller/internal/carbide/names.go).
const (
	annNodeRebootRequestedAt = "sim.dpu.nvidia.com/node-reboot-requested-at"
	annNodeRebootCompletedAt = "sim.dpu.nvidia.com/node-reboot-completed-at"
	annPhaseEnteredAt        = "sim.dpu.nvidia.com/phase-entered-at"
)

// OperatorVersion is simulatedOperatorVersion
// (internal/controller/operator_config.go:40).
const OperatorVersion = "v30.0.0"

// happyPath is simulator.HappyPath (internal/simulator/phases.go:30): the
// phases a DPU walks from creation to Ready.
var happyPath = []string{
	"Initializing",
	"Node Effect", // gated on the {node}-hold DPUNodeMaintenance
	"Pending",
	"Prepare BFB",
	"DPU Config",
	"Config FW Parameters",
	"Initialize Interface",
	"OS Installing",
	"Rebooting", // sets the reboot annotation, waits for NICo to clear it
	"DPU Cluster Config",
	"Host Network Configuration",
	"Node Effect Removal",
	"Ready",
}

// next is simulator.Next (phases.go:48).
func next(current string) (string, bool) {
	for i, phase := range happyPath {
		if phase == current && i+1 < len(happyPath) {
			return happyPath[i+1], true
		}
	}
	return "", false
}

type object = map[string]any

// Operator is the fake DPF operator.
type Operator struct {
	// Client reaches the API server.
	Client *dpf.Client
	// Namespace is the DPF namespace; empty means dpf.Namespace.
	Namespace string
	// PhaseDwell is how long a dwell-gated phase lasts (the simulator's
	// --phase-dwell, 3 seconds by default). Zero means 3 seconds.
	PhaseDwell time.Duration
	// Tick is the polling interval. Zero means a tenth of PhaseDwell.
	Tick time.Duration
}

func (o *Operator) namespace() string {
	if o.Namespace == "" {
		return dpf.Namespace
	}
	return o.Namespace
}

func (o *Operator) dwell() time.Duration {
	if o.PhaseDwell <= 0 {
		return 3 * time.Second
	}
	return o.PhaseDwell
}

// EnsureOperatorConfig is OperatorConfigKeeper.ensure
// (internal/controller/operator_config.go:83): the DPFOperatorConfig exists
// and reports the simulated operator version.
func (o *Operator) EnsureOperatorConfig(ctx context.Context) error {
	ns := o.namespace()
	var cfg object
	found, err := o.Client.Get(ctx, dpf.ResourceDPFOperatorConfig, ns, dpf.OperatorConfigName, &cfg)
	if err != nil {
		return err
	}
	if !found {
		// newOperatorConfig (operator_config.go:143)
		cfg = object{
			"apiVersion": dpf.ResourceDPFOperatorConfig.APIVersion(),
			"kind":       dpf.ResourceDPFOperatorConfig.Kind,
			"metadata":   object{"name": dpf.OperatorConfigName, "namespace": ns},
			"spec": object{
				"deploymentMode": "zero-trust",
				"provisioningController": object{
					"installInterface": object{
						"installViaRedfish": object{"skipDPUNodeDiscovery": true},
					},
				},
			},
		}
		if err := o.Client.Create(ctx, dpf.ResourceDPFOperatorConfig, ns, cfg, nil); err != nil {
			return err
		}
	}
	status, _ := cfg["status"].(object)
	if version, _ := status["version"].(string); version == OperatorVersion {
		return nil
	}
	return o.Client.MergePatchStatus(ctx, dpf.ResourceDPFOperatorConfig, ns, dpf.OperatorConfigName,
		object{"status": object{"version": OperatorVersion}})
}

// Run reconciles every DPUDevice each Tick until ctx is done.
func (o *Operator) Run(ctx context.Context) {
	tick := o.Tick
	if tick <= 0 {
		tick = o.dwell() / 10
	}
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	for {
		if err := o.ReconcileAll(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("dpfsim: reconcile failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// ReconcileAll reconciles every DPUDevice once.
func (o *Operator) ReconcileAll(ctx context.Context) error {
	var devices struct {
		Items []object `json:"items"`
	}
	if err := o.Client.List(ctx, dpf.ResourceDPUDevice, o.namespace(), "", &devices); err != nil {
		return err
	}
	var firstErr error
	for _, device := range devices.Items {
		if err := o.reconcile(ctx, device); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func meta(obj object) object {
	m, _ := obj["metadata"].(object)
	if m == nil {
		m = object{}
	}
	return m
}

func stringMap(obj object, field string) map[string]string {
	out := map[string]string{}
	raw, _ := obj[field].(object)
	for k, v := range raw {
		if s, ok := v.(string); ok {
			out[k] = s
		}
	}
	return out
}

func labels(obj object) map[string]string      { return stringMap(meta(obj), "labels") }
func annotations(obj object) map[string]string { return stringMap(meta(obj), "annotations") }
func name(obj object) string                   { s, _ := meta(obj)["name"].(string); return s }

func nested(obj object, path ...string) (any, bool) {
	var current any = obj
	for _, field := range path {
		m, ok := current.(object)
		if !ok {
			return nil, false
		}
		if current, ok = m[field]; !ok {
			return nil, false
		}
	}
	return current, true
}

func nestedString(obj object, path ...string) string {
	v, _ := nested(obj, path...)
	s, _ := v.(string)
	return s
}

func now() string { return time.Now().UTC().Format(time.RFC3339Nano) }

// errRequeue reports an expected wait: the reconcile is tried again on the
// next tick.
type errRequeue struct{ reason string }

func (e errRequeue) Error() string { return e.reason }

// reconcile is DPUDeviceReconciler.Reconcile
// (internal/controller/dpudevice_controller.go:106).
func (o *Operator) reconcile(ctx context.Context, device object) error {
	ns := o.namespace()
	deviceName := name(device)
	// Resolve the CR names from the NICo naming scheme (:119).
	deviceID := strings.TrimPrefix(deviceName, "device-")
	nodeID, found, err := o.resolveNodeID(ctx, deviceName, deviceID)
	if err != nil {
		return err
	}
	if !found {
		// The parent DPUNode may not be created yet (:123).
		return nil
	}
	dpuName := dpf.DpuCRName(deviceID, nodeID)
	nodeName := dpf.DpuNodeCRName(nodeID)

	// 1. Ensure the DPU CR exists (:138).
	dpu, err := o.ensureDPU(ctx, device, dpuName, nodeName)
	if err != nil {
		if _, ok := err.(errRequeue); ok {
			return nil
		}
		return err
	}

	// 2. Terminal? stop ticking (:155). simulator.IsTerminal (phases.go:58).
	phase := nestedString(dpu, "status", "phase")
	if phase == "Ready" || phase == "Error" {
		return nil
	}

	// 3. Gate on the current phase (:164). simulator.Gate (phases.go:80).
	switch phase {
	case "Node Effect":
		held, err := o.maintenanceHoldActive(ctx, nodeName)
		if err != nil {
			return err
		}
		if held {
			return nil
		}
	case "Rebooting":
		rebooted, err := o.rebootHandshake(ctx, nodeName, dpu)
		if err != nil {
			return err
		}
		if !rebooted {
			return nil
		}
	default:
		// GateDwell (:204)
		entered, err := time.Parse(time.RFC3339Nano, annotations(dpu)[annPhaseEnteredAt])
		if err != nil {
			// Missing or garbled stamp: stamp now and wait one full dwell.
			return o.stampPhaseEntry(ctx, dpuName)
		}
		if time.Since(entered) < o.dwell() {
			return nil
		}
	}

	// 4. Advance to the next phase and write status (:221).
	nextPhase, ok := next(phase)
	if !ok {
		// Unknown or empty phase: re-seed to Initializing (:223).
		return o.Client.MergePatchStatus(ctx, dpf.ResourceDPU, ns, dpuName, object{"status": object{"phase": "Initializing"}})
	}
	status := object{"phase": nextPhase}
	if bfb := nestedString(dpu, "spec", "bfb"); nextPhase == "Ready" && bfb != "" {
		// NICo checks a Ready DPU against its DPUDeployment by comparing
		// the basename of status.bfbFile with "<namespace>-<bfb>.bfb"
		// (:234, bfbFileFor :484).
		status["bfbFile"] = ns + "-" + bfb + ".bfb"
	}
	// The simulator's status update is conditional on the resourceVersion
	// it read (:240, a conflict requeues).
	if err := o.Client.MergePatchStatus(ctx, dpf.ResourceDPU, ns, dpuName, object{
		"metadata": object{"resourceVersion": meta(dpu)["resourceVersion"]},
		"status":   status,
	}); err != nil {
		if dpf.IsAlreadyExistsOrConflict(err) {
			return nil
		}
		return err
	}
	// 5. Stamp the entry time of the new phase (:251).
	return o.stampPhaseEntry(ctx, dpuName)
}

// stampPhaseEntry is stampPhaseEntry (dpudevice_controller.go:262).
func (o *Operator) stampPhaseEntry(ctx context.Context, dpuName string) error {
	return o.Client.MergePatch(ctx, dpf.ResourceDPU, o.namespace(), dpuName, object{
		"metadata": object{"annotations": object{annPhaseEnteredAt: now()}},
	})
}

// resolveNodeID is resolveNodeID (dpudevice_controller.go:285): the node id
// of the DPUNode whose spec.dpus[].name lists the device, by its CR name or
// its raw device id.
func (o *Operator) resolveNodeID(ctx context.Context, deviceName, deviceID string) (string, bool, error) {
	var nodes struct {
		Items []object `json:"items"`
	}
	if err := o.Client.List(ctx, dpf.ResourceDPUNode, o.namespace(), "", &nodes); err != nil {
		return "", false, err
	}
	for _, node := range nodes.Items {
		refs, _ := nested(node, "spec", "dpus")
		list, _ := refs.([]any)
		for _, raw := range list {
			ref, _ := raw.(object)
			if refName, _ := ref["name"].(string); refName == deviceName || refName == deviceID {
				return strings.TrimPrefix(name(node), "node-"), true, nil
			}
		}
	}
	return "", false, nil
}

// selectedDeployment is selectedDeployment (dpudevice_controller.go:320).
type selectedDeployment struct {
	name, flavor, bfb, blueFieldSoftware string
}

// selectDeployment is selectDeployment (dpudevice_controller.go:353) with
// deploymentFields (:327): the one usable DPUDeployment whose
// dpuNodeSelector matches the DPUNode's labels, marked ready.
func (o *Operator) selectDeployment(ctx context.Context, nodeName string) (selectedDeployment, bool, error) {
	ns := o.namespace()
	var node object
	found, err := o.Client.Get(ctx, dpf.ResourceDPUNode, ns, nodeName, &node)
	if err != nil || !found {
		return selectedDeployment{}, false, err
	}
	nodeLabels := labels(node)
	var deployments struct {
		Items []object `json:"items"`
	}
	if err := o.Client.List(ctx, dpf.ResourceDPUDeployment, ns, "", &deployments); err != nil {
		return selectedDeployment{}, false, err
	}
	var matches []selectedDeployment
	var matched []object
	for _, deployment := range deployments.Items {
		rawSets, _ := nested(deployment, "spec", "dpus", "dpuSets")
		sets, _ := rawSets.([]any)
		selects := false
		for _, raw := range sets {
			set, _ := raw.(object)
			matchLabels := stringMap(func() object {
				selector, _ := set["dpuNodeSelector"].(object)
				if selector == nil {
					return object{}
				}
				return selector
			}(), "matchLabels")
			if len(matchLabels) == 0 {
				continue
			}
			all := true
			for k, v := range matchLabels {
				if nodeLabels[k] != v {
					all = false
					break
				}
			}
			if all {
				selects = true
				break
			}
		}
		if !selects {
			continue
		}
		// deploymentFields (:327)
		dep := selectedDeployment{
			name:              name(deployment),
			bfb:               nestedString(deployment, "spec", "dpus", "bfb"),
			blueFieldSoftware: nestedString(deployment, "spec", "dpus", "blueFieldSoftware"),
			flavor:            nestedString(deployment, "spec", "dpus", "flavor"),
		}
		if dep.flavor == "" {
			dep.flavor = nestedString(deployment, "spec", "dpus", "flavorTemplate")
		}
		if usable := (dep.bfb != "") != (dep.blueFieldSoftware != "") && dep.flavor != ""; !usable {
			continue
		}
		matches = append(matches, dep)
		matched = append(matched, deployment)
	}
	if len(matches) != 1 {
		// None, or several: not selecting any (:412, :415).
		return selectedDeployment{}, false, nil
	}
	if err := o.markDeploymentReady(ctx, matched[0]); err != nil {
		return selectedDeployment{}, false, err
	}
	return matches[0], true, nil
}

// markDeploymentReady is markDeploymentReady (dpudevice_controller.go:439):
// the DPUDeployment reports DPUSetsReconciled True at its generation, which
// NICo requires before it looks at any DPU under the deployment.
func (o *Operator) markDeploymentReady(ctx context.Context, deployment object) error {
	generation, _ := meta(deployment)["generation"].(float64)
	rawConditions, _ := nested(deployment, "status", "conditions")
	conditions, _ := rawConditions.([]any)
	kept := make([]any, 0, len(conditions)+1)
	for _, raw := range conditions {
		condition, _ := raw.(object)
		if condition["type"] != "DPUSetsReconciled" {
			kept = append(kept, raw)
			continue
		}
		if observed, ok := condition["observedGeneration"].(float64); ok && condition["status"] == "True" && observed == generation {
			return nil
		}
	}
	kept = append(kept, object{
		"type":               "DPUSetsReconciled",
		"status":             "True",
		"reason":             "Simulated",
		"message":            "dpf-sim-controller: DPUSets reconciled",
		"lastTransitionTime": time.Now().UTC().Format(time.RFC3339),
		"observedGeneration": generation,
	})
	return o.Client.MergePatchStatus(ctx, dpf.ResourceDPUDeployment, o.namespace(), name(deployment), object{
		"status": object{"conditions": kept, "observedGeneration": generation},
	})
}

// ensureDPU is ensureDPU (dpudevice_controller.go:502): it creates the DPU
// CR when absent, seeded at Initializing with the labels NICo needs copied
// off the DPUDevice, and keeps an existing DPU under the deployment that
// selects its node.
func (o *Operator) ensureDPU(ctx context.Context, device object, dpuName, nodeName string) (object, error) {
	ns := o.namespace()
	deviceLabels := labels(device)
	var dpu object
	exists, err := o.Client.Get(ctx, dpf.ResourceDPU, ns, dpuName, &dpu)
	if err != nil {
		return nil, err
	}
	var hostBMCIP netip.Addr
	if label := deviceLabels[dpf.HostBmcIPLabel]; label != "" {
		// NICo writes IPv6 as eight hexadecimal groups separated by
		// hyphens; IPv4 labels are unchanged (:514).
		parsed, err := netip.ParseAddr(strings.ReplaceAll(label, "-", ":"))
		if err != nil {
			return nil, fmt.Errorf("invalid %s label on %s: %w", dpf.HostBmcIPLabel, name(device), err)
		}
		hostBMCIP = parsed
	}
	if exists {
		dep, ok, err := o.selectDeployment(ctx, nodeName)
		if err != nil {
			return nil, err
		}
		if ok {
			// spec.dpuFlavor is immutable: a DPU under another flavor is
			// deleted and recreated (:532).
			if nestedString(dpu, "spec", "dpuFlavor") != dep.flavor {
				if _, deleting := meta(dpu)["deletionTimestamp"]; !deleting {
					if err := o.Client.Delete(ctx, dpf.ResourceDPU, ns, dpuName, nil); err != nil && !dpf.IsNotFound(err) {
						return nil, err
					}
				}
				return nil, errRequeue{"DPU deleted for recreation under its DPUDeployment"}
			}
			wantControlled := deviceLabels[dpf.ControlledDeviceLabel]
			ownedBy := ns + "_" + dep.name
			dpuLabels := labels(dpu)
			if dpuLabels[dpf.DpuOwnedByDeploymentLabel] != ownedBy ||
				(wantControlled != "" && dpuLabels[dpf.ControlledDeviceLabel] != wantControlled) {
				patchLabels := object{dpf.DpuOwnedByDeploymentLabel: ownedBy}
				if wantControlled != "" {
					patchLabels[dpf.ControlledDeviceLabel] = wantControlled
				}
				if err := o.Client.MergePatch(ctx, dpf.ResourceDPU, ns, dpuName, object{"metadata": object{"labels": patchLabels}}); err != nil {
					return nil, err
				}
			}
		}
		if hostBMCIP.IsValid() && nestedString(dpu, "spec", "bmcIP") != hostBMCIP.String() {
			if err := o.Client.MergePatch(ctx, dpf.ResourceDPU, ns, dpuName, object{"spec": object{"bmcIP": hostBMCIP.String()}}); err != nil {
				return nil, err
			}
		}
		return dpu, nil
	}

	// Wait for NICo to finish populating the DPUDevice (:577).
	if deviceLabels[dpf.DpuMachineIDLabel] == "" {
		return nil, errRequeue{fmt.Sprintf("label %s is empty on %s", dpf.DpuMachineIDLabel, name(device))}
	}
	if deviceLabels[dpf.HostBmcIPLabel] == "" {
		return nil, errRequeue{fmt.Sprintf("label %s is empty on %s", dpf.HostBmcIPLabel, name(device))}
	}
	// Fallback when no usable deployment selects the node (:586).
	flavor, bfb, blueFieldSoftware := "sim", "sim", ""
	dpuLabels := object{
		// MUST propagate: NICo maps DPU events back to a machine by this.
		dpf.DpuMachineIDLabel: deviceLabels[dpf.DpuMachineIDLabel],
		dpf.HostBmcIPLabel:    deviceLabels[dpf.HostBmcIPLabel],
	}
	// NICo scopes its DPU watch to controlled devices (:594).
	if v := deviceLabels[dpf.ControlledDeviceLabel]; v != "" {
		dpuLabels[dpf.ControlledDeviceLabel] = v
	}
	dep, ok, err := o.selectDeployment(ctx, nodeName)
	if err != nil {
		return nil, err
	}
	if ok {
		flavor, bfb, blueFieldSoftware = dep.flavor, dep.bfb, dep.blueFieldSoftware
		dpuLabels[dpf.DpuOwnedByDeploymentLabel] = ns + "_" + dep.name
	}
	spec := object{
		"dpuNodeName":   nodeName,
		"dpuDeviceName": name(device),
		"serialNumber":  nestedString(device, "spec", "serialNumber"),
		// The HOST BMC IP: NICo's watcher parses this into the reboot
		// event that enqueues the host (:618).
		"bmcIP":      hostBMCIP.String(),
		"dpuFlavor":  flavor,
		"nodeEffect": object{"noEffect": true},
	}
	// A blueFieldSoftware-only DPU is created without spec.bfb (:644).
	if blueFieldSoftware != "" && bfb == "" {
		spec["blueFieldSoftware"] = blueFieldSoftware
	} else {
		spec["bfb"] = bfb
	}
	dpu = object{
		"apiVersion": dpf.ResourceDPU.APIVersion(),
		"kind":       dpf.ResourceDPU.Kind,
		"metadata": object{
			"name":        dpuName,
			"namespace":   ns,
			"labels":      dpuLabels,
			"annotations": object{annPhaseEnteredAt: now()},
		},
		"spec": spec,
	}
	var created object
	if err := o.Client.Create(ctx, dpf.ResourceDPU, ns, dpu, &created); err != nil {
		return nil, err
	}
	// Create does not persist the status subresource, so write the initial
	// phase explicitly (:663).
	if err := o.Client.MergePatchStatus(ctx, dpf.ResourceDPU, ns, dpuName, object{"status": object{"phase": "Initializing"}}); err != nil {
		return nil, err
	}
	var stored object
	if found, err := o.Client.Get(ctx, dpf.ResourceDPU, ns, dpuName, &stored); err != nil || !found {
		return nil, errRequeue{"DPU not readable after create"}
	}
	return stored, nil
}

// rebootHandshake is rebootHandshake (dpudevice_controller.go:687): one
// node-level reboot cycle, and whether this DPU's reboot need is satisfied.
// The request sets the reboot annotation and the requested-at stamp in one
// patch; NICo removing the reboot annotation completes the cycle; a DPU is
// satisfied when a cycle completed after it entered Rebooting.
func (o *Operator) rebootHandshake(ctx context.Context, nodeName string, dpu object) (bool, error) {
	ns := o.namespace()
	var node object
	found, err := o.Client.Get(ctx, dpf.ResourceDPUNode, ns, nodeName, &node)
	if err != nil || !found {
		return false, err
	}
	enteredAt, err := time.Parse(time.RFC3339Nano, annotations(dpu)[annPhaseEnteredAt])
	if err != nil {
		// No usable entry stamp: stamp now and evaluate next time (:697).
		return false, o.stampPhaseEntry(ctx, name(dpu))
	}
	nodeAnnotations := annotations(node)
	if completedAt, err := time.Parse(time.RFC3339Nano, nodeAnnotations[annNodeRebootCompletedAt]); err == nil && completedAt.After(enteredAt) {
		return true, nil // a cycle completed while this DPU was rebooting
	}
	_, requested := nodeAnnotations[annNodeRebootRequestedAt]
	// NICo gates on presence, not value (:710).
	_, pending := nodeAnnotations[dpf.RestartAnnotation]
	switch {
	case pending:
		return false, nil // cycle in flight
	case requested:
		// NICo removed the reboot annotation: the cycle finished (:716).
		return true, o.Client.MergePatch(ctx, dpf.ResourceDPUNode, ns, nodeName, object{
			"metadata": object{"annotations": object{
				annNodeRebootCompletedAt: now(),
				annNodeRebootRequestedAt: nil,
			}},
		})
	default:
		// No cycle satisfies this DPU and none is in flight: request one
		// (:725).
		return false, o.Client.MergePatch(ctx, dpf.ResourceDPUNode, ns, nodeName, object{
			"metadata": object{"annotations": object{
				dpf.RestartAnnotation:    "true",
				annNodeRebootRequestedAt: now(),
			}},
		})
	}
}

// maintenanceHoldActive is maintenanceHoldActive
// (dpudevice_controller.go:741): the operator creates the `<node>-hold`
// DPUNodeMaintenance carrying the hold annotation, and the DPU stays parked
// until NICo patches that annotation to "false".
func (o *Operator) maintenanceHoldActive(ctx context.Context, nodeName string) (bool, error) {
	ns := o.namespace()
	holdName := nodeName + "-hold"
	var maintenance object
	found, err := o.Client.Get(ctx, dpf.ResourceDPUNodeMaintenance, ns, holdName, &maintenance)
	if err != nil {
		return false, err
	}
	if !found {
		err := o.Client.Create(ctx, dpf.ResourceDPUNodeMaintenance, ns, object{
			"apiVersion": dpf.ResourceDPUNodeMaintenance.APIVersion(),
			"kind":       dpf.ResourceDPUNodeMaintenance.Kind,
			"metadata": object{
				"name":        holdName,
				"namespace":   ns,
				"annotations": object{dpf.HoldAnnotation: "true"},
			},
			"spec": object{"dpuNodeName": nodeName},
		}, nil)
		if err != nil && !dpf.IsAlreadyExistsOrConflict(err) {
			return false, err
		}
		return true, nil
	}
	// NICo releases by writing the literal string "false"; an absent key is
	// treated the same (:766).
	value, ok := annotations(maintenance)[dpf.HoldAnnotation]
	return ok && value != "false", nil
}
