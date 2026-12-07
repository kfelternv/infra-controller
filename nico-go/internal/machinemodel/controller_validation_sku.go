package machinemodel

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// SKU model (crates/api-model/src/sku.rs), the hardware inventory the SKU
// generator reads (crates/api-model/src/hardware_info.rs and
// machine/capabilities.rs) and the SKU validation health reports
// (crates/health-report/src/lib.rs).

// SkuVersionWithDriveLocation is SKU_VERSION_WITH_DRIVE_LOCATION (sku.rs:264).
const SkuVersionWithDriveLocation uint32 = 5

// HealthProbeIDSkuValidation is HealthProbeId::sku_validation().
const HealthProbeIDSkuValidation = "SkuValidation"

// Sku is model::sku::Sku (sku.rs:31), one row of machine_skus.
type Sku struct {
	SchemaVersion uint32
	ID            string
	Description   string
	Created       time.Time
	Updated       *time.Time
	Components    SkuComponents
	DeviceType    *string
}

// SkuComponents is model::sku::SkuComponents (sku.rs:96).
type SkuComponents struct {
	Chassis           SkuComponentChassis             `json:"chassis"`
	Cpus              []SkuComponentCpu               `json:"cpus"`
	Gpus              []SkuComponentGpu               `json:"gpus"`
	Memory            []SkuComponentMemory            `json:"memory"`
	InfinibandDevices []SkuComponentInfinibandDevices `json:"infiniband_devices"`
	Storage           []SkuComponentStorage           `json:"storage"`
	Tpm               *SkuComponentTpm                `json:"tpm"`
}

// MarshalJSON writes empty lists the way serde writes an empty Vec.
func (c SkuComponents) MarshalJSON() ([]byte, error) {
	type plain SkuComponents
	out := plain(c)
	if out.Cpus == nil {
		out.Cpus = []SkuComponentCpu{}
	}
	if out.Gpus == nil {
		out.Gpus = []SkuComponentGpu{}
	}
	if out.Memory == nil {
		out.Memory = []SkuComponentMemory{}
	}
	if out.InfinibandDevices == nil {
		out.InfinibandDevices = []SkuComponentInfinibandDevices{}
	}
	if out.Storage == nil {
		out.Storage = []SkuComponentStorage{}
	}
	return json.Marshal(out)
}

type SkuComponentChassis struct {
	Vendor       string `json:"vendor"`
	Model        string `json:"model"`
	Architecture string `json:"architecture"`
}

type SkuComponentCpu struct {
	Vendor      string `json:"vendor"`
	Model       string `json:"model"`
	ThreadCount uint32 `json:"thread_count"`
	Count       uint32 `json:"count"`
}

type SkuComponentGpu struct {
	Vendor      string `json:"vendor"`
	Model       string `json:"model"`
	TotalMemory string `json:"total_memory"`
	Count       uint32 `json:"count"`
}

// String is `Display for SkuComponentGpu`.
func (g SkuComponentGpu) String() string {
	return fmt.Sprintf("%dx%s/%s", g.Count, g.Vendor, g.Model)
}

type SkuComponentMemory struct {
	MemoryType string `json:"memory_type"`
	CapacityMb uint32 `json:"capacity_mb"`
	Count      uint32 `json:"count"`
}

type SkuComponentInfinibandDevices struct {
	Vendor          string   `json:"vendor"`
	Model           string   `json:"model"`
	Count           uint32   `json:"count"`
	InactiveDevices []uint32 `json:"inactive_devices"`
}

func (d SkuComponentInfinibandDevices) MarshalJSON() ([]byte, error) {
	type plain SkuComponentInfinibandDevices
	out := plain(d)
	if out.InactiveDevices == nil {
		out.InactiveDevices = []uint32{}
	}
	return json.Marshal(out)
}

type SkuComponentStorage struct {
	Model       string   `json:"model"`
	Count       uint32   `json:"count"`
	MinSizeMb   *uint32  `json:"min_size_mb,omitempty"`
	MaxSizeMb   *uint32  `json:"max_size_mb,omitempty"`
	PciPatterns []string `json:"pci_patterns,omitempty"`
}

// rustDebugStrings is `{:?}` of a Vec<String>.
func rustDebugStrings(in []string) string {
	parts := make([]string, len(in))
	for i, s := range in {
		parts[i] = strconv.Quote(s)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// rustDebugU32s is `{:?}` of a Vec<u32>.
func rustDebugU32s(in []uint32) string {
	parts := make([]string, len(in))
	for i, v := range in {
		parts[i] = strconv.FormatUint(uint64(v), 10)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// storageSizeRange is `Display for StorageSizeRange` (sku.rs:219).
func storageSizeRange(min, max *uint32) string {
	part := func(v *uint32) string {
		if v == nil {
			return "*"
		}
		return strconv.FormatUint(uint64(*v), 10)
	}
	return part(min) + "-" + part(max)
}

// String is `Display for SkuComponentStorage` (sku.rs:201).
func (s SkuComponentStorage) String() string {
	out := fmt.Sprintf("model: %s count %d", s.Model, s.Count)
	if s.MinSizeMb != nil || s.MaxSizeMb != nil {
		out += fmt.Sprintf(" size %s MB", storageSizeRange(s.MinSizeMb, s.MaxSizeMb))
	}
	if len(s.PciPatterns) != 0 {
		out += " pci " + rustDebugStrings(s.PciPatterns)
	}
	return out
}

type SkuComponentTpm struct {
	Vendor  string `json:"vendor"`
	Version string `json:"version"`
}

// SkuStatus is model::sku::SkuStatus (sku.rs:245), the machines.hw_sku_status
// column.
type SkuStatus struct {
	VerifyRequestTime   *time.Time `json:"verify_request_time"`
	LastMatchAttempt    *time.Time `json:"last_match_attempt"`
	LastGenerateAttempt *time.Time `json:"last_generate_attempt"`
}

// SkuStatus is the machine's `status.hw_sku`: nil when the hw_sku_status
// column is NULL.
func (m *Machine) SkuStatus() (*SkuStatus, error) {
	raw := m.Row.HwSkuStatus
	if len(raw) == 0 || strings.TrimSpace(string(raw)) == "null" {
		return nil, nil
	}
	var status SkuStatus
	if err := json.Unmarshal(raw, &status); err != nil {
		return nil, columnErr("hw_sku_status", err)
	}
	return &status, nil
}

// SkuEqualComponents is `PartialEq for SkuComponents`: every component
// field, including collection order.
func SkuEqualComponents(a, b SkuComponents) bool {
	x, errA := json.Marshal(a)
	y, errB := json.Marshal(b)
	return errA == nil && errB == nil && string(x) == string(y)
}

func u32Less(a, b *uint32) (less, equal bool) {
	switch {
	case a == nil && b == nil:
		return false, true
	case a == nil:
		return true, false
	case b == nil:
		return false, false
	}
	return *a < *b, *a == *b
}

// skuStorageLess is the derived `Ord for SkuComponentStorage`.
func skuStorageLess(a, b SkuComponentStorage) bool {
	if a.Model != b.Model {
		return a.Model < b.Model
	}
	if a.Count != b.Count {
		return a.Count < b.Count
	}
	if less, equal := u32Less(a.MinSizeMb, b.MinSizeMb); !equal {
		return less
	}
	if less, equal := u32Less(a.MaxSizeMb, b.MaxSizeMb); !equal {
		return less
	}
	for i := 0; i < len(a.PciPatterns) && i < len(b.PciPatterns); i++ {
		if a.PciPatterns[i] != b.PciPatterns[i] {
			return a.PciPatterns[i] < b.PciPatterns[i]
		}
	}
	return len(a.PciPatterns) < len(b.PciPatterns)
}

// skuIbLess is the derived `Ord for SkuComponentInfinibandDevices`.
func skuIbLess(a, b SkuComponentInfinibandDevices) bool {
	if a.Vendor != b.Vendor {
		return a.Vendor < b.Vendor
	}
	if a.Model != b.Model {
		return a.Model < b.Model
	}
	if a.Count != b.Count {
		return a.Count < b.Count
	}
	for i := 0; i < len(a.InactiveDevices) && i < len(b.InactiveDevices); i++ {
		if a.InactiveDevices[i] != b.InactiveDevices[i] {
			return a.InactiveDevices[i] < b.InactiveDevices[i]
		}
	}
	return len(a.InactiveDevices) < len(b.InactiveDevices)
}

func skuIbEqual(a, b SkuComponentInfinibandDevices) bool {
	return !skuIbLess(a, b) && !skuIbLess(b, a)
}

// ---------------------------------------------------------------------------
// diff_skus (sku.rs:270)

// DiffSkus is diff_skus: the differences of an actual SKU against an
// expected one. The version check is done on the expected SKU, so the order
// of the arguments matters.
//
// Core iterates hash maps for the "missing" GPU and InfiniBand lines, so
// their relative order is unspecified there; here they are in key order.
// Storage PCI patterns are compiled with Go's regexp (RE2 syntax, as Rust's
// regex crate); the text of an "Invalid storage PCI pattern" error is Go's.
func DiffSkus(actual, expected *Sku) []string {
	diffs := []string{}

	if actual.Components.Chassis.Model != expected.Components.Chassis.Model {
		diffs = append(diffs, fmt.Sprintf(`Actual chassis model "%s" does not match expected "%s"`,
			actual.Components.Chassis.Model, expected.Components.Chassis.Model))
	}
	if actual.Components.Chassis.Architecture != expected.Components.Chassis.Architecture {
		diffs = append(diffs, fmt.Sprintf(`Actual chassis architecture "%s" does not match expected "%s"`,
			actual.Components.Chassis.Architecture, expected.Components.Chassis.Architecture))
	}

	var expectedCPUCount, actualCPUCount, expectedThreadCount, actualThreadCount uint64
	for _, c := range expected.Components.Cpus {
		expectedCPUCount += uint64(c.Count)
		expectedThreadCount += uint64(c.ThreadCount)
	}
	for _, c := range actual.Components.Cpus {
		actualCPUCount += uint64(c.Count)
		actualThreadCount += uint64(c.ThreadCount)
	}
	if expectedCPUCount != actualCPUCount {
		diffs = append(diffs, fmt.Sprintf("Number of CPUs (%d) does not match expected (%d)", actualCPUCount, expectedCPUCount))
	}
	if expectedThreadCount != actualThreadCount {
		diffs = append(diffs, fmt.Sprintf("Number of CPU threads (%d) does not match expected (%d)", actualThreadCount, expectedThreadCount))
	}

	// FORGE-6856: Disable checking of VRAM because the value can change if
	// ECC mode is enabled on the GPU.
	expectedGpus := map[string]SkuComponentGpu{}
	for _, gpu := range expected.Components.Gpus {
		expectedGpus[gpu.Model] = gpu
	}
	for _, actualGpu := range actual.Components.Gpus {
		expectedGpu, ok := expectedGpus[actualGpu.Model]
		if !ok {
			diffs = append(diffs, fmt.Sprintf("Unexpected GPU config (%s) found", actualGpu))
			continue
		}
		delete(expectedGpus, actualGpu.Model)
		if actualGpu.Count != expectedGpu.Count {
			diffs = append(diffs, fmt.Sprintf("Expected gpu count (%d) does not match actual (%d) for gpu model (%s)",
				expectedGpu.Count, actualGpu.Count, expectedGpu.Model))
		}
	}
	missingGpus := make([]string, 0, len(expectedGpus))
	for model := range expectedGpus {
		missingGpus = append(missingGpus, model)
	}
	sort.Strings(missingGpus)
	for _, model := range missingGpus {
		diffs = append(diffs, fmt.Sprintf("Missing GPU config: %s", expectedGpus[model]))
	}

	type ibKey struct{ vendor, model string }
	expectedIb := map[ibKey]SkuComponentInfinibandDevices{}
	for _, ib := range expected.Components.InfinibandDevices {
		expectedIb[ibKey{ib.Vendor, ib.Model}] = ib
	}
	for _, actualIb := range actual.Components.InfinibandDevices {
		key := ibKey{actualIb.Vendor, actualIb.Model}
		expectedDev, ok := expectedIb[key]
		if !ok {
			diffs = append(diffs, fmt.Sprintf(`Unexpected %d InfiniBand devices of Vendor: "%s" and Model: "%s"`,
				actualIb.Count, actualIb.Vendor, actualIb.Model))
			continue
		}
		delete(expectedIb, key)
		if !skuIbEqual(expectedDev, actualIb) {
			msg := fmt.Sprintf(`Configuration mismatch for InfiniBand devices of Vendor: "%s" and Model: "%s". `, expectedDev.Vendor, expectedDev.Model)
			msg += fmt.Sprintf(`Expected "count: %d, inactive_devices: %s". `, expectedDev.Count, rustDebugU32s(expectedDev.InactiveDevices))
			msg += fmt.Sprintf(`Actual "count: %d, inactive_devices: %s". `, actualIb.Count, rustDebugU32s(actualIb.InactiveDevices))
			diffs = append(diffs, msg)
		}
	}
	missingIb := make([]ibKey, 0, len(expectedIb))
	for key := range expectedIb {
		missingIb = append(missingIb, key)
	}
	sort.Slice(missingIb, func(i, j int) bool {
		if missingIb[i].vendor != missingIb[j].vendor {
			return missingIb[i].vendor < missingIb[j].vendor
		}
		return missingIb[i].model < missingIb[j].model
	})
	for _, key := range missingIb {
		ib := expectedIb[key]
		diffs = append(diffs, fmt.Sprintf(`Missing %d InfiniBand devices of Vendor: "%s" and Model: "%s"`, ib.Count, ib.Vendor, ib.Model))
	}

	// Each product is below 2^64; Core sums in u128. A sum of real inventory
	// is far below 2^64.
	var actualTotalMemory, expectedTotalMemory uint64
	for _, m := range actual.Components.Memory {
		actualTotalMemory += uint64(m.CapacityMb) * uint64(m.Count)
	}
	for _, m := range expected.Components.Memory {
		expectedTotalMemory += uint64(m.CapacityMb) * uint64(m.Count)
	}
	if expectedTotalMemory != actualTotalMemory {
		diffs = append(diffs, fmt.Sprintf("Actual memory (%d) differs from expected (%d)", actualTotalMemory, expectedTotalMemory))
	}

	if expected.SchemaVersion >= SkuVersionWithDriveLocation {
		diffs = diffStorageByLocation(actual, expected, diffs)
	} else {
		diffs = diffStorageByModel(actual, expected, diffs)
	}

	// Vendor and Model fields do not contain useful information. We really
	// only care about the spec version supported and that a TPM exists.
	actualTpm, expectedTpm := actual.Components.Tpm, expected.Components.Tpm
	switch {
	case actualTpm == nil && expectedTpm == nil:
	case actualTpm == nil:
		diffs = append(diffs, fmt.Sprintf("Missing a TPM module: version: %s", expectedTpm.Version))
	case expectedTpm == nil:
		diffs = append(diffs, fmt.Sprintf("Found unexpected TPM config: version: %s", actualTpm.Version))
	default:
		if actualTpm.Version != expectedTpm.Version {
			diffs = append(diffs, fmt.Sprintf("Expected TPM version (%s) does not match actual (%s)", expectedTpm.Version, actualTpm.Version))
		}
	}
	return diffs
}

// diffStorageByModel is diff_storage_by_model (sku.rs:458): the legacy
// (schema version < 5) comparison by model and count.
func diffStorageByModel(actual, expected *Sku, diffs []string) []string {
	// v5 actual SKUs have one entry per drive; aggregate by model.
	actualStorage := map[string]SkuComponentStorage{}
	for _, s := range actual.Components.Storage {
		if e, ok := actualStorage[s.Model]; ok {
			e.Count += s.Count
			actualStorage[s.Model] = e
		} else {
			actualStorage[s.Model] = s
		}
	}
	for _, es := range expected.Components.Storage {
		if as, ok := actualStorage[es.Model]; ok {
			delete(actualStorage, es.Model)
			if as.Count != es.Count {
				diffs = append(diffs, fmt.Sprintf("Expected device count (%d) does not match actual (%d) for storage model (%s)", es.Count, as.Count, as.Model))
			}
		} else {
			diffs = append(diffs, fmt.Sprintf("Missing storage config: %s", es))
		}
	}
	models := make([]string, 0, len(actualStorage))
	for model := range actualStorage {
		models = append(models, model)
	}
	sort.Strings(models)
	for _, model := range models {
		diffs = append(diffs, fmt.Sprintf("Found unexpected storage config: %s", actualStorage[model]))
	}
	return diffs
}

// discoveredDrive is DiscoveredDrive (sku.rs:491).
type discoveredDrive struct {
	path   *string
	sizeMb *uint32
}

func (d discoveredDrive) describe() string {
	path := "<unknown>"
	if d.path != nil {
		path = *d.path
	}
	if d.sizeMb != nil {
		return fmt.Sprintf("path %s, size %d MB", path, *d.sizeMb)
	}
	return fmt.Sprintf("path %s, size <unknown>", path)
}

func (d discoveredDrive) sizeInRange(min, max *uint32) bool {
	// Fail safe: an unknown size can only satisfy a group that configures
	// no size bounds.
	if d.sizeMb == nil {
		return min == nil && max == nil
	}
	return (min == nil || *d.sizeMb >= *min) && (max == nil || *d.sizeMb <= *max)
}

func containsInt(list []int, v int) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// augmentDrive is augment_drive (sku.rs:517): Kuhn's augmenting path.
func augmentDrive(drive int, slotGroup []int, eligibility [][]int, slotToDrive []int, visited []bool) bool {
	for s := range slotGroup {
		if visited[s] || !containsInt(eligibility[slotGroup[s]], drive) {
			continue
		}
		visited[s] = true
		freed := slotToDrive[s] < 0 || augmentDrive(slotToDrive[s], slotGroup, eligibility, slotToDrive, visited)
		if freed {
			slotToDrive[s] = drive
			return true
		}
	}
	return false
}

// diffStorageByLocation is diff_storage_by_location (sku.rs:553): the
// schema version >= 5 comparison by drive size range, count and PCI
// location.
func diffStorageByLocation(actual, expected *Sku, diffs []string) []string {
	drives := make([]discoveredDrive, len(actual.Components.Storage))
	for i := range actual.Components.Storage {
		s := &actual.Components.Storage[i]
		if len(s.PciPatterns) > 0 {
			drives[i].path = &s.PciPatterns[0]
		}
		drives[i].sizeMb = s.MinSizeMb
	}

	// Location-constrained groups before generic (size-only) ones.
	var groups []*SkuComponentStorage
	for i := range expected.Components.Storage {
		if len(expected.Components.Storage[i].PciPatterns) != 0 {
			groups = append(groups, &expected.Components.Storage[i])
		}
	}
	for i := range expected.Components.Storage {
		if len(expected.Components.Storage[i].PciPatterns) == 0 {
			groups = append(groups, &expected.Components.Storage[i])
		}
	}

	eligibility := make([][]int, 0, len(groups))
	for _, es := range groups {
		var eligible []int
		if len(es.PciPatterns) == 0 {
			for i, drive := range drives {
				if drive.sizeInRange(es.MinSizeMb, es.MaxSizeMb) {
					eligible = append(eligible, i)
				}
			}
		} else {
			compiled := make([]*regexp.Regexp, len(es.PciPatterns))
			for i, pattern := range es.PciPatterns {
				re, err := regexp.Compile(pattern)
				if err != nil {
					diffs = append(diffs, fmt.Sprintf("Invalid storage PCI pattern \"%s\": %s", pattern, err))
					continue
				}
				compiled[i] = re
			}
			for i, drive := range drives {
				if drive.path == nil {
					continue
				}
				for _, re := range compiled {
					if re != nil && re.MatchString(*drive.path) {
						eligible = append(eligible, i)
						break
					}
				}
			}
			for i, re := range compiled {
				if re == nil {
					continue
				}
				found := false
				for _, d := range drives {
					if d.path != nil && re.MatchString(*d.path) {
						found = true
						break
					}
				}
				if !found {
					diffs = append(diffs, fmt.Sprintf("Expected storage drive at PCI location /%s/ not found", es.PciPatterns[i]))
				}
			}
		}
		eligibility = append(eligibility, eligible)
	}

	// Expand each group into `count` slots and find a maximum matching.
	var slotGroup []int
	for g, es := range groups {
		for i := uint32(0); i < es.Count; i++ {
			slotGroup = append(slotGroup, g)
		}
	}
	slotToDrive := make([]int, len(slotGroup))
	for i := range slotToDrive {
		slotToDrive[i] = -1
	}
	for drive := range drives {
		visited := make([]bool, len(slotGroup))
		augmentDrive(drive, slotGroup, eligibility, slotToDrive, visited)
	}

	driveToGroup := make([]int, len(drives))
	for i := range driveToGroup {
		driveToGroup[i] = -1
	}
	assignedPerGroup := make([]uint32, len(groups))
	for s, occupant := range slotToDrive {
		if occupant >= 0 {
			driveToGroup[occupant] = slotGroup[s]
			assignedPerGroup[slotGroup[s]]++
		}
	}

	// Report groups that could not be fully satisfied.
	for g, es := range groups {
		if assignedPerGroup[g] == es.Count {
			continue
		}
		if len(es.PciPatterns) == 0 {
			diffs = append(diffs, fmt.Sprintf("Expected %d storage drive(s) (%s) but found %d matching the size range", es.Count, *es, assignedPerGroup[g]))
		} else if len(eligibility[g]) != 0 {
			diffs = append(diffs, fmt.Sprintf("Expected %d storage drive(s) (%s) but matched %d at those PCI locations", es.Count, *es, assignedPerGroup[g]))
		}
	}

	// Report size mismatches for drives claimed by a location-constrained
	// group.
	for i, drive := range drives {
		g := driveToGroup[i]
		if g < 0 {
			continue
		}
		es := groups[g]
		if len(es.PciPatterns) != 0 && !drive.sizeInRange(es.MinSizeMb, es.MaxSizeMb) {
			diffs = append(diffs, fmt.Sprintf("Storage drive (%s) is outside expected size range %s MB", drive.describe(), storageSizeRange(es.MinSizeMb, es.MaxSizeMb)))
		}
	}

	// Any drive not claimed by a group is unexpected.
	for i, drive := range drives {
		if driveToGroup[i] < 0 {
			diffs = append(diffs, fmt.Sprintf("Found unexpected storage drive (%s)", drive.describe()))
		}
	}
	return diffs
}

// ---------------------------------------------------------------------------
// Hardware inventory the SKU generator reads

// SkuHardwareInfo is the part of model::hardware_info::HardwareInfo
// (hardware_info.rs:34) SKU generation reads. Unlike serde it does not
// reject inventory entries with missing required fields.
type SkuHardwareInfo struct {
	InfinibandInterfaces []SkuHwInfinibandInterface `json:"infiniband_interfaces"`
	CPUInfo              []SkuHwCPUInfo             `json:"cpu_info"`
	BlockDevices         []SkuHwBlockDevice         `json:"block_devices"`
	MachineType          string                     `json:"machine_type"`
	NvmeDevices          []SkuHwNvmeDevice          `json:"nvme_devices"`
	DmiData              *SkuHwDmiData              `json:"dmi_data"`
	Gpus                 []SkuHwGpu                 `json:"gpus"`
	MemoryDevices        []SkuHwMemoryDeviceGroup   `json:"memory_devices"`
	TpmDescription       *SkuHwTpmDescription       `json:"tpm_description"`
}

type SkuHwPciProperties struct {
	Vendor      string  `json:"vendor"`
	Description *string `json:"description"`
	Slot        *string `json:"slot"`
}

type SkuHwInfinibandInterface struct {
	GUID          string              `json:"guid"`
	PciProperties *SkuHwPciProperties `json:"pci_properties"`
}

type SkuHwCPUInfo struct {
	Model   string `json:"model"`
	Vendor  string `json:"vendor"`
	Sockets uint32 `json:"sockets"`
	Cores   uint32 `json:"cores"`
	Threads uint32 `json:"threads"`
}

type SkuHwBlockDevice struct {
	Model      string `json:"model"`
	Serial     string `json:"serial"`
	DeviceType string `json:"device_type"`
}

type SkuHwNvmeDevice struct {
	Model   string  `json:"model"`
	Serial  string  `json:"serial"`
	SizeMb  *uint32 `json:"size_mb"`
	PciPath *string `json:"pci_path"`
}

type SkuHwDmiData struct {
	ProductName string `json:"product_name"`
	SysVendor   string `json:"sys_vendor"`
}

type SkuHwGpu struct {
	Name        string `json:"name"`
	TotalMemory string `json:"total_memory"`
}

// SkuHwMemoryDeviceGroup is MemoryDeviceGroup; a missing count is 1.
type SkuHwMemoryDeviceGroup struct {
	SizeMb  *uint32 `json:"size_mb"`
	MemType *string `json:"mem_type"`
	Count   *uint32 `json:"count"`
}

func (g SkuHwMemoryDeviceGroup) count() uint32 {
	if g.Count == nil {
		return 1
	}
	return *g.Count
}

type SkuHwTpmDescription struct {
	Vendor  string `json:"vendor"`
	TpmSpec string `json:"tpm_spec"`
}

// IsDgxH100 is HardwareInfo::is_dgx_h100 (hardware_info.rs:488).
func (h *SkuHardwareInfo) IsDgxH100() bool {
	return h.DmiData != nil && h.DmiData.SysVendor == "NVIDIA" && h.DmiData.ProductName == "DGXH100"
}

// SkuHardwareInfo decodes the machine's `status.hardware_info`; nil without
// a topology.
func (m *Machine) SkuHardwareInfo() (*SkuHardwareInfo, error) {
	raw := m.HardwareInfo
	if len(raw) == 0 || strings.TrimSpace(string(raw)) == "null" {
		return nil, nil
	}
	var info SkuHardwareInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return nil, err
	}
	return &info, nil
}

// skuIbStatusObservation is the part of MachineInfinibandStatusObservation
// the InfiniBand capability reads.
type skuIbStatusObservation struct {
	IbInterfaces []struct {
		GUID string `json:"guid"`
		Lid  uint16 `json:"lid"`
	} `json:"ib_interfaces"`
}

func (m *Machine) skuIbStatus() (*skuIbStatusObservation, error) {
	raw := m.Row.InfinibandStatusObservation
	if len(raw) == 0 || strings.TrimSpace(string(raw)) == "null" {
		return nil, nil
	}
	var obs skuIbStatusObservation
	if err := json.Unmarshal(raw, &obs); err != nil {
		return nil, columnErr("infiniband_status_observation", err)
	}
	return &obs, nil
}

// skuInfinibandDevices is
// MachineCapabilityInfiniband::from_ib_interfaces_and_status
// (capabilities.rs:169) mapped to SkuComponentInfinibandDevices. Core
// returns the capabilities in hash order; the callers that do not sort them
// (SKU versions 0 and 1) get them sorted here.
func skuInfinibandDevices(interfaces []SkuHwInfinibandInterface, status *skuIbStatusObservation) []SkuComponentInfinibandDevices {
	sorted := make([]*SkuHwInfinibandInterface, len(interfaces))
	for i := range interfaces {
		sorted[i] = &interfaces[i]
	}
	slot := func(iface *SkuHwInfinibandInterface) string {
		if iface.PciProperties == nil || iface.PciProperties.Slot == nil {
			return ""
		}
		return *iface.PciProperties.Slot
	}
	sort.SliceStable(sorted, func(i, j int) bool { return slot(sorted[i]) < slot(sorted[j]) })

	byName := map[string]*SkuComponentInfinibandDevices{}
	for _, iface := range sorted {
		// Skip any interface where we can't get PCI details.
		if iface.PciProperties == nil || iface.PciProperties.Description == nil {
			continue
		}
		name := *iface.PciProperties.Description
		// Check if we have an observation for this device on UFM.
		active := false
		if status != nil {
			for _, port := range status.IbInterfaces {
				if port.GUID == iface.GUID {
					active = port.Lid != 0xffff
					break
				}
			}
		}
		dev, ok := byName[name]
		if !ok {
			dev = &SkuComponentInfinibandDevices{Vendor: iface.PciProperties.Vendor, Model: name, InactiveDevices: []uint32{}}
			byName[name] = dev
		}
		dev.Count++
		if !active {
			dev.InactiveDevices = append(dev.InactiveDevices, dev.Count-1)
		}
	}
	out := make([]SkuComponentInfinibandDevices, 0, len(byName))
	for _, dev := range byName {
		out = append(out, *dev)
	}
	sort.Slice(out, func(i, j int) bool { return skuIbLess(out[i], out[j]) })
	return out
}

func saturatingAddU32(a, b uint32) uint32 {
	if a+b < a {
		return ^uint32(0)
	}
	return a + b
}

// skuMemoryComponents is memory_components_from_hardware_info (sku.rs:475):
// the components in (type, capacity) order and the total in MB.
func skuMemoryComponents(info *SkuHardwareInfo) ([]SkuComponentMemory, uint64) {
	type key struct {
		memType string
		cap     uint32
	}
	components := map[key]*SkuComponentMemory{}
	var total uint64
	for _, mem := range info.MemoryDevices {
		if mem.SizeMb == nil {
			continue
		}
		add := uint64(*mem.SizeMb) * uint64(mem.count())
		if total+add < total {
			total = ^uint64(0)
		} else {
			total += add
		}
		k := key{cap: *mem.SizeMb}
		if mem.MemType != nil {
			k.memType = *mem.MemType
		}
		if entry, ok := components[k]; ok {
			entry.Count = saturatingAddU32(entry.Count, mem.count())
		} else {
			components[k] = &SkuComponentMemory{CapacityMb: k.cap, MemoryType: k.memType, Count: mem.count()}
		}
	}
	out := make([]SkuComponentMemory, 0, len(components))
	for _, c := range components {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].MemoryType != out[j].MemoryType {
			return out[i].MemoryType < out[j].MemoryType
		}
		return out[i].CapacityMb < out[j].CapacityMb
	})
	return out, total
}

// SkuCapacityString is carbide_utils::sku::capacity_string (utils/src/sku.rs:17):
// byte_unit's appropriate binary unit of size_mb MiB, written as byte_unit's
// `Display for AdjustedByte` writes it ("512 GiB", "1.5 TiB").
func SkuCapacityString(sizeMb uint64) string {
	const mib = 1 << 20
	if sizeMb > (^uint64(0))/mib {
		return "Invalid"
	}
	bytes := sizeMb * mib
	units := []struct {
		name string
		size uint64
	}{{"EiB", 1 << 60}, {"PiB", 1 << 50}, {"TiB", 1 << 40}, {"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10}}
	for _, u := range units {
		if bytes >= u.size {
			return strconv.FormatFloat(float64(bytes)/float64(u.size), 'f', -1, 64) + " " + u.name
		}
	}
	return strconv.FormatFloat(float64(bytes), 'f', -1, 64) + " B"
}

// skuChronoDisplay is chrono's `Display for DateTime<Utc>`.
func skuChronoDisplay(t time.Time) string {
	t = t.UTC()
	out := t.Format("2006-01-02 15:04:05")
	switch nanos := t.Nanosecond(); {
	case nanos == 0:
	case nanos%1_000_000 == 0:
		out += fmt.Sprintf(".%03d", nanos/1_000_000)
	case nanos%1_000 == 0:
		out += fmt.Sprintf(".%06d", nanos/1_000)
	default:
		out += fmt.Sprintf(".%09d", nanos)
	}
	return out + " UTC"
}

func skuChassis(info *SkuHardwareInfo) SkuComponentChassis {
	chassis := SkuComponentChassis{Architecture: info.MachineType}
	if info.DmiData != nil {
		chassis.Vendor = info.DmiData.SysVendor
		chassis.Model = info.DmiData.ProductName
	}
	return chassis
}

func skuDescription(model string, cpus, gpus uint32, totalMem uint64, ibDevices []SkuComponentInfinibandDevices) string {
	description := fmt.Sprintf("%s; %dxCPU; %dxGPU; %s", model, cpus, gpus, SkuCapacityString(totalMem))
	var numIb uint32
	for _, c := range ibDevices {
		numIb += c.Count
	}
	if numIb != 0 {
		description += fmt.Sprintf("; %dxIB", numIb)
	}
	return description
}

// errSkuNoHardwareInfo is the machine without hardware info.
type skuGenerateError struct{ op string }

func (e *skuGenerateError) Error() string { return e.op }

// SkuGenerateOp returns the operation name of a generation failure Core
// reports as DatabaseError::new(op, sqlx::Error::RowNotFound).
func SkuGenerateOp(err error) (string, bool) {
	if e, ok := err.(*skuGenerateError); ok {
		return e.op, true
	}
	return "", false
}

// GenerateSkuFromMachineAtVersion is the model part of
// db::sku::generate_sku_from_machine_at_version (api-db/src/sku.rs:457) for
// a machine row that was already loaded: versions 0 to 5.
func GenerateSkuFromMachineAtVersion(machine *Machine, schemaVersion uint32, now time.Time) (*Sku, error) {
	suffix := ""
	if schemaVersion >= 2 {
		suffix = fmt.Sprintf(" (v%d)", schemaVersion)
	}
	if schemaVersion > 5 {
		return nil, &skuGenerateError{op: "generate_sku_from_machine_at_version"}
	}
	if machine == nil {
		return nil, &skuGenerateError{op: "generate sku: find machine" + suffix}
	}
	info, err := machine.SkuHardwareInfo()
	if err != nil {
		return nil, err
	}
	if info == nil {
		return nil, &skuGenerateError{op: "generate sku: load hardware info" + suffix}
	}
	ibStatus, err := machine.skuIbStatus()
	if err != nil {
		return nil, err
	}

	if schemaVersion <= 1 {
		return generateSkuV0Or1(info, ibStatus, schemaVersion, now), nil
	}

	sku := generateBaseSkuFromHardware(info, ibStatus, schemaVersion, now)
	countByModel := func(models []string) []SkuComponentStorage {
		counts := map[string]uint32{}
		for _, model := range models {
			counts[model]++
		}
		keys := make([]string, 0, len(counts))
		for model := range counts {
			keys = append(keys, model)
		}
		sort.Strings(keys)
		out := make([]SkuComponentStorage, 0, len(keys))
		for _, model := range keys {
			out = append(out, SkuComponentStorage{Model: model, Count: counts[model]})
		}
		return out
	}
	switch schemaVersion {
	case 2:
		// The block device inventory has duplicate entries for disks and
		// their partitions; only disks count.
		var models []string
		for _, s := range info.BlockDevices {
			if s.DeviceType == "disk" {
				models = append(models, s.Model)
			}
		}
		sku.Components.Storage = countByModel(models)
	case 3, 4:
		var models []string
		for _, nvme := range info.NvmeDevices {
			models = append(models, nvme.Model)
		}
		sku.Components.Storage = countByModel(models)
	case 5:
		// One storage entry per NVMe drive: its size as an exact point and
		// its PCI location as its single pattern.
		storage := make([]SkuComponentStorage, 0, len(info.NvmeDevices))
		for _, nvme := range info.NvmeDevices {
			entry := SkuComponentStorage{Model: nvme.Model, Count: 1, MinSizeMb: nvme.SizeMb, MaxSizeMb: nvme.SizeMb}
			if nvme.PciPath != nil {
				entry.PciPatterns = []string{skuDriveLocation(*nvme.PciPath)}
			}
			storage = append(storage, entry)
		}
		sort.SliceStable(storage, func(i, j int) bool { return skuStorageLess(storage[i], storage[j]) })
		sku.Components.Storage = storage
	}
	if schemaVersion >= 4 && info.TpmDescription != nil {
		sku.Components.Tpm = &SkuComponentTpm{Vendor: info.TpmDescription.Vendor, Version: info.TpmDescription.TpmSpec}
	}
	return sku, nil
}

// skuDriveLocation is drive_location (api-db/src/sku.rs:984): the sysfs
// path without the kernel-assigned instance node.
func skuDriveLocation(pciPath string) string {
	if i := strings.LastIndexByte(pciPath, '/'); i > 0 {
		return pciPath[:i]
	}
	return pciPath
}

// generateSkuV0Or1 is generate_sku_from_machine_at_version_0_or_1
// (api-db/src/sku.rs:497).
func generateSkuV0Or1(info *SkuHardwareInfo, ibStatus *skuIbStatusObservation, schemaVersion uint32, now time.Time) *Sku {
	chassis := skuChassis(info)

	type gpuKey struct{ name, totalMemory string }
	gpuCounts := map[gpuKey]uint32{}
	var gpuKeys []gpuKey
	for _, gpu := range info.Gpus {
		k := gpuKey{gpu.Name, gpu.TotalMemory}
		if _, ok := gpuCounts[k]; !ok {
			gpuKeys = append(gpuKeys, k)
		}
		gpuCounts[k] = saturatingAddU32(gpuCounts[k], 1)
	}
	sort.Slice(gpuKeys, func(i, j int) bool {
		if gpuKeys[i].name != gpuKeys[j].name {
			return gpuKeys[i].name < gpuKeys[j].name
		}
		return gpuKeys[i].totalMemory < gpuKeys[j].totalMemory
	})
	gpus := make([]SkuComponentGpu, 0, len(gpuKeys))
	var gpuTotal uint32
	for _, k := range gpuKeys {
		gpus = append(gpus, SkuComponentGpu{Vendor: "NVIDIA", Model: k.name, Count: gpuCounts[k], TotalMemory: k.totalMemory})
		gpuTotal += gpuCounts[k]
	}

	memory, totalMem := skuMemoryComponents(info)
	ib := skuInfinibandDevices(info.InfinibandInterfaces, ibStatus)

	cpus := make([]SkuComponentCpu, 0, len(info.CPUInfo))
	var sockets uint32
	for _, c := range info.CPUInfo {
		cpus = append(cpus, SkuComponentCpu{Vendor: c.Vendor, Model: c.Model, Count: c.Sockets, ThreadCount: c.Threads})
		sockets += c.Sockets
	}

	storage := []SkuComponentStorage{}
	if schemaVersion >= 1 {
		counts := map[string]uint32{}
		var models []string
		for _, dev := range info.BlockDevices {
			if _, ok := counts[dev.Model]; !ok {
				models = append(models, dev.Model)
			}
			counts[dev.Model]++
		}
		sort.Strings(models)
		for _, model := range models {
			storage = append(storage, SkuComponentStorage{Model: model, Count: counts[model]})
		}
	}

	return &Sku{
		SchemaVersion: schemaVersion,
		ID:            fmt.Sprintf("%s %s", chassis.Model, skuChronoDisplay(now)),
		Description:   skuDescription(chassis.Model, sockets, gpuTotal, totalMem, ib),
		Created:       now.UTC(),
		Components: SkuComponents{
			Chassis:           chassis,
			Cpus:              cpus,
			Gpus:              gpus,
			Memory:            memory,
			InfinibandDevices: ib,
			Storage:           storage,
		},
	}
}

// generateBaseSkuFromHardware is generate_base_sku_from_hardware
// (api-db/src/sku.rs:630): chassis, and the CPU, GPU and InfiniBand
// components from the machine's capabilities
// (MachineCapabilitiesSet::from_hardware_info, capabilities.rs:310).
func generateBaseSkuFromHardware(info *SkuHardwareInfo, ibStatus *skuIbStatusObservation, schemaVersion uint32, now time.Time) *Sku {
	chassis := skuChassis(info)

	// MachineCapabilityCpu::from(&CpuInfo), one per cpu_info entry, sorted.
	cpus := make([]SkuComponentCpu, 0, len(info.CPUInfo))
	var cpuTotal uint32
	for _, c := range info.CPUInfo {
		cpus = append(cpus, SkuComponentCpu{Vendor: c.Vendor, Model: c.Model, ThreadCount: c.Threads, Count: c.Sockets})
		cpuTotal += c.Sockets
	}
	sort.SliceStable(cpus, func(i, j int) bool {
		a, b := cpus[i], cpus[j]
		if a.Vendor != b.Vendor {
			return a.Vendor < b.Vendor
		}
		if a.Model != b.Model {
			return a.Model < b.Model
		}
		if a.ThreadCount != b.ThreadCount {
			return a.ThreadCount < b.ThreadCount
		}
		return a.Count < b.Count
	})

	// GPUs de-duplicated by name; the memory capacity is the first seen.
	gpuIndex := map[string]int{}
	var gpus []SkuComponentGpu
	var gpuTotal uint32
	for _, gpu := range info.Gpus {
		if i, ok := gpuIndex[gpu.Name]; ok {
			gpus[i].Count++
		} else {
			gpuIndex[gpu.Name] = len(gpus)
			// hardware_info doesn't provide the vendor.
			gpus = append(gpus, SkuComponentGpu{Vendor: "NVIDIA", Model: gpu.Name, TotalMemory: gpu.TotalMemory, Count: 1})
		}
		gpuTotal++
	}
	sort.SliceStable(gpus, func(i, j int) bool {
		a, b := gpus[i], gpus[j]
		if a.Vendor != b.Vendor {
			return a.Vendor < b.Vendor
		}
		if a.Model != b.Model {
			return a.Model < b.Model
		}
		if a.TotalMemory != b.TotalMemory {
			return a.TotalMemory < b.TotalMemory
		}
		return a.Count < b.Count
	})
	if gpus == nil {
		gpus = []SkuComponentGpu{}
	}

	memory, totalMem := skuMemoryComponents(info)
	ib := skuInfinibandDevices(info.InfinibandInterfaces, ibStatus)

	return &Sku{
		SchemaVersion: schemaVersion,
		ID:            fmt.Sprintf("%s %s", chassis.Model, skuChronoDisplay(now)),
		Description:   skuDescription(chassis.Model, cpuTotal, gpuTotal, totalMem, ib),
		Created:       now.UTC(),
		Components: SkuComponents{
			Chassis:           chassis,
			Cpus:              cpus,
			Gpus:              gpus,
			Memory:            memory,
			InfinibandDevices: ib,
			Storage:           []SkuComponentStorage{},
		},
	}
}

// ---------------------------------------------------------------------------
// SKU validation health reports (health-report/src/lib.rs:198, :209)

func skuValidationAlert(message string, now time.Time) HealthReport {
	r := EmptyHealthReport(HealthReportSkuValidationSource, now)
	r.Alerts = []HealthProbeAlert{{
		ID:              HealthProbeIDSkuValidation,
		InAlertSince:    r.ObservedAt,
		Message:         message,
		Classifications: []string{HealthAlertClassificationPreventAllocations},
	}}
	return r
}

// SkuMismatchHealthReport is HealthReport::sku_mismatch.
func SkuMismatchHealthReport(mismatches []string, now time.Time) HealthReport {
	return skuValidationAlert(strings.Join(mismatches, "\n"), now)
}

// SkuMissingHealthReport is HealthReport::sku_missing.
func SkuMissingHealthReport(skuID string, now time.Time) HealthReport {
	return skuValidationAlert(fmt.Sprintf("The assigned sku %s does not exist", skuID), now)
}
