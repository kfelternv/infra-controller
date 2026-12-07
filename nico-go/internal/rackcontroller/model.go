package rackcontroller

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// ID is carbide_uuid::rack::RackId: the rack id as text.
type ID string

func (id ID) String() string { return string(id) }

// Rack is model::rack::Rack (rack.rs:67): a managed rack and its persisted
// controller state.
type Rack struct {
	ID                     ID
	RackProfileID          *string
	RackGroupID            *string
	Config                 RackConfig
	ControllerState        configversion.Versioned[State]
	ControllerStateOutcome *statecontroller.PersistentStateHandlerOutcome
	FirmwareUpgradeJob     *FirmwareUpgradeJob
	NvosUpdateJob          *NvosUpdateJob
	HealthReports          machinemodel.HealthReportSources
	Created                time.Time
	Updated                time.Time
	Deleted                *time.Time
	Metadata               machinemodel.Metadata
	Version                configversion.ConfigVersion
}

// Timestamp is a chrono DateTime<Utc> in JSON: RFC 3339, written with `Z`
// and 0, 3, 6 or 9 fractional digits.
type Timestamp struct{ time.Time }

func (t Timestamp) MarshalJSON() ([]byte, error) {
	return jsonString(machinemodel.FormatTime(t.Time)), nil
}

// UnmarshalJSON follows chrono's deserializer: RFC 3339 with any offset,
// converted to UTC; a space is accepted for the `T`. (The same parse as
// machinemodel's unexported parseRFC3339.)
func (t *Timestamp) UnmarshalJSON(raw []byte) error {
	s, err := asString(raw, "an RFC 3339 formatted date and time string")
	if err != nil {
		return err
	}
	parsed, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		var err2 error
		parsed, err2 = time.Parse("2006-01-02 15:04:05.999999999Z07:00", s)
		if err2 != nil {
			return fmt.Errorf("invalid RFC 3339 timestamp %q", s)
		}
	}
	t.Time = parsed.UTC()
	return nil
}

// PowerAction is model::component_manager::PowerAction
// (component_manager.rs:22).
type PowerAction string

var powerActions = []PowerAction{"On", "GracefulShutdown", "ForceOff", "GracefulRestart", "ForceRestart", "AcPowercycle"}

// ActivityKind names a MaintenanceActivity variant (rack.rs:918).
type ActivityKind string

const (
	ActivityFirmwareUpgrade     ActivityKind = "FirmwareUpgrade"
	ActivityNvosUpdate          ActivityKind = "NvosUpdate"
	ActivityConfigureNmxCluster ActivityKind = "ConfigureNmxCluster"
	ActivityPowerSequence       ActivityKind = "PowerSequence"
	ActivityPowerControl        ActivityKind = "PowerControl"
)

// MaintenanceActivity is rack.rs:918. Only the fields of Kind are set.
type MaintenanceActivity struct {
	Kind ActivityKind
	// FirmwareUpgrade
	FirmwareVersion *string
	Components      []string
	ForceUpdate     bool
	// NvosUpdate
	ConfigJSON string
	// PowerControl
	Action PowerAction
}

// String is `impl Display for MaintenanceActivity` (rack.rs:957).
func (a MaintenanceActivity) String() string { return string(a.Kind) }

// MarshalJSON writes the externally tagged enum.
func (a MaintenanceActivity) MarshalJSON() ([]byte, error) {
	switch a.Kind {
	case ActivityConfigureNmxCluster, ActivityPowerSequence:
		return jsonString(string(a.Kind)), nil
	case ActivityFirmwareUpgrade:
		components := a.Components
		if components == nil {
			components = []string{}
		}
		body, err := marshalNoEscape(struct {
			FirmwareVersion *string  `json:"firmware_version"`
			Components      []string `json:"components"`
			ForceUpdate     bool     `json:"force_update"`
		}{a.FirmwareVersion, components, a.ForceUpdate})
		if err != nil {
			return nil, err
		}
		return []byte(`{"FirmwareUpgrade":` + string(body) + `}`), nil
	case ActivityNvosUpdate:
		return []byte(`{"NvosUpdate":{"config_json":` + string(jsonString(a.ConfigJSON)) + `}}`), nil
	case ActivityPowerControl:
		action, err := marshalUnit("PowerAction", a.Action, powerActions...)
		if err != nil {
			return nil, err
		}
		return []byte(`{"PowerControl":{"action":` + string(action) + `}}`), nil
	}
	return nil, fmt.Errorf("unknown maintenance activity %q", a.Kind)
}

func decodeBool(raw []byte) (bool, error) {
	switch string(bytes.TrimSpace(raw)) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	return false, fmt.Errorf("invalid type: %s, expected a boolean", describeJSON(raw))
}

// defaultBool reads a `#[serde(default)] bool` field.
func defaultBool(m map[string]json.RawMessage, name string) (bool, error) {
	raw, ok := m[name]
	if !ok {
		return false, nil
	}
	v, err := decodeBool(raw)
	if err != nil {
		return false, fmt.Errorf("%s: %w", name, err)
	}
	return v, nil
}

// decodeStrings reads a Vec<String>.
func decodeStrings(raw []byte) ([]string, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '[' {
		return nil, fmt.Errorf("invalid type: %s, expected a sequence", describeJSON(raw))
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		s, err := asString(item, "a string")
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// defaultStrings reads a `#[serde(default)] Vec<String>` field.
func defaultStrings(m map[string]json.RawMessage, name string) ([]string, error) {
	raw, ok := m[name]
	if !ok {
		return []string{}, nil
	}
	out, err := decodeStrings(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return out, nil
}

// UnmarshalJSON reads the externally tagged enum.
func (a *MaintenanceActivity) UnmarshalJSON(raw []byte) error {
	name, content, err := externallyTagged(raw, "MaintenanceActivity")
	if err != nil {
		return err
	}
	out := MaintenanceActivity{Kind: ActivityKind(name)}
	switch out.Kind {
	case ActivityConfigureNmxCluster, ActivityPowerSequence:
		*a = out
		return unitContent(name, content)
	case ActivityFirmwareUpgrade:
		m, err := structContent(name, content)
		if err != nil {
			return err
		}
		if out.FirmwareVersion, err = optionalString(m, "firmware_version"); err != nil {
			return err
		}
		if out.Components, err = defaultStrings(m, "components"); err != nil {
			return err
		}
		if out.ForceUpdate, err = defaultBool(m, "force_update"); err != nil {
			return err
		}
	case ActivityNvosUpdate:
		m, err := structContent(name, content)
		if err != nil {
			return err
		}
		if out.ConfigJSON, err = requiredString(m, "config_json"); err != nil {
			return err
		}
	case ActivityPowerControl:
		m, err := structContent(name, content)
		if err != nil {
			return err
		}
		action, err := requiredField(m, "action")
		if err != nil {
			return err
		}
		if out.Action, err = unmarshalUnit(action, "PowerAction", powerActions...); err != nil {
			return fmt.Errorf("action: %w", err)
		}
	default:
		return unknownVariant(name, "FirmwareUpgrade", "NvosUpdate", "ConfigureNmxCluster", "PowerSequence", "PowerControl")
	}
	*a = out
	return nil
}

// sameKind is MaintenanceActivity::same_kind (rack.rs:951).
func (a MaintenanceActivity) sameKind(o MaintenanceActivity) bool { return a.Kind == o.Kind }

// MaintenanceScope is rack.rs:974. Switch and power shelf ids are kept as
// text; their format is not checked here.
type MaintenanceScope struct {
	// ActionID is a uuid; left out of the JSON when nil.
	ActionID      *string
	MachineIDs    []machinemodel.HostMachineID
	SwitchIDs     []string
	PowerShelfIDs []string
	Activities    []MaintenanceActivity
	RequestedAt   *Timestamp
}

// isFullRack is MaintenanceScope::is_full_rack (rack.rs:999).
func (s *MaintenanceScope) isFullRack() bool {
	return len(s.MachineIDs) == 0 && len(s.SwitchIDs) == 0 && len(s.PowerShelfIDs) == 0
}

// shouldRun is MaintenanceScope::should_run (rack.rs:1005).
func (s *MaintenanceScope) shouldRun(activity MaintenanceActivity) bool {
	for _, a := range s.Activities {
		if a.sameKind(activity) {
			return true
		}
	}
	return len(s.Activities) == 0 && activity.Kind != ActivityPowerSequence
}

// MarshalJSON writes the fields in serde's order.
func (s MaintenanceScope) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString("{")
	if s.ActionID != nil {
		buf.WriteString(`"action_id":`)
		buf.Write(jsonString(*s.ActionID))
		buf.WriteString(",")
	}
	machines := make([]string, len(s.MachineIDs))
	for i, id := range s.MachineIDs {
		machines[i] = id.String()
	}
	writeList := func(name string, v any) error {
		b, err := marshalNoEscape(v)
		if err != nil {
			return err
		}
		buf.WriteString(`"` + name + `":`)
		buf.Write(b)
		buf.WriteString(",")
		return nil
	}
	nonNil := func(v []string) []string {
		if v == nil {
			return []string{}
		}
		return v
	}
	activities := s.Activities
	if activities == nil {
		activities = []MaintenanceActivity{}
	}
	for _, f := range []struct {
		name string
		v    any
	}{{"machine_ids", machines}, {"switch_ids", nonNil(s.SwitchIDs)}, {"power_shelf_ids", nonNil(s.PowerShelfIDs)}, {"activities", activities}} {
		if err := writeList(f.name, f.v); err != nil {
			return nil, err
		}
	}
	buf.WriteString(`"requested_at":`)
	if s.RequestedAt == nil {
		buf.WriteString("null")
	} else {
		b, _ := s.RequestedAt.MarshalJSON()
		buf.Write(b)
	}
	buf.WriteString("}")
	return buf.Bytes(), nil
}

// UnmarshalJSON reads the scope; every field has a serde default.
func (s *MaintenanceScope) UnmarshalJSON(raw []byte) error {
	m, err := asObject(raw, "struct MaintenanceScope")
	if err != nil {
		return err
	}
	out := MaintenanceScope{MachineIDs: []machinemodel.HostMachineID{}, Activities: []MaintenanceActivity{}}
	if id, err := optionalString(m, "action_id"); err != nil {
		return err
	} else if id != nil {
		parsed, err := machinemodel.ParseUUID(*id)
		if err != nil {
			return fmt.Errorf("action_id: %w", err)
		}
		text := parsed.String()
		out.ActionID = &text
	}
	if ids, ok := m["machine_ids"]; ok {
		if out.MachineIDs, err = decodeHostMachineIDs(ids); err != nil {
			return fmt.Errorf("machine_ids: %w", err)
		}
	}
	if out.SwitchIDs, err = defaultStrings(m, "switch_ids"); err != nil {
		return err
	}
	if out.PowerShelfIDs, err = defaultStrings(m, "power_shelf_ids"); err != nil {
		return err
	}
	if rawActivities, ok := m["activities"]; ok {
		t := bytes.TrimSpace(rawActivities)
		if len(t) == 0 || t[0] != '[' {
			return fmt.Errorf("activities: invalid type: %s, expected a sequence", describeJSON(t))
		}
		var items []json.RawMessage
		if err := json.Unmarshal(t, &items); err != nil {
			return err
		}
		for _, item := range items {
			var a MaintenanceActivity
			if err := a.UnmarshalJSON(item); err != nil {
				return fmt.Errorf("activities: %w", err)
			}
			out.Activities = append(out.Activities, a)
		}
	}
	if rawTime, ok := m["requested_at"]; ok && !isJSONNull(rawTime) {
		var t Timestamp
		if err := t.UnmarshalJSON(rawTime); err != nil {
			return fmt.Errorf("requested_at: %w", err)
		}
		out.RequestedAt = &t
	}
	*s = out
	return nil
}

// RackConfig is rack.rs:1041, the `config` column of a rack.
type RackConfig struct {
	IngestionInProgress             bool
	ReprovisionRequested            bool
	TopologyChanged                 bool
	MaintenanceRequested            *MaintenanceScope
	MaintenanceTerminationRequested bool
}

// MarshalJSON writes the five fields in serde's order.
func (c RackConfig) MarshalJSON() ([]byte, error) {
	scope := []byte("null")
	if c.MaintenanceRequested != nil {
		var err error
		if scope, err = c.MaintenanceRequested.MarshalJSON(); err != nil {
			return nil, err
		}
	}
	return []byte(fmt.Sprintf(`{"ingestion_in_progress":%t,"reprovision_requested":%t,"topology_changed":%t,"maintenance_requested":%s,"maintenance_termination_requested":%t}`,
		c.IngestionInProgress, c.ReprovisionRequested, c.TopologyChanged, scope, c.MaintenanceTerminationRequested)), nil
}

// UnmarshalJSON reads the config; every field has a serde default and
// unknown fields are ignored.
func (c *RackConfig) UnmarshalJSON(raw []byte) error {
	m, err := asObject(raw, "struct RackConfig")
	if err != nil {
		return err
	}
	var out RackConfig
	if out.IngestionInProgress, err = defaultBool(m, "ingestion_in_progress"); err != nil {
		return err
	}
	if out.ReprovisionRequested, err = defaultBool(m, "reprovision_requested"); err != nil {
		return err
	}
	if out.TopologyChanged, err = defaultBool(m, "topology_changed"); err != nil {
		return err
	}
	if rawScope, ok := m["maintenance_requested"]; ok && !isJSONNull(rawScope) {
		var scope MaintenanceScope
		if err := scope.UnmarshalJSON(rawScope); err != nil {
			return fmt.Errorf("maintenance_requested: %w", err)
		}
		out.MaintenanceRequested = &scope
	}
	if out.MaintenanceTerminationRequested, err = defaultBool(m, "maintenance_termination_requested"); err != nil {
		return err
	}
	*c = out
	return nil
}

// clone returns a deep copy (Rust: RackConfig::clone).
func (c RackConfig) clone() RackConfig {
	out := c
	if c.MaintenanceRequested != nil {
		s := *c.MaintenanceRequested
		s.MachineIDs = append([]machinemodel.HostMachineID(nil), s.MachineIDs...)
		s.SwitchIDs = append([]string(nil), s.SwitchIDs...)
		s.PowerShelfIDs = append([]string(nil), s.PowerShelfIDs...)
		s.Activities = append([]MaintenanceActivity(nil), s.Activities...)
		out.MaintenanceRequested = &s
	}
	return out
}

// FirmwareUpgradeJob is rack.rs:85, the `firmware_upgrade_job` column. It is
// decoded with machinemodel's serde so a value Core rejects fails the load.
// The ported states only read whether a job exists and clear it; they never
// write one. `status` values (FirmwareProgressState, rack.rs:238) are kept as
// text: serde accepts any string there.
type FirmwareUpgradeJob struct {
	JobID                  *string                       `serde:"job_id"`
	FirmwareID             *string                       `serde:"firmware_id,default"`
	Status                 *string                       `serde:"status"`
	StartedAt              *time.Time                    `serde:"started_at"`
	CompletedAt            *time.Time                    `serde:"completed_at"`
	ReturnToCompleted      bool                          `serde:"return_to_completed,default"`
	BatchJobIDs            []string                      `serde:"batch_job_ids,default"`
	Machines               []FirmwareUpgradeDeviceStatus `serde:"machines,default"`
	Switches               []FirmwareUpgradeDeviceStatus `serde:"switches,default"`
	PowerShelves           []FirmwareUpgradeDeviceStatus `serde:"power_shelves,default"`
	IngestionPowerShelfIDs *[]string                     `serde:"ingestion_power_shelf_ids,default"`
}

// FirmwareUpgradeDeviceStatus is rack.rs:267.
type FirmwareUpgradeDeviceStatus struct {
	NodeID       string  `serde:"node_id,default"`
	Mac          string  `serde:"mac"`
	BmcIP        string  `serde:"bmc_ip"`
	Status       string  `serde:"status"`
	JobID        *string `serde:"job_id,default"`
	ParentJobID  *string `serde:"parent_job_id,default"`
	ErrorMessage *string `serde:"error_message,default"`
}

// NvosUpdateJob is rack.rs:128, the `nvos_update_job` column. Read only, as
// FirmwareUpgradeJob.
type NvosUpdateJob struct {
	Request       *RackNvosUpdateRequest   `serde:"request,default,skipnone"`
	JobID         *string                  `serde:"job_id"`
	FirmwareID    string                   `serde:"firmware_id"`
	ImageFilename string                   `serde:"image_filename"`
	LocalFilePath string                   `serde:"local_file_path"`
	Version       *string                  `serde:"version"`
	Status        *string                  `serde:"status"`
	StartedAt     *time.Time               `serde:"started_at"`
	CompletedAt   *time.Time               `serde:"completed_at"`
	Switches      []NvosUpdateSwitchStatus `serde:"switches,default"`
}

// RackNvosUpdateRequest is rack.rs:146.
type RackNvosUpdateRequest struct {
	TargetVersion *string   `serde:"target_version,default,skipnone"`
	RequestedAt   time.Time `serde:"requested_at"`
	SwitchIDs     []string  `serde:"switch_ids"`
	Firmware      bool      `serde:"firmware"`
	Skipped       bool      `serde:"skipped"`
	Failure       *string   `serde:"failure"`
}

// NvosUpdateSwitchStatus is rack.rs:180. PasswordUpdate is
// NvosPasswordUpdateState (rack.rs:206, `#[serde(tag = "status",
// rename_all = "snake_case")]`), checked by validate.
type NvosUpdateSwitchStatus struct {
	NodeID         string                   `serde:"node_id,default"`
	Mac            string                   `serde:"mac"`
	BmcIP          string                   `serde:"bmc_ip"`
	NvosIP         string                   `serde:"nvos_ip"`
	Status         string                   `serde:"status"`
	JobID          *string                  `serde:"job_id,default"`
	ErrorMessage   *string                  `serde:"error_message,default"`
	PasswordUpdate *NvosPasswordUpdateState `serde:"password_update,default"`
}

// NvosPasswordUpdateState is rack.rs:206: not_started, in_progress (with a
// job_id) or completed. A nil pointer in NvosUpdateSwitchStatus is the
// default, not_started.
type NvosPasswordUpdateState struct {
	Status string  `serde:"status"`
	JobID  *string `serde:"job_id"`
}

func (s *NvosPasswordUpdateState) validate() error {
	if s == nil {
		return nil
	}
	switch s.Status {
	case "not_started", "completed":
		return nil
	case "in_progress":
		if s.JobID == nil {
			return fmt.Errorf("missing field `job_id`")
		}
		return nil
	}
	return unknownVariant(s.Status, "not_started", "in_progress", "completed")
}

func decodeFirmwareUpgradeJob(raw []byte) (*FirmwareUpgradeJob, error) {
	var job FirmwareUpgradeJob
	if err := machinemodel.Unmarshal(raw, &job); err != nil {
		return nil, err
	}
	return &job, nil
}

func decodeNvosUpdateJob(raw []byte) (*NvosUpdateJob, error) {
	var job NvosUpdateJob
	if err := machinemodel.Unmarshal(raw, &job); err != nil {
		return nil, err
	}
	for i := range job.Switches {
		if err := job.Switches[i].PasswordUpdate.validate(); err != nil {
			return nil, fmt.Errorf("switches[%d].password_update: %w", i, err)
		}
	}
	return &job, nil
}
