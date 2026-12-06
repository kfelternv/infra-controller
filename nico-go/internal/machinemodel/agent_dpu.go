package machinemodel

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
)

// Model pieces RecordDpuNetworkStatus needs: the DPU agent health report
// fix-ups, the "did an observed version change" comparison and the DPU agent
// upgrade policy.

// HealthReportDpuAgentSource is HealthReport::DPU_AGENT_SOURCE
// (crates/health-report/src/lib.rs:64).
const HealthReportDpuAgentSource = "forge-dpu-agent"

// UpdateInAlertSince is HealthReport::update_in_alert_since
// (crates/health-report/src/lib.rs:224): every alert keeps the in_alert_since
// of the alert with the same id and target in the previous report, and gets
// now otherwise.
func (r *HealthReport) UpdateInAlertSince(previous *HealthReport, now time.Time) {
	type key struct {
		id        string
		hasTarget bool
		target    string
	}
	keyOf := func(a HealthProbeAlert) key {
		k := key{id: a.ID}
		if a.Target != nil {
			k.hasTarget, k.target = true, *a.Target
		}
		return k
	}
	previousTimes := map[key]time.Time{}
	if previous != nil {
		for _, a := range previous.Alerts {
			if a.InAlertSince != nil {
				previousTimes[keyOf(a)] = *a.InAlertSince
			}
		}
	}
	for i := range r.Alerts {
		since, ok := previousTimes[keyOf(r.Alerts[i])]
		if !ok {
			since = now
		}
		r.Alerts[i].InAlertSince = &since
	}
}

func dpunetRawIsNone(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

// dpunetOptionalVersion reads an Option<ConfigVersion> field of a raw JSON
// object: nil when the object or the field is absent or null.
func dpunetOptionalVersion(raw json.RawMessage, field string) (*configversion.ConfigVersion, error) {
	if dpunetRawIsNone(raw) {
		return nil, nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}
	value, ok := obj[field]
	if !ok || dpunetRawIsNone(value) {
		return nil, nil
	}
	var text string
	if err := json.Unmarshal(value, &text); err != nil {
		return nil, err
	}
	v, err := configversion.Parse(text)
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func dpunetVersionsDiffer(a, b *configversion.ConfigVersion) bool {
	if a == nil || b == nil {
		return a != b
	}
	return *a != *b
}

// AnyObservedVersionChanged is
// MachineNetworkStatusObservation::any_observed_version_changed
// (crates/api-model/src/machine/network.rs:91), with
// InstanceNetworkStatusObservation::any_observed_version_changed
// (crates/api-model/src/instance/status/network.rs:477) for the instance
// observations, which this package keeps as raw JSON.
func (o MachineNetworkStatusObservation) AnyObservedVersionChanged(other MachineNetworkStatusObservation) (bool, error) {
	selfService, err := dpunetOptionalVersion(o.ServiceVpcNetworkObservation, "network_config_version")
	if err != nil {
		return false, err
	}
	otherService, err := dpunetOptionalVersion(other.ServiceVpcNetworkObservation, "network_config_version")
	if err != nil {
		return false, err
	}
	if dpunetVersionsDiffer(o.NetworkConfigVersion, other.NetworkConfigVersion) || dpunetVersionsDiffer(selfService, otherService) {
		return true, nil
	}

	selfNone, otherNone := dpunetRawIsNone(o.InstanceNetworkObservation), dpunetRawIsNone(other.InstanceNetworkObservation)
	switch {
	case selfNone && otherNone:
		return false, nil
	case selfNone != otherNone:
		return true, nil
	}
	for _, field := range []string{"config_version", "instance_config_version"} {
		a, err := dpunetOptionalVersion(o.InstanceNetworkObservation, field)
		if err != nil {
			return false, err
		}
		b, err := dpunetOptionalVersion(other.InstanceNetworkObservation, field)
		if err != nil {
			return false, err
		}
		if dpunetVersionsDiffer(a, b) {
			return true, nil
		}
	}
	return false, nil
}

// ---------------------------------------------------------------------------
// DPU agent upgrade policy (crates/api-model/src/machine/upgrade_policy.rs)

// AgentUpgradePolicy is how Core decides whether a DPU should upgrade its
// forge-dpu-agent.
type AgentUpgradePolicy string

const (
	AgentUpgradePolicyOff    AgentUpgradePolicy = "Off"
	AgentUpgradePolicyUpOnly AgentUpgradePolicy = "UpOnly"
	AgentUpgradePolicyUpDown AgentUpgradePolicy = "UpDown"
)

// AgentUpgradePolicyFromDB is `From<&str> for AgentUpgradePolicy`: an unknown
// name disables upgrades.
func AgentUpgradePolicyFromDB(name string) AgentUpgradePolicy {
	switch name {
	case "Off", "off":
		return AgentUpgradePolicyOff
	case "UpOnly", "uponly", "up_only":
		return AgentUpgradePolicyUpOnly
	case "UpDown", "updown", "up_down":
		return AgentUpgradePolicyUpDown
	}
	return AgentUpgradePolicyOff
}

// ShouldUpgrade is AgentUpgradePolicy::should_upgrade (:42). Core panics
// (`parse().unwrap()`) on a build version whose commit or hotfix count is not
// a number; that is the error returned here.
func (p AgentUpgradePolicy) ShouldUpgrade(agentVersion, carbideAPIVersion string) (bool, error) {
	switch p {
	case AgentUpgradePolicyUpOnly:
		agent, panicked, err := ParseBuildVersion(agentVersion)
		if panicked {
			return false, err
		}
		if err != nil {
			// An agent with an invalid build version is upgraded.
			return true, nil
		}
		carbide, panicked, err := ParseBuildVersion(carbideAPIVersion)
		if panicked {
			return false, err
		}
		if err != nil {
			return false, nil
		}
		return agent.Compare(carbide) < 0, nil
	case AgentUpgradePolicyUpDown:
		return agentVersion != carbideAPIVersion, nil
	}
	return false, nil
}

// BuildVersion (:118) is a build version in date (v2023.08) or semver
// (v0.0.4) form.
type BuildVersion struct {
	Version string
	Rc      string
	Hotfix  uint64
	Commits uint64
	GitHash string
	IsDirty bool
}

// dpunetParseUsize is `str::parse::<usize>()`: an optional '+' and decimal
// digits.
func dpunetParseUsize(s string) (uint64, error) {
	digits := strings.TrimPrefix(s, "+")
	if digits == "" {
		return 0, fmt.Errorf("cannot parse integer from empty string")
	}
	for _, c := range digits {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("invalid digit found in string")
		}
	}
	v, err := strconv.ParseUint(digits, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("number too large to fit in target type")
	}
	return v, nil
}

// dpunetIsNumeric is char::is_numeric for the first character of a version
// part; build versions are ASCII.
func dpunetIsNumeric(c rune) bool { return c >= '0' && c <= '9' }

// ParseBuildVersion is `TryFrom<&str> for BuildVersion` (:186). panicked is
// set where Core panics instead of returning an error.
func ParseBuildVersion(s string) (v BuildVersion, panicked bool, err error) {
	s, isDirty := strings.CutSuffix(s, "-dirty")
	if s == "" {
		return v, false, errors.New("build version is empty")
	}
	if !strings.HasPrefix(s, "v") {
		return v, false, errors.New("build version should start with a 'v'")
	}
	parts := strings.Split(s[1:], "-")
	if parts[0] == "" {
		return v, false, errors.New("build version should have a version number after 'v'")
	}
	if c := parts[0][0]; c < '0' || c > '9' {
		return v, false, errors.New("build version should start with a digit after 'v'")
	}
	number := func(part string) (uint64, bool) {
		n, perr := dpunetParseUsize(part)
		if perr != nil {
			panicked, err = true, fmt.Errorf("invalid build version %q: %v", s, perr)
			return 0, false
		}
		return n, true
	}
	v = BuildVersion{Version: parts[0], IsDirty: isDirty}
	var ok bool
	switch len(parts) {
	case 1:
	case 2:
		v.Rc = parts[1]
	case 3:
		if parts[1] == "" {
			// `parts[1].chars().next().unwrap()` panics.
			return BuildVersion{}, true, fmt.Errorf("invalid build version %q: empty part", s)
		}
		first := []rune(parts[1])[0]
		if dpunetIsNumeric(first) {
			if v.Commits, ok = number(parts[1]); !ok {
				return BuildVersion{}, panicked, err
			}
			v.GitHash = parts[2]
		} else {
			v.Rc = parts[1]
			if v.Hotfix, ok = number(parts[2]); !ok {
				return BuildVersion{}, panicked, err
			}
		}
	case 4:
		v.Rc = parts[1]
		if v.Commits, ok = number(parts[2]); !ok {
			return BuildVersion{}, panicked, err
		}
		v.GitHash = parts[3]
	case 5:
		v.Rc = parts[1]
		if v.Hotfix, ok = number(parts[2]); !ok {
			return BuildVersion{}, panicked, err
		}
		if v.Commits, ok = number(parts[3]); !ok {
			return BuildVersion{}, panicked, err
		}
		v.GitHash = parts[4]
	default:
		return BuildVersion{}, false, fmt.Errorf("invalid build version. has %d dash-separated parts", len(parts))
	}
	return v, false, nil
}

func (v BuildVersion) isDateVersion() bool { return strings.HasPrefix(v.Version, "20") }

// dpunetParseU32 is `str::parse::<u32>()`.
func dpunetParseU32(s string) (uint32, bool) {
	n, err := dpunetParseUsize(s)
	if err != nil || n > 1<<32-1 {
		return 0, false
	}
	return uint32(n), true
}

// rcNumber is BuildVersion::rc_number: `rc8` and `rc.8`.
func (v BuildVersion) rcNumber() (uint32, bool) {
	rest, ok := strings.CutPrefix(v.Rc, "rc")
	if !ok {
		return 0, false
	}
	rest = strings.TrimPrefix(rest, ".")
	return dpunetParseU32(rest)
}

func dpunetCompare[T uint32 | uint64](a, b T) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// compareRc is BuildVersion::compare_rc: a final release is newer than any
// release candidate.
func (v BuildVersion) compareRc(o BuildVersion) int {
	left, hasLeft := v.rcNumber()
	right, hasRight := o.rcNumber()
	switch {
	case hasLeft && hasRight:
		return dpunetCompare(left, right)
	case hasLeft:
		return -1
	case hasRight:
		return 1
	}
	return 0
}

func (v BuildVersion) parseSemver() ([3]uint32, bool) {
	parts := strings.Split(v.Version, ".")
	var out [3]uint32
	if len(parts) < 3 {
		return out, false
	}
	for i := 0; i < 3; i++ {
		n, ok := dpunetParseU32(parts[i])
		if !ok {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// Compare is `Ord for BuildVersion` (:286): version, rc, hotfix, commits.
func (v BuildVersion) Compare(o BuildVersion) int {
	rest := func() int {
		if c := v.compareRc(o); c != 0 {
			return c
		}
		if c := dpunetCompare(v.Hotfix, o.Hotfix); c != 0 {
			return c
		}
		return dpunetCompare(v.Commits, o.Commits)
	}
	selfDate, otherDate := v.isDateVersion(), o.isDateVersion()
	switch {
	case selfDate && !otherDate:
		return -1
	case !selfDate && otherDate:
		return 1
	case !selfDate && !otherDate:
		a, okA := v.parseSemver()
		b, okB := o.parseSemver()
		if okA && okB {
			for i := 0; i < 3; i++ {
				if c := dpunetCompare(a[i], b[i]); c != 0 {
					return c
				}
			}
			return rest()
		}
	}
	if c := strings.Compare(v.Version, o.Version); c != 0 {
		return c
	}
	return rest()
}
