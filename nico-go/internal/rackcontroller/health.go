package rackcontroller

import (
	"context"
	"fmt"
	"net/netip"
	"sort"
	"strings"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

// ---------------------------------------------------------------------
// crates/api-model/src/rack.rs: aggregate health

// deriveRackAggregateHealth is derive_rack_aggregate_health (rack.rs:374):
// the replace report if there is one, else the merge of all merge reports in
// source order, with the rack-firmware report summarized into one alert.
func deriveRackAggregateHealth(sources machinemodel.HealthReportSources) machinemodel.HealthReport {
	if sources.Replace != nil {
		return sources.Replace.Clone()
	}
	now := time.Now().UTC()
	output := machinemodel.EmptyHealthReport("rack-aggregate-health", now)
	for _, source := range sortedKeys(sources.Merges) {
		report := sources.Merges[source]
		if report.Source == machinemodel.HealthReportRackFirmwareSource {
			output.Merge(summarizeFirmwareMismatches(report))
		} else {
			output.Merge(report)
		}
	}
	output.ObservedAt = &now
	return output
}

// summarizeFirmwareMismatches is summarize_firmware_mismatches (rack.rs:391):
// the RackFirmwareMismatch alerts of the report become one alert without a
// target, with the earliest in_alert_since.
func summarizeFirmwareMismatches(report machinemodel.HealthReport) machinemodel.HealthReport {
	const probeID = machinemodel.HealthProbeIDRackFirmwareMismatch
	var mismatches []machinemodel.HealthProbeAlert
	for _, alert := range report.Alerts {
		if alert.ID == probeID {
			mismatches = append(mismatches, alert)
		}
	}
	if len(mismatches) == 0 {
		return report.Clone()
	}
	// Option<String> order: None first.
	sort.SliceStable(mismatches, func(i, j int) bool {
		a, b := mismatches[i].Target, mismatches[j].Target
		switch {
		case a == nil:
			return b != nil
		case b == nil:
			return false
		}
		return *a < *b
	})
	var since *time.Time
	messages := make([]string, 0, len(mismatches))
	classifications := map[string]struct{}{}
	for _, alert := range mismatches {
		if alert.InAlertSince != nil && (since == nil || alert.InAlertSince.Before(*since)) {
			t := *alert.InAlertSince
			since = &t
		}
		messages = append(messages, alert.Message)
		for _, c := range alert.Classifications {
			classifications[c] = struct{}{}
		}
	}
	summary := machinemodel.HealthProbeAlert{
		ID:              probeID,
		InAlertSince:    since,
		Message:         fmt.Sprintf("Firmware version mismatch in %d rack component(s):\n%s", len(mismatches), strings.Join(messages, "\n")),
		Classifications: sortedKeys(classifications),
	}
	out := report.Clone()
	kept := out.Alerts[:0]
	for _, alert := range out.Alerts {
		if alert.ID != probeID {
			kept = append(kept, alert)
		}
	}
	out.Alerts = append(kept, summary)
	return out
}

// ---------------------------------------------------------------------
// component_inventory.rs

// componentInventoryHealthSource is COMPONENT_INVENTORY_HEALTH_SOURCE
// (component_inventory.rs:28).
const componentInventoryHealthSource = "rack-component-inventory"

// rackComponentCounts is RackComponentCounts (component_inventory.rs:31).
type rackComponentCounts struct {
	compute    uint32
	switches   uint32
	powerShelf uint32
}

// loadRackComponentCounts is RackComponentCounts::load
// (component_inventory.rs:38): the rack's machines, and its switches and
// power shelves that are not marked deleted.
func loadRackComponentCounts(ctx context.Context, q Querier, rackID ID) (rackComponentCounts, error) {
	rack := rackID.String()
	machines, err := machinedb.FindMachineIDs(ctx, q, machinedb.MachineSearchConfig{RackID: &rack})
	if err != nil {
		return rackComponentCounts{}, dbErr(err)
	}
	switches, err := findSwitchIDs(ctx, q, componentSearchFilter{rackID: &rackID})
	if err != nil {
		return rackComponentCounts{}, dbErr(err)
	}
	shelves, err := findPowerShelfIDs(ctx, q, componentSearchFilter{rackID: &rackID})
	if err != nil {
		return rackComponentCounts{}, dbErr(err)
	}
	return rackComponentCounts{compute: uint32(len(machines)), switches: uint32(len(switches)), powerShelf: uint32(len(shelves))}, nil
}

// missingComponentReport is RackComponentCounts::missing_component_report
// (component_inventory.rs:77): one alert per component type the rack has
// fewer of than its profile says, nil when none is short.
func (c rackComponentCounts) missingComponentReport(capabilities *RackCapabilitiesSet) *machinemodel.HealthReport {
	components := []struct {
		name             string
		expected, actual uint32
	}{
		{"compute", capabilities.Compute.Count, c.compute},
		{"switch", capabilities.Switch.Count, c.switches},
		{"power_shelf", capabilities.PowerShelf.Count, c.powerShelf},
	}
	var alerts []machinemodel.HealthProbeAlert
	for _, component := range components {
		if component.expected <= component.actual {
			continue
		}
		missing := component.expected - component.actual
		target := component.name
		alerts = append(alerts, machinemodel.HealthProbeAlert{
			ID:     machinemodel.HealthProbeIDMissingRackComponent,
			Target: &target,
			Message: fmt.Sprintf("Rack component count is below the rack profile: expected %d, found %d, missing %d",
				component.expected, component.actual, missing),
			Classifications: []string{machinemodel.HealthAlertClassificationHardware},
		})
	}
	if len(alerts) == 0 {
		return nil
	}
	now := time.Now().UTC()
	return &machinemodel.HealthReport{
		Source:     componentInventoryHealthSource,
		ObservedAt: &now,
		Successes:  []machinemodel.HealthProbeSuccess{},
		Alerts:     alerts,
	}
}

// ---------------------------------------------------------------------
// firmware_health.rs

// firmwareHealthSource is SOURCE (firmware_health.rs:31).
const firmwareHealthSource = machinemodel.HealthReportRackFirmwareSource

// trayFirmware is TrayFirmware (firmware_health.rs:34).
type trayFirmware struct {
	deviceID string
	address  *netip.Addr
	report   *explorermodel.EndpointExplorationReport
}

// rackDevice is a tray's id and BMC address.
type rackDevice struct {
	id      string
	address *netip.Addr
}

// loadFirmwareHealthReport is load_report (firmware_health.rs:58): compare
// the firmware inventories site explorer recorded for the rack's compute
// trays, switches and power shelves, each type on its own.
func loadFirmwareHealthReport(ctx context.Context, q Querier, rack *Rack) (*machinemodel.HealthReport, error) {
	machines, err := getMachinesFromRack(ctx, q, rack)
	if err != nil {
		return nil, err
	}
	var compute []rackDevice
	for _, machine := range machines {
		device := rackDevice{id: machine.ID.String()}
		if ip := machine.Row.BmcInfo.IP; ip != nil {
			addr := ip.Addr
			device.address = &addr
		}
		compute = append(compute, device)
	}
	switchIDs, err := findSwitchIDs(ctx, q, componentSearchFilter{rackID: &rack.ID})
	if err != nil {
		return nil, dbErr(err)
	}
	switches, err := findSwitchesByIDs(ctx, q, switchIDs)
	if err != nil {
		return nil, dbErr(err)
	}
	shelfIDs, err := findPowerShelfIDs(ctx, q, componentSearchFilter{rackID: &rack.ID})
	if err != nil {
		return nil, dbErr(err)
	}
	shelves, err := findPowerShelvesByIDs(ctx, q, shelfIDs)
	if err != nil {
		return nil, dbErr(err)
	}
	devicesOf := func(components []rackComponent) []rackDevice {
		var out []rackDevice
		for _, c := range components {
			out = append(out, rackDevice{id: c.id, address: c.bmcIP})
		}
		return out
	}
	groups := []struct {
		kind    string
		devices []rackDevice
	}{
		{"compute", compute},
		{"switch", devicesOf(switches)},
		{"power_shelf", devicesOf(shelves)},
	}
	addresses := []netip.Addr{}
	for _, group := range groups {
		for _, device := range group.devices {
			if device.address != nil {
				addresses = append(addresses, *device.address)
			}
		}
	}
	endpoints, err := exploredb.FindByIPs(ctx, q, addresses)
	if err != nil {
		return nil, dbErr(err)
	}
	reports := map[netip.Addr]*explorermodel.EndpointExplorationReport{}
	for i := range endpoints {
		if endpoints[i].WaitingForExplorerRefresh {
			continue
		}
		reports[endpoints[i].Address] = &endpoints[i].Report
	}
	var previous *machinemodel.HealthReport
	if p, ok := rack.HealthReports.Merges[firmwareHealthSource]; ok {
		previous = &p
	}
	var alerts []machinemodel.HealthProbeAlert
	for _, group := range groups {
		trays := make([]trayFirmware, 0, len(group.devices))
		for _, device := range group.devices {
			tray := trayFirmware{deviceID: device.id, address: device.address}
			if device.address != nil {
				tray.report = reports[*device.address]
			}
			trays = append(trays, tray)
		}
		alerts = append(alerts, compareTrayFirmware(group.kind, trays, previous)...)
	}
	if len(alerts) == 0 {
		return nil, nil
	}
	now := time.Now().UTC()
	return &machinemodel.HealthReport{
		Source:     firmwareHealthSource,
		ObservedAt: &now,
		Successes:  []machinemodel.HealthProbeSuccess{},
		Alerts:     alerts,
	}, nil
}

// compareTrayFirmware is compare (firmware_health.rs:137): compare exact
// versions for matching inventory ids within one tray type. Missing reports
// or versions cannot prove recovery of an existing alert.
func compareTrayFirmware(kind string, trays []trayFirmware, previousReport *machinemodel.HealthReport) []machinemodel.HealthProbeAlert {
	if len(trays) < 2 {
		return nil
	}
	inventories := make([]map[string]string, len(trays))
	for i, tray := range trays {
		inventory := map[string]string{}
		if tray.report != nil && tray.report.LastExplorationError == nil {
			for _, service := range tray.report.Service {
				for _, entry := range service.Inventories {
					if entry.Version != nil && strings.TrimSpace(*entry.Version) != "" {
						inventory[entry.ID] = *entry.Version
					}
				}
			}
		}
		inventories[i] = inventory
	}
	prefix := kind + "/"
	previousAlerts := map[string]machinemodel.HealthProbeAlert{}
	if previousReport != nil {
		for _, alert := range previousReport.Alerts {
			if alert.Target == nil {
				continue
			}
			if id, ok := strings.CutPrefix(*alert.Target, prefix); ok {
				previousAlerts[id] = alert
			}
		}
	}
	idSet := map[string]struct{}{}
	for _, inventory := range inventories {
		for id := range inventory {
			idSet[id] = struct{}{}
		}
	}
	for id := range previousAlerts {
		idSet[id] = struct{}{}
	}
	var alerts []machinemodel.HealthProbeAlert
	for _, id := range sortedKeys(idSet) {
		versions := map[string][]string{}
		for i, inventory := range inventories {
			version, ok := inventory[id]
			if !ok {
				continue
			}
			device := trays[i].deviceID
			if trays[i].address != nil {
				device = fmt.Sprintf("%s (bmc ip: %s)", trays[i].deviceID, trays[i].address)
			}
			versions[version] = append(versions[version], device)
		}
		if len(versions) > 1 {
			var details strings.Builder
			for index, version := range sortedKeys(versions) {
				if index != 0 {
					details.WriteString("; ")
				}
				devices := versions[version]
				sort.Strings(devices)
				fmt.Fprintf(&details, "%s: [%s]", version, strings.Join(devices, ", "))
			}
			target := prefix + id
			alerts = append(alerts, machinemodel.HealthProbeAlert{
				ID:              machinemodel.HealthProbeIDRackFirmwareMismatch,
				Target:          &target,
				Message:         fmt.Sprintf("%s trays report different firmware for %s: %s", kind, id, details.String()),
				Classifications: []string{machinemodel.HealthAlertClassificationHardware},
			})
			continue
		}
		missing := false
		for _, inventory := range inventories {
			if _, ok := inventory[id]; !ok {
				missing = true
				break
			}
		}
		if missing {
			if alert, ok := previousAlerts[id]; ok {
				alerts = append(alerts, alert)
			}
		}
	}
	return alerts
}
