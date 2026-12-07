package dpf

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math/rand/v2"
	"net/netip"
	"time"
)

// DpuEvent is DpuEvent (types.rs): one observed DPU update.
type DpuEvent struct {
	DpuName    string
	UID        string
	DeviceName string
	NodeName   string
	Phase      Phase
	// StatusPhase is the DpuStatusPhase variant name.
	StatusPhase string
	Labels      map[string]string
}

// WatcherCallbacks are the callbacks of DpuWatcherBuilder (watcher.rs). A
// nil callback is a no-op. Callbacks fire on any update of a DPU, not only
// on phase transitions, so they must be idempotent. A callback error makes
// the watcher handle the DPU again about 30 seconds later.
type WatcherCallbacks struct {
	// OnDpuEvent is on_dpu_event.
	OnDpuEvent func(ctx context.Context, event DpuEvent) error
	// OnRebootRequired is on_reboot_required: the DPU is in the Rebooting
	// phase. hostBmcIP is DPU.spec.bmcIP.
	OnRebootRequired func(ctx context.Context, dpuName, nodeName string, hostBmcIP netip.Addr) error
	// OnDpuReady is on_dpu_ready.
	OnDpuReady func(ctx context.Context, dpuName, deviceName, nodeName string) error
	// OnMaintenanceNeeded is on_maintenance_needed: the DPU is in the Node
	// Effect phase.
	OnMaintenanceNeeded func(ctx context.Context, dpuName, nodeName string) error
	// OnError is on_error.
	OnError func(ctx context.Context, dpuName, deviceName, nodeName string) error
}

// The requeue delays of KubeRepository::watch (repository/kube.rs:232).
const (
	watchHandlerRetryDelay = 30 * time.Second
	watchResyncInterval    = time.Hour
	watchRestartDelay      = 5 * time.Second
)

// jitter is jitter (repository/kube.rs:992): base +- fraction.
func jitter(base time.Duration, fraction float64) time.Duration {
	spread := float64(base) * fraction
	return base + time.Duration((rand.Float64()*2-1)*spread)
}

// handleDpu is the handler closure of spawn_watcher (watcher.rs:318).
func (cbs *WatcherCallbacks) handleDpu(ctx context.Context, dpu *DPU) error {
	status, ok := dpu.status()
	if !ok || status.Phase == nil || dpu.Metadata.Name == "" {
		return nil
	}
	phase, ok := PhaseFromStatus(*status.Phase)
	if !ok {
		return nil
	}
	variant := statusPhaseVariants[*status.Phase]
	dpuName, deviceName, nodeName := dpu.Metadata.Name, dpu.Spec.DpuDeviceName, dpu.Spec.DpuNodeName
	if cbs.OnDpuEvent != nil {
		if err := cbs.OnDpuEvent(ctx, DpuEvent{
			DpuName: dpuName, UID: dpu.Metadata.UID, DeviceName: deviceName, NodeName: nodeName,
			Phase: phase, StatusPhase: variant, Labels: dpu.Metadata.Labels,
		}); err != nil {
			return err
		}
	}
	if variant == "NodeEffect" && cbs.OnMaintenanceNeeded != nil {
		if err := cbs.OnMaintenanceNeeded(ctx, dpuName, nodeName); err != nil {
			return err
		}
	}
	if variant == "Ready" && cbs.OnDpuReady != nil {
		if err := cbs.OnDpuReady(ctx, dpuName, deviceName, nodeName); err != nil {
			return err
		}
	}
	if variant == "Error" && cbs.OnError != nil {
		if err := cbs.OnError(ctx, dpuName, deviceName, nodeName); err != nil {
			return err
		}
	}
	if variant == "Rebooting" {
		var hostBmcIP netip.Addr
		if dpu.Spec.BmcIP != nil {
			hostBmcIP, _ = netip.ParseAddr(*dpu.Spec.BmcIP)
		}
		if !hostBmcIP.IsValid() {
			slog.Warn("Skipping reboot event with missing or invalid BMC IP", "dpu_name", dpuName)
			return nil
		}
		if cbs.OnRebootRequired != nil {
			if err := cbs.OnRebootRequired(ctx, dpuName, nodeName, hostBmcIP); err != nil {
				return err
			}
		}
	}
	return nil
}

// RunWatcher is the DPU watcher (watcher.rs spawn_watcher over
// KubeRepository::watch): it lists the DPUs matching labelSelector, handles
// each, then follows the watch stream and handles every added or modified
// DPU. It returns when ctx is done.
//
// Core runs a kube-runtime Controller, which requeues a DPU 30 seconds
// (+-20%) after a failed handler and an hour (+-20%) after a successful one.
// Here a failed handler is retried after the same delay with a fresh read of
// the DPU, and the hourly pass is one list of all DPUs.
func (s *SDK) RunWatcher(ctx context.Context, labelSelector string, cbs WatcherCallbacks) {
	retry := make(chan string, 1024)
	handle := func(dpu *DPU) {
		if err := cbs.handleDpu(ctx, dpu); err != nil && ctx.Err() == nil {
			slog.Warn("DPU watch handler failed, requeuing", "error", err, "dpu_name", dpu.Metadata.Name)
			name := dpu.Metadata.Name
			time.AfterFunc(jitter(watchHandlerRetryDelay, 0.2), func() {
				select {
				case retry <- name:
				default:
				}
			})
		}
	}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case name := <-retry:
				dpu, err := s.getDpu(ctx, name)
				if err == nil && dpu != nil {
					handle(dpu)
				}
			}
		}
	}()

	for ctx.Err() == nil {
		var list struct {
			Metadata struct {
				ResourceVersion string `json:"resourceVersion"`
			} `json:"metadata"`
			Items []DPU `json:"items"`
		}
		if err := s.client.List(ctx, ResourceDPU, s.namespace, labelSelector, &list); err != nil {
			if ctx.Err() == nil {
				slog.Warn("DPU reconciliation error", "error", err)
				sleepCtx(ctx, jitter(watchRestartDelay, 0.2))
			}
			continue
		}
		for i := range list.Items {
			handle(&list.Items[i])
		}
		resourceVersion := list.Metadata.ResourceVersion
		resyncAt := time.Now().Add(jitter(watchResyncInterval, 0.2))
		for ctx.Err() == nil && time.Now().Before(resyncAt) {
			watchCtx, cancel := context.WithDeadline(ctx, resyncAt)
			err := s.client.Watch(watchCtx, ResourceDPU, s.namespace, labelSelector, resourceVersion, func(event WatchEvent) error {
				var dpu DPU
				if err := json.Unmarshal(event.Object, &dpu); err != nil {
					return nil
				}
				if dpu.Metadata.ResourceVersion != "" {
					resourceVersion = dpu.Metadata.ResourceVersion
				}
				if event.Type == "ADDED" || event.Type == "MODIFIED" {
					handle(&dpu)
				}
				return nil
			})
			cancel()
			if errors.Is(err, ErrWatchExpired) {
				break
			}
			if err != nil && ctx.Err() == nil && watchCtx.Err() == nil {
				slog.Warn("DPU reconciliation error", "error", err)
				sleepCtx(ctx, jitter(watchRestartDelay, 0.2))
				break
			}
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}
