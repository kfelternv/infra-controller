package rackcontroller

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// This file is the rack profile model (crates/api-model/src/rack_type.rs)
// as far as the rack controller reads it, and its decoding from the JSON
// form the server keeps `[rack_profiles.<ID>]` in.

// RackCapability is RackCapabilityCompute / RackCapabilitySwitch /
// RackCapabilityPowerShelf (rack_type.rs:290-355): the three structs have
// the same fields.
type RackCapability struct {
	Name       *string
	Count      uint32
	Vendor     *string
	SlotIDs    *[]uint32
	Attributes map[string]string
}

// RackCapabilitiesSet is rack_type.rs:361.
type RackCapabilitiesSet struct {
	Compute    RackCapability
	Switch     RackCapability
	PowerShelf RackCapability
}

// RackFirmwareObjectConfig is rack_type.rs:373.
type RackFirmwareObjectConfig struct {
	URL                   string
	AccessTokenCredential *string
	// FetchTimeout defaults to 30 seconds.
	FetchTimeout time.Duration
}

// RackProfile is rack_type.rs:411.
type RackProfile struct {
	// ProductFamily is trimmed and not empty when set.
	ProductFamily  *string
	FirmwareObject *RackFirmwareObjectConfig
	// RackHardwareType is any text.
	RackHardwareType *string
	// RackHardwareTopology is one of rackHardwareTopologies.
	RackHardwareTopology *string
	// RackHardwareClass is "dev" or "prod".
	RackHardwareClass *string
	Attributes        map[string]string
	RackCapabilities  RackCapabilitiesSet
}

// RackProfileConfig is rack_type.rs:536: the profiles keyed by profile id.
type RackProfileConfig map[string]RackProfile

// rackHardwareTopologies is RackHardwareTopology (rack_type.rs:214).
var rackHardwareTopologies = []string{
	"gb200_nvl36r1_c2g4_topology",
	"gb300_nvl36r1_c2g4_topology",
	"gb200_nvl72r1_c2g4_topology",
	"gb300_nvl72r1_c2g4_topology",
	"vr_nvl8r1_c2g4_rtf_topology",
	"vr_nvl72r1_c2g4_topology",
}

func denyUnknown(m map[string]json.RawMessage, owner string, known ...string) error {
	for _, k := range sortedKeys(m) {
		found := false
		for _, n := range known {
			if k == n {
				found = true
			}
		}
		if !found {
			return fmt.Errorf("unknown field `%s` in %s", k, owner)
		}
	}
	return nil
}

func decodeStringMap(m map[string]json.RawMessage, name string) (map[string]string, error) {
	out := map[string]string{}
	raw, ok := m[name]
	if !ok {
		return out, nil
	}
	fields, err := asObject(raw, "a map")
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	for k, v := range fields {
		s, err := asString(v, "a string")
		if err != nil {
			return nil, fmt.Errorf("%s.%s: %w", name, k, err)
		}
		out[k] = s
	}
	return out, nil
}

func decodeCapability(m map[string]json.RawMessage, name, owner string) (RackCapability, error) {
	raw, err := requiredField(m, name)
	if err != nil {
		return RackCapability{}, err
	}
	fields, err := asObject(raw, "struct "+owner)
	if err != nil {
		return RackCapability{}, fmt.Errorf("%s: %w", name, err)
	}
	wrap := func(err error) error { return fmt.Errorf("%s: %w", name, err) }
	if err := denyUnknown(fields, owner, "name", "count", "vendor", "slot_ids", "attributes"); err != nil {
		return RackCapability{}, wrap(err)
	}
	var out RackCapability
	if out.Name, err = optionalString(fields, "name"); err != nil {
		return out, wrap(err)
	}
	count, err := requiredField(fields, "count")
	if err != nil {
		return out, wrap(err)
	}
	if err := json.Unmarshal(count, &out.Count); err != nil || isJSONNull(count) {
		return out, wrap(fmt.Errorf("count: invalid value %s, expected u32", string(bytes.TrimSpace(count))))
	}
	if out.Vendor, err = optionalString(fields, "vendor"); err != nil {
		return out, wrap(err)
	}
	if slots, ok := fields["slot_ids"]; ok && !isJSONNull(slots) {
		var ids []uint32
		if err := json.Unmarshal(slots, &ids); err != nil {
			return out, wrap(fmt.Errorf("slot_ids: %w", err))
		}
		if ids == nil {
			ids = []uint32{}
		}
		out.SlotIDs = &ids
	}
	if out.Attributes, err = decodeStringMap(fields, "attributes"); err != nil {
		return out, wrap(err)
	}
	return out, nil
}

// decodeConfigDuration reads a duration the config holds as text ("30s",
// "5m", "1h30m": Go duration syntax) or as a number of seconds.
func decodeConfigDuration(raw []byte) (time.Duration, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) > 0 && raw[0] == '"' {
		s, err := asString(raw, "a duration")
		if err != nil {
			return 0, err
		}
		return time.ParseDuration(strings.ReplaceAll(s, " ", ""))
	}
	var seconds float64
	if err := json.Unmarshal(raw, &seconds); err != nil || isJSONNull(raw) {
		return 0, fmt.Errorf("invalid type: %s, expected a duration", describeJSON(raw))
	}
	return time.Duration(seconds * float64(time.Second)), nil
}

func decodeFirmwareObject(raw []byte) (*RackFirmwareObjectConfig, error) {
	m, err := asObject(raw, "struct RackFirmwareObjectConfig")
	if err != nil {
		return nil, err
	}
	if err := denyUnknown(m, "RackFirmwareObjectConfig", "url", "access_token_credential", "fetch_timeout"); err != nil {
		return nil, err
	}
	out := &RackFirmwareObjectConfig{FetchTimeout: 30 * time.Second}
	if out.URL, err = requiredString(m, "url"); err != nil {
		return nil, err
	}
	if u, err := url.Parse(out.URL); err != nil || u.Scheme == "" {
		return nil, fmt.Errorf("url: invalid URL %q", out.URL)
	}
	if out.AccessTokenCredential, err = optionalString(m, "access_token_credential"); err != nil {
		return nil, err
	}
	if out.AccessTokenCredential != nil && *out.AccessTokenCredential == "" {
		return nil, errors.New("firmware artifact access-token credential name must not be empty")
	}
	if timeout, ok := m["fetch_timeout"]; ok {
		if out.FetchTimeout, err = decodeConfigDuration(timeout); err != nil {
			return nil, fmt.Errorf("fetch_timeout: %w", err)
		}
	}
	return out, nil
}

// ParseRackProfile decodes one `[rack_profiles.<ID>]` value from JSON, with
// the rules of serde's derive on RackProfile: unknown fields are rejected
// and rack_capabilities with its three counts is required.
func ParseRackProfile(raw json.RawMessage) (RackProfile, error) {
	var out RackProfile
	m, err := asObject(raw, "struct RackProfile")
	if err != nil {
		return out, err
	}
	if err := denyUnknown(m, "RackProfile", "product_family", "firmware_object", "rack_hardware_type",
		"rack_hardware_topology", "rack_hardware_class", "attributes", "rack_capabilities"); err != nil {
		return out, err
	}
	if out.ProductFamily, err = optionalString(m, "product_family"); err != nil {
		return out, err
	}
	if out.ProductFamily != nil {
		trimmed := strings.TrimSpace(*out.ProductFamily)
		if trimmed == "" {
			return out, errors.New("product_family: rack product family must not be empty")
		}
		out.ProductFamily = &trimmed
	}
	if fw, ok := m["firmware_object"]; ok && !isJSONNull(fw) {
		if out.FirmwareObject, err = decodeFirmwareObject(fw); err != nil {
			return out, fmt.Errorf("firmware_object: %w", err)
		}
	}
	if out.RackHardwareType, err = optionalString(m, "rack_hardware_type"); err != nil {
		return out, err
	}
	if out.RackHardwareTopology, err = optionalString(m, "rack_hardware_topology"); err != nil {
		return out, err
	}
	if t := out.RackHardwareTopology; t != nil {
		known := false
		for _, k := range rackHardwareTopologies {
			known = known || k == *t
		}
		if !known {
			return out, fmt.Errorf("rack_hardware_topology: %w", unknownVariant(*t, rackHardwareTopologies...))
		}
	}
	if out.RackHardwareClass, err = optionalString(m, "rack_hardware_class"); err != nil {
		return out, err
	}
	if c := out.RackHardwareClass; c != nil && *c != "dev" && *c != "prod" {
		return out, fmt.Errorf("rack_hardware_class: %w", unknownVariant(*c, "dev", "prod"))
	}
	if out.Attributes, err = decodeStringMap(m, "attributes"); err != nil {
		return out, err
	}
	rawCaps, err := requiredField(m, "rack_capabilities")
	if err != nil {
		return out, err
	}
	caps, err := asObject(rawCaps, "struct RackCapabilitiesSet")
	if err != nil {
		return out, fmt.Errorf("rack_capabilities: %w", err)
	}
	if err := denyUnknown(caps, "RackCapabilitiesSet", "compute", "switch", "power_shelf"); err != nil {
		return out, fmt.Errorf("rack_capabilities: %w", err)
	}
	if out.RackCapabilities.Compute, err = decodeCapability(caps, "compute", "RackCapabilityCompute"); err != nil {
		return out, fmt.Errorf("rack_capabilities: %w", err)
	}
	if out.RackCapabilities.Switch, err = decodeCapability(caps, "switch", "RackCapabilitySwitch"); err != nil {
		return out, fmt.Errorf("rack_capabilities: %w", err)
	}
	if out.RackCapabilities.PowerShelf, err = decodeCapability(caps, "power_shelf", "RackCapabilityPowerShelf"); err != nil {
		return out, fmt.Errorf("rack_capabilities: %w", err)
	}
	return out, nil
}

// ParseRackProfiles decodes `[rack_profiles]` from the JSON form of each
// profile, keyed by profile id.
func ParseRackProfiles(raw map[string]json.RawMessage) (RackProfileConfig, error) {
	out := RackProfileConfig{}
	for _, id := range sortedKeys(raw) {
		profile, err := ParseRackProfile(raw[id])
		if err != nil {
			return nil, fmt.Errorf("rack_profiles.%s: %w", id, err)
		}
		out[id] = profile
	}
	return out, nil
}

// DefaultRackProfiles returns the profiles of the shipped helm config
// (helm/charts/nico-api/files/carbide-api-config.toml:206-303), the ones
// core.DefaultRackProfileIDs names. Every profile has 16 compute trays and 9
// switches; they differ in family, topology, vendors and power shelf count.
func DefaultRackProfiles() RackProfileConfig {
	type row struct {
		id, family, topology, computeName, computeVendor, powerVendor string
		powerShelves                                                  uint32
	}
	rows := []row{
		{"NVL72", "gb200", "gb200_nvl72r1_c2g4_topology", "", "NVIDIA", "LiteOn", 8},
		{"NVL72_GB300", "gb300", "gb300_nvl72r1_c2g4_topology", "", "Lenovo", "LiteOn", 6},
		{"VR_NVL72R1_C2G4_NVIDIA", "vrnvl72", "vr_nvl72r1_c2g4_topology", "", "NVIDIA", "LiteOn", 4},
		{"VR_NVL72R1_C2G4_NVIDIA_NO_POWERSHELF", "vrnvl72", "vr_nvl72r1_c2g4_topology", "", "NVIDIA", "LiteOn", 0},
		{"GB300_NVL72R1_C2G4_NVIDIA", "gb300", "gb300_nvl72r1_c2g4_topology", "GB300", "NVIDIA", "LiteOn", 6},
		{"GB300_NVL72R1_C2G4_NVIDIA_NO_POWERSHELF", "gb300", "gb300_nvl72r1_c2g4_topology", "GB300", "NVIDIA", "LiteOn", 0},
		{"GB300_NVL72R1_C2G4_LENOVO", "gb300", "gb300_nvl72r1_c2g4_topology", "GB300", "Lenovo", "LiteOn", 6},
		{"GB300_NVL72R1_C2G4_LENOVO_NO_POWERSHELF", "gb300", "gb300_nvl72r1_c2g4_topology", "GB300", "Lenovo", "LiteOn", 0},
		{"GB300_NVL72R1_C2G4_SMC", "gb300", "gb300_nvl72r1_c2g4_topology", "GB300", "Supermicro", "Delta", 6},
		{"GB300_NVL72R1_C2G4_SMC_NO_POWERSHELF", "gb300", "gb300_nvl72r1_c2g4_topology", "GB300", "Supermicro", "Delta", 0},
		{"GB200_NVL72R1_C2G4_NVIDIA", "gb200", "gb200_nvl72r1_c2g4_topology", "GB200", "NVIDIA", "LiteOn", 8},
		{"GB200_NVL72R1_C2G4_NVIDIA_NO_POWERSHELF", "gb200", "gb200_nvl72r1_c2g4_topology", "GB200", "NVIDIA", "LiteOn", 0},
		{"GB200_NVL72R1_C2G4_WIWYNN", "gb200", "gb200_nvl72r1_c2g4_topology", "GB200", "WIWYNN", "LiteOn", 8},
		{"GB200_NVL72R1_C2G4_WIWYNN_NO_POWERSHELF", "gb200", "gb200_nvl72r1_c2g4_topology", "GB200", "WIWYNN", "LiteOn", 0},
	}
	out := RackProfileConfig{}
	for _, r := range rows {
		r := r
		compute := RackCapability{Count: 16, Vendor: &r.computeVendor, Attributes: map[string]string{}}
		if r.computeName != "" {
			compute.Name = &r.computeName
		}
		nvidia := "NVIDIA"
		out[r.id] = RackProfile{
			ProductFamily:        &r.family,
			RackHardwareTopology: &r.topology,
			Attributes:           map[string]string{},
			RackCapabilities: RackCapabilitiesSet{
				Compute:    compute,
				Switch:     RackCapability{Count: 9, Vendor: &nvidia, Attributes: map[string]string{}},
				PowerShelf: RackCapability{Count: r.powerShelves, Vendor: &r.powerVendor, Attributes: map[string]string{}},
			},
		}
	}
	return out
}
