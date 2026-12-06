package preingestion

// The firmware configuration model: Core's `model::firmware` (Firmware,
// FirmwareComponent, FirmwareEntry, HostFirmwareConfig) and
// `carbide_firmware::config` (FirmwareConfig, FirmwareConfigSnapshot).

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
)

// Firmware is `model::firmware::Firmware`: the firmware known for one
// vendor and model.
type Firmware struct {
	Vendor              explorermodel.BMCVendor
	Model               string
	Components          map[explorermodel.FirmwareComponentType]*FirmwareComponent
	ExplicitStartNeeded bool
	Ordering            []explorermodel.FirmwareComponentType
}

// FirmwareComponent is `model::firmware::FirmwareComponent`.
type FirmwareComponent struct {
	// CurrentVersionReportedAs matches the Redfish inventory id that reports
	// this component's version. Rust uses the `regex` crate; this is Go's
	// regexp (both RE2 syntax).
	CurrentVersionReportedAs  *regexp.Regexp
	PreingestUpgradeWhenBelow *string
	KnownFirmware             []FirmwareEntry
}

// FirmwareFileArtifact is `model::firmware::FirmwareFileArtifact`.
type FirmwareFileArtifact struct {
	Filename *string `json:"filename,omitempty"`
	URL      *string `json:"url,omitempty"`
	SHA256   string  `json:"sha256"`
}

// FirmwareEntry is `model::firmware::FirmwareEntry`. Scout is kept as raw
// JSON: preingestion does not read it.
type FirmwareEntry struct {
	Version                     string                 `json:"version"`
	MandatoryUpgradeFromPriorty *string                `json:"mandatory_upgrade_from_priority"`
	Default                     bool                   `json:"default"`
	Filename                    *string                `json:"filename"`
	Filenames                   []string               `json:"filenames"`
	URL                         *string                `json:"url"`
	Checksum                    *string                `json:"checksum"`
	InstallOnlySpecified        bool                   `json:"install_only_specified"`
	PowerDrainsNeeded           *uint32                `json:"power_drains_needed"`
	PreingestionExclusiveConfig bool                   `json:"preingestion_exclusive_config"`
	PreUpdateResets             bool                   `json:"pre_update_resets"`
	Script                      *string                `json:"script"`
	Files                       []FirmwareFileArtifact `json:"files"`
	Scout                       json.RawMessage        `json:"scout,omitempty"`
}

// ArtifactCount is FirmwareEntry::artifact_count.
func (e *FirmwareEntry) ArtifactCount() int {
	switch {
	case len(e.Files) > 0:
		return len(e.Files)
	case len(e.Filenames) > 0:
		return len(e.Filenames)
	case e.Filename != nil || e.URL != nil:
		return 1
	}
	return 0
}

// GetFilename is FirmwareEntry::get_filename.
func (e *FirmwareEntry) GetFilename(pos uint32) string {
	if len(e.Filenames) == 0 {
		if e.Filename != nil {
			return *e.Filename
		}
		return "/dev/null"
	}
	if int(pos) < len(e.Filenames) {
		return e.Filenames[pos]
	}
	return "/dev/null"
}

// GetURL is FirmwareEntry::get_url.
func (e *FirmwareEntry) GetURL() string {
	if e.URL == nil {
		return legacyNoURLSentinel
	}
	return *e.URL
}

// GetChecksum is FirmwareEntry::get_checksum.
func (e *FirmwareEntry) GetChecksum() string {
	if e.Checksum == nil {
		return ""
	}
	return *e.Checksum
}

// MatchingVersionID is Firmware::matching_version_id.
func (f *Firmware) MatchingVersionID(redfishID string, firmwareType explorermodel.FirmwareComponentType) bool {
	component := f.Components[firmwareType]
	if component == nil || component.CurrentVersionReportedAs == nil {
		return false
	}
	return component.CurrentVersionReportedAs.MatchString(redfishID)
}

// OrderingOrDefault is Firmware::ordering: BMC then UEFI when none is
// configured.
func (f *Firmware) OrderingOrDefault() []explorermodel.FirmwareComponentType {
	if len(f.Ordering) == 0 {
		return []explorermodel.FirmwareComponentType{explorermodel.FirmwareBmc, explorermodel.FirmwareUefi}
	}
	return slices.Clone(f.Ordering)
}

func (f *Firmware) clone() *Firmware {
	out := *f
	out.Ordering = slices.Clone(f.Ordering)
	out.Components = make(map[explorermodel.FirmwareComponentType]*FirmwareComponent, len(f.Components))
	for k, c := range f.Components {
		cc := *c
		cc.KnownFirmware = slices.Clone(c.KnownFirmware)
		out.Components[k] = &cc
	}
	return &out
}

// FindInventory is ExploredEndpoint::find_inventory: the first inventory
// entry matching the component's `current_version_reported_as`.
func FindInventory(endpoint *explorermodel.ExploredEndpoint, fwInfo *Firmware, firmwareType explorermodel.FirmwareComponentType) *explorermodel.Inventory {
	for si := range endpoint.Report.Service {
		inventories := endpoint.Report.Service[si].Inventories
		for ii := range inventories {
			if fwInfo.MatchingVersionID(inventories[ii].ID, firmwareType) {
				return &inventories[ii]
			}
		}
	}
	return nil
}

// FindVersion is ExploredEndpoint::find_version.
func FindVersion(endpoint *explorermodel.ExploredEndpoint, fwInfo *Firmware, firmwareType explorermodel.FirmwareComponentType) *string {
	inventory := FindInventory(endpoint, fwInfo, firmwareType)
	if inventory == nil {
		return nil
	}
	slog.Debug("Found matching firmware version", "bmc_ip_address", endpoint.Address,
		"firmware_type", firmwareType, "version", inventory.Version)
	return inventory.Version
}

// FindAllVersions is ExploredEndpoint::find_all_versions.
func FindAllVersions(endpoint *explorermodel.ExploredEndpoint, fwInfo *Firmware, firmwareType explorermodel.FirmwareComponentType) []string {
	var versions []string
	for _, service := range endpoint.Report.Service {
		for _, inventory := range service.Inventories {
			if fwInfo.MatchingVersionID(inventory.ID, firmwareType) && inventory.Version != nil {
				versions = append(versions, *inventory.Version)
			}
		}
	}
	slog.Debug("Found matching firmware versions", "bmc_ip_address", endpoint.Address,
		"version_count", len(versions), "firmware_type", firmwareType, "versions", versions)
	return versions
}

// HostFirmwareConfig is `model::firmware::HostFirmwareConfig`: one
// `host_firmware_config.config` document.
type HostFirmwareConfig struct {
	Vendor              explorermodel.BMCVendor
	Model               string
	Components          map[explorermodel.FirmwareComponentType]*FirmwareComponent
	ExplicitStartNeeded *bool
	Ordering            []explorermodel.FirmwareComponentType
}

func strictDecode(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

// UnmarshalJSON follows the serde derive: unknown component fields are
// rejected (`deny_unknown_fields`), the regex is compiled.
func (c *FirmwareComponent) UnmarshalJSON(data []byte) error {
	var wire struct {
		CurrentVersionReportedAs  *string         `json:"current_version_reported_as"`
		PreingestUpgradeWhenBelow *string         `json:"preingest_upgrade_when_below"`
		KnownFirmware             []FirmwareEntry `json:"known_firmware"`
	}
	if err := strictDecode(data, &wire); err != nil {
		return err
	}
	*c = FirmwareComponent{PreingestUpgradeWhenBelow: wire.PreingestUpgradeWhenBelow, KnownFirmware: wire.KnownFirmware}
	if wire.CurrentVersionReportedAs != nil {
		re, err := regexp.Compile(*wire.CurrentVersionReportedAs)
		if err != nil {
			return fmt.Errorf("current_version_reported_as: %w", err)
		}
		c.CurrentVersionReportedAs = re
	}
	return nil
}

// UnmarshalJSON follows the serde derive (`deny_unknown_fields`, a files[]
// artifact must set filename or url).
func (e *FirmwareEntry) UnmarshalJSON(data []byte) error {
	type plain FirmwareEntry
	var wire plain
	if err := strictDecode(data, &wire); err != nil {
		return err
	}
	set := func(v *string) bool { return v != nil && strings.TrimSpace(*v) != "" }
	for _, file := range wire.Files {
		if !set(file.Filename) && !set(file.URL) {
			return errors.New("firmware files[] artifact must set filename or url")
		}
	}
	*e = FirmwareEntry(wire)
	return nil
}

func (a *FirmwareFileArtifact) UnmarshalJSON(data []byte) error {
	type plain FirmwareFileArtifact
	var wire plain
	if err := strictDecode(data, &wire); err != nil {
		return err
	}
	*a = FirmwareFileArtifact(wire)
	return nil
}

func (c *HostFirmwareConfig) UnmarshalJSON(data []byte) error {
	var wire struct {
		Vendor              *explorermodel.BMCVendor                                   `json:"vendor"`
		Model               *string                                                    `json:"model"`
		Components          map[explorermodel.FirmwareComponentType]*FirmwareComponent `json:"components"`
		ExplicitStartNeeded *bool                                                      `json:"explicit_start_needed"`
		Ordering            []explorermodel.FirmwareComponentType                      `json:"ordering"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Vendor == nil || wire.Model == nil || wire.Components == nil {
		return errors.New("HostFirmwareConfig: vendor, model and components are required")
	}
	*c = HostFirmwareConfig{Vendor: *wire.Vendor, Model: *wire.Model, Components: wire.Components,
		ExplicitStartNeeded: wire.ExplicitStartNeeded, Ordering: wire.Ordering}
	return nil
}

// FirmwareConfig is `carbide_firmware::FirmwareConfig`: the configured host
// and DPU firmware, keyed "{vendor}:{model lowercased}".
type FirmwareConfig struct {
	baseMap map[string]*Firmware
	// FirmwareDirectory is Core's `firmware_directory`: subdirectories with a
	// metadata.toml each. Merging them needs a TOML parser, which this port
	// does not have; a non-empty directory is reported by CreateSnapshot and
	// not merged.
	FirmwareDirectory string
}

// NewFirmwareConfig is FirmwareConfig::new.
func NewFirmwareConfig(firmwareDir string, hostModels, dpuModels []*Firmware) *FirmwareConfig {
	cfg := &FirmwareConfig{baseMap: map[string]*Firmware{}, FirmwareDirectory: firmwareDir}
	for _, host := range hostModels {
		cfg.baseMap[vendorModelToKey(host.Vendor, host.Model)] = host.clone()
	}
	for _, dpu := range dpuModels {
		cfg.baseMap[vendorModelToKey(dpu.Vendor, explorermodel.DpuModelFromString(dpu.Model).String())] = dpu.clone()
	}
	return cfg
}

func vendorModelToKey(vendor explorermodel.BMCVendor, model string) string {
	return vendor.String() + ":" + strings.ToLower(model)
}

// FirmwareConfigSnapshot is `carbide_firmware::FirmwareConfigSnapshot`.
type FirmwareConfigSnapshot struct {
	data map[string]*Firmware
}

// CreateSnapshot is FirmwareConfig::create_snapshot, without the
// metadata.toml merge (see FirmwareDirectory).
func (c *FirmwareConfig) CreateSnapshot() *FirmwareConfigSnapshot {
	data := make(map[string]*Firmware, len(c.baseMap))
	for key, firmware := range c.baseMap {
		data[key] = firmware.clone()
	}
	if c.FirmwareDirectory != "" {
		slog.Error("not ported to nico-go: carbide_firmware::FirmwareConfig::merge_firmware_configs (metadata.toml); firmware directory is not merged",
			"firmware_directory", c.FirmwareDirectory)
	}
	return &FirmwareConfigSnapshot{data: data}
}

// CreateSnapshotWithOverrides is FirmwareConfig::create_snapshot_with_overrides.
func (c *FirmwareConfig) CreateSnapshotWithOverrides(overrides []HostFirmwareConfig) *FirmwareConfigSnapshot {
	snapshot := c.CreateSnapshot()
	for _, override := range overrides {
		mergeFirmwareOverride(snapshot.data, override)
	}
	return snapshot
}

// mergeFirmwareOverride is merge_firmware_override.
func mergeFirmwareOverride(data map[string]*Firmware, override HostFirmwareConfig) {
	key := vendorModelToKey(override.Vendor, override.Model)
	cur, ok := data[key]
	if !ok {
		data[key] = &Firmware{
			Vendor: override.Vendor, Model: override.Model, Components: override.Components,
			ExplicitStartNeeded: override.ExplicitStartNeeded != nil && *override.ExplicitStartNeeded,
			Ordering:            override.Ordering,
		}
		return
	}
	cur.Vendor, cur.Model = override.Vendor, override.Model
	if override.ExplicitStartNeeded != nil {
		cur.ExplicitStartNeeded = *override.ExplicitStartNeeded
	}
	for _, componentType := range override.Ordering {
		if !slices.Contains(cur.Ordering, componentType) {
			cur.Ordering = append(cur.Ordering, componentType)
		}
	}
	for componentType, overrideComponent := range override.Components {
		curComponent, ok := cur.Components[componentType]
		if !ok {
			cur.Components[componentType] = overrideComponent
			continue
		}
		// merge_component_override
		if overrideComponent.CurrentVersionReportedAs != nil {
			curComponent.CurrentVersionReportedAs = overrideComponent.CurrentVersionReportedAs
		}
		if overrideComponent.PreingestUpgradeWhenBelow != nil {
			curComponent.PreingestUpgradeWhenBelow = overrideComponent.PreingestUpgradeWhenBelow
		}
		if slices.ContainsFunc(overrideComponent.KnownFirmware, func(e FirmwareEntry) bool { return e.Default }) {
			for i := range curComponent.KnownFirmware {
				curComponent.KnownFirmware[i].Default = false
			}
		}
		for _, firmware := range overrideComponent.KnownFirmware {
			// upsert_firmware_entry
			index := slices.IndexFunc(curComponent.KnownFirmware, func(e FirmwareEntry) bool { return e.Version == firmware.Version })
			if index >= 0 {
				curComponent.KnownFirmware[index] = firmware
			} else {
				curComponent.KnownFirmware = append(curComponent.KnownFirmware, firmware)
			}
		}
	}
}

// Find is FirmwareConfigSnapshot::find.
func (s *FirmwareConfigSnapshot) Find(vendor explorermodel.BMCVendor, model string) *Firmware {
	if dpuModel := explorermodel.DpuModelFromString(model); dpuModel != explorermodel.DpuModelUnknown {
		model = dpuModel.String()
	}
	key := vendorModelToKey(vendor, model)
	ret := s.data[key]
	if ret == nil && vendor == explorermodel.BMCVendorLenovoAMI {
		ret = s.data[vendorModelToKey(explorermodel.BMCVendorLenovo, model)]
	}
	slog.Debug("Firmware config lookup completed", "key", key, "found", ret != nil)
	if ret == nil {
		return nil
	}
	return ret.clone()
}

// FindFwInfoForHost is FirmwareConfigSnapshot::find_fw_info_for_host.
func (s *FirmwareConfigSnapshot) FindFwInfoForHost(endpoint *explorermodel.ExploredEndpoint) *Firmware {
	report := &endpoint.Report
	if report.Vendor == nil {
		return nil
	}
	if report.Model != nil {
		if found := s.Find(*report.Vendor, *report.Model); found != nil {
			return found
		}
	}
	if model, ok := report.ModelName(); ok {
		return s.Find(*report.Vendor, model)
	}
	return nil
}

// firmwareCacheFilename is carbide_firmware::artifact_cache::
// firmware_cache_filename: {dir}/{hex sha256 of url}/{last path segment}.
func firmwareCacheFilename(firmwareCacheDirectory, rawURL string) (string, bool) {
	sum := sha256.Sum256([]byte(rawURL))
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme == "" || parsed.Opaque != "" {
		return "", false
	}
	path := parsed.EscapedPath()
	filename := strings.TrimSpace(path[strings.LastIndexByte(path, '/')+1:])
	if filename == "" || filename == "." || filename == ".." {
		return "", false
	}
	return filepath.Join(firmwareCacheDirectory, hex.EncodeToString(sum[:]), filename), true
}

// resolvedFirmwareArtifact is ResolvedFirmwareArtifact; remote is false for
// ResolvedFirmwareArtifactSource::Local.
type resolvedFirmwareArtifact struct {
	localPath string
	remote    bool
	url       string
	sha256    string
}

// resolveFilesFirmwareArtifact is carbide_firmware::
// resolve_files_firmware_artifact. A nil artifact with a nil error means the
// entry has no files[].
func resolveFilesFirmwareArtifact(firmwareCacheDirectory string, firmware *FirmwareEntry, pos uint32) (*resolvedFirmwareArtifact, error) {
	if len(firmware.Files) == 0 {
		return nil, nil
	}
	if int(pos) >= len(firmware.Files) {
		return nil, fmt.Errorf("firmware version %s has no files[] artifact at index %d", firmware.Version, pos)
	}
	artifact := firmware.Files[pos]
	trimmed := func(v *string) string {
		if v == nil {
			return ""
		}
		return strings.TrimSpace(*v)
	}
	rawURL, filename := trimmed(artifact.URL), trimmed(artifact.Filename)
	switch {
	case rawURL != "":
		localPath, ok := firmwareCacheFilename(firmwareCacheDirectory, rawURL)
		if !ok {
			return nil, fmt.Errorf("firmware version %s files[] artifact at index %d URL does not include a filename", firmware.Version, pos)
		}
		return &resolvedFirmwareArtifact{localPath: localPath, remote: true, url: rawURL, sha256: artifact.SHA256}, nil
	case filename != "":
		return &resolvedFirmwareArtifact{localPath: filename}, nil
	}
	return nil, fmt.Errorf("firmware version %s files[] artifact at index %d has no filename or URL", firmware.Version, pos)
}
