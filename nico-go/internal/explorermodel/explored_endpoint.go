package explorermodel

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// This file holds the row-level site explorer model that report.go left out:
// Rust's ExploredEndpoint, PreingestionState with its phase enums,
// ExploredManagedSwitch, SiteExplorationReport and SiteExplorerLastRun
// (crates/api-model/src/site_explorer/mod.rs). JSON is serde's.

// chronoTime is a `chrono::DateTime<Utc>` with chrono's serde encoding:
// RFC 3339 with a `Z` suffix and 0, 3, 6 or 9 fractional digits
// (`SecondsFormat::AutoSi`).
type chronoTime time.Time

// FormatChronoTime renders t as chrono's serde does.
func FormatChronoTime(t time.Time) string {
	t = t.UTC()
	base := t.Format("2006-01-02T15:04:05")
	ns := t.Nanosecond()
	switch {
	case ns == 0:
		return base + "Z"
	case ns%1_000_000 == 0:
		return fmt.Sprintf("%s.%03dZ", base, ns/1_000_000)
	case ns%1_000 == 0:
		return fmt.Sprintf("%s.%06dZ", base, ns/1_000)
	}
	return fmt.Sprintf("%s.%09dZ", base, ns)
}

func (t chronoTime) MarshalText() ([]byte, error) {
	return []byte(FormatChronoTime(time.Time(t))), nil
}

func (t *chronoTime) UnmarshalText(text []byte) error {
	v, err := time.Parse(time.RFC3339Nano, string(text))
	if err != nil {
		return err
	}
	*t = chronoTime(v.UTC())
	return nil
}

func chronoPtr(t *time.Time) *chronoTime {
	if t == nil {
		return nil
	}
	c := chronoTime(*t)
	return &c
}

func timePtr(t *chronoTime) *time.Time {
	if t == nil {
		return nil
	}
	v := time.Time(*t)
	return &v
}

// ExploredEndpoint is one row of `explored_endpoints`.
type ExploredEndpoint struct {
	// The IP address of the endpoint we explored.
	Address netip.Addr
	// The data we gathered about the endpoint.
	Report EndpointExplorationReport
	// The version of Report; increases every time the report is updated.
	ReportVersion configversion.ConfigVersion
	// State within the preingestion state machine.
	PreingestionState PreingestionState
	// Preingestion is waiting for site explorer to refresh the state.
	WaitingForExplorerRefresh bool
	// Whether exploration is queued.
	ExplorationRequested  bool
	LastRedfishBmcReset   *time.Time
	LastIpmitoolBmcReset  *time.Time
	LastRedfishReboot     *time.Time
	LastRedfishPowercycle *time.Time
	// Whether this host is allowed to power on.
	PauseIngestionAndPoweron bool
	// Prevents site explorer from taking remediation actions on redfish errors.
	PauseRemediation bool
	// The MAC address of the boot interface of this host endpoint.
	BootInterfaceMac *nettype.MAC
	// The vendor-native Redfish interface id of the boot interface.
	BootInterfaceID *string
}

type exploredEndpointJSON struct {
	Address                   jsonIP                      `json:"Address"`
	Report                    EndpointExplorationReport   `json:"Report"`
	ReportVersion             configversion.ConfigVersion `json:"ReportVersion"`
	PreingestionState         PreingestionState           `json:"PreingestionState"`
	WaitingForExplorerRefresh bool                        `json:"WaitingForExplorerRefresh"`
	ExplorationRequested      bool                        `json:"ExplorationRequested"`
	LastRedfishBmcReset       *chronoTime                 `json:"LastRedfishBmcReset"`
	LastIpmitoolBmcReset      *chronoTime                 `json:"LastIpmitoolBmcReset"`
	LastRedfishReboot         *chronoTime                 `json:"LastRedfishReboot"`
	LastRedfishPowercycle     *chronoTime                 `json:"LastRedfishPowercycle"`
	PauseIngestionAndPoweron  bool                        `json:"PauseIngestionAndPoweron"`
	PauseRemediation          bool                        `json:"PauseRemediation"`
	BootInterfaceMac          *jsonMAC                    `json:"BootInterfaceMac"`
	BootInterfaceID           *string                     `json:"BootInterfaceId"`
}

func (e ExploredEndpoint) MarshalJSON() ([]byte, error) {
	out := exploredEndpointJSON{
		Address:                   jsonIP(e.Address),
		Report:                    e.Report,
		ReportVersion:             e.ReportVersion,
		PreingestionState:         e.PreingestionState,
		WaitingForExplorerRefresh: e.WaitingForExplorerRefresh,
		ExplorationRequested:      e.ExplorationRequested,
		LastRedfishBmcReset:       chronoPtr(e.LastRedfishBmcReset),
		LastIpmitoolBmcReset:      chronoPtr(e.LastIpmitoolBmcReset),
		LastRedfishReboot:         chronoPtr(e.LastRedfishReboot),
		LastRedfishPowercycle:     chronoPtr(e.LastRedfishPowercycle),
		PauseIngestionAndPoweron:  e.PauseIngestionAndPoweron,
		PauseRemediation:          e.PauseRemediation,
		BootInterfaceID:           e.BootInterfaceID,
	}
	if e.BootInterfaceMac != nil {
		m := jsonMAC(*e.BootInterfaceMac)
		out.BootInterfaceMac = &m
	}
	return marshalNoEscape(out)
}

func (e *ExploredEndpoint) UnmarshalJSON(data []byte) error {
	var in exploredEndpointJSON
	if err := decodeObject(data, "ExploredEndpoint", &in, []string{
		"Address", "Report", "ReportVersion", "PreingestionState",
		"WaitingForExplorerRefresh", "ExplorationRequested",
		"PauseIngestionAndPoweron", "PauseRemediation",
	}); err != nil {
		return err
	}
	*e = ExploredEndpoint{
		Address:                   netip.Addr(in.Address),
		Report:                    in.Report,
		ReportVersion:             in.ReportVersion,
		PreingestionState:         in.PreingestionState,
		WaitingForExplorerRefresh: in.WaitingForExplorerRefresh,
		ExplorationRequested:      in.ExplorationRequested,
		LastRedfishBmcReset:       timePtr(in.LastRedfishBmcReset),
		LastIpmitoolBmcReset:      timePtr(in.LastIpmitoolBmcReset),
		LastRedfishReboot:         timePtr(in.LastRedfishReboot),
		LastRedfishPowercycle:     timePtr(in.LastRedfishPowercycle),
		PauseIngestionAndPoweron:  in.PauseIngestionAndPoweron,
		PauseRemediation:          in.PauseRemediation,
		BootInterfaceID:           in.BootInterfaceID,
	}
	if in.BootInterfaceMac != nil {
		m := nettype.MAC(*in.BootInterfaceMac)
		e.BootInterfaceMac = &m
	}
	return nil
}

// String is Rust's Display: "<address> / <report version>".
func (e *ExploredEndpoint) String() string {
	return fmt.Sprintf("%s / %s", e.Address, e.ReportVersion)
}

// neverExploredQuickRetries is NEVER_EXPLORED_QUICK_RETRIES: how many failed
// probes keep an expected, never-explored endpoint in the refresh-wait tier.
const neverExploredQuickRetries uint64 = 3

// ExplorationTier is the tier of the site explorer's `explorations_per_run`
// budget an endpoint competes in.
type ExplorationTier int

const (
	// TierPriority: an operator requested the exploration.
	TierPriority ExplorationTier = iota
	// TierRefreshWait: the endpoint waits on its next report.
	TierRefreshWait
	// TierRoutine: the periodic refresh of a complete report.
	TierRoutine
)

// ExplorationTier is Rust's `ExploredEndpoint::exploration_tier`.
func (e *ExploredEndpoint) ExplorationTier(expected bool, timeoutsBeforePreventAllocations uint32) ExplorationTier {
	if e.ExplorationRequested {
		return TierPriority
	}
	lastErr := e.Report.LastExplorationError
	if (expected &&
		e.Report.EndpointType == EndpointTypeUnknown &&
		e.ReportVersion.VersionNr() <= neverExploredQuickRetries) ||
		(e.WaitingForExplorerRefresh && e.PreingestionState.ParksForExplorerRefresh()) ||
		(e.Report.EndpointType == EndpointTypeBmc &&
			lastErr != nil && lastErr.Type == ErrTypeConnectionTimeout &&
			lastErr.ConsecutiveCount < timeoutsBeforePreventAllocations) {
		return TierRefreshWait
	}
	return TierRoutine
}

// BootInterface returns the fully-populated boot interface (MAC and Redfish
// interface id), or nil when either part is missing or the id is empty.
func (e *ExploredEndpoint) BootInterface() *MachineBootInterface {
	t := e.BootInterfaceTarget()
	if t == nil || !t.HasInterfaceID {
		return nil
	}
	return &MachineBootInterface{MacAddress: t.MacAddress, InterfaceID: t.InterfaceID}
}

// BootInterfaceTarget returns the boot interface selector site explorer
// evaluates: Pair for a complete record, MacOnly for a MAC alone, nil
// without a MAC.
func (e *ExploredEndpoint) BootInterfaceTarget() *MachineBootInterfaceTarget {
	return MachineBootInterfaceTargetFromParts(e.BootInterfaceMac, e.BootInterfaceID)
}

// HasBluefieldPartNumber is Rust's `has_bluefield_part_number`.
func (e *ExploredEndpoint) HasBluefieldPartNumber() bool {
	for i := range e.Report.Chassis {
		c := &e.Report.Chassis[i]
		if c.PartNumber != nil && IsBluefieldPartNumber(trimSpace(*c.PartNumber)) {
			return true
		}
		for j := range c.NetworkAdapters {
			p := c.NetworkAdapters[j].PartNumber
			if p != nil && IsBluefieldPartNumber(trimSpace(*p)) {
				return true
			}
		}
	}
	return false
}

// PreingestionStateKind is the variant of a PreingestionState: the value of
// its JSON `state` tag.
type PreingestionStateKind string

const (
	PreingestionInitial                     PreingestionStateKind = "initial"
	PreingestionCheckFirmware               PreingestionStateKind = "checkfirmware"
	PreingestionRecheckVersions             PreingestionStateKind = "recheckversions"
	PreingestionScriptRunning               PreingestionStateKind = "scriptrunning"
	PreingestionBfbRecoveryNeeded           PreingestionStateKind = "bfbrecoveryneeded"
	PreingestionBfbPlatformPowercycle       PreingestionStateKind = "bfbplatformpowercycle"
	PreingestionBfbCopyInProgress           PreingestionStateKind = "bfbcopyinprogress"
	PreingestionBfbInstallationWait         PreingestionStateKind = "bfbinstallationwait"
	PreingestionInitialReset                PreingestionStateKind = "initialreset"
	PreingestionInitialBMCReset             PreingestionStateKind = "initialbmcreset"
	PreingestionSetNtpServers               PreingestionStateKind = "setntpservers"
	PreingestionFirmwareCheckRefreshWait    PreingestionStateKind = "firmwarecheckrefreshwait"
	PreingestionTimeSyncReset               PreingestionStateKind = "timesyncreset"
	PreingestionRackFirmwareUpdateWait      PreingestionStateKind = "rackfirmwareupdatewait"
	PreingestionNvosPasswordRotation        PreingestionStateKind = "nvospasswordrotation"
	PreingestionUpgradeFirmwareWait         PreingestionStateKind = "upgradefirmwarewait"
	PreingestionResetForNewFirmware         PreingestionStateKind = "resetfornewfirmware"
	PreingestionNewFirmwareReportedWait     PreingestionStateKind = "newfirmwarereportedwait"
	PreingestionRecheckVersionsAfterFailure PreingestionStateKind = "recheckversionsafterfailure"
	PreingestionFailed                      PreingestionStateKind = "failed"
	PreingestionComplete                    PreingestionStateKind = "complete"
)

// BfbPlatformPowercyclePhase is Rust's enum of the same name.
type BfbPlatformPowercyclePhase string

const (
	BfbPhasePowerOff         BfbPlatformPowercyclePhase = "poweroff"
	BfbPhasePowerOn          BfbPlatformPowercyclePhase = "poweron"
	BfbPhaseWaitingForDpuBmc BfbPlatformPowercyclePhase = "waitingfordpubmc"
)

// InitialResetPhase is Rust's enum of the same name.
type InitialResetPhase string

const (
	InitialResetStart        InitialResetPhase = "start"
	InitialResetBMCWasReset  InitialResetPhase = "bmcwasreset"
	InitialResetWaitHostBoot InitialResetPhase = "waithostboot"
)

// TimeSyncResetPhase is Rust's enum of the same name.
type TimeSyncResetPhase string

const (
	TimeSyncResetStart        TimeSyncResetPhase = "start"
	TimeSyncResetBMCWasReset  TimeSyncResetPhase = "bmcwasreset"
	TimeSyncResetWaitHostBoot TimeSyncResetPhase = "waithostboot"
)

// PowerDrainState is Rust's enum of the same name.
type PowerDrainState string

const (
	PowerDrainOff        PowerDrainState = "off"
	PowerDrainPowercycle PowerDrainState = "powercycle"
	PowerDrainOn         PowerDrainState = "on"
)

func checkEnum[T ~string](typeName string, v T, allowed ...T) error {
	for _, a := range allowed {
		if v == a {
			return nil
		}
	}
	return fmt.Errorf("%s: unknown variant %q", typeName, string(v))
}

func (p *BfbPlatformPowercyclePhase) UnmarshalText(b []byte) error {
	*p = BfbPlatformPowercyclePhase(b)
	return checkEnum("BfbPlatformPowercyclePhase", *p, BfbPhasePowerOff, BfbPhasePowerOn, BfbPhaseWaitingForDpuBmc)
}

func (p *InitialResetPhase) UnmarshalText(b []byte) error {
	*p = InitialResetPhase(b)
	return checkEnum("InitialResetPhase", *p, InitialResetStart, InitialResetBMCWasReset, InitialResetWaitHostBoot)
}

func (p *TimeSyncResetPhase) UnmarshalText(b []byte) error {
	*p = TimeSyncResetPhase(b)
	return checkEnum("TimeSyncResetPhase", *p, TimeSyncResetStart, TimeSyncResetBMCWasReset, TimeSyncResetWaitHostBoot)
}

func (p *PowerDrainState) UnmarshalText(b []byte) error {
	*p = PowerDrainState(b)
	return checkEnum("PowerDrainState", *p, PowerDrainOff, PowerDrainPowercycle, PowerDrainOn)
}

// InitialBmcResetPhaseKind is the variant of an InitialBmcResetPhase.
type InitialBmcResetPhaseKind string

const (
	InitialBmcResetStart                  InitialBmcResetPhaseKind = "start"
	InitialBmcResetWaitForBmc             InitialBmcResetPhaseKind = "waitforbmc"
	InitialBmcResetWaitForExplorerRefresh InitialBmcResetPhaseKind = "waitforexplorerrefresh"
)

// InitialBmcResetPhase is Rust's enum of the same name: `Start { attempts }`,
// `WaitForBmc`, `WaitForExplorerRefresh`. Attempts is meaningful for Start.
type InitialBmcResetPhase struct {
	Kind     InitialBmcResetPhaseKind
	Attempts uint32
}

func (p InitialBmcResetPhase) MarshalJSON() ([]byte, error) {
	switch p.Kind {
	case InitialBmcResetStart:
		return marshalNoEscape(map[string]any{"start": struct {
			Attempts uint32 `json:"attempts"`
		}{p.Attempts}})
	case InitialBmcResetWaitForBmc, InitialBmcResetWaitForExplorerRefresh:
		return marshalNoEscape(string(p.Kind))
	}
	return nil, fmt.Errorf("InitialBmcResetPhase: invalid kind %q", p.Kind)
}

func (p *InitialBmcResetPhase) UnmarshalJSON(data []byte) error {
	var s string
	if json.Unmarshal(data, &s) == nil {
		k := InitialBmcResetPhaseKind(s)
		if k != InitialBmcResetWaitForBmc && k != InitialBmcResetWaitForExplorerRefresh {
			return fmt.Errorf("InitialBmcResetPhase: unknown variant %q", s)
		}
		*p = InitialBmcResetPhase{Kind: k}
		return nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(data, &m); err != nil {
		return fmt.Errorf("InitialBmcResetPhase: %w", err)
	}
	raw, ok := m["start"]
	if !ok || len(m) != 1 {
		return fmt.Errorf("InitialBmcResetPhase: expected a map with the single key `start`")
	}
	var body struct {
		Attempts *uint32 `json:"attempts"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return fmt.Errorf("InitialBmcResetPhase: %w", err)
	}
	if body.Attempts == nil {
		return fmt.Errorf("InitialBmcResetPhase: missing field `attempts`")
	}
	*p = InitialBmcResetPhase{Kind: InitialBmcResetStart, Attempts: *body.Attempts}
	return nil
}

// NvosPasswordRotationKind is the variant of an NvosPasswordRotationState.
type NvosPasswordRotationKind string

const (
	NvosRotationCheck  NvosPasswordRotationKind = "check"
	NvosRotationRotate NvosPasswordRotationKind = "rotate"
)

// NvosPasswordRotationState is Rust's enum of the same name: `Check` or
// `Rotate { target_version, job_id }`.
type NvosPasswordRotationState struct {
	Kind          NvosPasswordRotationKind
	TargetVersion uint32
	JobID         *string
}

func (s NvosPasswordRotationState) MarshalJSON() ([]byte, error) {
	switch s.Kind {
	case NvosRotationCheck:
		return marshalNoEscape("check")
	case NvosRotationRotate:
		return marshalNoEscape(map[string]any{"rotate": struct {
			TargetVersion uint32  `json:"target_version"`
			JobID         *string `json:"job_id"`
		}{s.TargetVersion, s.JobID}})
	}
	return nil, fmt.Errorf("NvosPasswordRotationState: invalid kind %q", s.Kind)
}

func (s *NvosPasswordRotationState) UnmarshalJSON(data []byte) error {
	var str string
	if json.Unmarshal(data, &str) == nil {
		if str != "check" {
			return fmt.Errorf("NvosPasswordRotationState: unknown variant %q", str)
		}
		*s = NvosPasswordRotationState{Kind: NvosRotationCheck}
		return nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(data, &m); err != nil {
		return fmt.Errorf("NvosPasswordRotationState: %w", err)
	}
	raw, ok := m["rotate"]
	if !ok || len(m) != 1 {
		return fmt.Errorf("NvosPasswordRotationState: expected a map with the single key `rotate`")
	}
	var body struct {
		TargetVersion *uint32 `json:"target_version"`
		JobID         *string `json:"job_id"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return fmt.Errorf("NvosPasswordRotationState: %w", err)
	}
	if body.TargetVersion == nil {
		return fmt.Errorf("NvosPasswordRotationState: missing field `target_version`")
	}
	*s = NvosPasswordRotationState{Kind: NvosRotationRotate, TargetVersion: *body.TargetVersion, JobID: body.JobID}
	return nil
}

// PreingestionState is Rust's enum of the same name flattened into one
// struct: State selects the variant and only that variant's fields are
// meaningful.
//
//	initial, checkfirmware, recheckversions, scriptrunning,
//	firmwarecheckrefreshwait, complete   (none)
//	bfbrecoveryneeded            Reason, HostBmcIP, DpuBmcMac, PreCopyPowercycle
//	bfbplatformpowercycle        HostBmcIP, DpuBmcMac, BfbPhase, PostInstall
//	bfbcopyinprogress            StartedAt, HostBmcIP, DpuBmcMac
//	bfbinstallationwait          StartedAt, HostBmcIP, DpuBmcMac
//	initialreset                 InitialResetPhase, LastTime
//	initialbmcreset              InitialBmcResetPhase
//	setntpservers                SetAt, Attempts
//	timesyncreset                TimeSyncResetPhase, LastTime, Attempt
//	rackfirmwareupdatewait       BackendJobID
//	nvospasswordrotation         RotationState
//	upgradefirmwarewait          TaskID, FinalVersion, UpgradeType, PowerDrainsNeeded, FirmwareNumber
//	resetfornewfirmware          FinalVersion, UpgradeType, PowerDrainsNeeded, DelayUntil, LastPowerDrainOperation
//	newfirmwarereportedwait      FinalVersion, UpgradeType, PreviousResetTime
//	recheckversionsafterfailure  Reason
//	failed                       Reason
type PreingestionState struct {
	State PreingestionStateKind

	Reason                  string
	HostBmcIP               netip.Addr
	DpuBmcMac               *nettype.MAC
	PreCopyPowercycle       bool
	BfbPhase                BfbPlatformPowercyclePhase
	PostInstall             bool
	StartedAt               time.Time
	InitialResetPhase       InitialResetPhase
	LastTime                time.Time
	InitialBmcResetPhase    InitialBmcResetPhase
	SetAt                   *time.Time
	Attempts                uint32
	TimeSyncResetPhase      TimeSyncResetPhase
	Attempt                 uint32
	BackendJobID            *string
	RotationState           NvosPasswordRotationState
	TaskID                  string
	FinalVersion            string
	UpgradeType             FirmwareComponentType
	PowerDrainsNeeded       *uint32
	FirmwareNumber          *uint32
	DelayUntil              *int64
	LastPowerDrainOperation *PowerDrainState
	PreviousResetTime       *int64
}

// BfbTargetMac is Rust's `bfb_target_mac`: the DPU BMC identity retained
// across BFB recovery phases; nil outside BFB recovery or for legacy states.
func (s *PreingestionState) BfbTargetMac() *nettype.MAC {
	switch s.State {
	case PreingestionBfbRecoveryNeeded, PreingestionBfbPlatformPowercycle,
		PreingestionBfbCopyInProgress, PreingestionBfbInstallationWait:
		return s.DpuBmcMac
	}
	return nil
}

// ParksForExplorerRefresh is Rust's `parks_for_explorer_refresh`.
func (s *PreingestionState) ParksForExplorerRefresh() bool {
	switch s.State {
	case PreingestionInitialBMCReset:
		return s.InitialBmcResetPhase.Kind == InitialBmcResetWaitForExplorerRefresh
	case PreingestionFirmwareCheckRefreshWait, PreingestionRecheckVersions,
		PreingestionNewFirmwareReportedWait, PreingestionRecheckVersionsAfterFailure:
		return true
	}
	return false
}

func (s PreingestionState) MarshalJSON() ([]byte, error) {
	var w objectWriter
	w.field("state", string(s.State))
	mac := func() {
		if s.DpuBmcMac != nil {
			w.field("dpu_bmc_mac", jsonMAC(*s.DpuBmcMac))
		}
	}
	switch s.State {
	case PreingestionInitial, PreingestionCheckFirmware, PreingestionRecheckVersions,
		PreingestionScriptRunning, PreingestionFirmwareCheckRefreshWait, PreingestionComplete:
	case PreingestionBfbRecoveryNeeded:
		w.field("reason", s.Reason)
		w.field("host_bmc_ip", jsonIP(s.HostBmcIP))
		mac()
		w.field("pre_copy_powercycle", s.PreCopyPowercycle)
	case PreingestionBfbPlatformPowercycle:
		w.field("host_bmc_ip", jsonIP(s.HostBmcIP))
		mac()
		w.field("phase", string(s.BfbPhase))
		w.field("post_install", s.PostInstall)
	case PreingestionBfbCopyInProgress, PreingestionBfbInstallationWait:
		w.field("started_at", chronoTime(s.StartedAt))
		w.field("host_bmc_ip", jsonIP(s.HostBmcIP))
		mac()
	case PreingestionInitialReset:
		w.field("phase", string(s.InitialResetPhase))
		w.field("last_time", chronoTime(s.LastTime))
	case PreingestionInitialBMCReset:
		w.field("phase", s.InitialBmcResetPhase)
	case PreingestionSetNtpServers:
		w.field("set_at", chronoPtr(s.SetAt))
		w.field("attempts", s.Attempts)
	case PreingestionTimeSyncReset:
		w.field("phase", string(s.TimeSyncResetPhase))
		w.field("last_time", chronoTime(s.LastTime))
		w.field("attempt", s.Attempt)
	case PreingestionRackFirmwareUpdateWait:
		if s.BackendJobID != nil {
			w.field("backend_job_id", *s.BackendJobID)
		}
	case PreingestionNvosPasswordRotation:
		w.field("rotation_state", s.RotationState)
	case PreingestionUpgradeFirmwareWait:
		w.field("task_id", s.TaskID)
		w.field("final_version", s.FinalVersion)
		w.field("upgrade_type", s.UpgradeType)
		w.field("power_drains_needed", s.PowerDrainsNeeded)
		w.field("firmware_number", s.FirmwareNumber)
	case PreingestionResetForNewFirmware:
		w.field("final_version", s.FinalVersion)
		w.field("upgrade_type", s.UpgradeType)
		w.field("power_drains_needed", s.PowerDrainsNeeded)
		w.field("delay_until", s.DelayUntil)
		w.field("last_power_drain_operation", s.LastPowerDrainOperation)
	case PreingestionNewFirmwareReportedWait:
		w.field("final_version", s.FinalVersion)
		w.field("upgrade_type", s.UpgradeType)
		w.field("previous_reset_time", s.PreviousResetTime)
	case PreingestionRecheckVersionsAfterFailure, PreingestionFailed:
		w.field("reason", s.Reason)
	default:
		return nil, fmt.Errorf("PreingestionState: invalid state %q", s.State)
	}
	return w.bytes()
}

// preingestionStateJSON carries every variant's fields as optionals; which
// are required depends on the variant.
type preingestionStateJSON struct {
	State                   *string                    `json:"state"`
	Reason                  *string                    `json:"reason"`
	HostBmcIP               *jsonIP                    `json:"host_bmc_ip"`
	DpuBmcMac               *jsonMAC                   `json:"dpu_bmc_mac"`
	PreCopyPowercycle       *bool                      `json:"pre_copy_powercycle"`
	Phase                   json.RawMessage            `json:"phase"`
	PostInstall             *bool                      `json:"post_install"`
	StartedAt               *chronoTime                `json:"started_at"`
	LastTime                *chronoTime                `json:"last_time"`
	SetAt                   *chronoTime                `json:"set_at"`
	Attempts                *uint32                    `json:"attempts"`
	Attempt                 *uint32                    `json:"attempt"`
	BackendJobID            *string                    `json:"backend_job_id"`
	RotationState           *NvosPasswordRotationState `json:"rotation_state"`
	TaskID                  *string                    `json:"task_id"`
	FinalVersion            *string                    `json:"final_version"`
	UpgradeType             *FirmwareComponentType     `json:"upgrade_type"`
	PowerDrainsNeeded       *uint32                    `json:"power_drains_needed"`
	FirmwareNumber          *uint32                    `json:"firmware_number"`
	DelayUntil              *int64                     `json:"delay_until"`
	LastPowerDrainOperation *PowerDrainState           `json:"last_power_drain_operation"`
	PreviousResetTime       *int64                     `json:"previous_reset_time"`
}

func (s *PreingestionState) UnmarshalJSON(data []byte) error {
	var in preingestionStateJSON
	if err := json.Unmarshal(data, &in); err != nil {
		return fmt.Errorf("PreingestionState: %w", err)
	}
	if in.State == nil {
		return fmt.Errorf("PreingestionState: missing field `state`")
	}
	missing := func(field string) error {
		return fmt.Errorf("PreingestionState: missing field `%s`", field)
	}
	out := PreingestionState{State: PreingestionStateKind(*in.State)}
	mac := func() {
		if in.DpuBmcMac != nil {
			m := nettype.MAC(*in.DpuBmcMac)
			out.DpuBmcMac = &m
		}
	}
	phase := func(dst any) error {
		if len(in.Phase) == 0 {
			return missing("phase")
		}
		if err := json.Unmarshal(in.Phase, dst); err != nil {
			return fmt.Errorf("PreingestionState: phase: %w", err)
		}
		return nil
	}
	switch out.State {
	case PreingestionInitial, PreingestionCheckFirmware, PreingestionRecheckVersions,
		PreingestionScriptRunning, PreingestionFirmwareCheckRefreshWait, PreingestionComplete:
	case PreingestionBfbRecoveryNeeded:
		if in.Reason == nil {
			return missing("reason")
		}
		if in.HostBmcIP == nil {
			return missing("host_bmc_ip")
		}
		out.Reason, out.HostBmcIP = *in.Reason, netip.Addr(*in.HostBmcIP)
		mac()
		if in.PreCopyPowercycle != nil {
			out.PreCopyPowercycle = *in.PreCopyPowercycle
		}
	case PreingestionBfbPlatformPowercycle:
		if in.HostBmcIP == nil {
			return missing("host_bmc_ip")
		}
		out.HostBmcIP = netip.Addr(*in.HostBmcIP)
		mac()
		if err := phase(&out.BfbPhase); err != nil {
			return err
		}
		if in.PostInstall != nil {
			out.PostInstall = *in.PostInstall
		}
	case PreingestionBfbCopyInProgress, PreingestionBfbInstallationWait:
		if in.StartedAt == nil {
			return missing("started_at")
		}
		if in.HostBmcIP == nil {
			return missing("host_bmc_ip")
		}
		out.StartedAt, out.HostBmcIP = time.Time(*in.StartedAt), netip.Addr(*in.HostBmcIP)
		mac()
	case PreingestionInitialReset:
		if err := phase(&out.InitialResetPhase); err != nil {
			return err
		}
		if in.LastTime == nil {
			return missing("last_time")
		}
		out.LastTime = time.Time(*in.LastTime)
	case PreingestionInitialBMCReset:
		if err := phase(&out.InitialBmcResetPhase); err != nil {
			return err
		}
	case PreingestionSetNtpServers:
		out.SetAt = timePtr(in.SetAt)
		if in.Attempts != nil {
			out.Attempts = *in.Attempts
		}
	case PreingestionTimeSyncReset:
		if err := phase(&out.TimeSyncResetPhase); err != nil {
			return err
		}
		if in.LastTime == nil {
			return missing("last_time")
		}
		out.LastTime = time.Time(*in.LastTime)
		if in.Attempt != nil {
			out.Attempt = *in.Attempt
		}
	case PreingestionRackFirmwareUpdateWait:
		out.BackendJobID = in.BackendJobID
	case PreingestionNvosPasswordRotation:
		if in.RotationState == nil {
			return missing("rotation_state")
		}
		out.RotationState = *in.RotationState
	case PreingestionUpgradeFirmwareWait:
		if in.TaskID == nil {
			return missing("task_id")
		}
		if in.FinalVersion == nil {
			return missing("final_version")
		}
		if in.UpgradeType == nil {
			return missing("upgrade_type")
		}
		out.TaskID, out.FinalVersion, out.UpgradeType = *in.TaskID, *in.FinalVersion, *in.UpgradeType
		out.PowerDrainsNeeded, out.FirmwareNumber = in.PowerDrainsNeeded, in.FirmwareNumber
	case PreingestionResetForNewFirmware:
		if in.FinalVersion == nil {
			return missing("final_version")
		}
		if in.UpgradeType == nil {
			return missing("upgrade_type")
		}
		out.FinalVersion, out.UpgradeType = *in.FinalVersion, *in.UpgradeType
		out.PowerDrainsNeeded, out.DelayUntil = in.PowerDrainsNeeded, in.DelayUntil
		out.LastPowerDrainOperation = in.LastPowerDrainOperation
	case PreingestionNewFirmwareReportedWait:
		if in.FinalVersion == nil {
			return missing("final_version")
		}
		if in.UpgradeType == nil {
			return missing("upgrade_type")
		}
		out.FinalVersion, out.UpgradeType = *in.FinalVersion, *in.UpgradeType
		out.PreviousResetTime = in.PreviousResetTime
	case PreingestionRecheckVersionsAfterFailure, PreingestionFailed:
		if in.Reason == nil {
			return missing("reason")
		}
		out.Reason = *in.Reason
	default:
		return fmt.Errorf("PreingestionState: unknown variant `%s`", *in.State)
	}
	*s = out
	return nil
}

// ExploredManagedSwitch is Rust's struct of the same name.
type ExploredManagedSwitch struct {
	// The switch's BMC IP.
	BmcIP netip.Addr
	// Exploration report for this switch endpoint.
	Report EndpointExplorationReport
}

// BmcInfo is Rust's `ExploredManagedSwitch::bmc_info`.
func (s *ExploredManagedSwitch) BmcInfo() BmcInfo {
	return BmcInfo{IP: Ptr(s.BmcIP)}
}

type exploredManagedSwitchJSON struct {
	BmcIP  jsonIP                    `json:"BmcIp"`
	Report EndpointExplorationReport `json:"Report"`
}

func (s ExploredManagedSwitch) MarshalJSON() ([]byte, error) {
	return marshalNoEscape(exploredManagedSwitchJSON{jsonIP(s.BmcIP), s.Report})
}

func (s *ExploredManagedSwitch) UnmarshalJSON(data []byte) error {
	var in exploredManagedSwitchJSON
	if err := decodeObject(data, "ExploredManagedSwitch", &in, []string{"BmcIp", "Report"}); err != nil {
		return err
	}
	*s = ExploredManagedSwitch{netip.Addr(in.BmcIP), in.Report}
	return nil
}

// SiteExplorerLastRun is the operator-facing status of the latest site
// explorer run.
type SiteExplorerLastRun struct {
	StartedAt                   time.Time
	FinishedAt                  time.Time
	Success                     bool
	Error                       *string
	FailureCategory             *string
	EndpointExplorations        int64
	EndpointExplorationsSuccess int64
	EndpointExplorationsFailed  int64
	LastSuccessfulFinishedAt    *time.Time
	LastFailedFinishedAt        *time.Time
}

type siteExplorerLastRunJSON struct {
	StartedAt                   *chronoTime `json:"StartedAt"`
	FinishedAt                  *chronoTime `json:"FinishedAt"`
	Success                     bool        `json:"Success"`
	Error                       *string     `json:"Error,omitempty"`
	FailureCategory             *string     `json:"FailureCategory,omitempty"`
	EndpointExplorations        int64       `json:"EndpointExplorations"`
	EndpointExplorationsSuccess int64       `json:"EndpointExplorationsSuccess"`
	EndpointExplorationsFailed  int64       `json:"EndpointExplorationsFailed"`
	LastSuccessfulFinishedAt    *chronoTime `json:"LastSuccessfulFinishedAt,omitempty"`
	LastFailedFinishedAt        *chronoTime `json:"LastFailedFinishedAt,omitempty"`
}

func (r SiteExplorerLastRun) MarshalJSON() ([]byte, error) {
	return marshalNoEscape(siteExplorerLastRunJSON{
		StartedAt:                   chronoPtr(&r.StartedAt),
		FinishedAt:                  chronoPtr(&r.FinishedAt),
		Success:                     r.Success,
		Error:                       r.Error,
		FailureCategory:             r.FailureCategory,
		EndpointExplorations:        r.EndpointExplorations,
		EndpointExplorationsSuccess: r.EndpointExplorationsSuccess,
		EndpointExplorationsFailed:  r.EndpointExplorationsFailed,
		LastSuccessfulFinishedAt:    chronoPtr(r.LastSuccessfulFinishedAt),
		LastFailedFinishedAt:        chronoPtr(r.LastFailedFinishedAt),
	})
}

func (r *SiteExplorerLastRun) UnmarshalJSON(data []byte) error {
	var in siteExplorerLastRunJSON
	if err := decodeObject(data, "SiteExplorerLastRun", &in, []string{
		"StartedAt", "FinishedAt", "Success", "EndpointExplorations",
		"EndpointExplorationsSuccess", "EndpointExplorationsFailed",
	}); err != nil {
		return err
	}
	if in.StartedAt == nil || in.FinishedAt == nil {
		return fmt.Errorf("SiteExplorerLastRun: StartedAt and FinishedAt must not be null")
	}
	*r = SiteExplorerLastRun{
		StartedAt:                   time.Time(*in.StartedAt),
		FinishedAt:                  time.Time(*in.FinishedAt),
		Success:                     in.Success,
		Error:                       in.Error,
		FailureCategory:             in.FailureCategory,
		EndpointExplorations:        in.EndpointExplorations,
		EndpointExplorationsSuccess: in.EndpointExplorationsSuccess,
		EndpointExplorationsFailed:  in.EndpointExplorationsFailed,
		LastSuccessfulFinishedAt:    timePtr(in.LastSuccessfulFinishedAt),
		LastFailedFinishedAt:        timePtr(in.LastFailedFinishedAt),
	}
	return nil
}

// SiteExplorationReport is the data gathered from exploring a site.
type SiteExplorationReport struct {
	// Metadata about the latest site explorer run, if it has run.
	LastRun *SiteExplorerLastRun
	// The endpoints that had been explored.
	Endpoints []ExploredEndpoint
	// The managed hosts which have been explored.
	ManagedHosts []ExploredManagedHost
}

type siteExplorationReportJSON struct {
	LastRun      *SiteExplorerLastRun  `json:"LastRun,omitempty"`
	Endpoints    []ExploredEndpoint    `json:"Endpoints"`
	ManagedHosts []ExploredManagedHost `json:"ManagedHosts"`
}

func (r SiteExplorationReport) MarshalJSON() ([]byte, error) {
	out := siteExplorationReportJSON{r.LastRun, r.Endpoints, r.ManagedHosts}
	if out.Endpoints == nil {
		out.Endpoints = []ExploredEndpoint{}
	}
	if out.ManagedHosts == nil {
		out.ManagedHosts = []ExploredManagedHost{}
	}
	return marshalNoEscape(out)
}

func (r *SiteExplorationReport) UnmarshalJSON(data []byte) error {
	var in siteExplorationReportJSON
	if err := decodeObject(data, "SiteExplorationReport", &in, []string{"Endpoints", "ManagedHosts"}); err != nil {
		return err
	}
	*r = SiteExplorationReport{in.LastRun, in.Endpoints, in.ManagedHosts}
	return nil
}
