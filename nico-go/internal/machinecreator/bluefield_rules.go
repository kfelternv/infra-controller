package machinecreator

import (
	"fmt"
	"slices"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
)

// Port of crates/hw-identification/src/host_bluefield.rs and its built-in
// rules (host_bluefield/defaults.rs): classify BlueField part numbers by
// Redfish inventory source.

// InventorySource is `InventorySource`.
type InventorySource int

const (
	// SourceSystemPcieDevice is a PCIe device listed by a ComputerSystem.
	SourceSystemPcieDevice InventorySource = iota
	// SourceChassis is the Chassis record itself.
	SourceChassis
	// SourceChassisNetworkAdapter is a NetworkAdapter on a chassis.
	SourceChassisNetworkAdapter
	// SourceDpuProductChassis is the product chassis of a DPU's own BMC report.
	SourceDpuProductChassis
)

// DpuProduct is `DpuProduct`.
type DpuProduct int

const (
	ProductBlueField2Dpu DpuProduct = iota
	ProductBlueField3Dpu
	ProductBlueField3SuperNic
	ProductBlueField3SuperNic9D3B4
	ProductBlueField4Dpu
	ProductUnspecifiedBlueField
)

// HostBlueFieldRule is `HostBlueFieldRule`.
type HostBlueFieldRule struct {
	ID          string
	Sources     []InventorySource
	PartNumbers []explorermodel.Pattern
	Product     DpuProduct
}

// HostBlueFieldRules is `HostBlueFieldRules`: site rules in declaration
// order, checked before the built-in rules.
type HostBlueFieldRules struct{ site []HostBlueFieldRule }

var cardInventory = []InventorySource{SourceSystemPcieDevice, SourceChassis, SourceChassisNetworkAdapter, SourceDpuProductChassis}

// defaultHostBlueFieldRules is DEFAULT_HOST_BLUEFIELD_RULES, in match order.
var defaultHostBlueFieldRules = []HostBlueFieldRule{
	{"nvidia-bluefield2-dpu", cardInventory, []explorermodel.Pattern{explorermodel.Prefix("MBF2")}, ProductBlueField2Dpu},
	{"nvidia-bluefield3-dpu", cardInventory, []explorermodel.Pattern{explorermodel.Prefix("900-9D3B6")}, ProductBlueField3Dpu},
	{"lenovo-thinksystem-bluefield3-dpu", cardInventory, []explorermodel.Pattern{explorermodel.Exact("SN37B36732"), explorermodel.Exact("SN37C16116")}, ProductBlueField3Dpu},
	{"nvidia-bluefield3-supernic-9d3b4", cardInventory, []explorermodel.Pattern{explorermodel.Prefix("900-9D3B4")}, ProductBlueField3SuperNic9D3B4},
	{"nvidia-bluefield3-supernic", cardInventory, []explorermodel.Pattern{explorermodel.Prefix("900-9D3D4")}, ProductBlueField3SuperNic},
	{"nvidia-bluefield4-dpu", cardInventory, []explorermodel.Pattern{explorermodel.Prefix("900-9D4B4"), explorermodel.Prefix("900-9D4A4")}, ProductBlueField4Dpu},
	{"nvidia-bluefield-unspecified", cardInventory, []explorermodel.Pattern{explorermodel.Contains("BlueField")}, ProductUnspecifiedBlueField},
}

// NewHostBlueFieldRules is `TryFrom<Vec<HostBlueFieldRule>>`: it validates
// the site rules against the built-in ones.
func NewHostBlueFieldRules(site []HostBlueFieldRule) (HostBlueFieldRules, error) {
	ids := map[string]struct{}{}
	check := func(rules []HostBlueFieldRule) error {
		for index, rule := range rules {
			id := rule.ID
			if id == "" || strings.TrimSpace(id) != id {
				return fmt.Errorf("invalid host DPU rule ID %q at index %d: expected a nonempty ID without leading or trailing whitespace", id, index)
			}
			if _, dup := ids[id]; dup {
				return fmt.Errorf("duplicate host DPU rule ID %q", id)
			}
			ids[id] = struct{}{}
			if len(rule.Sources) == 0 || len(rule.PartNumbers) == 0 {
				return fmt.Errorf("host DPU rule %q requires at least one source and part-number pattern", id)
			}
			for _, p := range rule.PartNumbers {
				if strings.TrimSpace(p.Text) == "" {
					return fmt.Errorf("host DPU rule %q has a blank part-number pattern", id)
				}
			}
		}
		return nil
	}
	if err := check(defaultHostBlueFieldRules); err != nil {
		return HostBlueFieldRules{}, err
	}
	if err := check(site); err != nil {
		return HostBlueFieldRules{}, err
	}
	return HostBlueFieldRules{site: site}, nil
}

// ClassifyPartNumber is `classify_part_number`: the product of the first
// rule matching this source and part number, site rules first.
func (r HostBlueFieldRules) ClassifyPartNumber(source InventorySource, partNumber string) (DpuProduct, bool) {
	for _, rules := range [][]HostBlueFieldRule{r.site, defaultHostBlueFieldRules} {
		for i := range rules {
			rule := &rules[i]
			if !slices.Contains(rule.Sources, source) {
				continue
			}
			for _, p := range rule.PartNumbers {
				if p.Matches(partNumber) {
					return rule.Product, true
				}
			}
		}
	}
	return 0, false
}
