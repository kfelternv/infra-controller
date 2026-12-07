package powershelfcontroller

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// This file ports crates/api-model/src/power_shelf/mod.rs and slas.rs, and
// the parts of crates/api-model/src/rack.rs a power shelf row carries
// (MaintenanceActivity, RackFirmwareUpgradeStatus).

// ---------------------------------------------------------------------------
// JSON helpers

// jsonString encodes s without Go's HTML escaping, which serde does not do.
func jsonString(s string) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return bytes.TrimRight(buf.Bytes(), "\n")
}

// formatChronoTime writes t as chrono's serde writes a DateTime<Utc>: RFC
// 3339 with `Z` and 0, 3, 6 or 9 fractional digits.
func formatChronoTime(t time.Time) string { return machinemodel.FormatTime(t) }

// parseChronoTime follows chrono's DateTime<Utc> deserializer: RFC 3339 with
// any offset, converted to UTC. chrono also accepts a space for the `T`.
func parseChronoTime(s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		var err2 error
		t, err2 = time.Parse("2006-01-02 15:04:05.999999999Z07:00", s)
		if err2 != nil {
			return time.Time{}, fmt.Errorf("invalid RFC 3339 timestamp %q", s)
		}
	}
	return t.UTC(), nil
}

// object decodes a JSON object into its raw fields.
func object(b []byte, what string) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(b, &fields); err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	if fields == nil {
		return nil, fmt.Errorf("%s: invalid type: null, expected an object", what)
	}
	return fields, nil
}

func isNull(raw json.RawMessage) bool { return bytes.Equal(bytes.TrimSpace(raw), []byte("null")) }

// required decodes a field serde requires.
func required[T any](fields map[string]json.RawMessage, name string, dst *T) error {
	raw, ok := fields[name]
	if !ok {
		return fmt.Errorf("missing field `%s`", name)
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("field `%s`: %w", name, err)
	}
	return nil
}

// optional decodes an Option field: absent or null is None.
func optional[T any](fields map[string]json.RawMessage, name string) (*T, error) {
	raw, ok := fields[name]
	if !ok || isNull(raw) {
		return nil, nil
	}
	var v T
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("field `%s`: %w", name, err)
	}
	return &v, nil
}

func requiredTime(fields map[string]json.RawMessage, name string) (time.Time, error) {
	var s string
	if err := required(fields, name, &s); err != nil {
		return time.Time{}, err
	}
	return parseChronoTime(s)
}

func optionalTime(fields map[string]json.RawMessage, name string) (*time.Time, error) {
	s, err := optional[string](fields, name)
	if err != nil || s == nil {
		return nil, err
	}
	t, err := parseChronoTime(*s)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// ---------------------------------------------------------------------------
// PowerShelfConfig, PowerShelfStatus (mod.rs:50-67)

// PowerShelfConfig is PowerShelfConfig (mod.rs:51).
type PowerShelfConfig struct {
	Name     string
	Capacity *uint32 // Power capacity in watts
	Voltage  *uint32 // Voltage in volts
}

// MarshalJSON writes the fields in serde's order.
func (c PowerShelfConfig) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString(`{"name":`)
	buf.Write(jsonString(c.Name))
	buf.WriteString(`,"capacity":`)
	writeOptU32(&buf, c.Capacity)
	buf.WriteString(`,"voltage":`)
	writeOptU32(&buf, c.Voltage)
	buf.WriteString("}")
	return buf.Bytes(), nil
}

func writeOptU32(buf *bytes.Buffer, v *uint32) {
	if v == nil {
		buf.WriteString("null")
		return
	}
	buf.WriteString(strconv.FormatUint(uint64(*v), 10))
}

func (c *PowerShelfConfig) UnmarshalJSON(b []byte) error {
	fields, err := object(b, "PowerShelfConfig")
	if err != nil {
		return err
	}
	var out PowerShelfConfig
	if err := required(fields, "name", &out.Name); err != nil {
		return err
	}
	if out.Capacity, err = optional[uint32](fields, "capacity"); err != nil {
		return err
	}
	if out.Voltage, err = optional[uint32](fields, "voltage"); err != nil {
		return err
	}
	*c = out
	return nil
}

// PowerShelfStatus is PowerShelfStatus (mod.rs:58).
type PowerShelfStatus struct {
	ShelfName string
	// PowerState is the lowercase power state the Ready poll observed.
	PowerState   string
	HealthStatus string // "ok", "warning", "critical"
}

func (s PowerShelfStatus) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString(`{"shelf_name":`)
	buf.Write(jsonString(s.ShelfName))
	buf.WriteString(`,"power_state":`)
	buf.Write(jsonString(s.PowerState))
	buf.WriteString(`,"health_status":`)
	buf.Write(jsonString(s.HealthStatus))
	buf.WriteString("}")
	return buf.Bytes(), nil
}

func (s *PowerShelfStatus) UnmarshalJSON(b []byte) error {
	fields, err := object(b, "PowerShelfStatus")
	if err != nil {
		return err
	}
	var out PowerShelfStatus
	if err := required(fields, "shelf_name", &out.ShelfName); err != nil {
		return err
	}
	if err := required(fields, "power_state", &out.PowerState); err != nil {
		return err
	}
	if err := required(fields, "health_status", &out.HealthStatus); err != nil {
		return err
	}
	*s = out
	return nil
}

// ---------------------------------------------------------------------------
// PowerShelfMaintenanceOperation (mod.rs:214)

// The values of the "operation" tag.
const (
	OperationPowerOn  = "poweron"
	OperationPowerOff = "poweroff"
)

// MaintenanceOperation is PowerShelfMaintenanceOperation
// (`#[serde(tag = "operation", rename_all = "lowercase")]`):
//
//	{"operation":"poweron"}
//	{"operation":"poweroff","graceful":false}
type MaintenanceOperation struct {
	// Operation is OperationPowerOn or OperationPowerOff.
	Operation string
	// Graceful is set for PowerOff (`#[serde(default)]`).
	Graceful bool
}

// PowerOn is PowerShelfMaintenanceOperation::PowerOn.
func PowerOn() MaintenanceOperation { return MaintenanceOperation{Operation: OperationPowerOn} }

// PowerOff is PowerShelfMaintenanceOperation::PowerOff { graceful }.
func PowerOff(graceful bool) MaintenanceOperation {
	return MaintenanceOperation{Operation: OperationPowerOff, Graceful: graceful}
}

func (o MaintenanceOperation) MarshalJSON() ([]byte, error) {
	switch o.Operation {
	case OperationPowerOn:
		return []byte(`{"operation":"poweron"}`), nil
	case OperationPowerOff:
		return []byte(`{"operation":"poweroff","graceful":` + strconv.FormatBool(o.Graceful) + `}`), nil
	default:
		return nil, fmt.Errorf("unknown power shelf maintenance operation %q", o.Operation)
	}
}

func (o *MaintenanceOperation) UnmarshalJSON(b []byte) error {
	fields, err := object(b, "PowerShelfMaintenanceOperation")
	if err != nil {
		return err
	}
	var tag string
	if err := required(fields, "operation", &tag); err != nil {
		return err
	}
	switch tag {
	case OperationPowerOn:
		*o = PowerOn()
	case OperationPowerOff:
		graceful := false
		if raw, ok := fields["graceful"]; ok {
			if err := json.Unmarshal(raw, &graceful); err != nil {
				return fmt.Errorf("field `graceful`: %w", err)
			}
		}
		*o = PowerOff(graceful)
	default:
		return fmt.Errorf("unknown variant `%s`, expected `poweron` or `poweroff`", tag)
	}
	return nil
}

// ---------------------------------------------------------------------------
// PowerShelfMaintenanceRequest (mod.rs:227)

// MaintenanceRequest is PowerShelfMaintenanceRequest.
type MaintenanceRequest struct {
	// ActionID is the durable CM action reference
	// (`#[serde(default, skip_serializing_if = "Option::is_none")]`), a
	// hyphenated lowercase UUID.
	ActionID    *string
	RequestedAt time.Time
	Initiator   string
	Operation   MaintenanceOperation
}

// Equal is `impl PartialEq for PowerShelfMaintenanceRequest` (mod.rs:238):
// log correlation (action_id) is not request identity.
func (r MaintenanceRequest) Equal(other MaintenanceRequest) bool {
	return r.RequestedAt.Equal(other.RequestedAt) && r.Initiator == other.Initiator && r.Operation == other.Operation
}

func (r MaintenanceRequest) MarshalJSON() ([]byte, error) {
	op, err := r.Operation.MarshalJSON()
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	buf.WriteString("{")
	if r.ActionID != nil {
		buf.WriteString(`"action_id":`)
		buf.Write(jsonString(*r.ActionID))
		buf.WriteString(",")
	}
	buf.WriteString(`"requested_at":`)
	buf.Write(jsonString(formatChronoTime(r.RequestedAt)))
	buf.WriteString(`,"initiator":`)
	buf.Write(jsonString(r.Initiator))
	buf.WriteString(`,"operation":`)
	buf.Write(op)
	buf.WriteString("}")
	return buf.Bytes(), nil
}

func (r *MaintenanceRequest) UnmarshalJSON(b []byte) error {
	fields, err := object(b, "PowerShelfMaintenanceRequest")
	if err != nil {
		return err
	}
	var out MaintenanceRequest
	id, err := optional[string](fields, "action_id")
	if err != nil {
		return err
	}
	if id != nil {
		parsed, err := machinemodel.ParseUUID(*id)
		if err != nil {
			return fmt.Errorf("field `action_id`: %w", err)
		}
		s := string(parsed)
		out.ActionID = &s
	}
	if out.RequestedAt, err = requiredTime(fields, "requested_at"); err != nil {
		return err
	}
	if err := required(fields, "initiator", &out.Initiator); err != nil {
		return err
	}
	if err := required(fields, "operation", &out.Operation); err != nil {
		return err
	}
	*r = out
	return nil
}

// ---------------------------------------------------------------------------
// MaintenanceActivity (rack.rs:907)

// The MaintenanceActivity variants (externally tagged, no rename).
const (
	ActivityFirmwareUpgrade     = "FirmwareUpgrade"
	ActivityNvosUpdate          = "NvosUpdate"
	ActivityConfigureNmxCluster = "ConfigureNmxCluster"
	ActivityPowerSequence       = "PowerSequence"
	ActivityPowerControl        = "PowerControl"
)

// MaintenanceActivity is model::rack::MaintenanceActivity as far as the
// power shelf controller reads it: the variant. The variant's own fields are
// kept as the JSON they were read from and written back unchanged; they are
// not validated.
type MaintenanceActivity struct {
	// Kind is one of the Activity* constants.
	Kind string
	// raw is the activity as read; nil for an activity built in Go.
	raw json.RawMessage
}

// SameKind is MaintenanceActivity::same_kind (rack.rs:940).
func (a MaintenanceActivity) SameKind(other MaintenanceActivity) bool { return a.Kind == other.Kind }

func (a MaintenanceActivity) MarshalJSON() ([]byte, error) {
	if a.raw != nil {
		return a.raw, nil
	}
	switch a.Kind {
	case ActivityConfigureNmxCluster, ActivityPowerSequence:
		return jsonString(a.Kind), nil
	case ActivityFirmwareUpgrade:
		return []byte(`{"FirmwareUpgrade":{"firmware_version":null,"components":[],"force_update":false}}`), nil
	default:
		return nil, fmt.Errorf("maintenance activity %q cannot be written without its fields", a.Kind)
	}
}

func knownActivity(kind string) bool {
	switch kind {
	case ActivityFirmwareUpgrade, ActivityNvosUpdate, ActivityConfigureNmxCluster, ActivityPowerSequence, ActivityPowerControl:
		return true
	}
	return false
}

func (a *MaintenanceActivity) UnmarshalJSON(b []byte) error {
	const expected = "expected one of `FirmwareUpgrade`, `NvosUpdate`, `ConfigureNmxCluster`, `PowerSequence`, `PowerControl`"
	raw := append(json.RawMessage(nil), bytes.TrimSpace(b)...)
	var unit string
	if err := json.Unmarshal(b, &unit); err == nil {
		switch unit {
		case ActivityConfigureNmxCluster, ActivityPowerSequence:
			*a = MaintenanceActivity{Kind: unit, raw: raw}
			return nil
		case ActivityFirmwareUpgrade, ActivityNvosUpdate, ActivityPowerControl:
			return fmt.Errorf("MaintenanceActivity: invalid type: unit variant, expected struct variant")
		}
		return fmt.Errorf("MaintenanceActivity: unknown variant `%s`, %s", unit, expected)
	}
	fields, err := object(b, "MaintenanceActivity")
	if err != nil {
		return err
	}
	if len(fields) != 1 {
		return errors.New("MaintenanceActivity: expected map with a single key")
	}
	for kind := range fields {
		if !knownActivity(kind) {
			return fmt.Errorf("MaintenanceActivity: unknown variant `%s`, %s", kind, expected)
		}
		*a = MaintenanceActivity{Kind: kind, raw: raw}
	}
	return nil
}

// ---------------------------------------------------------------------------
// PowerShelfReprovisionRequest (mod.rs:251)

// ReprovisionRequest is PowerShelfReprovisionRequest.
type ReprovisionRequest struct {
	RequestedAt time.Time
	Initiator   string
	// Activities selects the rack maintenance phases to wait for
	// (`#[serde(default)]`). Empty means all.
	Activities []MaintenanceActivity
}

func (r ReprovisionRequest) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString(`{"requested_at":`)
	buf.Write(jsonString(formatChronoTime(r.RequestedAt)))
	buf.WriteString(`,"initiator":`)
	buf.Write(jsonString(r.Initiator))
	buf.WriteString(`,"activities":[`)
	for i, a := range r.Activities {
		if i > 0 {
			buf.WriteString(",")
		}
		b, err := a.MarshalJSON()
		if err != nil {
			return nil, err
		}
		buf.Write(b)
	}
	buf.WriteString("]}")
	return buf.Bytes(), nil
}

func (r *ReprovisionRequest) UnmarshalJSON(b []byte) error {
	fields, err := object(b, "PowerShelfReprovisionRequest")
	if err != nil {
		return err
	}
	var out ReprovisionRequest
	if out.RequestedAt, err = requiredTime(fields, "requested_at"); err != nil {
		return err
	}
	if err := required(fields, "initiator", &out.Initiator); err != nil {
		return err
	}
	if raw, ok := fields["activities"]; ok {
		if isNull(raw) {
			return errors.New("field `activities`: invalid type: null, expected a sequence")
		}
		if err := json.Unmarshal(raw, &out.Activities); err != nil {
			return fmt.Errorf("field `activities`: %w", err)
		}
	}
	*r = out
	return nil
}

// ---------------------------------------------------------------------------
// RackFirmwareUpgradeStatus (rack.rs:292)

// The RackFirmwareUpgradeState variants (`rename_all = "lowercase"`,
// externally tagged).
const (
	FirmwareUpgradeStarted    = "started"
	FirmwareUpgradeInProgress = "inprogress"
	FirmwareUpgradeCompleted  = "completed"
	FirmwareUpgradeFailed     = "failed"
)

// FirmwareUpgradeState is model::rack::RackFirmwareUpgradeState:
//
//	"started" | "inprogress" | "completed" | {"failed":{"cause":"..."}}
type FirmwareUpgradeState struct {
	// State is one of the FirmwareUpgrade* constants.
	State string
	// Cause is set for FirmwareUpgradeFailed.
	Cause string
}

func (s FirmwareUpgradeState) MarshalJSON() ([]byte, error) {
	switch s.State {
	case FirmwareUpgradeStarted, FirmwareUpgradeInProgress, FirmwareUpgradeCompleted:
		return jsonString(s.State), nil
	case FirmwareUpgradeFailed:
		return append(append([]byte(`{"failed":{"cause":`), jsonString(s.Cause)...), "}}"...), nil
	default:
		return nil, fmt.Errorf("unknown rack firmware upgrade state %q", s.State)
	}
}

func (s *FirmwareUpgradeState) UnmarshalJSON(b []byte) error {
	const expected = "expected one of `started`, `inprogress`, `completed`, `failed`"
	var unit string
	if err := json.Unmarshal(b, &unit); err == nil {
		switch unit {
		case FirmwareUpgradeStarted, FirmwareUpgradeInProgress, FirmwareUpgradeCompleted:
			*s = FirmwareUpgradeState{State: unit}
			return nil
		case FirmwareUpgradeFailed:
			return errors.New("RackFirmwareUpgradeState: invalid type: unit variant, expected struct variant")
		}
		return fmt.Errorf("RackFirmwareUpgradeState: unknown variant `%s`, %s", unit, expected)
	}
	fields, err := object(b, "RackFirmwareUpgradeState")
	if err != nil {
		return err
	}
	if len(fields) != 1 {
		return errors.New("RackFirmwareUpgradeState: expected map with a single key")
	}
	for kind, raw := range fields {
		if kind != FirmwareUpgradeFailed {
			if kind == FirmwareUpgradeStarted || kind == FirmwareUpgradeInProgress || kind == FirmwareUpgradeCompleted {
				if isNull(raw) {
					*s = FirmwareUpgradeState{State: kind}
					return nil
				}
				return errors.New("RackFirmwareUpgradeState: invalid type: map, expected unit variant")
			}
			return fmt.Errorf("RackFirmwareUpgradeState: unknown variant `%s`, %s", kind, expected)
		}
		inner, err := object(raw, "RackFirmwareUpgradeState::Failed")
		if err != nil {
			return err
		}
		out := FirmwareUpgradeState{State: FirmwareUpgradeFailed}
		if err := required(inner, "cause", &out.Cause); err != nil {
			return err
		}
		*s = out
	}
	return nil
}

// FirmwareUpgradeStatus is model::rack::RackFirmwareUpgradeStatus.
type FirmwareUpgradeStatus struct {
	TaskID    string
	Status    FirmwareUpgradeState
	StartedAt *time.Time
	EndedAt   *time.Time
}

// IsTerminal is RackFirmwareUpgradeStatus::is_terminal (rack.rs:307).
func (s FirmwareUpgradeStatus) IsTerminal() bool {
	return s.Status.State == FirmwareUpgradeCompleted || s.Status.State == FirmwareUpgradeFailed
}

// IsCurrentFor is RackFirmwareUpgradeStatus::is_current_for (rack.rs:315):
// the status belongs to the active rack-upgrade cycle.
func (s FirmwareUpgradeStatus) IsCurrentFor(requestedAt time.Time) bool {
	return (s.EndedAt != nil && !s.EndedAt.Before(requestedAt)) ||
		(s.StartedAt != nil && !s.StartedAt.Before(requestedAt))
}

func writeOptTime(buf *bytes.Buffer, t *time.Time) {
	if t == nil {
		buf.WriteString("null")
		return
	}
	buf.Write(jsonString(formatChronoTime(*t)))
}

func (s FirmwareUpgradeStatus) MarshalJSON() ([]byte, error) {
	status, err := s.Status.MarshalJSON()
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	buf.WriteString(`{"task_id":`)
	buf.Write(jsonString(s.TaskID))
	buf.WriteString(`,"status":`)
	buf.Write(status)
	buf.WriteString(`,"started_at":`)
	writeOptTime(&buf, s.StartedAt)
	buf.WriteString(`,"ended_at":`)
	writeOptTime(&buf, s.EndedAt)
	buf.WriteString("}")
	return buf.Bytes(), nil
}

func (s *FirmwareUpgradeStatus) UnmarshalJSON(b []byte) error {
	fields, err := object(b, "RackFirmwareUpgradeStatus")
	if err != nil {
		return err
	}
	var out FirmwareUpgradeStatus
	if err := required(fields, "task_id", &out.TaskID); err != nil {
		return err
	}
	if err := required(fields, "status", &out.Status); err != nil {
		return err
	}
	if out.StartedAt, err = optionalTime(fields, "started_at"); err != nil {
		return err
	}
	if out.EndedAt, err = optionalTime(fields, "ended_at"); err != nil {
		return err
	}
	*s = out
	return nil
}

// ---------------------------------------------------------------------------
// ReProvisioningState (mod.rs:264), PowerShelfDecommissioningState
// (mod.rs:317)

// ReProvisioningState is ReProvisioningState: a plain enum without serde
// attributes, written as its variant name.
type ReProvisioningState string

// ReProvisioningWaitingForRackFirmwareUpgrade is
// ReProvisioningState::WaitingForRackFirmwareUpgrade.
const ReProvisioningWaitingForRackFirmwareUpgrade ReProvisioningState = "WaitingForRackFirmwareUpgrade"

// DecommissioningState is PowerShelfDecommissioningState
// (`#[serde(tag = "state", rename_all = "lowercase")]`), written as
// {"state":"<value>"}.
type DecommissioningState string

const (
	DecommissioningSuppressingSiteExplorer          DecommissioningState = "suppressingsiteexplorer"
	DecommissioningSuppressingBmcDhcp               DecommissioningState = "suppressingbmcdhcp"
	DecommissioningFactoryResetBmc                  DecommissioningState = "factoryresetbmc"
	DecommissioningWaitingForBmcDhcpAcknowledgement DecommissioningState = "waitingforbmcdhcpacknowledgement"
	DecommissioningDeletingManagedCredentials       DecommissioningState = "deletingmanagedcredentials"
	DecommissioningDecommissioned                   DecommissioningState = "decommissioned"
)

func (d DecommissioningState) known() bool {
	switch d {
	case DecommissioningSuppressingSiteExplorer, DecommissioningSuppressingBmcDhcp, DecommissioningFactoryResetBmc,
		DecommissioningWaitingForBmcDhcpAcknowledgement, DecommissioningDeletingManagedCredentials, DecommissioningDecommissioned:
		return true
	}
	return false
}

// ---------------------------------------------------------------------------
// PowerShelfControllerState (mod.rs:271)

// StateKind is the value of the "state" tag of a PowerShelfControllerState.
type StateKind string

const (
	StateInitializing    StateKind = "initializing"
	StateFetchingData    StateKind = "fetchingdata"
	StateConfiguring     StateKind = "configuring"
	StateReady           StateKind = "ready"
	StateRotatingBmc     StateKind = "rotatingbmc"
	StateMaintenance     StateKind = "maintenance"
	StateReProvisioning  StateKind = "reprovisioning"
	StateDecommissioning StateKind = "decommissioning"
	StateError           StateKind = "error"
	StateDeleting        StateKind = "deleting"
)

// ControllerState is PowerShelfControllerState
// (`#[serde(tag = "state", rename_all = "lowercase")]`). Its JSON is what
// Core's serde writes:
//
//	{"state":"initializing"}
//	{"state":"rotatingbmc","retry_count":4}
//	{"state":"maintenance","operation":{"operation":"poweron"},"request":{...}}
//	{"state":"reprovisioning","reprovisioning_state":"WaitingForRackFirmwareUpgrade"}
//	{"state":"decommissioning","decommissioning_state":{"state":"suppressingsiteexplorer"}}
//	{"state":"error","cause":"..."}
//
// `request` is left out when it is nil.
type ControllerState struct {
	State StateKind
	// RetryCount is set for StateRotatingBmc.
	RetryCount uint32
	// Operation is set for StateMaintenance.
	Operation MaintenanceOperation
	// Request is set for StateMaintenance; nil for states saved before
	// requests were tracked.
	Request *MaintenanceRequest
	// ReprovisioningState is set for StateReProvisioning.
	ReprovisioningState ReProvisioningState
	// DecommissioningState is set for StateDecommissioning.
	DecommissioningState DecommissioningState
	// Cause is set for StateError.
	Cause string
}

// Constructors of the variants.

func Initializing() ControllerState { return ControllerState{State: StateInitializing} }
func FetchingData() ControllerState { return ControllerState{State: StateFetchingData} }
func Configuring() ControllerState  { return ControllerState{State: StateConfiguring} }
func Ready() ControllerState        { return ControllerState{State: StateReady} }
func Deleting() ControllerState     { return ControllerState{State: StateDeleting} }

func RotatingBmc(retryCount uint32) ControllerState {
	return ControllerState{State: StateRotatingBmc, RetryCount: retryCount}
}

func Maintenance(operation MaintenanceOperation, request *MaintenanceRequest) ControllerState {
	return ControllerState{State: StateMaintenance, Operation: operation, Request: request}
}

func ReProvisioning(state ReProvisioningState) ControllerState {
	return ControllerState{State: StateReProvisioning, ReprovisioningState: state}
}

func Decommissioning(state DecommissioningState) ControllerState {
	return ControllerState{State: StateDecommissioning, DecommissioningState: state}
}

func ErrorState(cause string) ControllerState {
	return ControllerState{State: StateError, Cause: cause}
}

// MarshalJSON writes the tag and then the variant's fields in serde's order.
func (s ControllerState) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString(`{"state":`)
	buf.Write(jsonString(string(s.State)))
	switch s.State {
	case StateInitializing, StateFetchingData, StateConfiguring, StateReady, StateDeleting:
	case StateRotatingBmc:
		buf.WriteString(`,"retry_count":`)
		buf.WriteString(strconv.FormatUint(uint64(s.RetryCount), 10))
	case StateMaintenance:
		op, err := s.Operation.MarshalJSON()
		if err != nil {
			return nil, err
		}
		buf.WriteString(`,"operation":`)
		buf.Write(op)
		if s.Request != nil {
			req, err := s.Request.MarshalJSON()
			if err != nil {
				return nil, err
			}
			buf.WriteString(`,"request":`)
			buf.Write(req)
		}
	case StateReProvisioning:
		if s.ReprovisioningState != ReProvisioningWaitingForRackFirmwareUpgrade {
			return nil, fmt.Errorf("unknown reprovisioning state %q", s.ReprovisioningState)
		}
		buf.WriteString(`,"reprovisioning_state":`)
		buf.Write(jsonString(string(s.ReprovisioningState)))
	case StateDecommissioning:
		if !s.DecommissioningState.known() {
			return nil, fmt.Errorf("unknown decommissioning state %q", s.DecommissioningState)
		}
		buf.WriteString(`,"decommissioning_state":{"state":`)
		buf.Write(jsonString(string(s.DecommissioningState)))
		buf.WriteString("}")
	case StateError:
		buf.WriteString(`,"cause":`)
		buf.Write(jsonString(s.Cause))
	default:
		return nil, fmt.Errorf("unknown power shelf controller state %q", s.State)
	}
	buf.WriteString("}")
	return buf.Bytes(), nil
}

// UnmarshalJSON accepts what serde accepts: the tag is required and must be
// a known lowercase variant, `cause` is required for error, `operation` for
// maintenance, `retry_count` and `request` default, and other fields are
// ignored.
func (s *ControllerState) UnmarshalJSON(b []byte) error {
	fields, err := object(b, "PowerShelfControllerState")
	if err != nil {
		return err
	}
	var tag string
	if err := required(fields, "state", &tag); err != nil {
		return err
	}
	out := ControllerState{State: StateKind(tag)}
	switch out.State {
	case StateInitializing, StateFetchingData, StateConfiguring, StateReady, StateDeleting:
	case StateRotatingBmc:
		if raw, ok := fields["retry_count"]; ok {
			if err := json.Unmarshal(raw, &out.RetryCount); err != nil {
				return fmt.Errorf("field `retry_count`: %w", err)
			}
		}
	case StateMaintenance:
		if err := required(fields, "operation", &out.Operation); err != nil {
			return err
		}
		if out.Request, err = optional[MaintenanceRequest](fields, "request"); err != nil {
			return err
		}
	case StateReProvisioning:
		var sub string
		if err := required(fields, "reprovisioning_state", &sub); err != nil {
			return err
		}
		if ReProvisioningState(sub) != ReProvisioningWaitingForRackFirmwareUpgrade {
			return fmt.Errorf("unknown variant `%s`, expected `WaitingForRackFirmwareUpgrade`", sub)
		}
		out.ReprovisioningState = ReProvisioningState(sub)
	case StateDecommissioning:
		raw, ok := fields["decommissioning_state"]
		if !ok {
			return errors.New("missing field `decommissioning_state`")
		}
		inner, err := object(raw, "PowerShelfDecommissioningState")
		if err != nil {
			return err
		}
		var sub string
		if err := required(inner, "state", &sub); err != nil {
			return err
		}
		out.DecommissioningState = DecommissioningState(sub)
		if !out.DecommissioningState.known() {
			return fmt.Errorf("unknown variant `%s` of PowerShelfDecommissioningState", sub)
		}
	case StateError:
		if err := required(fields, "cause", &out.Cause); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown variant `%s`, expected one of `initializing`, `fetchingdata`, `configuring`, `ready`, `rotatingbmc`, `maintenance`, `reprovisioning`, `decommissioning`, `error`, `deleting`", tag)
	}
	*s = out
	return nil
}

// ---------------------------------------------------------------------------
// PowerShelf (mod.rs:70)

// Metadata is model::metadata::Metadata.
type Metadata struct {
	Name        string
	Description string
	Labels      map[string]string
}

// PowerShelf is model::power_shelf::PowerShelf: the object state snapshot
// the controller loads.
type PowerShelf struct {
	ID explorermodel.PowerShelfID

	Config PowerShelfConfig
	Status *PowerShelfStatus

	Deleted *time.Time

	ControllerState configversion.Versioned[ControllerState]
	// ControllerStateOutcome is the result of the last state handler
	// iteration.
	ControllerStateOutcome *statecontroller.PersistentStateHandlerOutcome

	BmcMacAddress *nettype.MAC

	// BmcCredentialRotationRequested is the operator force-converge flag.
	BmcCredentialRotationRequested bool
	// DecommissionRequested starts decommissioning from Ready.
	DecommissionRequested bool

	// BmcInfo is resolved by the load query from the shelf's Bmc machine
	// interface.
	BmcInfo *machinemodel.BmcInfo

	RackID *string
	// NvlinkDomainUUID is the NVLink domain of the shelf's rack.
	NvlinkDomainUUID *string

	MaintenanceRequested *MaintenanceRequest
	// ReprovisioningRequested is set by the rack state machine.
	ReprovisioningRequested *ReprovisionRequest
	// FirmwareUpgradeStatus is reported by rack maintenance.
	FirmwareUpgradeStatus *FirmwareUpgradeStatus

	Metadata      Metadata
	Version       configversion.ConfigVersion
	HealthReports machinemodel.HealthReportSources
}

// IsMarkedAsDeleted is PowerShelf::is_marked_as_deleted (mod.rs:209).
func (p *PowerShelf) IsMarkedAsDeleted() bool { return p.Deleted != nil }

// DeriveAggregateHealth is derive_power_shelf_aggregate_health (mod.rs:194).
// Core iterates the BTreeMap of merges, that is in source order.
func DeriveAggregateHealth(sources machinemodel.HealthReportSources, now time.Time) machinemodel.HealthReport {
	if sources.Replace != nil {
		return *sources.Replace
	}
	output := machinemodel.EmptyHealthReport("power-shelf-aggregate-health", now)
	names := make([]string, 0, len(sources.Merges))
	for name := range sources.Merges {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		output.Merge(sources.Merges[name])
	}
	observed := now.UTC()
	output.ObservedAt = &observed
	return output
}

// ---------------------------------------------------------------------------
// SLAs (slas.rs, mod.rs:336)

const (
	slaInitializing = 300 * time.Second
	slaFetchingData = 300 * time.Second
	slaConfiguring  = 300 * time.Second
	slaDeleting     = 300 * time.Second
	slaMaintenance  = 300 * time.Second
	// slaRotatingBmc absorbs the up-to-5-minute site-explorer pause
	// handshake, a slow BMC, and the rotation engine's per-device backoff.
	slaRotatingBmc                               = 15 * time.Minute
	slaReprovisioning                            = time.Hour
	slaDecommissioningSuppressingSiteExplorer    = 300 * time.Second
	slaDecommissioningSuppressingBmcDhcp         = 300 * time.Second
	slaDecommissioningFactoryResetBmc            = 300 * time.Second
	slaDecommissioningWaitingForBmcDhcpAck       = 15 * time.Minute
	slaDecommissioningDeletingManagedCredentials = 300 * time.Second
)

// StateSLA is state_sla (mod.rs:336): the SLA of the state and whether the
// shelf has been in it for longer.
func StateSLA(state ControllerState, stateVersion configversion.ConfigVersion, now time.Time) statecontroller.StateSLA {
	timeInState := now.Sub(stateVersion.Timestamp())
	if timeInState < 0 {
		// chrono's to_std fails for a negative duration.
		timeInState = 24 * time.Hour
	}
	switch state.State {
	case StateInitializing:
		return statecontroller.WithSLA(slaInitializing, timeInState)
	case StateFetchingData:
		return statecontroller.WithSLA(slaFetchingData, timeInState)
	case StateConfiguring:
		return statecontroller.WithSLA(slaConfiguring, timeInState)
	case StateReady:
		return statecontroller.NoSLA()
	case StateRotatingBmc:
		return statecontroller.WithSLA(slaRotatingBmc, timeInState)
	case StateMaintenance:
		return statecontroller.WithSLA(slaMaintenance, timeInState)
	case StateReProvisioning:
		return statecontroller.WithSLA(slaReprovisioning, timeInState)
	case StateDecommissioning:
		switch state.DecommissioningState {
		case DecommissioningSuppressingSiteExplorer:
			return statecontroller.WithSLA(slaDecommissioningSuppressingSiteExplorer, timeInState)
		case DecommissioningSuppressingBmcDhcp:
			return statecontroller.WithSLA(slaDecommissioningSuppressingBmcDhcp, timeInState)
		case DecommissioningFactoryResetBmc:
			return statecontroller.WithSLA(slaDecommissioningFactoryResetBmc, timeInState)
		case DecommissioningWaitingForBmcDhcpAcknowledgement:
			return statecontroller.WithSLA(slaDecommissioningWaitingForBmcDhcpAck, timeInState)
		case DecommissioningDeletingManagedCredentials:
			return statecontroller.WithSLA(slaDecommissioningDeletingManagedCredentials, timeInState)
		default:
			return statecontroller.NoSLA()
		}
	case StateError:
		return statecontroller.NoSLA()
	case StateDeleting:
		return statecontroller.WithSLA(slaDeleting, timeInState)
	default:
		return statecontroller.NoSLA()
	}
}

// MetricStateNames is PowerShelfStateControllerIO::metric_state_names
// (io.rs:154).
func MetricStateNames(state ControllerState) (string, string) {
	switch state.State {
	case StateInitializing:
		return "initializing", ""
	case StateFetchingData:
		return "fetching_data", ""
	case StateConfiguring:
		return "configuring", ""
	case StateReady:
		return "ready", ""
	case StateRotatingBmc:
		return "rotatingbmc", ""
	case StateMaintenance:
		if state.Operation.Operation == OperationPowerOn {
			return "maintenance", "power_on"
		}
		return "maintenance", "power_off"
	case StateReProvisioning:
		return "reprovisioning", "waiting_for_rack_firmware_upgrade"
	case StateDecommissioning:
		return "decommissioning", string(state.DecommissioningState)
	case StateError:
		return "error", ""
	default:
		return "deleting", ""
	}
}
