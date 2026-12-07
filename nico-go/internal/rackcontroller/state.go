package rackcontroller

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

// This file is the controller state of a rack
// (crates/api-model/src/rack.rs:515-880): RackState and its nested enums,
// with the JSON serde writes and accepts.
//
// RackState is internally tagged (`#[serde(tag = "state", rename_all =
// "snake_case")]`); the nested enums are externally tagged with Rust variant
// names: a unit variant is a string, a struct variant a single-key object.

// State is RackState (rack.rs:548). The variants are the State* types.
type State interface {
	fmt.Stringer
	json.Marshaler
	rackState()
}

// StateCreated is RackState::Created. serde also reads "expected" and
// "unknown" as Created.
type StateCreated struct{}

// StateDiscovering is RackState::Discovering.
type StateDiscovering struct{}

// StateValidating is RackState::Validating. serde also reads the tag
// "validation" and the field name "rack_validation".
type StateValidating struct {
	ValidatingState ValidationState
}

// StateReady is RackState::Ready.
type StateReady struct{}

// StateMaintenance is RackState::Maintenance. serde also reads the field
// name "rack_maintenance".
type StateMaintenance struct {
	MaintenanceState MaintenanceState
}

// StateError is RackState::Error.
type StateError struct {
	Cause string
	// CertificateFailure is left out of the JSON when nil.
	CertificateFailure *SwitchCertificateFailure
	RecoveryPolicy     ErrorRecoveryPolicy
}

// StateDeleting is RackState::Deleting.
type StateDeleting struct{}

func (StateCreated) rackState()     {}
func (StateDiscovering) rackState() {}
func (StateValidating) rackState()  {}
func (StateReady) rackState()       {}
func (StateMaintenance) rackState() {}
func (StateError) rackState()       {}
func (StateDeleting) rackState()    {}

// String is `impl Display for RackState` (rack.rs:867).
func (StateCreated) String() string       { return "Created" }
func (StateDiscovering) String() string   { return "Discovering" }
func (s StateValidating) String() string  { return "Validating(" + s.ValidatingState.String() + ")" }
func (StateReady) String() string         { return "Ready" }
func (s StateMaintenance) String() string { return "Maintenance(" + s.MaintenanceState.String() + ")" }
func (s StateError) String() string       { return "Error(" + s.Cause + ")" }
func (StateDeleting) String() string      { return "Deleting" }

// ErrorRecoveryPolicy is RackErrorRecoveryPolicy (rack.rs:502), snake_case.
type ErrorRecoveryPolicy string

const (
	// RecoveryComponentsReady is the default.
	RecoveryComponentsReady            ErrorRecoveryPolicy = "components_ready"
	RecoveryMaintenanceRequestRequired ErrorRecoveryPolicy = "maintenance_request_required"
)

// SwitchCertificateFailure is model::component_manager::SwitchCertificateFailure
// (component_manager.rs:55).
type SwitchCertificateFailure struct {
	JobID        *string                        `json:"job_id"`
	NodeFailures []SwitchCertificateNodeFailure `json:"node_failures"`
}

// SwitchCertificateNodeFailure is component_manager.rs:65.
type SwitchCertificateNodeFailure struct {
	NodeID    string  `json:"node_id"`
	JobID     *string `json:"job_id"`
	ErrorCode *int32  `json:"error_code"`
	Message   string  `json:"message"`
}

// ValidationKind names a RackValidationState variant (rack.rs:802).
type ValidationKind string

const (
	ValidationPending       ValidationKind = "Pending"
	ValidationInProgress    ValidationKind = "InProgress"
	ValidationPartial       ValidationKind = "Partial"
	ValidationFailedPartial ValidationKind = "FailedPartial"
	ValidationValidated     ValidationKind = "Validated"
	ValidationFailed        ValidationKind = "Failed"
)

// ValidationState is RackValidationState. RunID is set for every kind but
// Pending.
type ValidationState struct {
	Kind  ValidationKind
	RunID string
}

// runID is RackValidationState::run_id (rack.rs:836).
func (v ValidationState) runID() (string, bool) {
	if v.Kind == ValidationPending {
		return "", false
	}
	return v.RunID, true
}

// String is `impl Display for RackValidationState` (rack.rs:853).
func (v ValidationState) String() string { return string(v.Kind) }

// FirmwareUpgradeState is rack.rs:737. NvosUpdateState is rack.rs:752.
type (
	FirmwareUpgradeState string
	NvosUpdateState      string
)

const (
	FirmwareUpgradeStart           FirmwareUpgradeState = "Start"
	FirmwareUpgradeWaitForComplete FirmwareUpgradeState = "WaitForComplete"
	NvosUpdateStart                NvosUpdateState      = "Start"
	NvosUpdateWaitForComplete      NvosUpdateState      = "WaitForComplete"
)

// RackPowerState is rack.rs:767.
type RackPowerState string

const (
	RackPowerPoweringOn  RackPowerState = "PoweringOn"
	RackPowerPoweringOff RackPowerState = "PoweringOff"
	RackPowerPowerReset  RackPowerState = "PowerReset"
)

// NmxKind names a ConfigureNmxClusterState variant (rack.rs:668).
type NmxKind string

const (
	NmxStart                              NmxKind = "Start"
	NmxWaitForSwitchCertificateJob        NmxKind = "WaitForSwitchCertificateJob"
	NmxWaitForScaleUpFabricManagerJob     NmxKind = "WaitForScaleUpFabricManagerJob"
	NmxWaitForPrimarySwitchCertificateJob NmxKind = "WaitForPrimarySwitchCertificateJob"
	// The four retired sub-states. ConfigureCertificates is a struct
	// variant without fields.
	NmxConfigureCertificates         NmxKind = "ConfigureCertificates"
	NmxDisableScaleUpFabricState     NmxKind = "DisableScaleUpFabricState"
	NmxConfigureScaleUpFabricManager NmxKind = "ConfigureScaleUpFabricManager"
	NmxWaitForFabricStatus           NmxKind = "WaitForFabricStatus"
)

// ConfigureNmxClusterState is rack.rs:668. JobID is set for the three
// WaitFor*Job kinds.
type ConfigureNmxClusterState struct {
	Kind  NmxKind
	JobID string
}

func (c ConfigureNmxClusterState) hasJob() bool {
	switch c.Kind {
	case NmxWaitForSwitchCertificateJob, NmxWaitForScaleUpFabricManagerJob, NmxWaitForPrimarySwitchCertificateJob:
		return true
	}
	return false
}

// String is `impl Display for ConfigureNmxClusterState` (rack.rs:709).
func (c ConfigureNmxClusterState) String() string {
	if c.hasJob() {
		return string(c.Kind) + "(" + c.JobID + ")"
	}
	return string(c.Kind)
}

// MaintenanceKind names a RackMaintenanceState variant (rack.rs:608).
type MaintenanceKind string

const (
	MaintenanceFirmwareUpgrade     MaintenanceKind = "FirmwareUpgrade"
	MaintenanceNVOSUpdate          MaintenanceKind = "NVOSUpdate"
	MaintenanceConfigureNmxCluster MaintenanceKind = "ConfigureNmxCluster"
	MaintenancePowerSequence       MaintenanceKind = "PowerSequence"
	MaintenanceCompleted           MaintenanceKind = "Completed"
)

// MaintenanceState is RackMaintenanceState. Only the field of Kind is set.
type MaintenanceState struct {
	Kind MaintenanceKind
	// FirmwareUpgrade is `rack_firmware_upgrade`.
	FirmwareUpgrade FirmwareUpgradeState
	// NvosUpdate is `nvos_update`.
	NvosUpdate NvosUpdateState
	// ConfigureNmxCluster is `configure_nmx_cluster`.
	ConfigureNmxCluster ConfigureNmxClusterState
	// RackPower is `rack_power` of PowerSequence.
	RackPower RackPowerState
	// RestartMachineIDs is `restart_machine_ids` of PowerSequence: nil is
	// None (left out of the JSON), a non-nil pointer is Some, also for an
	// empty list.
	RestartMachineIDs *[]machinemodel.HostMachineID
}

// String is `impl Display for RackMaintenanceState` (rack.rs:626).
func (m MaintenanceState) String() string {
	switch m.Kind {
	case MaintenanceFirmwareUpgrade:
		return "FirmwareUpgrade(" + string(m.FirmwareUpgrade) + ")"
	case MaintenanceNVOSUpdate:
		return "NVOSUpdate(" + string(m.NvosUpdate) + ")"
	case MaintenanceConfigureNmxCluster:
		return "ConfigureNmxCluster(" + m.ConfigureNmxCluster.String() + ")"
	case MaintenancePowerSequence:
		return "PowerSequence(" + string(m.RackPower) + ")"
	}
	return "Completed"
}

// ---------------------------------------------------------------------
// Encoding

// jsonString encodes s without Go's HTML escaping, which serde does not do.
func jsonString(s string) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return bytes.TrimRight(buf.Bytes(), "\n")
}

// marshalNoEscape is json.Marshal without HTML escaping.
func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func (StateCreated) MarshalJSON() ([]byte, error)     { return []byte(`{"state":"created"}`), nil }
func (StateDiscovering) MarshalJSON() ([]byte, error) { return []byte(`{"state":"discovering"}`), nil }
func (StateReady) MarshalJSON() ([]byte, error)       { return []byte(`{"state":"ready"}`), nil }
func (StateDeleting) MarshalJSON() ([]byte, error)    { return []byte(`{"state":"deleting"}`), nil }

func (s StateValidating) MarshalJSON() ([]byte, error) {
	sub, err := s.ValidatingState.MarshalJSON()
	if err != nil {
		return nil, err
	}
	return []byte(`{"state":"validating","validating_state":` + string(sub) + `}`), nil
}

func (s StateMaintenance) MarshalJSON() ([]byte, error) {
	sub, err := s.MaintenanceState.MarshalJSON()
	if err != nil {
		return nil, err
	}
	return []byte(`{"state":"maintenance","maintenance_state":` + string(sub) + `}`), nil
}

func (s StateError) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString(`{"state":"error","cause":`)
	buf.Write(jsonString(s.Cause))
	if s.CertificateFailure != nil {
		f := *s.CertificateFailure
		if f.NodeFailures == nil {
			f.NodeFailures = []SwitchCertificateNodeFailure{}
		}
		b, err := marshalNoEscape(f)
		if err != nil {
			return nil, err
		}
		buf.WriteString(`,"certificate_failure":`)
		buf.Write(b)
	}
	policy := s.RecoveryPolicy
	if policy == "" {
		policy = RecoveryComponentsReady
	}
	if policy != RecoveryComponentsReady && policy != RecoveryMaintenanceRequestRequired {
		return nil, fmt.Errorf("unknown rack error recovery policy %q", policy)
	}
	buf.WriteString(`,"recovery_policy":`)
	buf.Write(jsonString(string(policy)))
	buf.WriteString("}")
	return buf.Bytes(), nil
}

// MarshalJSON writes RackValidationState.
func (v ValidationState) MarshalJSON() ([]byte, error) {
	switch v.Kind {
	case ValidationPending:
		return []byte(`"Pending"`), nil
	case ValidationInProgress, ValidationPartial, ValidationFailedPartial, ValidationValidated, ValidationFailed:
		return []byte(`{"` + string(v.Kind) + `":{"run_id":` + string(jsonString(v.RunID)) + `}}`), nil
	}
	return nil, fmt.Errorf("unknown rack validation state %q", v.Kind)
}

// MarshalJSON writes ConfigureNmxClusterState.
func (c ConfigureNmxClusterState) MarshalJSON() ([]byte, error) {
	switch c.Kind {
	case NmxStart, NmxDisableScaleUpFabricState, NmxConfigureScaleUpFabricManager, NmxWaitForFabricStatus:
		return jsonString(string(c.Kind)), nil
	case NmxConfigureCertificates:
		return []byte(`{"ConfigureCertificates":{}}`), nil
	case NmxWaitForSwitchCertificateJob, NmxWaitForScaleUpFabricManagerJob, NmxWaitForPrimarySwitchCertificateJob:
		return []byte(`{"` + string(c.Kind) + `":{"job_id":` + string(jsonString(c.JobID)) + `}}`), nil
	}
	return nil, fmt.Errorf("unknown ConfigureNmxCluster state %q", c.Kind)
}

func marshalUnit[T ~string](enum string, v T, known ...T) ([]byte, error) {
	for _, k := range known {
		if v == k {
			return jsonString(string(v)), nil
		}
	}
	return nil, fmt.Errorf("unknown %s %q", enum, string(v))
}

// MarshalJSON writes RackMaintenanceState.
func (m MaintenanceState) MarshalJSON() ([]byte, error) {
	var field string
	var sub []byte
	var err error
	switch m.Kind {
	case MaintenanceCompleted:
		return []byte(`"Completed"`), nil
	case MaintenanceFirmwareUpgrade:
		field = "rack_firmware_upgrade"
		sub, err = marshalUnit("FirmwareUpgradeState", m.FirmwareUpgrade, FirmwareUpgradeStart, FirmwareUpgradeWaitForComplete)
	case MaintenanceNVOSUpdate:
		field = "nvos_update"
		sub, err = marshalUnit("NvosUpdateState", m.NvosUpdate, NvosUpdateStart, NvosUpdateWaitForComplete)
	case MaintenanceConfigureNmxCluster:
		field = "configure_nmx_cluster"
		sub, err = m.ConfigureNmxCluster.MarshalJSON()
	case MaintenancePowerSequence:
		field = "rack_power"
		sub, err = marshalUnit("RackPowerState", m.RackPower, RackPowerPoweringOn, RackPowerPoweringOff, RackPowerPowerReset)
	default:
		return nil, fmt.Errorf("unknown rack maintenance state %q", m.Kind)
	}
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	buf.WriteString(`{"` + string(m.Kind) + `":{"` + field + `":`)
	buf.Write(sub)
	if m.Kind == MaintenancePowerSequence && m.RestartMachineIDs != nil {
		buf.WriteString(`,"restart_machine_ids":[`)
		for i, id := range *m.RestartMachineIDs {
			if i > 0 {
				buf.WriteString(",")
			}
			buf.Write(jsonString(id.String()))
		}
		buf.WriteString("]")
	}
	buf.WriteString("}}")
	return buf.Bytes(), nil
}

// MarshalState is serde_json::to_string(&RackState).
func MarshalState(s State) ([]byte, error) {
	if s == nil {
		return nil, errors.New("nil rack state")
	}
	return s.MarshalJSON()
}

// ---------------------------------------------------------------------
// Decoding

func describeJSON(raw []byte) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return "nothing"
	}
	switch raw[0] {
	case '{':
		return "a map"
	case '[':
		return "a sequence"
	case '"':
		return "a string"
	case 'n':
		return "null"
	case 't', 'f':
		return "a boolean"
	}
	return "a number"
}

func isJSONNull(raw []byte) bool { return string(bytes.TrimSpace(raw)) == "null" }

// asObject splits a JSON object into its fields.
func asObject(raw []byte, what string) (map[string]json.RawMessage, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' {
		return nil, fmt.Errorf("invalid type: %s, expected %s", describeJSON(raw), what)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return m, nil
}

func asString(raw []byte, what string) (string, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '"' {
		return "", fmt.Errorf("invalid type: %s, expected %s", describeJSON(raw), what)
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", err
	}
	return s, nil
}

// field returns a struct field by its name or one of its serde aliases.
func field(m map[string]json.RawMessage, name string, aliases ...string) (json.RawMessage, bool, error) {
	raw, ok := m[name]
	for _, a := range aliases {
		if alt, has := m[a]; has {
			if ok {
				return nil, false, fmt.Errorf("duplicate field `%s`", name)
			}
			raw, ok = alt, true
		}
	}
	return raw, ok, nil
}

func requiredField(m map[string]json.RawMessage, name string, aliases ...string) (json.RawMessage, error) {
	raw, ok, err := field(m, name, aliases...)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("missing field `%s`", name)
	}
	return raw, nil
}

func requiredString(m map[string]json.RawMessage, name string) (string, error) {
	raw, err := requiredField(m, name)
	if err != nil {
		return "", err
	}
	s, err := asString(raw, "a string")
	if err != nil {
		return "", fmt.Errorf("%s: %w", name, err)
	}
	return s, nil
}

// optionalString reads an Option<String>: missing and null are None.
func optionalString(m map[string]json.RawMessage, name string) (*string, error) {
	raw, ok := m[name]
	if !ok || isJSONNull(raw) {
		return nil, nil
	}
	s, err := asString(raw, "a string")
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return &s, nil
}

func unknownVariant(got string, expected ...string) error {
	quoted := make([]string, len(expected))
	for i, e := range expected {
		quoted[i] = "`" + e + "`"
	}
	list := strings.Join(quoted, ", ")
	if len(quoted) > 1 {
		list = "one of " + list
	}
	return fmt.Errorf("unknown variant `%s`, expected %s", got, list)
}

// externallyTagged reads serde's externally tagged enum form: a string (a
// unit variant) or an object with exactly one key, the variant name.
// content is nil for the string form.
func externallyTagged(raw []byte, enum string) (name string, content json.RawMessage, err error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) > 0 && raw[0] == '"' {
		name, err = asString(raw, "enum "+enum)
		return name, nil, err
	}
	m, err := asObject(raw, "enum "+enum)
	if err != nil {
		return "", nil, err
	}
	if len(m) != 1 {
		return "", nil, fmt.Errorf("invalid value: map with %d entries, expected map with a single key for enum %s", len(m), enum)
	}
	for k, v := range m {
		name, content = k, v
	}
	return name, content, nil
}

// unitContent checks the content of a unit variant: the string form, or the
// map form with null.
func unitContent(variant string, content json.RawMessage) error {
	if content == nil || isJSONNull(content) {
		return nil
	}
	return fmt.Errorf("invalid type: %s, expected unit variant %s", describeJSON(content), variant)
}

// structContent checks the content of a struct variant: an object.
func structContent(variant string, content json.RawMessage) (map[string]json.RawMessage, error) {
	if content == nil {
		return nil, fmt.Errorf("invalid type: unit variant, expected struct variant %s", variant)
	}
	return asObject(content, "struct variant "+variant)
}

func unmarshalUnit[T ~string](raw []byte, enum string, known ...T) (T, error) {
	name, content, err := externallyTagged(raw, enum)
	if err != nil {
		return "", err
	}
	names := make([]string, len(known))
	for i, k := range known {
		names[i] = string(k)
	}
	for _, k := range known {
		if name == string(k) {
			return k, unitContent(name, content)
		}
	}
	return "", unknownVariant(name, names...)
}

// UnmarshalJSON reads RackValidationState.
func (v *ValidationState) UnmarshalJSON(raw []byte) error {
	name, content, err := externallyTagged(raw, "RackValidationState")
	if err != nil {
		return err
	}
	switch ValidationKind(name) {
	case ValidationPending:
		*v = ValidationState{Kind: ValidationPending}
		return unitContent(name, content)
	case ValidationInProgress, ValidationPartial, ValidationFailedPartial, ValidationValidated, ValidationFailed:
		m, err := structContent(name, content)
		if err != nil {
			return err
		}
		runID, err := requiredString(m, "run_id")
		if err != nil {
			return err
		}
		*v = ValidationState{Kind: ValidationKind(name), RunID: runID}
		return nil
	}
	return unknownVariant(name, "Pending", "InProgress", "Partial", "FailedPartial", "Validated", "Failed")
}

// UnmarshalJSON reads ConfigureNmxClusterState.
func (c *ConfigureNmxClusterState) UnmarshalJSON(raw []byte) error {
	name, content, err := externallyTagged(raw, "ConfigureNmxClusterState")
	if err != nil {
		return err
	}
	switch NmxKind(name) {
	case NmxStart, NmxDisableScaleUpFabricState, NmxConfigureScaleUpFabricManager, NmxWaitForFabricStatus:
		*c = ConfigureNmxClusterState{Kind: NmxKind(name)}
		return unitContent(name, content)
	case NmxConfigureCertificates:
		// A struct variant without fields absorbs the payload the retired
		// workflow wrote.
		if _, err := structContent(name, content); err != nil {
			return err
		}
		*c = ConfigureNmxClusterState{Kind: NmxConfigureCertificates}
		return nil
	case NmxWaitForSwitchCertificateJob, NmxWaitForScaleUpFabricManagerJob, NmxWaitForPrimarySwitchCertificateJob:
		m, err := structContent(name, content)
		if err != nil {
			return err
		}
		jobID, err := requiredString(m, "job_id")
		if err != nil {
			return err
		}
		*c = ConfigureNmxClusterState{Kind: NmxKind(name), JobID: jobID}
		return nil
	}
	return unknownVariant(name, "Start", "WaitForSwitchCertificateJob", "WaitForScaleUpFabricManagerJob",
		"WaitForPrimarySwitchCertificateJob", "ConfigureCertificates", "DisableScaleUpFabricState",
		"ConfigureScaleUpFabricManager", "WaitForFabricStatus")
}

// decodeHostMachineIDs reads a Vec<HostMachineId>.
func decodeHostMachineIDs(raw []byte) ([]machinemodel.HostMachineID, error) {
	var texts []json.RawMessage
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '[' {
		return nil, fmt.Errorf("invalid type: %s, expected a sequence", describeJSON(raw))
	}
	if err := json.Unmarshal(raw, &texts); err != nil {
		return nil, err
	}
	out := make([]machinemodel.HostMachineID, 0, len(texts))
	for _, t := range texts {
		s, err := asString(t, "a machine id")
		if err != nil {
			return nil, err
		}
		id, err := machinemodel.ParseHostMachineID(s)
		if err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, nil
}

// UnmarshalJSON reads RackMaintenanceState.
func (m *MaintenanceState) UnmarshalJSON(raw []byte) error {
	name, content, err := externallyTagged(raw, "RackMaintenanceState")
	if err != nil {
		return err
	}
	out := MaintenanceState{Kind: MaintenanceKind(name)}
	if out.Kind == MaintenanceCompleted {
		*m = out
		return unitContent(name, content)
	}
	var fieldName string
	switch out.Kind {
	case MaintenanceFirmwareUpgrade:
		fieldName = "rack_firmware_upgrade"
	case MaintenanceNVOSUpdate:
		fieldName = "nvos_update"
	case MaintenanceConfigureNmxCluster:
		fieldName = "configure_nmx_cluster"
	case MaintenancePowerSequence:
		fieldName = "rack_power"
	default:
		return unknownVariant(name, "FirmwareUpgrade", "NVOSUpdate", "ConfigureNmxCluster", "PowerSequence", "Completed")
	}
	fields, err := structContent(name, content)
	if err != nil {
		return err
	}
	sub, err := requiredField(fields, fieldName)
	if err != nil {
		return err
	}
	switch out.Kind {
	case MaintenanceFirmwareUpgrade:
		out.FirmwareUpgrade, err = unmarshalUnit(sub, "FirmwareUpgradeState", FirmwareUpgradeStart, FirmwareUpgradeWaitForComplete)
	case MaintenanceNVOSUpdate:
		out.NvosUpdate, err = unmarshalUnit(sub, "NvosUpdateState", NvosUpdateStart, NvosUpdateWaitForComplete)
	case MaintenanceConfigureNmxCluster:
		err = out.ConfigureNmxCluster.UnmarshalJSON(sub)
	case MaintenancePowerSequence:
		out.RackPower, err = unmarshalUnit(sub, "RackPowerState", RackPowerPoweringOn, RackPowerPoweringOff, RackPowerPowerReset)
		if err == nil {
			if ids, ok := fields["restart_machine_ids"]; ok && !isJSONNull(ids) {
				var list []machinemodel.HostMachineID
				list, err = decodeHostMachineIDs(ids)
				out.RestartMachineIDs = &list
			}
		}
	}
	if err != nil {
		return fmt.Errorf("%s: %w", fieldName, err)
	}
	*m = out
	return nil
}

func decodeCertificateFailure(raw []byte) (*SwitchCertificateFailure, error) {
	m, err := asObject(raw, "struct SwitchCertificateFailure")
	if err != nil {
		return nil, err
	}
	out := &SwitchCertificateFailure{NodeFailures: []SwitchCertificateNodeFailure{}}
	if out.JobID, err = optionalString(m, "job_id"); err != nil {
		return nil, err
	}
	rawNodes, err := requiredField(m, "node_failures")
	if err != nil {
		return nil, err
	}
	var nodes []json.RawMessage
	if t := bytes.TrimSpace(rawNodes); len(t) == 0 || t[0] != '[' {
		return nil, fmt.Errorf("node_failures: invalid type: %s, expected a sequence", describeJSON(rawNodes))
	}
	if err := json.Unmarshal(rawNodes, &nodes); err != nil {
		return nil, err
	}
	for _, n := range nodes {
		nm, err := asObject(n, "struct SwitchCertificateNodeFailure")
		if err != nil {
			return nil, err
		}
		var f SwitchCertificateNodeFailure
		if f.NodeID, err = requiredString(nm, "node_id"); err != nil {
			return nil, err
		}
		if f.JobID, err = optionalString(nm, "job_id"); err != nil {
			return nil, err
		}
		if code, ok := nm["error_code"]; ok && !isJSONNull(code) {
			var v int32
			if err := json.Unmarshal(code, &v); err != nil {
				return nil, fmt.Errorf("error_code: %w", err)
			}
			f.ErrorCode = &v
		}
		if f.Message, err = requiredString(nm, "message"); err != nil {
			return nil, err
		}
		out.NodeFailures = append(out.NodeFailures, f)
	}
	return out, nil
}

// UnmarshalState is serde_json::from_str::<RackState>. Fields serde does
// not know are ignored, as serde does without deny_unknown_fields; a
// missing tag, an unknown variant or a missing or mistyped field is an
// error.
func UnmarshalState(data []byte) (State, error) {
	if !json.Valid(data) {
		return nil, errors.New("invalid JSON")
	}
	m, err := asObject(data, "internally tagged enum RackState")
	if err != nil {
		return nil, err
	}
	rawTag, ok := m["state"]
	if !ok {
		return nil, errors.New("missing field `state`")
	}
	tag, err := asString(rawTag, "variant identifier")
	if err != nil {
		return nil, err
	}
	switch tag {
	case "created", "expected", "unknown":
		return StateCreated{}, nil
	case "discovering":
		return StateDiscovering{}, nil
	case "ready":
		return StateReady{}, nil
	case "deleting":
		return StateDeleting{}, nil
	case "validating", "validation":
		sub, err := requiredField(m, "validating_state", "rack_validation")
		if err != nil {
			return nil, err
		}
		var v ValidationState
		if err := v.UnmarshalJSON(sub); err != nil {
			return nil, fmt.Errorf("validating_state: %w", err)
		}
		return StateValidating{ValidatingState: v}, nil
	case "maintenance":
		sub, err := requiredField(m, "maintenance_state", "rack_maintenance")
		if err != nil {
			return nil, err
		}
		var v MaintenanceState
		if err := v.UnmarshalJSON(sub); err != nil {
			return nil, fmt.Errorf("maintenance_state: %w", err)
		}
		return StateMaintenance{MaintenanceState: v}, nil
	case "error":
		out := StateError{RecoveryPolicy: RecoveryComponentsReady}
		if out.Cause, err = requiredString(m, "cause"); err != nil {
			return nil, err
		}
		if raw, ok := m["certificate_failure"]; ok && !isJSONNull(raw) {
			if out.CertificateFailure, err = decodeCertificateFailure(raw); err != nil {
				return nil, fmt.Errorf("certificate_failure: %w", err)
			}
		}
		if raw, ok := m["recovery_policy"]; ok {
			policy, err := asString(raw, "variant identifier")
			if err != nil {
				return nil, fmt.Errorf("recovery_policy: %w", err)
			}
			switch ErrorRecoveryPolicy(policy) {
			case RecoveryComponentsReady, RecoveryMaintenanceRequestRequired:
				out.RecoveryPolicy = ErrorRecoveryPolicy(policy)
			default:
				return nil, fmt.Errorf("recovery_policy: %w", unknownVariant(policy, "components_ready", "maintenance_request_required"))
			}
		}
		return out, nil
	}
	return nil, unknownVariant(tag, "created", "discovering", "validating", "ready", "maintenance", "error", "deleting")
}

// sortedKeys returns the keys of m in order.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
