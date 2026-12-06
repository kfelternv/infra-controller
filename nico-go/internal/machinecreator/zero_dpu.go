package machinecreator

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// Port of the zero-DPU host path: `MachineCreator::create_zero_dpu_host`
// (machine_creator/mod.rs), `find_zero_dpu_host` (managed_host.rs),
// `zero_dpu_primary_mac` (boot_interfaces.rs) and `host_interfaces::reconcile`
// (host_interfaces.rs), with the api-db statements they run.

func hwAddrs(macs []nettype.MAC) []net.HardwareAddr {
	out := make([]net.HardwareAddr, len(macs))
	for i, m := range macs {
		out[i] = m.HW()
	}
	return out
}

func uuidArray(ids []string) string { return "{" + strings.Join(ids, ",") + "}" }

// scanMachineIDsByMac reads (mac_address, machine id) rows into a map; a
// later row for a MAC replaces an earlier one, as collecting into Rust's
// HashMap does.
func scanMachineIDsByMac(ctx context.Context, q Querier, query string, macs []nettype.MAC) (map[nettype.MAC]machinemodel.MachineID, error) {
	out := map[nettype.MAC]machinemodel.MachineID{}
	if len(macs) == 0 {
		return out, nil
	}
	rows, err := q.QueryContext(ctx, query, hwAddrs(macs))
	if err != nil {
		return nil, queryErr(query, err)
	}
	defer rows.Close()
	for rows.Next() {
		var macText, idText string
		if err := rows.Scan(&macText, &idText); err != nil {
			return nil, queryErr(query, err)
		}
		mac, err := nettype.ParseMAC(macText)
		if err != nil {
			return nil, queryErr(query, err)
		}
		id, err := machinemodel.ParseMachineID(idText)
		if err != nil {
			return nil, queryErr(query, err)
		}
		out[mac] = id
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(query, err)
	}
	return out, nil
}

// findMachineIDsByMacAddresses is `machine::find_machine_ids_by_mac_addresses`.
func findMachineIDsByMacAddresses(ctx context.Context, q Querier, macs []nettype.MAC) (map[nettype.MAC]machinemodel.MachineID, error) {
	return scanMachineIDsByMac(ctx, q, `
        SELECT mi.mac_address, m.id
        FROM machine_interfaces mi
        JOIN machines m ON m.id = mi.machine_id
        WHERE mi.mac_address = ANY($1) AND mi.interface_type != 'Bmc'
    `, macs)
}

// findPredictedMachineIDsByMacAddresses is
// `predicted_machine_interface::find_machine_ids_by_mac_addresses`.
func findPredictedMachineIDsByMacAddresses(ctx context.Context, q Querier, macs []nettype.MAC) (map[nettype.MAC]machinemodel.MachineID, error) {
	return scanMachineIDsByMac(ctx, q, "SELECT mac_address, machine_id FROM predicted_machine_interfaces "+
		"WHERE mac_address = ANY($1)", macs)
}

// findHostMachineIDByBmcMac is
// `machine_topology::find_machine_id_by_bmc_mac::<HostMachineId>`.
func findHostMachineIDByBmcMac(ctx context.Context, q Querier, mac nettype.MAC) (*machinemodel.HostMachineID, error) {
	query := `
        SELECT machine_id
        FROM machine_interfaces
        WHERE interface_type = 'Bmc'
            AND machine_id IS NOT NULL
            AND mac_address = $1::macaddr
    `
	var idText string
	err := q.QueryRowContext(ctx, query, mac.HW()).Scan(&idText)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, queryErr(query, err)
	}
	id, err := machinemodel.ParseMachineID(idText)
	if err != nil {
		return nil, err
	}
	host, err := id.AsHost()
	if err != nil {
		return nil, err
	}
	return &host, nil
}

// zeroDpuHostLookup is `ZeroDpuHostLookup`.
type zeroDpuHostLookup int

const (
	zeroDpuHostNotFound zeroDpuHostLookup = iota
	zeroDpuHostPredicted
	zeroDpuHostStable
	zeroDpuHostConflict
)

// findZeroDpuHost is `find_zero_dpu_host`: resolve host identity from owned
// interfaces or pending predictions and reject persisted DPU attachments.
func findZeroDpuHost(ctx context.Context, q Querier, bmcMac nettype.MAC, macs []nettype.MAC) (zeroDpuHostLookup, *machinemodel.HostMachineID, error) {
	// Interface ownership survives migration from a predicted to a stable ID.
	endpointMachineID, err := findHostMachineIDByBmcMac(ctx, q, bmcMac)
	if err != nil {
		return 0, nil, err
	}
	machineIDsByMac, err := findMachineIDsByMacAddresses(ctx, q, macs)
	if err != nil {
		return 0, nil, err
	}
	predictedIDsByMac, err := findPredictedMachineIDsByMacAddresses(ctx, q, macs)
	if err != nil {
		return 0, nil, err
	}
	lookup := zeroDpuHostNotFound
	var host *machinemodel.HostMachineID
scan:
	for _, mac := range macs {
		id, ok := machineIDsByMac[mac]
		if !ok {
			if id, ok = predictedIDsByMac[mac]; !ok {
				continue
			}
		}
		switch id.MachineType() {
		case machinemodel.MachineTypeHost:
			h, err := id.AsHost()
			if err != nil {
				return 0, nil, err
			}
			lookup, host = zeroDpuHostStable, &h
			break scan
		case machinemodel.MachineTypePredictedHost:
			h, err := id.AsHost()
			if err != nil {
				return 0, nil, err
			}
			if endpointMachineID == nil || *endpointMachineID != h {
				slog.Warn("Could not confirm that the predicted interface belongs to the explored BMC; skipping refresh",
					"mac_address", mac.String(), "predicted_machine_id", id.String(), "bmc_mac_address", bmcMac.String())
				return zeroDpuHostConflict, nil, nil
			}
			lookup, host = zeroDpuHostPredicted, &h
		default:
			return zeroDpuHostConflict, nil, nil
		}
	}
	if host == nil {
		return lookup, nil, nil
	}
	interfaces, err := interfacesByMachineID(ctx, q, host.MachineID)
	if err != nil {
		return 0, nil, err
	}
	for i := range interfaces {
		if interfaces[i].AttachedDpuID != nil {
			return zeroDpuHostConflict, nil, nil
		}
	}
	return lookup, host, nil
}

// retainedBootInterfaceByMac is `retained_boot_interface::find_by_mac`.
func retainedBootInterfaceByMac(ctx context.Context, q Querier, mac nettype.MAC, window *time.Duration) (found bool, err error) {
	query := "SELECT boot_interface_id FROM retained_boot_interfaces " +
		"WHERE mac_address = $1 " +
		"AND ($2::bigint IS NULL OR recorded_at > NOW() - ($2::bigint * INTERVAL '1 second'))"
	var seconds any
	if window != nil {
		seconds = int64(*window / time.Second)
	}
	var id string
	err = q.QueryRowContext(ctx, query, mac.HW(), seconds).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, queryErr(query, err)
	}
	return true, nil
}

// machineHasPrimaryInterface is `machine_interface::machine_has_primary_interface`.
func machineHasPrimaryInterface(ctx context.Context, q Querier, machineID machinemodel.MachineID) (bool, error) {
	query := "SELECT EXISTS(SELECT 1 FROM machine_interfaces WHERE machine_id=$1 AND primary_interface=true)"
	var exists bool
	if err := q.QueryRowContext(ctx, query, machineID.String()).Scan(&exists); err != nil {
		return false, queryErr(query, err)
	}
	return exists, nil
}

// zeroDpuPrimaryMac is `zero_dpu_primary_mac`: the declared primary;
// otherwise, unless the existing host already has a primary interface or
// prediction, the first MAC with a retained boot interface.
func zeroDpuPrimaryMac(ctx context.Context, q Querier, existing *machinemodel.HostMachineID, macs []nettype.MAC, declaredPrimary *nettype.MAC, retainedWindow *time.Duration) (*nettype.MAC, error) {
	if declaredPrimary != nil {
		return declaredPrimary, nil
	}
	if existing != nil {
		hasPrimary, err := machineHasPrimaryInterface(ctx, q, existing.MachineID)
		if err != nil {
			return nil, err
		}
		if !hasPrimary {
			predictions, err := predictedInterfacesByMachineID(ctx, q, existing.MachineID)
			if err != nil {
				return nil, err
			}
			for i := range predictions {
				hasPrimary = hasPrimary || predictions[i].Primary
			}
		}
		if hasPrimary {
			return nil, nil
		}
	}
	for i := range macs {
		found, err := retainedBootInterfaceByMac(ctx, q, macs[i], retainedWindow)
		if err != nil {
			return nil, err
		}
		if found {
			return &macs[i], nil
		}
	}
	return nil, nil
}

// --- host_interfaces::reconcile ----------------------------------------------

type hostInterfaceTaskKind int

const (
	taskDemoteOwnedInterfaces hostInterfaceTaskKind = iota
	taskDemoteOtherPredictions
	taskSetPrimary
	taskAssociate
	taskPromotePrediction
	taskSetBootID
	taskCreatePrediction
)

// hostInterfaceTask is `InterfaceTask`.
type hostInterfaceTask struct {
	kind        hostInterfaceTaskKind
	mac         nettype.MAC
	interfaceID string
	primary     bool
	bootID      *string
}

// hostInterfaces is `HostInterfaces`.
type hostInterfaces struct {
	interfaces  map[nettype.MAC]*ifaceSnap
	predictions map[nettype.MAC]*predictedInterface
}

// loadHostInterfaces is `HostInterfaces::load`.
func loadHostInterfaces(ctx context.Context, q Querier, macs []nettype.MAC) (*hostInterfaces, error) {
	// machine_interface::find_by_mac_addresses
	rows, err := scanInterfaces(q.QueryContext(ctx, interfaceSnapshotSQL+" WHERE mi.mac_address=ANY($1)", hwAddrs(macs)))
	if err != nil {
		return nil, queryErr(interfaceSnapshotSQL+" WHERE mi.mac_address=ANY($1)", err)
	}
	// predicted_machine_interface::find_by(List(MacAddressColumn))
	query := "SELECT " + predictedInterfaceColumns + " FROM predicted_machine_interfaces WHERE mac_address=ANY($1)"
	predRows, err := q.QueryContext(ctx, query, hwAddrs(macs))
	predictions, err := scanPredictedInterfaces(predRows, err, query)
	if err != nil {
		return nil, err
	}
	out := &hostInterfaces{interfaces: map[nettype.MAC]*ifaceSnap{}, predictions: map[nettype.MAC]*predictedInterface{}}
	for i := range rows {
		row := &rows[i]
		// A MAC may exist in multiple segments. Prefer a non-BMC row,
		// including an unowned row waiting for ingestion.
		current, ok := out.interfaces[row.MAC]
		if !ok || (current.InterfaceType == "Bmc" && row.InterfaceType != "Bmc") {
			out.interfaces[row.MAC] = row
		}
	}
	for i := range predictions {
		out.predictions[predictions[i].MAC] = &predictions[i]
	}
	return out, nil
}

// plan is `HostInterfaces::plan`.
func (h *hostInterfaces) plan(machineID machinemodel.MachineID, macs []nettype.MAC, bootIDs map[nettype.MAC]string, primaryMac *nettype.MAC) ([]hostInterfaceTask, error) {
	owner := machineID.String()
	// Only a MAC present in this report can become the selected primary.
	var selected *nettype.MAC
	if primaryMac != nil {
		for _, mac := range macs {
			if mac == *primaryMac {
				selected = primaryMac
				break
			}
		}
	}
	// A leased non-BMC interface that this host owns or can adopt as primary.
	var primaryRow *ifaceSnap
	if selected != nil {
		if row, ok := h.interfaces[*selected]; ok && row.InterfaceType != "Bmc" && (row.MachineID == nil || *row.MachineID == owner) {
			primaryRow = row
		}
	}
	// Clear the old primary before the selected leased NIC takes over.
	demoteReal := primaryRow != nil && (primaryRow.MachineID == nil || !primaryRow.Primary)
	var tasks []hostInterfaceTask
	if demoteReal {
		tasks = append(tasks, hostInterfaceTask{kind: taskDemoteOwnedInterfaces})
	}
	if selected != nil {
		tasks = append(tasks, hostInterfaceTask{kind: taskDemoteOtherPredictions, mac: *selected})
	}

	seen := map[nettype.MAC]struct{}{}
	for _, mac := range macs {
		if _, dup := seen[mac]; dup {
			continue
		}
		seen[mac] = struct{}{}
		isPrimary := selected != nil && *selected == mac
		if row, ok := h.interfaces[mac]; ok {
			switch {
			case row.MachineID != nil && *row.MachineID != owner:
				return nil, &AlreadyFoundError{Kind: "MachineInterface", ID: mac.String()}
			case row.MachineID != nil:
				wantPrimary := isPrimary && row.InterfaceType != "Bmc"
				// Account for the planned machine-wide demotion before comparing flags.
				currentPrimary := row.Primary && !demoteReal
				if (primaryRow != nil || row.InterfaceType == "Bmc") && currentPrimary != wantPrimary {
					tasks = append(tasks, hostInterfaceTask{kind: taskSetPrimary, interfaceID: row.ID, primary: wantPrimary})
				}
			default:
				if row.Primary != isPrimary {
					tasks = append(tasks, hostInterfaceTask{kind: taskSetPrimary, interfaceID: row.ID, primary: isPrimary})
				}
				tasks = append(tasks, hostInterfaceTask{kind: taskAssociate, interfaceID: row.ID})
			}
			continue
		}
		var bootID *string
		if id, ok := bootIDs[mac]; ok {
			bootID = &id
		}
		row, ok := h.predictions[mac]
		switch {
		case ok && row.MachineID != owner:
			return nil, &AlreadyFoundError{Kind: "PredictedMachineInterface", ID: mac.String()}
		case ok:
			if isPrimary && !row.Primary {
				tasks = append(tasks, hostInterfaceTask{kind: taskPromotePrediction, mac: mac})
			}
			if bootID != nil && (row.BootInterfaceID == nil || *row.BootInterfaceID != *bootID) {
				tasks = append(tasks, hostInterfaceTask{kind: taskSetBootID, mac: mac, bootID: bootID})
			}
		default:
			tasks = append(tasks, hostInterfaceTask{kind: taskCreatePrediction, mac: mac, bootID: bootID, primary: isPrimary})
		}
	}
	return tasks, nil
}

// applyHostInterfaceTasks is `host_interfaces::apply`.
func applyHostInterfaceTasks(ctx context.Context, q Querier, machineID machinemodel.MachineID, tasks []hostInterfaceTask) error {
	var demote, promote, associate []string
	var predictions, bootMacs []nettype.MAC
	var bootIDs []string
	var create []hostInterfaceTask
	for _, task := range tasks {
		switch task.kind {
		case taskDemoteOwnedInterfaces:
			if err := demotePrimaryInterfacesForMachine(ctx, q, machineID); err != nil {
				return err
			}
		case taskDemoteOtherPredictions:
			// predicted_machine_interface::demote_other_primary_interfaces_for_machine
			query := "UPDATE predicted_machine_interfaces SET primary_interface=false WHERE machine_id=$1 AND mac_address!=$2 AND primary_interface=true"
			if _, err := q.ExecContext(ctx, query, machineID.String(), task.mac.HW()); err != nil {
				return queryErr(query, err)
			}
		case taskSetPrimary:
			if task.primary {
				promote = append(promote, task.interfaceID)
			} else {
				demote = append(demote, task.interfaceID)
			}
		case taskAssociate:
			associate = append(associate, task.interfaceID)
		case taskPromotePrediction:
			predictions = append(predictions, task.mac)
		case taskSetBootID:
			bootMacs, bootIDs = append(bootMacs, task.mac), append(bootIDs, *task.bootID)
		case taskCreatePrediction:
			create = append(create, task)
		}
	}
	// machine_interface::set_primary_interfaces
	setPrimary := func(ids []string, primary bool) error {
		if len(ids) == 0 {
			return nil
		}
		query := "UPDATE machine_interfaces SET primary_interface=$1 " +
			"WHERE id=ANY($2) AND primary_interface IS DISTINCT FROM $1"
		if _, err := q.ExecContext(ctx, query, primary, uuidArray(ids)); err != nil {
			return queryErr(query, err)
		}
		return nil
	}
	if err := setPrimary(demote, false); err != nil {
		return err
	}
	if err := setPrimary(promote, true); err != nil {
		return err
	}
	// machine_interface::associate_interfaces_with_machine
	if len(associate) > 0 {
		query := "UPDATE machine_interfaces SET machine_id=$1, association_type='Machine'::association_type WHERE id=ANY($2)"
		if _, err := q.ExecContext(ctx, query, machineID.String(), uuidArray(associate)); err != nil {
			switch {
			case violatesConstraint(err, violationOnePrimary):
				return ErrOnePrimaryInterface
			case violatesConstraint(err, violationMaxOneAssociation):
				return ErrMaxOneInterfaceAssociation
			}
			return queryErr(query, err)
		}
		for _, id := range associate {
			slog.Info("Migrating unowned machine_interface to managed host", "machine_interface_id", id, "machine_id", machineID.String())
		}
	}
	// predicted_machine_interface::promote_interfaces
	if len(predictions) > 0 {
		query := "UPDATE predicted_machine_interfaces SET primary_interface=true WHERE mac_address=ANY($1)"
		if _, err := q.ExecContext(ctx, query, hwAddrs(predictions)); err != nil {
			return queryErr(query, err)
		}
	}
	// predicted_machine_interface::set_boot_interface_ids
	if len(bootMacs) > 0 {
		query := "UPDATE predicted_machine_interfaces AS p SET boot_interface_id=v.boot_id " +
			"FROM UNNEST($1::macaddr[], $2::text[]) AS v(mac, boot_id) WHERE p.mac_address=v.mac"
		if _, err := q.ExecContext(ctx, query, hwAddrs(bootMacs), bootIDs); err != nil {
			return queryErr(query, err)
		}
	}
	// predicted_machine_interface::create_many, in chunks of BIND_LIMIT / 5.
	const chunk = 65535 / 5
	for start := 0; start < len(create); start += chunk {
		end := min(start+chunk, len(create))
		var b strings.Builder
		b.WriteString("INSERT INTO predicted_machine_interfaces (machine_id, mac_address, expected_network_segment_type, boot_interface_id, primary_interface) VALUES ")
		args := make([]any, 0, (end-start)*5)
		for i, task := range create[start:end] {
			if i > 0 {
				b.WriteString(", ")
			}
			n := i * 5
			b.WriteString("($" + strconv.Itoa(n+1) + ", $" + strconv.Itoa(n+2) + ", $" + strconv.Itoa(n+3) + ", $" + strconv.Itoa(n+4) + ", $" + strconv.Itoa(n+5) + ")")
			args = append(args, machineID.String(), task.mac.HW(), "host_inband", nullable(task.bootID), task.primary)
		}
		if _, err := q.ExecContext(ctx, b.String(), args...); err != nil {
			return queryErr(b.String(), err)
		}
	}
	return nil
}

// reconcileHostInterfaces is `host_interfaces::reconcile`.
func reconcileHostInterfaces(ctx context.Context, q Querier, machineID machinemodel.MachineID, macs []nettype.MAC, bootIDs map[nettype.MAC]string, primaryMac *nettype.MAC) error {
	interfaces, err := loadHostInterfaces(ctx, q, macs)
	if err != nil {
		return err
	}
	tasks, err := interfaces.plan(machineID, macs, bootIDs, primaryMac)
	if err != nil {
		return err
	}
	return applyHostInterfaceTasks(ctx, q, machineID, tasks)
}

// createZeroDpuHost is `create_zero_dpu_host`: the predicted host machine of
// a host with no explored DPUs, with its interface ownership. nil when the
// host already exists.
func (c *Creator) createZeroDpuHost(ctx context.Context, q Querier, exploredHost *explorermodel.ExploredManagedHost, report *explorermodel.EndpointExplorationReport,
	expected *ExpectedMachine) (*machinemodel.HostMachineID, error) {
	macs := hostMacAddressesForPredictedMachine(report, expected)

	if lookup, _, err := findZeroDpuHost(ctx, q, expected.BmcMacAddress, macs); err != nil {
		return nil, err
	} else if lookup != zeroDpuHostNotFound {
		return nil, nil
	}

	primaryMac, err := zeroDpuPrimaryMac(ctx, q, nil, macs, expected.DeclaredPrimaryMac(), c.Config.RetainedBootInterfaceWindow)
	if err != nil {
		return nil, err
	}

	// Resolve the machine ID before borrowing interface IDs from the report.
	generated, err := report.GenerateMachineID(true)
	if err != nil {
		return nil, err
	}
	if generated == nil {
		return nil, internalf("generate_machine_id returned no machine ID for the zero-DPU host %s", exploredHost.HostBmcIP)
	}
	machineID, err := modelMachineID(*generated)
	if err != nil {
		return nil, err
	}
	if machineID.MachineType() != machinemodel.MachineTypePredictedHost {
		return nil, internalf("expected a predicted host machine ID, got %s", machineID)
	}
	host, err := machineID.AsHost()
	if err != nil {
		return nil, err
	}
	bootIDs := map[nettype.MAC]string{}
	for _, mac := range macs {
		if id, ok := report.FindInterfaceIDForMac(mac); ok {
			if _, dup := bootIDs[mac]; !dup {
				bootIDs[mac] = id
			}
		}
	}
	slog.Info("Minted predicted host ID for zero-DPU machine", "machine_id", machineID.String())

	existing, err := machinedb.FindOne(ctx, q, machineID, machinedb.MachineSearchConfig{IncludePredictedHost: true})
	if err != nil {
		return nil, err
	}
	if existing != nil {
		// There's already a machine with this ID, but we already looked
		// above for machines with the same MAC address as this one.
		slog.Warn("Predicted host already exists, with different mac addresses from this one. Potentially multiple machines with same serial number?",
			"machine_id", machineID.String(), "predicted_host_mac_addresses", macs)
		return nil, nil
	}

	// create_machine_from_explored_managed_host
	if _, err := machinedb.Create(ctx, q, c.Pools, machineID, machinemodel.ManagedHostStateCreated{}, &expected.Data, machinemodel.CurrentStateModelVersion); err != nil {
		return nil, err
	}
	if err := updateMachineTopology(ctx, q, machineID, exploredHost.BmcInfo(), &explorermodel.HardwareInfo{}); err != nil {
		return nil, err
	}

	if err := reconcileHostInterfaces(ctx, q, machineID, macs, bootIDs, primaryMac); err != nil {
		return nil, err
	}
	return &host, nil
}
