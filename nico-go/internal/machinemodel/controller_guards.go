package machinemodel

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"
)

// Two guards the machine state handler runs before every state's own logic.
// Their work (Kubernetes, DPF and instance table writes) is not ported; these
// predicates say when Core does nothing, so that a caller can refuse to
// handle a host for which Core would do that work.
//
// Both read columns this package keeps as raw JSON. They decode only the
// fields the guards look at and return an error (or "not a no-op") for
// anything they cannot classify, never "nothing to do".

// InstanceGuardView is the part of the snapshot's `instance` column
// (InstanceSnapshotPgJson, crates/api-model/src/instance/snapshot.rs) the
// preamble guards read.
type InstanceGuardView struct {
	// ID is instances.id.
	ID string
	// Deleted is instances.deleted.
	Deleted *time.Time
	// ServiceInterfaces is the length of
	// network_config.service_interfaces
	// (InstanceNetworkConfig.service_interfaces, a `#[serde(default)]` Vec).
	ServiceInterfaces int
}

// DecodeInstanceGuardView decodes the `instance` column. It returns nil, nil
// for no instance (a missing column, SQL NULL or JSON null).
func DecodeInstanceGuardView(instance json.RawMessage) (*InstanceGuardView, error) {
	if dpunetRawIsNone(instance) {
		return nil, nil
	}
	var row struct {
		ID            *string          `json:"id"`
		Deleted       *string          `json:"deleted"`
		NetworkConfig *json.RawMessage `json:"network_config"`
	}
	if err := json.Unmarshal(instance, &row); err != nil {
		return nil, columnErr("instance", err)
	}
	if row.ID == nil {
		return nil, columnErr("instance", fmt.Errorf("missing field `id`"))
	}
	view := &InstanceGuardView{ID: *row.ID}
	if row.Deleted != nil {
		t, err := parseRFC3339(*row.Deleted)
		if err != nil {
			return nil, columnErr("instance", fmt.Errorf("deleted: %w", err))
		}
		view.Deleted = &t
	}
	if row.NetworkConfig == nil || dpunetRawIsNone(*row.NetworkConfig) {
		return nil, columnErr("instance", fmt.Errorf("missing field `network_config`"))
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(*row.NetworkConfig, &fields); err != nil {
		return nil, columnErr("instance", fmt.Errorf("network_config: %w", err))
	}
	if raw, ok := fields["service_interfaces"]; ok {
		// serde's default applies to a missing key only: null is an error
		// for a Vec.
		var list []json.RawMessage
		if dpunetRawIsNone(raw) {
			return nil, columnErr("instance", fmt.Errorf("network_config.service_interfaces: invalid type: null, expected a sequence"))
		}
		if err := json.Unmarshal(raw, &list); err != nil {
			return nil, columnErr("instance", fmt.Errorf("network_config.service_interfaces: %w", err))
		}
		view.ServiceInterfaces = len(list)
	}
	return view, nil
}

// ServiceVpcReconcileIsNoop reports whether
// extension_services::service_vpc::reconcile
// (crates/machine-controller/src/handler/extension_services/service_vpc.rs:50)
// returns Ok(false) at its first statement, before any database, DPF or
// Kubernetes access: the host has no instance, or its instance has no
// service interfaces (service_vpc.rs:59-66).
//
// For every other snapshot reconcile reads and may write the database, so
// this returns false; it also returns false when the instance column cannot
// be decoded. The snapshot must have been loaded with instance data
// (LoadSnapshotOptions.IncludeInstanceData): without it Instance is always
// nil.
//
// The handler does not call reconcile at all in ManagedHostState::ForceDeletion
// (handler.rs:3814); this predicate does not look at the state.
func ServiceVpcReconcileIsNoop(s *ManagedHostStateSnapshot) bool {
	view, err := DecodeInstanceGuardView(s.Instance)
	if err != nil {
		return false
	}
	return view == nil || view.ServiceInterfaces == 0
}

// InstanceRebootPendingRequest reports whether instance_reboot::pending_request
// (crates/machine-controller/src/handler/instance_reboot.rs:99) is Some: the
// host's machines.hardware_dispatch column holds a dispatch that is pending
// (settled_at is null, hardware_dispatch.rs:31) and whose owner is
// HardwareDispatchOwner::InstanceReboot.
//
// present is false, with a nil error, exactly when the column is NULL, or
// the dispatch has a settled_at time, or its owner is MlxAdmin.
// instance_reboot::cancel_unsent_request (instance_reboot.rs:25) and
// instance_reboot::handle (instance_reboot.rs:112) return Ok(None) without
// touching the database or the BMC in those cases. Anything else that is not
// a pending InstanceReboot is an error.
func InstanceRebootPendingRequest(s *ManagedHostStateSnapshot) (present bool, err error) {
	raw := s.HostSnapshot.Row.HardwareDispatch
	if dpunetRawIsNone(raw) {
		return false, nil
	}
	fail := func(format string, args ...any) (bool, error) {
		return false, columnErr("hardware_dispatch", fmt.Errorf(format, args...))
	}
	var dispatch map[string]json.RawMessage
	if err := json.Unmarshal(raw, &dispatch); err != nil {
		return fail("%w", err)
	}

	owner, ok := dispatch["owner"]
	if !ok {
		return fail("missing field `owner`")
	}
	var variants map[string]json.RawMessage
	if err := json.Unmarshal(owner, &variants); err != nil || len(variants) != 1 {
		return fail("owner is not a single-variant HardwareDispatchOwner: %s", bytes.TrimSpace(owner))
	}
	var instanceReboot bool
	for name := range variants {
		switch name {
		case "InstanceReboot":
			instanceReboot = true
		case "MlxAdmin":
		default:
			return fail("unknown HardwareDispatchOwner variant %q", name)
		}
	}

	// settled_at: Option<DateTime<Utc>>; a missing key is None.
	if settled, ok := dispatch["settled_at"]; ok && !dpunetRawIsNone(settled) {
		var text string
		if err := json.Unmarshal(settled, &text); err != nil {
			return fail("settled_at: %w", err)
		}
		if _, err := parseRFC3339(text); err != nil {
			return fail("settled_at: %w", err)
		}
		return false, nil
	}
	return instanceReboot, nil
}
