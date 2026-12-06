package machinecreator

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"sort"
	"strings"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// The database functions managed host creation calls that neither machinedb
// nor interfaces.go carries. Each names the Rust function it ports; the ones
// marked "duplicated from internal/core" exist there unexported.

// queryID runs an `UPDATE ... RETURNING id` that Core reads with fetch_one.
func queryID(ctx context.Context, q Querier, query string, args ...any) error {
	var id string
	if err := q.QueryRowContext(ctx, query, args...).Scan(&id); err != nil {
		return queryErr(query, err)
	}
	return nil
}

// --- expected_dpu_loopback_reservation ---------------------------------------

// DpuLoopbackReservation is `DpuLoopbackReservation`.
type DpuLoopbackReservation struct {
	DpuOobNet0MacAddress nettype.MAC
	LoopbackIPv4         *netip.Addr
	LoopbackIPv6         *netip.Addr
}

func sameAddr(a, b *netip.Addr) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func sameReservations(a, b []DpuLoopbackReservation) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].DpuOobNet0MacAddress != b[i].DpuOobNet0MacAddress ||
			!sameAddr(a[i].LoopbackIPv4, b[i].LoopbackIPv4) || !sameAddr(a[i].LoopbackIPv6, b[i].LoopbackIPv6) {
			return false
		}
	}
	return true
}

// findReservationsForMachine is
// `expected_dpu_loopback_reservation::find_for_machine` (:73).
func findReservationsForMachine(ctx context.Context, q Querier, hostBmcMac nettype.MAC) ([]DpuLoopbackReservation, error) {
	query := "SELECT dpu_oob_net0_mac_address, loopback_ipv4, loopback_ipv6 " +
		"FROM expected_dpu_loopback_reservations " +
		"WHERE host_bmc_mac_address = $1 " +
		"ORDER BY dpu_oob_net0_mac_address"
	rows, err := q.QueryContext(ctx, query, hostBmcMac.HW())
	if err != nil {
		return nil, queryErr(query, err)
	}
	defer rows.Close()
	var out []DpuLoopbackReservation
	for rows.Next() {
		var (
			mac    string
			v4, v6 sql.NullString
			r      DpuLoopbackReservation
		)
		if err := rows.Scan(&mac, &v4, &v6); err != nil {
			return nil, queryErr(query, err)
		}
		if r.DpuOobNet0MacAddress, err = nettype.ParseMAC(mac); err != nil {
			return nil, queryErr(query, err)
		}
		if v4.Valid {
			a, err := nettype.DBIP(v4.String)
			if err != nil {
				return nil, queryErr(query, err)
			}
			if !a.Is4() {
				return nil, queryErr(query, fmt.Errorf("loopback_ipv4 holds a non-IPv4 address: %s", a))
			}
			r.LoopbackIPv4 = &a
		}
		if v6.Valid {
			a, err := nettype.DBIP(v6.String)
			if err != nil {
				return nil, queryErr(query, err)
			}
			if a.Is4() {
				return nil, queryErr(query, fmt.Errorf("loopback_ipv6 holds a non-IPv6 address: %s", a))
			}
			r.LoopbackIPv6 = &a
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(query, err)
	}
	return out, nil
}

// lockReservationsForMachine is
// `expected_dpu_loopback_reservation::lock_for_machine` (:153) with
// `lock_inventory`.
func lockReservationsForMachine(ctx context.Context, q Querier, hostBmcMac nettype.MAC) error {
	query := "LOCK TABLE expected_machines IN ROW EXCLUSIVE MODE"
	if _, err := q.ExecContext(ctx, query); err != nil {
		return queryErr(query, err)
	}
	query = "SELECT 1 FROM expected_dpu_loopback_reservations " +
		"WHERE host_bmc_mac_address = $1 " +
		"FOR UPDATE"
	rows, err := q.QueryContext(ctx, query, hostBmcMac.HW())
	if err != nil {
		return queryErr(query, err)
	}
	for rows.Next() {
	}
	if err := rows.Close(); err != nil {
		return queryErr(query, err)
	}
	if err := rows.Err(); err != nil {
		return queryErr(query, err)
	}
	return nil
}

// --- machine_interface -------------------------------------------------------

// loadAdminSegments is `load_admin_segments` (machine_interface.rs:4096):
// every admin segment, sorted by id, without locking. Duplicated from
// internal/core (adminrecLoadAdminSegments).
func loadAdminSegments(ctx context.Context, q Querier) ([]netSegment, error) {
	// network_segment::list_segment_ids (network_segment.rs:427)
	query := "SELECT id FROM network_segments where network_segment_type=$1"
	rows, err := q.QueryContext(ctx, query, "admin")
	if err != nil {
		return nil, queryErr(query, err)
	}
	var segmentIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, queryErr(query, err)
		}
		segmentIDs = append(segmentIDs, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, queryErr(query, err)
	}
	if err := rows.Close(); err != nil {
		return nil, queryErr(query, err)
	}
	segmentIDs = sortedUnique(segmentIDs)
	if len(segmentIDs) == 0 {
		return nil, nil
	}

	// network_segment::find_by(ObjectColumnFilter::List(IdColumn, ..)) (:898)
	segments, err := scanSegments(q.QueryContext(ctx, segmentSnapshotSQL+" WHERE id=ANY($1)", "{"+strings.Join(segmentIDs, ",")+"}"))
	if err != nil {
		return nil, err
	}
	sort.SliceStable(segments, func(i, j int) bool { return segments[i].ID < segments[j].ID })
	if len(segments) != len(segmentIDs) {
		return nil, internalf("Loaded %d admin segments for %d admin segment IDs", len(segments), len(segmentIDs))
	}
	return segments, nil
}

// lockAllAdminSegmentsForAllocation is
// `lock_all_admin_segments_for_allocation` (:2689) over
// `load_and_lock_all_admin_segments` (:4132): every admin segment, locked
// ascending, shared while every admin prefix is IPv4 and exclusive once any
// admin segment carries an IPv6 prefix. Duplicated from internal/core
// (adminrecLoadAndLockAllAdminSegments).
func lockAllAdminSegmentsForAllocation(ctx context.Context, q Querier) error {
	segments, err := loadAdminSegments(ctx, q)
	if err != nil {
		return err
	}
	segmentIDs := make([]string, len(segments))
	exclusive := false
	for i := range segments {
		segmentIDs[i] = segments[i].ID
		if segmentNeedsExclusiveLock(segments[i].Prefixes) {
			exclusive = true
		}
	}
	return lockSegments(ctx, q, segmentIDs, !exclusive)
}

// dpuOwnsOobMac is `machine_interface::dpu_owns_oob_mac` (:582).
func dpuOwnsOobMac(ctx context.Context, q Querier, dpuID machinemodel.MachineID, mac nettype.MAC) (bool, error) {
	query := `SELECT COALESCE(
        bool_and(machine_id IS NOT DISTINCT FROM $2) AND bool_or(interface_type = 'Data'),
        EXISTS (SELECT 1 FROM predicted_machine_interfaces
                WHERE mac_address = $1 AND machine_id = $2 AND expected_network_segment_type = 'underlay')
    )
    FROM machine_interfaces
    WHERE mac_address = $1
      AND (machine_id IS NOT NULL OR switch_id IS NOT NULL OR power_shelf_id IS NOT NULL)`
	var owns bool
	if err := q.QueryRowContext(ctx, query, mac.HW(), dpuID.String()).Scan(&owns); err != nil {
		return false, queryErr(query, err)
	}
	return owns, nil
}

// setPrimaryInterface is `machine_interface::set_primary_interface` (:269).
// Duplicated from internal/core.
func setPrimaryInterface(ctx context.Context, q Querier, interfaceID string, primary bool) error {
	query := "UPDATE machine_interfaces SET primary_interface=$1 WHERE id=$2::uuid RETURNING id"
	var id string
	err := q.QueryRowContext(ctx, query, primary, interfaceID).Scan(&id)
	if err != nil {
		if violatesConstraint(err, violationOnePrimary) {
			return ErrOnePrimaryInterface
		}
		return queryErr(query, err)
	}
	return nil
}

// demotePrimaryInterfacesForMachine is
// `machine_interface::demote_primary_interfaces_for_machine` (:343).
func demotePrimaryInterfacesForMachine(ctx context.Context, q Querier, machineID machinemodel.MachineID) error {
	query := "UPDATE machine_interfaces SET primary_interface=false WHERE machine_id=$1 AND primary_interface=true"
	if _, err := q.ExecContext(ctx, query, machineID.String()); err != nil {
		return queryErr(query, err)
	}
	return nil
}

// associateInterfaceWithMachine is
// `machine_interface::associate_interface_with_machine` (:488) for
// MachineInterfaceAssociation::Machine.
func associateInterfaceWithMachine(ctx context.Context, q Querier, interfaceID string, machineID machinemodel.MachineID) error {
	err := machinedb.AssociateInterfaceWithMachine(ctx, q, machinemodel.UUID(interfaceID), machineID)
	switch {
	case errors.Is(err, machinedb.ErrOnePrimaryInterface):
		return ErrOnePrimaryInterface
	case errors.Is(err, machinedb.ErrMaxOneInterfaceAssociation):
		return ErrMaxOneInterfaceAssociation
	}
	return err
}

// associateInterfaceWithDpuMachine is
// `machine_interface::associate_interface_with_dpu_machine` (:411).
// Duplicated from internal/core.
func associateInterfaceWithDpuMachine(ctx context.Context, q Querier, interfaceID string, dpuID machinemodel.MachineID) error {
	return queryID(ctx, q, "UPDATE machine_interfaces SET attached_dpu_machine_id=$1 where id=$2::uuid RETURNING id", dpuID.String(), interfaceID)
}

// associateBmcInterface is `machine_interface::associate_bmc_interface`
// (:433) for MachineInterfaceAssociation::Machine.
func associateBmcInterface(ctx context.Context, q Querier, interfaceID string, machineID machinemodel.MachineID) error {
	query := "UPDATE machine_interfaces SET machine_id=$1, association_type=$2::association_type, " +
		"interface_type='Bmc'::interface_type, primary_interface=false " +
		"WHERE id=$3::uuid RETURNING id"
	var id string
	err := q.QueryRowContext(ctx, query, machineID.String(), "Machine", interfaceID).Scan(&id)
	if err != nil {
		if violatesConstraint(err, violationMaxOneAssociation) {
			return ErrMaxOneInterfaceAssociation
		}
		return queryErr(query, err)
	}
	return nil
}

// interfacesByMachineID is `machine_interface::find_by_machine_ids` (:791)
// for one machine: its non-BMC interfaces, in the query's order.
func interfacesByMachineID(ctx context.Context, q Querier, machineID machinemodel.MachineID) ([]ifaceSnap, error) {
	list, err := scanInterfaces(q.QueryContext(ctx, interfaceSnapshotSQL+" WHERE mi.machine_id=ANY($1)", []string{machineID.String()}))
	if err != nil {
		return nil, err
	}
	var out []ifaceSnap
	for i := range list {
		if list[i].InterfaceType != "Bmc" {
			out = append(out, list[i])
		}
	}
	return out, nil
}

// createHostMachineDpuInterfaceProactively is
// `machine_interface::create_host_machine_dpu_interface_proactively`
// (:3209): the admin interface of the host behind a DPU, created or reused,
// attached to the DPU. Duplicated from internal/core
// (discCreateHostMachineDpuInterfaceProactively).
func createHostMachineDpuInterfaceProactively(ctx context.Context, q Querier, hw *explorermodel.HardwareInfo, dpuID machinemodel.MachineID,
	adminFnnEnabled bool, retainedWindow *time.Duration) (*ifaceSnap, error) {
	// network_segment::admin (network_segment.rs:1293)
	query := segmentSnapshotSQL + " WHERE network_segment_type = 'admin' ORDER BY ns.id"
	all, err := scanSegments(q.QueryContext(ctx, query))
	if err != nil {
		return nil, err
	}
	if len(all) == 0 {
		return nil, queryErr(query, sql.ErrNoRows)
	}
	var adminNetworks []netSegment
	for i := range all {
		network := &all[i]
		if len(network.Prefixes) == 0 {
			continue
		}
		anyV4, keep := false, true
		for j := range network.Prefixes {
			p := &network.Prefixes[j]
			if p.Prefix.Addr().Is4() {
				anyV4 = true
				if p.Gateway == nil {
					keep = false
				}
			}
		}
		if keep && (adminFnnEnabled || anyV4) {
			adminNetworks = append(adminNetworks, *network)
		}
	}
	if len(adminNetworks) == 0 {
		return nil, ErrAdminNetworkNotConfigured
	}

	hostMAC, err := hw.FactoryMacAddress()
	if err != nil {
		return nil, internalf("hardware info error: %s", err)
	}

	interfaces, err := interfacesByMAC(ctx, q, hostMAC)
	if err != nil {
		return nil, err
	}
	var machineInterface *ifaceSnap
	switch len(interfaces) {
	case 0:
		for i := range adminNetworks {
			// validate_dynamic_allocation (:1635)
			if adminNetworks[i].AllocationStrategy == "reserved" {
				return nil, internalf("segment %s configured for static DHCP leases only; no static reservation for MAC %s", adminNetworks[i].Name, hostMAC)
			}
		}
		// create (:2090): Automatic, InterfaceType::Data, AllocationType::Dhcp
		created, err := createDynamic(ctx, q, adminNetworks, hostMAC, true, "Data", "dhcp")
		if err != nil {
			return nil, err
		}
		if machineInterface, err = restoreRetainedBootInterface(ctx, q, created, retainedWindow); err != nil {
			return nil, err
		}
	case 1:
		machineInterface = &interfaces[0]
		if err := reconcileInterfaceSegmentCandidates(ctx, q, machineInterface, adminNetworks); err != nil {
			return nil, err
		}
	default:
		slog.Warn("Unexpected number of host admin interfaces for DPU topology MAC",
			"mac_address", hostMAC.String(), "matching_interface_count", len(interfaces), "expected_interface_count", 1)
		return nil, &DuplicateMacError{Mac: hostMAC.String()}
	}
	if err := associateInterfaceWithDpuMachine(ctx, q, machineInterface.ID, dpuID); err != nil {
		return nil, err
	}
	return machineInterface, nil
}

// --- predicted_machine_interface ---------------------------------------------

// predictedInterface is `PredictedMachineInterface`.
type predictedInterface struct {
	ID              string
	MachineID       string
	MAC             nettype.MAC
	SegType         string
	BootInterfaceID *string
	Primary         bool
}

const predictedInterfaceColumns = "id, machine_id, mac_address, expected_network_segment_type, boot_interface_id, primary_interface"

func scanPredictedInterfaces(rows *sql.Rows, err error, query string) ([]predictedInterface, error) {
	if err != nil {
		return nil, queryErr(query, err)
	}
	defer rows.Close()
	var out []predictedInterface
	for rows.Next() {
		var (
			p    predictedInterface
			mac  string
			boot sql.NullString
		)
		if err := rows.Scan(&p.ID, &p.MachineID, &mac, &p.SegType, &boot, &p.Primary); err != nil {
			return nil, queryErr(query, err)
		}
		if p.MAC, err = nettype.ParseMAC(mac); err != nil {
			return nil, queryErr(query, err)
		}
		p.BootInterfaceID = strPtr(boot)
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(query, err)
	}
	return out, nil
}

// predictedInterfaceByMAC is `predicted_machine_interface::find_by_mac_address`.
func predictedInterfaceByMAC(ctx context.Context, q Querier, mac nettype.MAC) (*predictedInterface, error) {
	query := "SELECT " + predictedInterfaceColumns + " FROM predicted_machine_interfaces WHERE mac_address=$1"
	rows, err := q.QueryContext(ctx, query, mac.HW())
	list, err := scanPredictedInterfaces(rows, err, query)
	if err != nil || len(list) == 0 {
		return nil, err
	}
	return &list[0], nil
}

// predictedInterfacesByMachineID is
// `predicted_machine_interface::find_by_machine_id`.
func predictedInterfacesByMachineID(ctx context.Context, q Querier, machineID machinemodel.MachineID) ([]predictedInterface, error) {
	query := "SELECT " + predictedInterfaceColumns + " FROM predicted_machine_interfaces WHERE machine_id=$1"
	rows, err := q.QueryContext(ctx, query, machineID.String())
	return scanPredictedInterfaces(rows, err, query)
}

// createPredictedInterface is `predicted_machine_interface::create` (:175).
// segmentType is the `network_segment_type_t` label.
func createPredictedInterface(ctx context.Context, q Querier, machineID machinemodel.MachineID, mac nettype.MAC, segmentType string, bootInterfaceID *string, primary bool) error {
	query := `INSERT INTO predicted_machine_interfaces (machine_id, mac_address, expected_network_segment_type, boot_interface_id, primary_interface) VALUES ($1, $2, $3, $4, $5)
        RETURNING ` + predictedInterfaceColumns
	rows, err := q.QueryContext(ctx, query, machineID.String(), mac.HW(), segmentType, nullable(bootInterfaceID), primary)
	if _, err := scanPredictedInterfaces(rows, err, query); err != nil {
		return err
	}
	return nil
}

// ensureDpuOobInterfaceOwnership is
// `machine_interface::ensure_dpu_oob_interface_ownership` (:609).
func ensureDpuOobInterfaceOwnership(ctx context.Context, q Querier, dpuID machinemodel.MachineID, oobMac nettype.MAC) (bool, error) {
	interfaces, err := interfacesByMAC(ctx, q, oobMac)
	if err != nil {
		return false, err
	}
	if len(interfaces) > 0 && interfaces[0].MachineID == nil {
		slog.Info("Associating machine interface with machine", "machine_interface_id", interfaces[0].ID, "machine_id", dpuID.String())
		if err := associateInterfaceWithMachine(ctx, q, interfaces[0].ID, dpuID); err != nil {
			return false, err
		}
		if err := associateInterfaceWithDpuMachine(ctx, q, interfaces[0].ID, dpuID); err != nil {
			return false, err
		}
		return true, nil
	}
	if len(interfaces) == 0 {
		prediction, err := predictedInterfaceByMAC(ctx, q, oobMac)
		if err != nil {
			return false, err
		}
		if prediction != nil {
			if prediction.MachineID != dpuID.String() {
				return false, &AlreadyFoundError{Kind: "PredictedMachineInterface", ID: oobMac.String()}
			}
			return false, nil
		}
		if err := createPredictedInterface(ctx, q, dpuID, oobMac, "underlay", nil, true); err != nil {
			return false, err
		}
		slog.Info("Created predicted DPU OOB interface", "machine_id", dpuID.String(), "mac_address", oobMac.String())
		return true, nil
	}
	return false, nil
}

// --- bmc_metadata ------------------------------------------------------------

// updateBmcNetworkIntoTopologies is
// `bmc_metadata::update_bmc_network_into_topologies`.
func updateBmcNetworkIntoTopologies(ctx context.Context, q Querier, machineID machinemodel.MachineID, bmcInfo *explorermodel.BmcInfo) error {
	if bmcInfo.Mac == nil {
		return internalf("BMC Info in machine_topologies does not have a MAC address for machine %s", machineID)
	}
	slog.Info("Updating BMC info", "machine_id", machineID.String())
	value, err := json.Marshal(bmcInfo)
	if err != nil {
		return err
	}
	// A entry with same machine id is already created by discover_machine call.
	// Just update json by adding a ipmi_ip entry.
	query := "UPDATE machine_topologies SET topology = jsonb_set(topology, '{bmc_info}', $1, true) WHERE machine_id=$2 RETURNING machine_id"
	var id string
	err = q.QueryRowContext(ctx, query, string(value), machineID.String()).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return &NotFoundError{Kind: "machine_topologies.machine_id", ID: machineID.String()}
	}
	if err != nil {
		return queryErr(query, err)
	}
	return nil
}

// enrichMacAddress is `bmc_metadata::enrich_mac_address` (:108).
func enrichMacAddress(ctx context.Context, q Querier, bmcInfo *explorermodel.BmcInfo, caller string, machineID machinemodel.MachineID, persist bool) error {
	if bmcInfo.IP == nil {
		return internalf("%s cannot enrich BMC Info without a valid BMC IP address for machine %s: %+v", caller, machineID, *bmcInfo)
	}
	if bmcInfo.Mac != nil {
		return nil
	}
	iface, err := interfaceByIP(ctx, q, *bmcInfo.IP)
	if err != nil {
		return err
	}
	if iface == nil {
		// This should never happen. Should we return an error here?
		slog.Info("Failed to enrich BMC information: machine interface not found",
			"caller", caller, "machine_id", machineID.String(), "bmc_ip_address", bmcInfo.IP.String())
		return nil
	}
	slog.Info("Enriching BMC information", "caller", caller, "machine_id", machineID.String(), "mac_address", iface.MAC.String())
	mac := iface.MAC
	bmcInfo.Mac = &mac
	bmcInfo.MachineInterfaceID = &iface.ID
	if persist {
		return updateBmcNetworkIntoTopologies(ctx, q, machineID, bmcInfo)
	}
	return nil
}

// updateBmcNetworkIntoMachineInterfaces is
// `bmc_metadata::update_bmc_network_into_machine_interfaces` (:56).
func updateBmcNetworkIntoMachineInterfaces(ctx context.Context, q Querier, machineID machinemodel.MachineID, bmcInfo *explorermodel.BmcInfo) error {
	if bmcInfo.Mac == nil {
		return internalf("BMC Info does not have a MAC address for machine %s", machineID)
	}
	bmcMac := *bmcInfo.Mac
	var iface *ifaceSnap
	var err error
	switch {
	case bmcInfo.MachineInterfaceID != nil:
		if iface, err = interfaceFindOne(ctx, q, *bmcInfo.MachineInterfaceID); err != nil {
			return err
		}
	case bmcInfo.IP != nil:
		if iface, err = interfaceByIP(ctx, q, *bmcInfo.IP); err != nil {
			return err
		}
		if iface == nil {
			return &NotFoundError{Kind: "machine_interfaces.address", ID: bmcInfo.IP.String()}
		}
	default:
		list, err := interfacesByMAC(ctx, q, bmcMac)
		if err != nil {
			return err
		}
		if len(list) == 0 {
			return &NotFoundError{Kind: "machine_interfaces.mac_address", ID: bmcMac.String()}
		}
		iface = &list[0]
	}
	if iface.MAC != bmcMac {
		return internalf("BMC interface %s MAC %s does not match BMC Info MAC %s for machine %s", iface.ID, iface.MAC, bmcMac, machineID)
	}
	if err := associateBmcInterface(ctx, q, iface.ID, machineID); err != nil {
		return err
	}
	bmcInfo.MachineInterfaceID = &iface.ID
	return updateBmcNetworkIntoTopologies(ctx, q, machineID, bmcInfo)
}

// --- rack --------------------------------------------------------------------

// rackRow is the part of `Rack` creation reads.
type rackRow struct {
	ID            string
	RackProfileID *string
}

// ensureRackExists is `ensure_rack_exists` (lib.rs:242): the rack row, created
// from its expected rack when it does not exist; nil when there is no
// expected rack either.
func ensureRackExists(ctx context.Context, q Querier, rackID string) (*rackRow, error) {
	// rack::find_by(ObjectColumnFilter::One(IdColumn, rack_id))
	query := `SELECT id, rack_profile_id, rack_group_id, config, controller_state,
                controller_state_version, controller_state_outcome, health_reports,
                firmware_upgrade_job, nvos_update_job, created, updated, deleted,
                name, description, labels, version FROM racks WHERE id=$1`
	rows, err := q.QueryContext(ctx, query, rackID)
	if err != nil {
		return nil, queryErr(query, err)
	}
	var found []rackRow
	for rows.Next() {
		var (
			r       rackRow
			profile sql.NullString
			rest    [15]any
		)
		dest := []any{&r.ID, &profile}
		for i := range rest {
			dest = append(dest, &rest[i])
		}
		if err := rows.Scan(dest...); err != nil {
			rows.Close()
			return nil, queryErr(query, err)
		}
		r.RackProfileID = strPtr(profile)
		found = append(found, r)
	}
	if err := rows.Close(); err != nil {
		return nil, queryErr(query, err)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(query, err)
	}
	if len(found) > 0 {
		return &found[len(found)-1], nil
	}

	// expected_rack::find_by_rack_id (:26)
	query = `SELECT rack_id, rack_profile_id, metadata_name, metadata_description, metadata_labels,
        rack_group_id
        FROM expected_racks WHERE rack_id=$1`
	var (
		expectedID, profileID, name, description, labels string
		groupID                                          sql.NullString
	)
	err = q.QueryRowContext(ctx, query, rackID).Scan(&expectedID, &profileID, &name, &description, &labels, &groupID)
	if errors.Is(err, sql.ErrNoRows) {
		slog.Warn("No expected rack record found; skipping rack creation", "rack_id", rackID)
		return nil, nil
	}
	if err != nil {
		return nil, queryErr(query, err)
	}

	slog.Info("Rack does not exist, creating from expected rack", "rack_id", rackID)
	// rack::create_from_expected (:153) over create_with_group, with
	// RackConfig::default().
	const defaultRackConfig = `{"ingestion_in_progress":false,"reprovision_requested":false,"topology_changed":false,"maintenance_requested":null,"maintenance_termination_requested":false}`
	if name == "" {
		name = expectedID
	}
	version := configversion.Initial()
	query = `INSERT INTO racks(id, rack_profile_id, config, controller_state, controller_state_version, controller_state_outcome, name, description, labels, version, rack_group_id)
            VALUES($1, $2, $3::json, $4::json, $5, NULL, $6, $7, $8::jsonb, $9, $10)
            RETURNING id, rack_profile_id, rack_group_id, config, controller_state,
                      controller_state_version, controller_state_outcome, health_reports,
                      firmware_upgrade_job, nvos_update_job, created, updated, deleted,
                      name, description, labels, version`
	var (
		created rackRow
		profile sql.NullString
		rest    [15]any
	)
	dest := []any{&created.ID, &profile}
	for i := range rest {
		dest = append(dest, &rest[i])
	}
	err = q.QueryRowContext(ctx, query, expectedID, profileID, defaultRackConfig, `{"state":"created"}`, version, name, description, labels, version, nullableNull(groupID)).
		Scan(dest...)
	if err != nil {
		return nil, queryErr(query, err)
	}
	created.RackProfileID = strPtr(profile)
	return &created, nil
}

func nullableNull(s sql.NullString) any {
	if !s.Valid {
		return nil
	}
	return s.String
}
