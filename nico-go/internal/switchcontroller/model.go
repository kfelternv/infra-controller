// Package switchcontroller ports NICo Core's switch state controller
// (crates/switch-controller): the state handler that drives a switch from
// Created to Ready.
//
// Core's component manager (the NV switch backend: RMS or NSM) is reached
// through the ComponentManager interface. nil is Core's `None`, a site
// without a `[component_manager]` section. A state or branch that is not
// ported returns a state handler error that names the Rust function (see
// notPorted), so the switch visibly stops there. Nothing is skipped silently.
package switchcontroller

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// ID is carbide_uuid::switch::SwitchId, in its text form.
type ID string

func (id ID) String() string { return string(id) }

// StateKind is the `state` tag of SwitchControllerState
// (crates/api-model/src/switch/mod.rs: `#[serde(tag = "state",
// rename_all = "lowercase")]`).
type StateKind string

const (
	StateCreated         StateKind = "created"
	StateInitializing    StateKind = "initializing"
	StateConfiguring     StateKind = "configuring"
	StateFetchInfo       StateKind = "fetchinfo"
	StateValidating      StateKind = "validating"
	StateBomValidating   StateKind = "bomvalidating"
	StateReady           StateKind = "ready"
	StateDecommissioning StateKind = "decommissioning"
	StateRotatingBmc     StateKind = "rotatingbmc"
	StateMaintenance     StateKind = "maintenance"
	StateReProvisioning  StateKind = "reprovisioning"
	StateError           StateKind = "error"
	StateDeleting        StateKind = "deleting"
)

// Variant names of the externally tagged sub-state enums (no serde rename).
const (
	// InitializingState
	InitializingWaitForOsMachineInterface = "WaitForOsMachineInterface"
	// ValidatingState
	ValidatingValidationComplete = "ValidationComplete"
	// BomValidatingState
	BomValidatingBomValidationComplete = "BomValidationComplete"
	// ReProvisioningState
	ReProvisioningWaitingForRackFirmwareUpgrade = "WaitingForRackFirmwareUpgrade"
	ReProvisioningWaitingForNVOSUpgrade         = "WaitingForNVOSUpgrade"
	ReProvisioningWaitingForNMXCConfigure       = "WaitingForNMXCConfigure"
)

// JobState is DisableMtlsState and ConfigureCertificateState: `Start` or
// `WaitForComplete { job_id }`.
type JobState struct {
	// WaitForComplete is false for `Start`.
	WaitForComplete bool
	JobID           string
}

// ConfiguringKind is the variant of ConfiguringState.
type ConfiguringKind string

const (
	ConfiguringDisableMtls          ConfiguringKind = "DisableMtls"
	ConfiguringConfigureCertificate ConfiguringKind = "ConfigureCertificate"
	ConfiguringRotateOsPassword     ConfiguringKind = "RotateOsPassword"
)

// ConfiguringState is model::switch::ConfiguringState.
type ConfiguringState struct {
	Kind ConfiguringKind
	// Job is `disable_mtls` or `configure_certificate`.
	Job JobState
}

// DecommissioningState is SwitchDecommissioningState (`#[serde(tag =
// "state", rename_all = "lowercase")]`).
type DecommissioningState struct {
	// State is the lowercase variant name.
	State string
	// Error is set for nvosfactoryresetoutcomeunknown.
	Error string
	// JobID is set for waitingfornvosfactoryreset.
	JobID string
}

// decommissioningMetricNames maps a decommissioning variant to its metric
// substate (io.rs:157-186).
var decommissioningMetricNames = map[string]string{
	"suppressingsiteexplorer":           "suppressing_site_explorer",
	"suppressingnvosdhcp":               "suppressing_nvos_dhcp",
	"factoryresetnvos":                  "factory_reset_nvos",
	"waitingfornvosfactoryreset":        "waiting_for_nvos_factory_reset",
	"nvosfactoryresetoutcomeunknown":    "nvos_factory_reset_outcome_unknown",
	"rebootingswitch":                   "rebooting_switch",
	"waitingfornvosdhcpacknowledgement": "waiting_for_nvos_dhcp_acknowledgement",
	"suppressingbmcdhcp":                "suppressing_bmc_dhcp",
	"factoryresetbmc":                   "factory_reset_bmc",
	"waitingforbmcdhcpacknowledgement":  "waiting_for_bmc_dhcp_acknowledgement",
	"deletingmanagedcredentials":        "deleting_managed_credentials",
	"decommissioned":                    "decommissioned",
}

// MaintenanceOperation is SwitchMaintenanceOperation (`#[serde(tag =
// "operation", rename_all = "lowercase")]`).
type MaintenanceOperation struct {
	// Operation is poweron, poweroff, reset or reconfigurecertificate.
	Operation string
	// Graceful is set for poweroff and reset.
	Graceful bool
}

// MaintenanceRequest is SwitchMaintenanceRequest.
type MaintenanceRequest struct {
	// ActionID is the uuid text, nil when absent or null.
	ActionID *string
	// RequestedAt is the stored timestamp, re-encoded as chrono does.
	RequestedAt time.Time
	Initiator   string
	Operation   MaintenanceOperation
}

// ReprovisionRequest is SwitchReprovisionRequest. Activities holds the
// variant name of each crate::rack::MaintenanceActivity.
type ReprovisionRequest struct {
	Initiator  string
	Activities []string
}

// State is model::switch::SwitchControllerState.
type State struct {
	Kind StateKind
	// Initializing is `initializing_state`.
	Initializing string
	// Config is `config_state`.
	Config ConfiguringState
	// Validating is `validating_state`.
	Validating string
	// BomValidating is `bom_validating_state`.
	BomValidating string
	// Decommissioning is `decommissioning_state`.
	Decommissioning DecommissioningState
	// RetryCount is RotatingBmc's `retry_count`.
	RetryCount uint32
	// Maintenance fields.
	Operation            MaintenanceOperation
	Request              *MaintenanceRequest
	ConfigureCertificate *JobState
	// ReProvisioning is `reprovisioning_state`.
	ReProvisioning string
	// Cause is Error's `cause`.
	Cause string
}

// Constructors for the states the ported handlers produce.

func initializingState() State {
	return State{Kind: StateInitializing, Initializing: InitializingWaitForOsMachineInterface}
}

func configuringState(kind ConfiguringKind, job JobState) State {
	return State{Kind: StateConfiguring, Config: ConfiguringState{Kind: kind, Job: job}}
}

func errorState(cause string) State { return State{Kind: StateError, Cause: cause} }

// maintenanceForRequest is SwitchControllerState::maintenance_for_request.
func maintenanceForRequest(request MaintenanceRequest) State {
	s := State{Kind: StateMaintenance, Operation: request.Operation, Request: &request}
	if request.Operation.Operation == "reconfigurecertificate" {
		s.ConfigureCertificate = &JobState{}
	}
	return s
}

// jsonString encodes s as serde_json does (no HTML escaping).
func jsonString(s string) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return bytes.TrimRight(buf.Bytes(), "\n")
}

func (j JobState) marshal() []byte {
	if !j.WaitForComplete {
		return []byte(`"Start"`)
	}
	return []byte(`{"WaitForComplete":{"job_id":` + string(jsonString(j.JobID)) + `}}`)
}

func (c ConfiguringState) marshal() ([]byte, error) {
	switch c.Kind {
	case ConfiguringDisableMtls:
		return []byte(`{"DisableMtls":{"disable_mtls":` + string(c.Job.marshal()) + `}}`), nil
	case ConfiguringConfigureCertificate:
		return []byte(`{"ConfigureCertificate":{"configure_certificate":` + string(c.Job.marshal()) + `}}`), nil
	case ConfiguringRotateOsPassword:
		return []byte(`"RotateOsPassword"`), nil
	}
	return nil, fmt.Errorf("unknown ConfiguringState %q", c.Kind)
}

func (o MaintenanceOperation) marshal() ([]byte, error) {
	switch o.Operation {
	case "poweron", "reconfigurecertificate":
		return []byte(`{"operation":"` + o.Operation + `"}`), nil
	case "poweroff":
		return []byte(`{"operation":"poweroff","graceful":` + strconv.FormatBool(o.Graceful) + `}`), nil
	case "reset":
		// `#[serde(skip_serializing_if = "std::ops::Not::not")]`
		if o.Graceful {
			return []byte(`{"operation":"reset","graceful":true}`), nil
		}
		return []byte(`{"operation":"reset"}`), nil
	}
	return nil, fmt.Errorf("unknown SwitchMaintenanceOperation %q", o.Operation)
}

// chronoRFC3339 formats t as chrono's DateTime<Utc> serde does
// (RFC 3339, `Z`, fractional digits in groups of three as needed).
func chronoRFC3339(t time.Time) string {
	t = t.UTC()
	ns := t.Nanosecond()
	switch {
	case ns == 0:
		return t.Format("2006-01-02T15:04:05Z")
	case ns%1_000_000 == 0:
		return t.Format("2006-01-02T15:04:05.000Z")
	case ns%1_000 == 0:
		return t.Format("2006-01-02T15:04:05.000000Z")
	}
	return t.Format("2006-01-02T15:04:05.000000000Z")
}

// MarshalJSON writes the request as serde does: action_id only when set.
func (r MaintenanceRequest) MarshalJSON() ([]byte, error) {
	op, err := r.Operation.marshal()
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	buf.WriteByte('{')
	if r.ActionID != nil {
		buf.WriteString(`"action_id":`)
		buf.Write(jsonString(*r.ActionID))
		buf.WriteByte(',')
	}
	buf.WriteString(`"requested_at":"` + chronoRFC3339(r.RequestedAt) + `","initiator":`)
	buf.Write(jsonString(r.Initiator))
	buf.WriteString(`,"operation":`)
	buf.Write(op)
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// MarshalJSON writes the state as serde_json writes SwitchControllerState:
// the `state` tag first, then the variant's fields in declaration order.
func (s State) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString(`{"state":"` + string(s.Kind) + `"`)
	switch s.Kind {
	case StateCreated, StateFetchInfo, StateReady, StateDeleting:
	case StateInitializing:
		if s.Initializing != InitializingWaitForOsMachineInterface {
			return nil, fmt.Errorf("unknown InitializingState %q", s.Initializing)
		}
		buf.WriteString(`,"initializing_state":"` + s.Initializing + `"`)
	case StateConfiguring:
		c, err := s.Config.marshal()
		if err != nil {
			return nil, err
		}
		buf.WriteString(`,"config_state":`)
		buf.Write(c)
	case StateValidating:
		if s.Validating != ValidatingValidationComplete {
			return nil, fmt.Errorf("unknown ValidatingState %q", s.Validating)
		}
		buf.WriteString(`,"validating_state":"` + s.Validating + `"`)
	case StateBomValidating:
		if s.BomValidating != BomValidatingBomValidationComplete {
			return nil, fmt.Errorf("unknown BomValidatingState %q", s.BomValidating)
		}
		buf.WriteString(`,"bom_validating_state":"` + s.BomValidating + `"`)
	case StateDecommissioning:
		d := s.Decommissioning
		if _, ok := decommissioningMetricNames[d.State]; !ok {
			return nil, fmt.Errorf("unknown SwitchDecommissioningState %q", d.State)
		}
		buf.WriteString(`,"decommissioning_state":{"state":"` + d.State + `"`)
		switch d.State {
		case "nvosfactoryresetoutcomeunknown":
			buf.WriteString(`,"error":`)
			buf.Write(jsonString(d.Error))
		case "waitingfornvosfactoryreset":
			buf.WriteString(`,"job_id":`)
			buf.Write(jsonString(d.JobID))
		}
		buf.WriteByte('}')
	case StateRotatingBmc:
		buf.WriteString(`,"retry_count":` + strconv.FormatUint(uint64(s.RetryCount), 10))
	case StateMaintenance:
		op, err := s.Operation.marshal()
		if err != nil {
			return nil, err
		}
		buf.WriteString(`,"operation":`)
		buf.Write(op)
		if s.Request != nil {
			r, err := s.Request.MarshalJSON()
			if err != nil {
				return nil, err
			}
			buf.WriteString(`,"request":`)
			buf.Write(r)
		}
		if s.ConfigureCertificate != nil {
			buf.WriteString(`,"configure_certificate":`)
			buf.Write(s.ConfigureCertificate.marshal())
		}
	case StateReProvisioning:
		switch s.ReProvisioning {
		case ReProvisioningWaitingForRackFirmwareUpgrade, ReProvisioningWaitingForNVOSUpgrade, ReProvisioningWaitingForNMXCConfigure:
		default:
			return nil, fmt.Errorf("unknown ReProvisioningState %q", s.ReProvisioning)
		}
		buf.WriteString(`,"reprovisioning_state":"` + s.ReProvisioning + `"`)
	case StateError:
		buf.WriteString(`,"cause":`)
		buf.Write(jsonString(s.Cause))
	default:
		return nil, fmt.Errorf("unknown SwitchControllerState %q", s.Kind)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

func object(raw json.RawMessage, what string) (map[string]json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return nil, fmt.Errorf("%s: expected an object, got %s", what, string(raw))
	}
	return m, nil
}

func requiredString(m map[string]json.RawMessage, key, what string) (string, error) {
	raw, ok := m[key]
	if !ok {
		return "", fmt.Errorf("%s: missing field `%s`", what, key)
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", fmt.Errorf("%s: field `%s`: %w", what, key, err)
	}
	return s, nil
}

// unitVariant decodes an externally tagged enum that has only unit variants.
func unitVariant(m map[string]json.RawMessage, key, what string, variants ...string) (string, error) {
	v, err := requiredString(m, key, what)
	if err != nil {
		return "", err
	}
	for _, known := range variants {
		if v == known {
			return v, nil
		}
	}
	return "", fmt.Errorf("%s: unknown variant `%s`", what, v)
}

func parseJobState(raw json.RawMessage, what string) (JobState, error) {
	var name string
	if json.Unmarshal(raw, &name) == nil {
		if name == "Start" {
			return JobState{}, nil
		}
		return JobState{}, fmt.Errorf("%s: unknown variant `%s`", what, name)
	}
	m, err := object(raw, what)
	if err != nil {
		return JobState{}, err
	}
	inner, ok := m["WaitForComplete"]
	if !ok || len(m) != 1 {
		return JobState{}, fmt.Errorf("%s: unknown variant in %s", what, string(raw))
	}
	fields, err := object(inner, what)
	if err != nil {
		return JobState{}, err
	}
	jobID, err := requiredString(fields, "job_id", what)
	if err != nil {
		return JobState{}, err
	}
	return JobState{WaitForComplete: true, JobID: jobID}, nil
}

func parseConfiguringState(raw json.RawMessage) (ConfiguringState, error) {
	const what = "ConfiguringState"
	var name string
	if json.Unmarshal(raw, &name) == nil {
		if name == string(ConfiguringRotateOsPassword) {
			return ConfiguringState{Kind: ConfiguringRotateOsPassword}, nil
		}
		return ConfiguringState{}, fmt.Errorf("%s: unknown variant `%s`", what, name)
	}
	m, err := object(raw, what)
	if err != nil {
		return ConfiguringState{}, err
	}
	if len(m) != 1 {
		return ConfiguringState{}, fmt.Errorf("%s: expected one variant in %s", what, string(raw))
	}
	for variant, inner := range m {
		var field string
		switch ConfiguringKind(variant) {
		case ConfiguringDisableMtls:
			field = "disable_mtls"
		case ConfiguringConfigureCertificate:
			field = "configure_certificate"
		default:
			return ConfiguringState{}, fmt.Errorf("%s: unknown variant `%s`", what, variant)
		}
		fields, err := object(inner, what)
		if err != nil {
			return ConfiguringState{}, err
		}
		jobRaw, ok := fields[field]
		if !ok {
			return ConfiguringState{}, fmt.Errorf("%s: missing field `%s`", what, field)
		}
		job, err := parseJobState(jobRaw, field)
		if err != nil {
			return ConfiguringState{}, err
		}
		return ConfiguringState{Kind: ConfiguringKind(variant), Job: job}, nil
	}
	panic("unreachable")
}

func parseMaintenanceOperation(raw json.RawMessage) (MaintenanceOperation, error) {
	const what = "SwitchMaintenanceOperation"
	m, err := object(raw, what)
	if err != nil {
		return MaintenanceOperation{}, err
	}
	op, err := requiredString(m, "operation", what)
	if err != nil {
		return MaintenanceOperation{}, err
	}
	out := MaintenanceOperation{Operation: op}
	switch op {
	case "poweron", "reconfigurecertificate":
	case "poweroff", "reset":
		// `#[serde(default)]`
		if g, ok := m["graceful"]; ok {
			if err := json.Unmarshal(g, &out.Graceful); err != nil {
				return MaintenanceOperation{}, fmt.Errorf("%s: field `graceful`: %w", what, err)
			}
		}
	default:
		return MaintenanceOperation{}, fmt.Errorf("%s: unknown variant `%s`", what, op)
	}
	return out, nil
}

func isJSONNull(raw json.RawMessage) bool { return string(bytes.TrimSpace(raw)) == "null" }

// ParseMaintenanceRequest decodes a SwitchMaintenanceRequest.
func ParseMaintenanceRequest(raw json.RawMessage) (MaintenanceRequest, error) {
	const what = "SwitchMaintenanceRequest"
	m, err := object(raw, what)
	if err != nil {
		return MaintenanceRequest{}, err
	}
	var out MaintenanceRequest
	if a, ok := m["action_id"]; ok && !isJSONNull(a) {
		var id string
		if err := json.Unmarshal(a, &id); err != nil {
			return MaintenanceRequest{}, fmt.Errorf("%s: field `action_id`: %w", what, err)
		}
		out.ActionID = &id
	}
	at, err := requiredString(m, "requested_at", what)
	if err != nil {
		return MaintenanceRequest{}, err
	}
	if out.RequestedAt, err = time.Parse(time.RFC3339Nano, at); err != nil {
		return MaintenanceRequest{}, fmt.Errorf("%s: field `requested_at`: %w", what, err)
	}
	if out.Initiator, err = requiredString(m, "initiator", what); err != nil {
		return MaintenanceRequest{}, err
	}
	opRaw, ok := m["operation"]
	if !ok {
		return MaintenanceRequest{}, fmt.Errorf("%s: missing field `operation`", what)
	}
	if out.Operation, err = parseMaintenanceOperation(opRaw); err != nil {
		return MaintenanceRequest{}, err
	}
	return out, nil
}

// maintenanceActivityKinds are the variants of
// crate::rack::MaintenanceActivity (crates/api-model/src/rack.rs:907).
var maintenanceActivityKinds = map[string]bool{
	"FirmwareUpgrade": true, "NvosUpdate": true, "ConfigureNmxCluster": true,
	"PowerSequence": true, "PowerControl": true,
}

// ParseReprovisionRequest decodes a SwitchReprovisionRequest, keeping the
// variant name of each activity.
func ParseReprovisionRequest(raw json.RawMessage) (ReprovisionRequest, error) {
	const what = "SwitchReprovisionRequest"
	m, err := object(raw, what)
	if err != nil {
		return ReprovisionRequest{}, err
	}
	var out ReprovisionRequest
	if _, err := requiredString(m, "requested_at", what); err != nil {
		return ReprovisionRequest{}, err
	}
	if out.Initiator, err = requiredString(m, "initiator", what); err != nil {
		return ReprovisionRequest{}, err
	}
	// `#[serde(default)] activities`
	if a, ok := m["activities"]; ok {
		var items []json.RawMessage
		if err := json.Unmarshal(a, &items); err != nil {
			return ReprovisionRequest{}, fmt.Errorf("%s: field `activities`: %w", what, err)
		}
		for _, item := range items {
			var name string
			if json.Unmarshal(item, &name) != nil {
				obj, err := object(item, "MaintenanceActivity")
				if err != nil || len(obj) != 1 {
					return ReprovisionRequest{}, fmt.Errorf("MaintenanceActivity: expected one variant in %s", string(item))
				}
				for k := range obj {
					name = k
				}
			}
			if !maintenanceActivityKinds[name] {
				return ReprovisionRequest{}, fmt.Errorf("MaintenanceActivity: unknown variant `%s`", name)
			}
			out.Activities = append(out.Activities, name)
		}
	}
	return out, nil
}

// UnmarshalJSON decodes a stored SwitchControllerState. An unknown state,
// variant or a missing field is an error, as it is for serde.
func (s *State) UnmarshalJSON(raw []byte) error {
	const what = "SwitchControllerState"
	m, err := object(raw, what)
	if err != nil {
		return err
	}
	kind, err := requiredString(m, "state", what)
	if err != nil {
		return err
	}
	out := State{Kind: StateKind(kind)}
	switch out.Kind {
	case StateCreated, StateFetchInfo, StateReady, StateDeleting:
	case StateInitializing:
		out.Initializing, err = unitVariant(m, "initializing_state", "InitializingState", InitializingWaitForOsMachineInterface)
	case StateConfiguring:
		c, ok := m["config_state"]
		if !ok {
			return fmt.Errorf("%s: missing field `config_state`", what)
		}
		out.Config, err = parseConfiguringState(c)
	case StateValidating:
		out.Validating, err = unitVariant(m, "validating_state", "ValidatingState", ValidatingValidationComplete)
	case StateBomValidating:
		out.BomValidating, err = unitVariant(m, "bom_validating_state", "BomValidatingState", BomValidatingBomValidationComplete)
	case StateDecommissioning:
		d, ok := m["decommissioning_state"]
		if !ok {
			return fmt.Errorf("%s: missing field `decommissioning_state`", what)
		}
		var dm map[string]json.RawMessage
		if dm, err = object(d, "SwitchDecommissioningState"); err != nil {
			return err
		}
		if out.Decommissioning.State, err = requiredString(dm, "state", "SwitchDecommissioningState"); err != nil {
			return err
		}
		if _, ok := decommissioningMetricNames[out.Decommissioning.State]; !ok {
			return fmt.Errorf("SwitchDecommissioningState: unknown variant `%s`", out.Decommissioning.State)
		}
		switch out.Decommissioning.State {
		case "nvosfactoryresetoutcomeunknown":
			out.Decommissioning.Error, err = requiredString(dm, "error", "SwitchDecommissioningState")
		case "waitingfornvosfactoryreset":
			out.Decommissioning.JobID, err = requiredString(dm, "job_id", "SwitchDecommissioningState")
		}
	case StateRotatingBmc:
		// `#[serde(default)] retry_count`
		if r, ok := m["retry_count"]; ok {
			if err := json.Unmarshal(r, &out.RetryCount); err != nil {
				return fmt.Errorf("%s: field `retry_count`: %w", what, err)
			}
		}
	case StateMaintenance:
		op, ok := m["operation"]
		if !ok {
			return fmt.Errorf("%s: missing field `operation`", what)
		}
		if out.Operation, err = parseMaintenanceOperation(op); err != nil {
			return err
		}
		if r, ok := m["request"]; ok && !isJSONNull(r) {
			req, err := ParseMaintenanceRequest(r)
			if err != nil {
				return err
			}
			out.Request = &req
		}
		if c, ok := m["configure_certificate"]; ok && !isJSONNull(c) {
			job, err := parseJobState(c, "ConfigureCertificateState")
			if err != nil {
				return err
			}
			out.ConfigureCertificate = &job
		}
	case StateReProvisioning:
		out.ReProvisioning, err = unitVariant(m, "reprovisioning_state", "ReProvisioningState",
			ReProvisioningWaitingForRackFirmwareUpgrade, ReProvisioningWaitingForNVOSUpgrade, ReProvisioningWaitingForNMXCConfigure)
	case StateError:
		out.Cause, err = requiredString(m, "cause", what)
	default:
		return fmt.Errorf("%s: unknown variant `%s`", what, kind)
	}
	if err != nil {
		return err
	}
	*s = out
	return nil
}

// BmcInfo is model::bmc_info::BmcInfo as SWITCHES_WITH_BMC_INFO builds it
// (machine_interface_id, ip and mac; the query sets no port).
type BmcInfo struct {
	IP   *string  `json:"ip"`
	Port *uint16  `json:"port"`
	Mac  *string  `json:"mac"`
	_    struct{} `json:"-"`
}

// Switch is model::switch::Switch, reduced to the fields the ported handlers
// read. Columns the handlers do not read (config, status, firmware and
// fabric manager status, metadata) are not decoded.
type Switch struct {
	ID                             ID
	Deleted                        *time.Time
	BmcMacAddress                  *nettype.MAC
	BmcInfo                        *BmcInfo
	BmcCredentialRotationRequested bool
	DecommissionRequested          bool
	ControllerState                configversion.Versioned[State]
	MaintenanceRequested           *MaintenanceRequest
	ReprovisioningRequested        *ReprovisionRequest
	RackID                         *string
	IsPrimary                      bool
	SlotNumber                     *int32
	TrayIndex                      *int32
	HealthReports                  machinemodel.HealthReportSources
}

// IsMarkedAsDeleted is Switch::is_marked_as_deleted.
func (s *Switch) IsMarkedAsDeleted() bool { return s.Deleted != nil }

// DeriveAggregateHealth is derive_switch_aggregate_health (mod.rs).
func DeriveAggregateHealth(sources machinemodel.HealthReportSources, now time.Time) machinemodel.HealthReport {
	if sources.Replace != nil {
		return sources.Replace.Clone()
	}
	output := machinemodel.EmptyHealthReport("switch-aggregate-health", now)
	for _, report := range sources.Merges {
		output.Merge(report)
	}
	now = now.UTC()
	output.ObservedAt = &now
	return output
}

// SLAs in seconds (crates/api-model/src/switch/slas.rs).
const (
	slaInitializing = 300 * time.Second
	slaConfiguring  = 300 * time.Second
	slaFetchInfo    = 300 * time.Second
	slaValidating   = 300 * time.Second
	slaDeleting     = 300 * time.Second
	slaMaintenance  = 300 * time.Second
	slaRotatingBmc  = 15 * time.Minute
)

// decommissioningSLAs is the decommissioning arm of state_sla; a variant
// that is absent (decommissioned) has no SLA.
var decommissioningSLAs = map[string]time.Duration{
	"suppressingsiteexplorer":           300 * time.Second,
	"suppressingnvosdhcp":               300 * time.Second,
	"factoryresetnvos":                  300 * time.Second,
	"nvosfactoryresetoutcomeunknown":    300 * time.Second,
	"waitingfornvosfactoryreset":        15 * time.Minute,
	"rebootingswitch":                   300 * time.Second,
	"waitingfornvosdhcpacknowledgement": 15 * time.Minute,
	"suppressingbmcdhcp":                300 * time.Second,
	"factoryresetbmc":                   300 * time.Second,
	"waitingforbmcdhcpacknowledgement":  15 * time.Minute,
	"deletingmanagedcredentials":        300 * time.Second,
}

// StateSLA is model::switch::state_sla.
func StateSLA(state State, version configversion.ConfigVersion, now time.Time) statecontroller.StateSLA {
	timeInState := now.Sub(version.Timestamp())
	if timeInState < 0 {
		// `.to_std().unwrap_or(24h)`
		timeInState = 24 * time.Hour
	}
	switch state.Kind {
	case StateCreated, StateInitializing:
		return statecontroller.WithSLA(slaInitializing, timeInState)
	case StateConfiguring, StateBomValidating, StateReProvisioning:
		return statecontroller.WithSLA(slaConfiguring, timeInState)
	case StateFetchInfo:
		return statecontroller.WithSLA(slaFetchInfo, timeInState)
	case StateValidating:
		return statecontroller.WithSLA(slaValidating, timeInState)
	case StateDecommissioning:
		if sla, ok := decommissioningSLAs[state.Decommissioning.State]; ok {
			return statecontroller.WithSLA(sla, timeInState)
		}
		return statecontroller.NoSLA()
	case StateRotatingBmc:
		return statecontroller.WithSLA(slaRotatingBmc, timeInState)
	case StateMaintenance:
		return statecontroller.WithSLA(slaMaintenance, timeInState)
	case StateDeleting:
		return statecontroller.WithSLA(slaDeleting, timeInState)
	}
	// Ready, Error
	return statecontroller.NoSLA()
}

// MetricStateNames is SwitchStateControllerIO::metric_state_names
// (io.rs:148).
func MetricStateNames(state State) (string, string) {
	switch state.Kind {
	case StateDecommissioning:
		return "decommissioning", decommissioningMetricNames[state.Decommissioning.State]
	case StateMaintenance:
		switch state.Operation.Operation {
		case "poweron":
			return "maintenance", "power_on"
		case "poweroff":
			return "maintenance", "power_off"
		case "reset":
			return "maintenance", "reset"
		}
		if state.ConfigureCertificate != nil && state.ConfigureCertificate.WaitForComplete {
			return "maintenance", "reconfigure_certificate_wait"
		}
		return "maintenance", "reconfigure_certificate"
	}
	return string(state.Kind), ""
}
