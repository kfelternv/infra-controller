package machinecreator

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/netip"
	"sort"
	"strings"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// Port of crates/site-explorer/src/inventory_creator/mod.rs
// (`InventoryCreator`), switch_creator.rs (`SwitchCreator`),
// power_shelf_creator.rs (`PowerShelfCreator`) and rack_order.rs.

// InventoryConfig is the part of `inventory_creator::Config` the switch and
// power shelf creators and the `create_hosts` gate read. Core holds the three
// create flags as atomics the operator can flip at runtime: set them before
// each run.
type InventoryConfig struct {
	// CreateMachines is `create_machines`.
	CreateMachines bool
	// CreatePowerShelves is `create_power_shelves`.
	CreatePowerShelves bool
	// PowerShelvesCreatedPerRun is `power_shelves_created_per_run`.
	PowerShelvesCreatedPerRun uint64
	// CreateSwitches is `create_switches`.
	CreateSwitches bool
	// SwitchesCreatedPerRun is `switches_created_per_run`.
	SwitchesCreatedPerRun uint64
}

// InventoryCreator is `InventoryCreator`: the machine creator with the switch
// and power shelf creators.
type InventoryCreator struct {
	// Machines is `machine_creator`; its Pool is the database pool of all
	// three creators.
	Machines *Creator
	// Config is the switch, power shelf and create-gate configuration.
	Config InventoryConfig
}

// --- rack_order.rs -----------------------------------------------------------

// rackRank is `RackRank`: Racked sorts before Unracked.
type rackRank struct {
	unracked        bool
	missingAfterRun int
	missingNow      int
	rackID          string
}

func saturatingSub(a, b int) int {
	if b > a {
		return 0
	}
	return a - b
}

// OrderHostsByRackCompletion is `order_hosts_by_rack_completion`: sort the
// identified hosts into a rack-affine creation order and report how the
// racks fill. Racks with the fewest expected hosts still lacking a machine
// once this run's hosts are created come first; then by how many lack a
// machine now, then by rack id; hosts without an expected rack come last, and
// ingested hosts after all others.
func OrderHostsByRackCompletion(hosts []IdentifiedManagedHost, index ExpectedIndex, ingestedBmcIPs map[netip.Addr]struct{}) RackHostFill {
	// host_of: the BMC MAC and rack of the expected machine at this BMC.
	hostOf := func(bmcIP netip.Addr) (nettype.MAC, string, bool) {
		expected := index.MatchedExpectedMachine(bmcIP)
		if expected == nil || expected.Data.RackID == nil {
			return nettype.MAC{}, "", false
		}
		return expected.BmcMacAddress, *expected.Data.RackID, true
	}
	add := func(perRack map[string]map[nettype.MAC]struct{}, rackID string, mac nettype.MAC) {
		if perRack[rackID] == nil {
			perRack[rackID] = map[nettype.MAC]struct{}{}
		}
		perRack[rackID][mac] = struct{}{}
	}
	ingestedPerRack := map[string]map[nettype.MAC]struct{}{}
	for bmcIP := range ingestedBmcIPs {
		if mac, rackID, ok := hostOf(bmcIP); ok {
			add(ingestedPerRack, rackID, mac)
		}
	}
	candidatesPerRack := map[string]map[nettype.MAC]struct{}{}
	for i := range hosts {
		bmcIP := hosts[i].ExploredHost.HostBmcIP
		if _, ingested := ingestedBmcIPs[bmcIP]; ingested {
			continue
		}
		if mac, rackID, ok := hostOf(bmcIP); ok {
			add(candidatesPerRack, rackID, mac)
		}
	}

	var fill RackHostFill
	type missing struct{ afterRun, now int }
	missingPerRack := map[string]missing{}
	for rackID, expected := range index.ExpectedHostsPerRack() {
		missingNow := saturatingSub(expected, len(ingestedPerRack[rackID]))
		missingAfterRun := saturatingSub(missingNow, len(candidatesPerRack[rackID]))
		fill.Expected++
		if missingNow == 0 {
			fill.AllHostsIngested++
		} else if missingAfterRun == 0 {
			fill.CompletableThisRun++
		}
		missingPerRack[rackID] = missing{missingAfterRun, missingNow}
	}

	type key struct {
		ingested bool
		rack     rackRank
		bmcIP    netip.Addr
	}
	keyOf := func(h *IdentifiedManagedHost) key {
		bmcIP := h.ExploredHost.HostBmcIP
		rank := rackRank{unracked: true}
		if _, rackID, ok := hostOf(bmcIP); ok {
			if m, ok := missingPerRack[rackID]; ok {
				rank = rackRank{missingAfterRun: m.afterRun, missingNow: m.now, rackID: rackID}
			}
		}
		_, ingested := ingestedBmcIPs[bmcIP]
		return key{ingested: ingested, rack: rank, bmcIP: bmcIP}
	}
	less := func(a, b key) bool {
		if a.ingested != b.ingested {
			return !a.ingested
		}
		if a.rack.unracked != b.rack.unracked {
			return !a.rack.unracked
		}
		if a.rack.missingAfterRun != b.rack.missingAfterRun {
			return a.rack.missingAfterRun < b.rack.missingAfterRun
		}
		if a.rack.missingNow != b.rack.missingNow {
			return a.rack.missingNow < b.rack.missingNow
		}
		if a.rack.rackID != b.rack.rackID {
			return a.rack.rackID < b.rack.rackID
		}
		return a.bmcIP.Compare(b.bmcIP) < 0
	}
	keys := make(map[netip.Addr]key, len(hosts))
	for i := range hosts {
		keys[hosts[i].ExploredHost.HostBmcIP] = keyOf(&hosts[i])
	}
	sort.SliceStable(hosts, func(i, j int) bool {
		return less(keys[hosts[i].ExploredHost.HostBmcIP], keys[hosts[j].ExploredHost.HostBmcIP])
	})
	return fill
}

// --- InventoryCreator --------------------------------------------------------

// CreateHosts is `InventoryCreator::create_hosts`: order the identified hosts
// by rack completion and create them, running the switch and power shelf pass
// between host creations whenever the run pauses for it. hosts is reordered
// in place. Nothing happens when `create_machines` is off.
func (ic *InventoryCreator) CreateHosts(ctx context.Context, metrics *Metrics, hosts []IdentifiedManagedHost, index ExpectedIndex,
	ingestedBmcIPs map[netip.Addr]struct{}, suppressedBmcMacs map[nettype.MAC]struct{}) {
	if !ic.Config.CreateMachines {
		return
	}
	fill := OrderHostsByRackCompletion(hosts, index, ingestedBmcIPs)
	metrics.RackHostFill = &fill
	slog.Info("Ordered the identified hosts by rack completion", "expected_rack_count", fill.Expected,
		"all_hosts_ingested_rack_count", fill.AllHostsIngested, "completable_this_run_rack_count", fill.CompletableThisRun)

	creation := ic.Machines.NewCreationRun(hosts, index, ingestedBmcIPs)
	var latency time.Duration
	for {
		start := time.Now()
		progress := creation.CreateHosts(ctx, metrics)
		latency += time.Since(start)
		if progress == CreationDone {
			break
		}
		slog.Info("Running the switch and power shelf pass between host creations", "created_machine_count", metrics.CreatedMachines)
		if err := ic.CreateSwitchesAndPowerShelves(ctx, metrics, index, suppressedBmcMacs); err != nil {
			slog.Warn("Switch and power shelf pass between host creations failed; the end-of-run pass retries", "error", err)
		}
	}
	metrics.CreateMachinesLatency = &latency
	metrics.phase("create_machines", latency)
}

func addLatency(total **time.Duration, d time.Duration) {
	if *total != nil {
		d += **total
	}
	*total = &d
}

// CreateSwitchesAndPowerShelves is
// `InventoryCreator::create_switches_and_power_shelves`.
func (ic *InventoryCreator) CreateSwitchesAndPowerShelves(ctx context.Context, metrics *Metrics, index ExpectedIndex, suppressedBmcMacs map[nettype.MAC]struct{}) error {
	start := time.Now()
	powerShelves, err := ic.identifyPowerShelvesToIngest(ctx, index, suppressedBmcMacs)
	if err != nil {
		return err
	}
	metrics.phase("identify_power_shelves_to_ingest", time.Since(start))

	if ic.Config.CreatePowerShelves {
		start := time.Now()
		err := ic.createPowerShelves(ctx, metrics, powerShelves, index)
		latency := time.Since(start)
		addLatency(&metrics.CreatePowerShelvesLatency, latency)
		metrics.phase("create_power_shelves", latency)
		if err != nil {
			return err
		}
	} else if len(powerShelves) > 0 {
		slog.Info("Identified power shelves during exploration but create_power_shelves=false; skipping PowerShelf creation. "+
			"Set [site_explorer] create_power_shelves=true and declare matching expected_power_shelves records to ingest them.",
			"power_shelf_count", len(powerShelves))
	}

	start = time.Now()
	switches, err := ic.identifySwitchesToIngest(ctx, index, suppressedBmcMacs)
	if err != nil {
		return err
	}
	metrics.phase("identify_switches_to_ingest", time.Since(start))

	if ic.Config.CreateSwitches {
		start := time.Now()
		err := ic.createSwitches(ctx, metrics, switches, index)
		latency := time.Since(start)
		addLatency(&metrics.CreateSwitchesLatency, latency)
		metrics.phase("create_switches", latency)
		if err != nil {
			return err
		}
	} else if len(switches) > 0 {
		slog.Info("Identified switches during exploration but create_switches=false; skipping Switch creation. "+
			"Set [site_explorer] create_switches=true and declare matching expected_switches records to ingest them.",
			"switch_count", len(switches))
	}
	return nil
}

// exploredEndpointRow is what this package reads of an `explored_endpoints`
// row (Rust `ExploredEndpoint`): address, report and whether preingestion is
// complete.
type exploredEndpointRow struct {
	Address              netip.Addr
	Report               *explorermodel.EndpointExplorationReport
	PreingestionComplete bool
}

const exploredEndpointColumns = `SELECT
            address, exploration_report, version, preingestion_state,
            waiting_for_explorer_refresh, exploration_requested, last_redfish_bmc_reset,
            last_ipmitool_bmc_reset, last_redfish_reboot, last_redfish_powercycle,
            pause_ingestion_and_poweron, pause_remediation, boot_interface_mac, boot_interface_id
        FROM explored_endpoints
        `

func scanExploredEndpoints(rows *sql.Rows, err error, query string) ([]exploredEndpointRow, error) {
	if err != nil {
		return nil, queryErr(query, err)
	}
	defer rows.Close()
	var out []exploredEndpointRow
	for rows.Next() {
		var (
			address, report, state string
			rest                   [11]any
		)
		dest := []any{&address, &report, &rest[0], &state}
		for i := 1; i < len(rest); i++ {
			dest = append(dest, &rest[i])
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, queryErr(query, err)
		}
		row := exploredEndpointRow{Report: &explorermodel.EndpointExplorationReport{}}
		if row.Address, err = netip.ParseAddr(strings.TrimSuffix(strings.TrimSuffix(address, "/32"), "/128")); err != nil {
			return nil, queryErr(query, err)
		}
		if err := json.Unmarshal([]byte(report), row.Report); err != nil {
			return nil, queryErr(query, err)
		}
		var preingestion struct {
			State string `json:"state"`
		}
		if err := json.Unmarshal([]byte(state), &preingestion); err != nil {
			return nil, queryErr(query, err)
		}
		row.PreingestionComplete = preingestion.State == "complete"
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(query, err)
	}
	return out, nil
}

// findAllPreingestionComplete is
// `explored_endpoints::find_all_preingestion_complete`.
func findAllPreingestionComplete(ctx context.Context, q Querier) ([]exploredEndpointRow, error) {
	query := exploredEndpointColumns + `WHERE preingestion_state->'state' = '"complete"'`
	rows, err := q.QueryContext(ctx, query)
	return scanExploredEndpoints(rows, err, query)
}

// findExploredEndpointsByIPs is `explored_endpoints::find_by_ips`.
func findExploredEndpointsByIPs(ctx context.Context, q Querier, ips []netip.Addr) ([]exploredEndpointRow, error) {
	query := exploredEndpointColumns + `WHERE address=ANY($1)`
	rows, err := q.QueryContext(ctx, query, ips)
	return scanExploredEndpoints(rows, err, query)
}

// isPreingestionComplete is `is_preingestion_complete`: every address of the
// BMC's interfaces, and the explored address, has completed preingestion.
func isPreingestionComplete(ctx context.Context, q Querier, bmcMac nettype.MAC, bmcIP netip.Addr) (bool, error) {
	// Re-read aliases under the shared interface lock because candidate
	// selection can be stale: machine_interface::find_by_mac_address_for_update.
	query := "SELECT id FROM machine_interfaces WHERE mac_address = $1 ORDER BY id FOR UPDATE"
	if _, err := q.ExecContext(ctx, query, bmcMac.HW()); err != nil {
		return false, queryErr(query, err)
	}
	interfaces, err := interfacesByMAC(ctx, q, bmcMac)
	if err != nil {
		return false, err
	}
	addresses := map[netip.Addr]struct{}{bmcIP: {}}
	for i := range interfaces {
		for _, a := range interfaces[i].Addresses {
			addresses[a] = struct{}{}
		}
	}
	list := sortedAddrs(addresses)
	endpoints, err := findExploredEndpointsByIPs(ctx, q, list)
	if err != nil {
		return false, err
	}
	for _, address := range list {
		complete := false
		for i := range endpoints {
			if endpoints[i].Address == address && endpoints[i].PreingestionComplete {
				complete = true
				break
			}
		}
		if !complete {
			slog.Info("Waiting for all BMC endpoints to complete preingestion", "bmc_mac_address", bmcMac.String(), "bmc_ip_address", address)
			return false, nil
		}
	}
	return true, nil
}

// associateBmcInterfaceWith is `machine_interface::associate_bmc_interface`
// for MachineInterfaceAssociation::Switch ("switch_id", "Switch") and
// ::PowerShelf ("power_shelf_id", "PowerShelf").
func associateBmcInterfaceWith(ctx context.Context, q Querier, interfaceID, column, association, ownerID string) error {
	query := "UPDATE machine_interfaces SET " + column + "=$1, association_type=$2::association_type, " +
		"interface_type='Bmc'::interface_type, primary_interface=false " +
		"WHERE id=$3::uuid RETURNING id"
	var id string
	if err := q.QueryRowContext(ctx, query, ownerID, association, interfaceID).Scan(&id); err != nil {
		if violatesConstraint(err, violationMaxOneAssociation) {
			return ErrMaxOneInterfaceAssociation
		}
		return queryErr(query, err)
	}
	return nil
}

// metadataForCreate is the metadata `switch::create` and `power_shelf::create`
// store: the expected name, or the id when it is empty.
func metadataForCreate(metadata Metadata, id string) (name, description, labels string, err error) {
	name = metadata.Name
	if name == "" {
		name = id
	}
	labelMap := metadata.Labels
	if labelMap == nil {
		labelMap = map[string]string{}
	}
	raw, err := json.Marshal(labelMap)
	return name, metadata.Description, string(raw), err
}

// --- switches ----------------------------------------------------------------

// ExploredManagedSwitch is `ExploredManagedSwitch`.
type ExploredManagedSwitch struct {
	BmcIP  netip.Addr
	Report *explorermodel.EndpointExplorationReport
}

// identifySwitchesToIngest is `SwitchCreator::identify_switches_to_ingest`.
func (ic *InventoryCreator) identifySwitchesToIngest(ctx context.Context, index ExpectedIndex, suppressedBmcMacs map[nettype.MAC]struct{}) ([]ExploredManagedSwitch, error) {
	endpoints, err := findAllPreingestionComplete(ctx, ic.Machines.Pool)
	if err != nil {
		return nil, err
	}
	var out []ExploredManagedSwitch
	for i := range endpoints {
		ep := &endpoints[i]
		if expected := index.MatchedExpectedSwitch(ep.Address); expected != nil {
			if _, suppressed := suppressedBmcMacs[expected.BmcMacAddress]; suppressed {
				slog.Info("Skipping ingestion of suppressed switch", "bmc_ip_address", ep.Address, "bmc_mac_address", expected.BmcMacAddress.String())
				continue
			}
		}
		if ep.Report.EndpointType == explorermodel.EndpointTypeBmc && ep.Report.IsSwitch() {
			out = append(out, ExploredManagedSwitch{BmcIP: ep.Address, Report: ep.Report})
		}
	}
	return out, nil
}

// switchesWithBmcInfo is SWITCHES_WITH_BMC_INFO (switch.rs:328).
const switchesWithBmcInfo = `SELECT
    id, config, status, deleted, bmc_mac_address, bmc_info,
    bmc_credential_rotation_requested, decommission_requested,
    controller_state, controller_state_version, controller_state_outcome,
    switch_maintenance_requested || jsonb_build_object('action_id', (SELECT id FROM cm_actions WHERE switch_id = switches.id AND request_key = switches.switch_maintenance_requested->>'requested_at')) AS switch_maintenance_requested, switch_reprovisioning_requested,
    firmware_upgrade_status, nvos_update_status, fabric_manager_status,
    nvlink_domain_uuid, name, description, labels, version, is_primary,
    rack_id, slot_number, tray_index, health_reports
FROM (
    SELECT s.*, bmc.json AS bmc_info
    FROM switches s
    LEFT JOIN LATERAL (
        SELECT jsonb_strip_nulls(jsonb_build_object(
            'machine_interface_id', bmc_i.id,
            'ip', host(bmc_addr.address),
            'mac', bmc_i.mac_address::text
        )) AS json
        FROM machine_interfaces bmc_i
        LEFT JOIN LATERAL (
            SELECT a.address
            FROM machine_interface_addresses a
            WHERE a.interface_id = bmc_i.id
            ORDER BY family(a.address), a.address
            LIMIT 1
        ) AS bmc_addr ON true
        WHERE bmc_i.switch_id = s.id
          AND bmc_i.interface_type = 'Bmc'
        ORDER BY bmc_i.created ASC
        LIMIT 1
    ) AS bmc ON true
) AS switches`

// findIDAndConfig runs a `find_by` of switches or power shelves and returns
// each row's id and config, the two columns the creators read.
func findIDAndConfig(ctx context.Context, q Querier, query string, args ...any) (ids, configs []string, err error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, queryErr(query, err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, nil, queryErr(query, err)
	}
	for rows.Next() {
		var id, config string
		rest := make([]any, len(columns)-2)
		dest := []any{&id, &config}
		for i := range rest {
			dest = append(dest, &rest[i])
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, nil, queryErr(query, err)
		}
		ids, configs = append(ids, id), append(configs, config)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, queryErr(query, err)
	}
	return ids, configs, nil
}

// createSwitches is `SwitchCreator::create_switches`.
func (ic *InventoryCreator) createSwitches(ctx context.Context, metrics *Metrics, switches []ExploredManagedSwitch, index ExpectedIndex) error {
	// One query replaces a per-switch transaction for switches that already
	// exist; `create_switch` keeps its own checks for the rest.
	// switch::find_all_bmc_mac_addresses
	query := "SELECT bmc_mac_address FROM switches WHERE bmc_mac_address IS NOT NULL"
	rows, err := ic.Machines.Pool.QueryContext(ctx, query)
	if err != nil {
		return queryErr("switch::find_all_bmc_mac_addresses", err)
	}
	existing := map[nettype.MAC]struct{}{}
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			rows.Close()
			return queryErr("switch::find_all_bmc_mac_addresses", err)
		}
		mac, err := nettype.ParseMAC(text)
		if err != nil {
			rows.Close()
			return queryErr("switch::find_all_bmc_mac_addresses", err)
		}
		existing[mac] = struct{}{}
	}
	if err := rows.Close(); err != nil {
		return queryErr("switch::find_all_bmc_mac_addresses", err)
	}
	if err := rows.Err(); err != nil {
		return queryErr("switch::find_all_bmc_mac_addresses", err)
	}

	skippedExisting := 0
	for i := range switches {
		explored := &switches[i]
		// The cap counts every pass of the run, so a later pass starts from
		// where the earlier ones left the count.
		if uint64(metrics.CreatedSwitchesCount) >= ic.Config.SwitchesCreatedPerRun {
			break
		}
		expected := index.MatchedExpectedSwitch(explored.BmcIP)
		if expected == nil {
			slog.Info("No expected switch found", "bmc_ip_address", explored.BmcIP)
			continue
		}
		if _, ok := existing[expected.BmcMacAddress]; ok {
			skippedExisting++
			continue
		}
		created, err := ic.CreateManagedSwitch(ctx, explored, expected)
		switch {
		case err != nil:
			slog.Error("Failed to create managed switch", "error", err, "bmc_ip_address", explored.BmcIP)
		case created:
			slog.Info("Created managed switch from explored endpoint", "bmc_ip_address", explored.BmcIP,
				"bmc_mac_address", expected.BmcMacAddress.String(), "rack_id", expected.RackID)
			metrics.CreatedSwitchesCount++
		}
	}
	if skippedExisting > 0 {
		slog.Info("Skipped switches that already exist", "skipped_existing_switches", skippedExisting)
	}
	return nil
}

// CreateManagedSwitch is `SwitchCreator::create_managed_switch`: one switch
// in its own transaction. created is false when the switch exists or its BMC
// endpoints have not completed preingestion.
func (ic *InventoryCreator) CreateManagedSwitch(ctx context.Context, explored *ExploredManagedSwitch, expected *ExpectedSwitch) (created bool, err error) {
	err = ic.Machines.inTx(ctx, func(tx *sql.Tx) error {
		created, err = ic.createSwitch(ctx, tx, explored, expected)
		return err
	})
	return created && err == nil, err
}

// createSwitch is `SwitchCreator::create_switch` with
// `create_switch_from_explored_switch`.
func (ic *InventoryCreator) createSwitch(ctx context.Context, q Querier, explored *ExploredManagedSwitch, expected *ExpectedSwitch) (bool, error) {
	// Defense against the duplicate-switches bug: if a switch already exists
	// for this BMC MAC, don't make another one.
	// switch::find_by_bmc_mac_address
	ids, _, err := findIDAndConfig(ctx, q, switchesWithBmcInfo+" WHERE bmc_mac_address=$1", expected.BmcMacAddress.HW())
	if err != nil {
		return false, err
	}
	if len(ids) > 0 {
		slog.Warn("Switch already exists for this BMC MAC; skipping discovery", "bmc_mac_address", expected.BmcMacAddress.String(), "existing_switch_id", ids[0])
		return false, nil
	}

	complete, err := isPreingestionComplete(ctx, q, expected.BmcMacAddress, explored.BmcIP)
	if err != nil || !complete {
		return false, err
	}

	// generate_switch_id fails for a missing chassis serial and the literal
	// "NA" placeholder; the switch is picked back up on a later cycle.
	generated, err := explored.Report.GenerateSwitchID()
	if err != nil {
		return false, err
	}
	if generated == nil {
		return false, internalf("generate_switch_id returned no switch ID for %s", explored.BmcIP)
	}
	switchID := generated.String()
	slog.Info("switch ID generated", "switch_id", switchID)

	// switch::find_by_id
	ids, _, err = findIDAndConfig(ctx, q, switchesWithBmcInfo+" WHERE id=$1", switchID)
	if err != nil {
		return false, err
	}
	if len(ids) > 1 {
		return false, queryErr("Switch::find_by_id", internalf("searching for switch %s returned multiple results", switchID))
	}
	if len(ids) == 1 {
		slog.Warn("Switch already exists, skipping.", "switch_id", switchID)
		return false, nil
	}

	// create_switch_from_explored_switch
	name := expected.Metadata.Name
	if name == "" {
		name = expected.SerialNumber
	}
	// SwitchConfig { name, enable_nmxc: false, fabric_manager_config: None }
	config, err := json.Marshal(struct {
		Name                string  `json:"name"`
		EnableNmxc          bool    `json:"enable_nmxc"`
		FabricManagerConfig *string `json:"fabric_manager_config"`
	}{Name: name})
	if err != nil {
		return false, err
	}
	metadataName, description, labels, err := metadataForCreate(expected.Metadata, switchID)
	if err != nil {
		return false, err
	}
	// switch::create: SwitchControllerState::Created, slot_number and
	// tray_index None.
	query := "INSERT INTO switches (id, name, config, controller_state, controller_state_version, bmc_mac_address, description, labels, version, rack_id, slot_number, tray_index) VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb, $9, $10, $11, $12) RETURNING id"
	var id string
	if err := q.QueryRowContext(ctx, query, switchID, metadataName, string(config), `{"state":"created"}`, configversion.Initial(),
		expected.BmcMacAddress.HW(), description, labels, configversion.Initial(), nullable(expected.RackID), nil, nil).Scan(&id); err != nil {
		return false, queryErr("create switch", err)
	}

	// Link the switch's BMC machine_interface back to the switch and mark it
	// as a `Bmc` interface.
	interfaces, err := interfacesByMAC(ctx, q, expected.BmcMacAddress)
	if err != nil {
		return false, err
	}
	if len(interfaces) > 0 {
		if err := associateBmcInterfaceWith(ctx, q, interfaces[0].ID, "switch_id", "Switch", switchID); err != nil {
			return false, err
		}
	}
	if expected.RackID != nil {
		if _, err := ensureRackExists(ctx, q, *expected.RackID); err != nil {
			return false, err
		}
	}
	return true, nil
}

// --- power shelves -----------------------------------------------------------

// identifyPowerShelvesToIngest is
// `PowerShelfCreator::identify_power_shelves_to_ingest`.
func (ic *InventoryCreator) identifyPowerShelvesToIngest(ctx context.Context, index ExpectedIndex, suppressedBmcMacs map[nettype.MAC]struct{}) ([]exploredEndpointRow, error) {
	endpoints, err := findAllPreingestionComplete(ctx, ic.Machines.Pool)
	if err != nil {
		return nil, err
	}
	var out []exploredEndpointRow
	for _, ep := range endpoints {
		if expected := index.MatchedExpectedPowerShelf(ep.Address); expected != nil {
			if _, suppressed := suppressedBmcMacs[expected.BmcMacAddress]; suppressed {
				slog.Info("Skipping ingestion of suppressed power shelf", "bmc_ip_address", ep.Address, "bmc_mac_address", expected.BmcMacAddress.String())
				continue
			}
		}
		if ep.Report.EndpointType != explorermodel.EndpointTypeBmc {
			continue
		}
		if ep.Report.IsPowerShelf() {
			out = append(out, ep)
		}
	}
	return out, nil
}

// powerShelvesWithBmcInfo is POWER_SHELVES_WITH_BMC_INFO (power_shelf.rs:268).
const powerShelvesWithBmcInfo = `SELECT
    id, config, status, deleted, bmc_mac_address, bmc_info,
    bmc_credential_rotation_requested, decommission_requested,
    controller_state, controller_state_version, controller_state_outcome,
    power_shelf_maintenance_requested || jsonb_build_object('action_id', (SELECT id FROM cm_actions WHERE power_shelf_id = power_shelves.id AND request_key = power_shelves.power_shelf_maintenance_requested->>'requested_at')) AS power_shelf_maintenance_requested, power_shelf_reprovisioning_requested,
    firmware_upgrade_status, nvlink_domain_uuid, name, description, labels,
    version, rack_id, health_reports
FROM (
    SELECT ps.*, bmc.json AS bmc_info
    FROM power_shelves ps
    LEFT JOIN LATERAL (
        SELECT jsonb_strip_nulls(jsonb_build_object(
            'machine_interface_id', bmc_i.id,
            'ip', host(bmc_addr.address),
            'mac', bmc_i.mac_address::text
        )) AS json
        FROM machine_interfaces bmc_i
        LEFT JOIN LATERAL (
            SELECT a.address
            FROM machine_interface_addresses a
            WHERE a.interface_id = bmc_i.id
            ORDER BY family(a.address), a.address
            LIMIT 1
        ) AS bmc_addr ON true
        WHERE bmc_i.power_shelf_id = ps.id
          AND bmc_i.interface_type = 'Bmc'
        ORDER BY bmc_i.created ASC
        LIMIT 1
    ) AS bmc ON true
) AS power_shelves`

// powerShelfAlreadyExists is `power_shelf_already_exists`.
func powerShelfAlreadyExists(expected *ExpectedPowerShelf, existingBmcMacs map[nettype.MAC]struct{}, existingNames map[string]struct{}) bool {
	if _, ok := existingBmcMacs[expected.BmcMacAddress]; ok {
		return true
	}
	_, ok := existingNames[expected.Metadata.Name]
	return expected.Metadata.Name != "" && ok
}

// createPowerShelves is `PowerShelfCreator::create_power_shelves`.
func (ic *InventoryCreator) createPowerShelves(ctx context.Context, metrics *Metrics, powerShelves []exploredEndpointRow, index ExpectedIndex) error {
	// One query replaces a per-shelf transaction for shelves that already
	// exist; `create_power_shelf` keeps its own checks for the rest.
	// power_shelf::find_all_bmc_mac_addresses_and_names
	query := "SELECT bmc_mac_address, COALESCE(config->>'name', name) FROM power_shelves"
	const op = "power_shelf::find_all_bmc_mac_addresses_and_names"
	rows, err := ic.Machines.Pool.QueryContext(ctx, query)
	if err != nil {
		return queryErr(op, err)
	}
	existingBmcMacs := map[nettype.MAC]struct{}{}
	existingNames := map[string]struct{}{}
	for rows.Next() {
		var macText sql.NullString
		var name string
		if err := rows.Scan(&macText, &name); err != nil {
			rows.Close()
			return queryErr(op, err)
		}
		if macText.Valid {
			mac, err := nettype.ParseMAC(macText.String)
			if err != nil {
				rows.Close()
				return queryErr(op, err)
			}
			existingBmcMacs[mac] = struct{}{}
		}
		existingNames[name] = struct{}{}
	}
	if err := rows.Close(); err != nil {
		return queryErr(op, err)
	}
	if err := rows.Err(); err != nil {
		return queryErr(op, err)
	}

	skippedExisting := 0
	for i := range powerShelves {
		endpoint := &powerShelves[i]
		// The cap counts every pass of the run.
		if uint64(metrics.CreatedPowerShelvesCount) >= ic.Config.PowerShelvesCreatedPerRun {
			break
		}
		expected := index.MatchedExpectedPowerShelf(endpoint.Address)
		if expected == nil {
			slog.Info("No expected power shelf found", "bmc_ip_address", endpoint.Address)
			continue
		}
		if powerShelfAlreadyExists(expected, existingBmcMacs, existingNames) {
			skippedExisting++
			continue
		}
		created, err := ic.CreatePowerShelf(ctx, endpoint.Address, endpoint.Report, expected)
		switch {
		case err != nil:
			slog.Error("Failed to create power shelf", "error", err, "bmc_ip_address", endpoint.Address)
		case created:
			metrics.CreatedPowerShelvesCount++
		}
	}
	if skippedExisting > 0 {
		slog.Info("Skipped power shelves that already exist", "skipped_existing_power_shelves", skippedExisting)
	}
	return nil
}

// CreatePowerShelf is `PowerShelfCreator::create_power_shelf`: one power
// shelf in its own transaction. created is false when a shelf with this BMC
// MAC or name exists or its BMC endpoints have not completed preingestion.
func (ic *InventoryCreator) CreatePowerShelf(ctx context.Context, address netip.Addr, report *explorermodel.EndpointExplorationReport, expected *ExpectedPowerShelf) (created bool, err error) {
	tx, err := ic.Machines.Pool.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after commit

	// Defense against the duplicate-power-shelves bug.
	// power_shelf::find_by_bmc_mac_address
	ids, _, err := findIDAndConfig(ctx, tx, powerShelvesWithBmcInfo+" WHERE bmc_mac_address=$1", expected.BmcMacAddress.HW())
	if err != nil {
		return false, err
	}
	if len(ids) > 0 {
		slog.Warn("Power shelf already exists for this BMC MAC; skipping discovery", "bmc_mac_address", expected.BmcMacAddress.String(),
			"existing_power_shelf_id", ids[0], "bmc_ip_address", address)
		return false, tx.Rollback()
	}

	// Check if a power shelf with the same name already exists.
	if expected.Metadata.Name != "" {
		// power_shelf::find_by(ObjectColumnFilter::All)
		_, configs, err := findIDAndConfig(ctx, tx, powerShelvesWithBmcInfo+" WHERE true")
		if err != nil {
			return false, err
		}
		for _, raw := range configs {
			var config struct {
				Name string `json:"name"`
			}
			if err := json.Unmarshal([]byte(raw), &config); err != nil {
				return false, queryErr(powerShelvesWithBmcInfo+" WHERE true", err)
			}
			if config.Name == expected.Metadata.Name {
				slog.Warn("Power shelf with this name already exists; skipping creation", "power_shelf_name", expected.Metadata.Name, "bmc_ip_address", address)
				return false, tx.Rollback()
			}
		}
	}

	complete, err := isPreingestionComplete(ctx, tx, expected.BmcMacAddress, address)
	if err != nil {
		return false, err
	}
	if !complete {
		return false, tx.Rollback()
	}

	// Mint the power shelf id from the chassis: prefer a chassis whose id
	// identifies it as a power shelf, falling back to the first chassis, and
	// to defaults for missing fields.
	var chassis *explorermodel.Chassis
	for i := range report.Chassis {
		if strings.Contains(strings.ToLower(report.Chassis[i].ID), "powershelf") {
			chassis = &report.Chassis[i]
			break
		}
	}
	if chassis == nil && len(report.Chassis) > 0 {
		chassis = &report.Chassis[0]
	}
	if chassis == nil {
		slog.Warn("Power shelf endpoint reports no chassis; using defaults for the power shelf id", "bmc_ip_address", address)
	}
	serial, vendor, model := expected.Metadata.Name, "NVIDIA", "PowerShelf"
	if chassis != nil {
		if s, ok := chassis.InventorySerialNumber(); ok {
			serial = s
		}
		if chassis.Manufacturer != nil {
			vendor = *chassis.Manufacturer
		}
		if chassis.Model != nil {
			model = *chassis.Model
		}
	}
	powerShelfID := explorermodel.PowerShelfIDFromHardwareInfo(serial, vendor, model).String()

	// PowerShelfConfig { name, capacity: Some(100), voltage: Some(240) }
	config, err := json.Marshal(struct {
		Name     string `json:"name"`
		Capacity uint32 `json:"capacity"`
		Voltage  uint32 `json:"voltage"`
	}{Name: expected.Metadata.Name, Capacity: 100, Voltage: 240})
	if err != nil {
		return false, err
	}
	metadataName, description, labels, err := metadataForCreate(expected.Metadata, powerShelfID)
	if err != nil {
		return false, err
	}
	// power_shelf::create: PowerShelfControllerState::Initializing.
	query := "INSERT INTO power_shelves (id, name, config, controller_state, controller_state_version, bmc_mac_address, description, labels, version, rack_id) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10) RETURNING id"
	var id string
	if err := tx.QueryRowContext(ctx, query, powerShelfID, metadataName, string(config), `{"state":"initializing"}`, configversion.Initial(),
		expected.BmcMacAddress.HW(), description, labels, configversion.Initial(), nullable(expected.RackID)).Scan(&id); err != nil {
		return false, queryErr("create power_shelf", err)
	}

	interfaces, err := interfacesByMAC(ctx, tx, expected.BmcMacAddress)
	if err != nil {
		return false, err
	}
	if len(interfaces) > 0 {
		// The shelf's BMC/PMC interface is its management endpoint.
		if err := associateBmcInterfaceWith(ctx, tx, interfaces[0].ID, "power_shelf_id", "PowerShelf", powerShelfID); err != nil {
			return false, err
		}
	}
	if expected.RackID != nil {
		if _, err := ensureRackExists(ctx, tx, *expected.RackID); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	slog.Info("Created power shelf", "power_shelf_id", powerShelfID, "bmc_ip_address", address)
	return true, nil
}
