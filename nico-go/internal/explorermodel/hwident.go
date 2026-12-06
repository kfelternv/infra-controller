package explorermodel

import (
	"slices"
	"strings"
)

// Port of the parts of crates/hw-identification that the report model uses:
// text patterns, BlueField BMC identification, and host serial rules.

// PatternKind selects how a Pattern compares.
type PatternKind int

const (
	PatternExact PatternKind = iota
	PatternPrefix
	PatternContains
)

// Pattern is an exact, prefix, or substring match. Comparisons ignore ASCII
// case and trim surrounding whitespace from both values.
type Pattern struct {
	Kind PatternKind
	Text string
}

func Exact(text string) Pattern    { return Pattern{PatternExact, text} }
func Prefix(text string) Pattern   { return Pattern{PatternPrefix, text} }
func Contains(text string) Pattern { return Pattern{PatternContains, text} }

func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

// Matches tests an inventory value after trimming whitespace and ignoring
// ASCII case. A blank pattern matches nothing.
func (p Pattern) Matches(value string) bool {
	text := asciiLower(strings.TrimSpace(p.Text))
	if text == "" {
		return false
	}
	value = asciiLower(strings.TrimSpace(value))
	switch p.Kind {
	case PatternExact:
		return value == text
	case PatternPrefix:
		return strings.HasPrefix(value, text)
	default:
		return strings.Contains(value, text)
	}
}

// Hardware facts (crates/hw-identification/src/hw).
var (
	// Case-sensitive ComputerSystem IDs published by BlueField BMC firmware.
	bluefieldSystemIDs = []string{"Bluefield", "BlueField_0"}
	// Chassis IDs that carry card identity in BlueField Redfish inventory.
	bluefieldProductChassisIDs = []string{"Card1", "Bluefield_BMC", "BlueField_BMC_0"}

	bluefield2ModelNames   = []Pattern{Contains("BlueField 2"), Contains("BlueField-2")}
	bluefield3ModelNames   = []Pattern{Contains("BlueField 3"), Contains("BlueField-3")}
	bluefield4BMCModelName = []Pattern{Exact("B4240"), Exact("B4240V"), Exact("BlueField-4")}
)

const (
	computeTrayChassisID         = "Chassis_0"
	gb200PdbChassisAssemblyModel = "GB200 NVL"
	pdbChassisFruName            = "PDB Chassis FRU Assembly0"
	titaniaBiancaFruProductName  = "Titania-Bianca Compute Tray PDB"
	vrNvlChassisFruAssemblyModel = "P4107"
	vrNvlChassisFruName          = "PDB_0 Chassis FRU Assembly0"
)

// IsBluefieldSystemID reports whether id is a BlueField ComputerSystem ID.
func IsBluefieldSystemID(id string) bool { return slices.Contains(bluefieldSystemIDs, id) }

// IsDpuProductChassisID reports whether id is a chassis that carries the
// card's identity on a BlueField BMC.
func IsDpuProductChassisID(id string) bool { return slices.Contains(bluefieldProductChassisIDs, id) }

type modelSource int

const (
	sourceServiceRootProduct modelSource = iota
	sourceChassisModel
)

type bluefieldModelRule struct {
	sources    []modelSource
	modelNames []Pattern
	generation DpuModel
}

var defaultBluefieldModelRules = []bluefieldModelRule{
	{[]modelSource{sourceServiceRootProduct, sourceChassisModel}, bluefield2ModelNames, DpuModelBlueField2},
	{[]modelSource{sourceServiceRootProduct, sourceChassisModel}, bluefield3ModelNames, DpuModelBlueField3},
	{[]modelSource{sourceServiceRootProduct, sourceChassisModel}, bluefield4BMCModelName, DpuModelBlueField4},
}

// ChassisModel is one chassis ID and its reported model.
type ChassisModel struct{ ID, Model string }

// IdentifyBluefieldGeneration is Rust's `bluefield_bmc::identify_generation`.
// It returns false when no generation is recognized or recognized generations
// conflict. The result is never DpuModelUnknown when ok is true.
func IdentifyBluefieldGeneration(rootProduct *string, chassisModels []ChassisModel) (DpuModel, bool) {
	return identifyGenerationWithRules(defaultBluefieldModelRules, rootProduct, chassisModels)
}

func identifyGenerationWithRules(rules []bluefieldModelRule, rootProduct *string, chassisModels []ChassisModel) (DpuModel, bool) {
	var generations []DpuModel
	if rootProduct != nil {
		if g, ok := matchModel(rules, sourceServiceRootProduct, *rootProduct); ok {
			generations = append(generations, g)
		}
	}
	for _, c := range chassisModels {
		if !IsDpuProductChassisID(c.ID) {
			continue
		}
		if g, ok := matchModel(rules, sourceChassisModel, c.Model); ok {
			generations = append(generations, g)
		}
	}
	if len(generations) == 0 {
		return DpuModelUnknown, false
	}
	for _, g := range generations[1:] {
		if g != generations[0] {
			return DpuModelUnknown, false
		}
	}
	return generations[0], true
}

func matchModel(rules []bluefieldModelRule, source modelSource, value string) (DpuModel, bool) {
	for _, rule := range rules {
		if !slices.Contains(rule.sources, source) {
			continue
		}
		for _, name := range rule.modelNames {
			if name.Matches(value) {
				return rule.generation, true
			}
		}
	}
	return DpuModelUnknown, false
}

// IsComputeTrayAssembly identifies the assembly used for the GB200 or Vera
// Rubin compute tray's inventory serial.
func IsComputeTrayAssembly(chassisID string, assemblyModel *string) bool {
	if chassisID != computeTrayChassisID || assemblyModel == nil {
		return false
	}
	switch *assemblyModel {
	case gb200PdbChassisAssemblyModel, titaniaBiancaFruProductName, vrNvlChassisFruAssemblyModel:
		return true
	}
	return false
}

// HostSerialSourceKind names a serial-bearing field in a host report.
type HostSerialSourceKind int

const (
	HostSerialSystemSerial HostSerialSourceKind = iota
	HostSerialSystemSku
	HostSerialChassis
	HostSerialChassisAssembly
)

// HostSerialSource is a serial-bearing field in a host exploration report.
// ChassisID is used by the chassis kinds; Name, Model and MemberID are the
// optional assembly selectors, all of which must match.
type HostSerialSource struct {
	Kind      HostSerialSourceKind
	ChassisID Pattern
	Name      *Pattern
	Model     *Pattern
	MemberID  *Pattern
}

// HostSerialRule selects a serial source for hosts whose hardware class
// matches; a nil HardwareClass matches every host.
type HostSerialRule struct {
	ID            string
	HardwareClass *Pattern
	Source        HostSerialSource
}

// HostSerialRules are ordered site overrides; the built-in rules follow them.
// Loading rules from configuration (and its validation) is not ported.
type HostSerialRules []HostSerialRule

func computeTrayAssemblyRule(id, name, model string) HostSerialRule {
	return HostSerialRule{ID: id, Source: HostSerialSource{
		Kind:      HostSerialChassisAssembly,
		ChassisID: Exact(computeTrayChassisID),
		Name:      Ptr(Exact(name)),
		Model:     Ptr(Exact(model)),
	}}
}

// defaultHostSerialRules are the built-in host serial rules in match order.
var defaultHostSerialRules = []HostSerialRule{
	computeTrayAssemblyRule("gb200-pdb-chassis-fru", pdbChassisFruName, gb200PdbChassisAssemblyModel),
	computeTrayAssemblyRule("wiwynn-gb200-kinabalu-pdb-chassis-fru", pdbChassisFruName, "KINABALU PDB"),
	computeTrayAssemblyRule("titania-bianca-pdb-chassis-fru", pdbChassisFruName, titaniaBiancaFruProductName),
	computeTrayAssemblyRule("vr-nvl-pdb-chassis-fru", vrNvlChassisFruName, vrNvlChassisFruAssemblyModel),
	computeTrayAssemblyRule("vr-nvl-pdb-chassis-fru-unindexed", pdbChassisFruName, vrNvlChassisFruAssemblyModel),
}

func matchingSources(rules []HostSerialRule, hardwareClass *string) []HostSerialSource {
	var out []HostSerialSource
	for _, rule := range rules {
		if rule.HardwareClass == nil || (hardwareClass != nil && rule.HardwareClass.Matches(*hardwareClass)) {
			out = append(out, rule.Source)
		}
	}
	return out
}

// SiteSources returns the site overrides, in declaration order, that apply
// to this hardware class.
func (r HostSerialRules) SiteSources(hardwareClass *string) []HostSerialSource {
	return matchingSources(r, hardwareClass)
}

// BuiltInHostSerialSources returns the built-in sources for a hardware class.
func BuiltInHostSerialSources(hardwareClass *string) []HostSerialSource {
	return matchingSources(defaultHostSerialRules, hardwareClass)
}

// NeedsChassisAssembly reports whether any assembly rule, site or built-in,
// needs this chassis's Assembly.
func (r HostSerialRules) NeedsChassisAssembly(id string) bool {
	for _, rules := range [][]HostSerialRule{r, defaultHostSerialRules} {
		for _, rule := range rules {
			if rule.Source.Kind == HostSerialChassisAssembly && rule.Source.ChassisID.Matches(id) {
				return true
			}
		}
	}
	return false
}

// Part-number predicates (site_explorer/mod.rs).

var lenovoBf3DpuPartNumbers = []string{"sn37b36732", "sn37c16116"}

// IsBf3DpuPartNumber reports whether the part number is a BlueField-3 DPU.
func IsBf3DpuPartNumber(partNumber string) bool {
	n := strings.ToLower(strings.TrimSpace(partNumber))
	return strings.HasPrefix(n, "900-9d3b6") || slices.Contains(lenovoBf3DpuPartNumbers, n)
}

// IsBf3SupernicPartNumber reports whether the part number is a BlueField-3
// SuperNIC.
func IsBf3SupernicPartNumber(partNumber string) bool {
	n := strings.ToLower(strings.TrimSpace(partNumber))
	return strings.HasPrefix(n, "900-9d3b4") || strings.HasPrefix(n, "900-9d3d4")
}

// IsBf2DpuPartNumber reports whether the part number is a BlueField-2 DPU.
func IsBf2DpuPartNumber(partNumber string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(partNumber)), "mbf2")
}

// IsBf4DpuPartNumber reports whether the part number is a BlueField-4 DPU.
// As in Rust, the value is not trimmed.
func IsBf4DpuPartNumber(partNumber string) bool {
	n := strings.ToLower(partNumber)
	return strings.HasPrefix(n, "900-9d4b4") || strings.HasPrefix(n, "900-9d4a4")
}

// IsBluefieldPartNumber reports whether the string is a BlueField part number.
func IsBluefieldPartNumber(partNumber string) bool {
	n := strings.ToLower(strings.TrimSpace(partNumber))
	return strings.Contains(n, "bluefield") ||
		IsBf3DpuPartNumber(n) ||
		IsBf3SupernicPartNumber(n) ||
		IsBf2DpuPartNumber(n) ||
		IsBf4DpuPartNumber(n)
}
