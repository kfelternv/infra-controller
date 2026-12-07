package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"sort"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// FindSwitchIds, FindPowerShelfIds, AdminForceDeleteSwitch and
// AdminForceDeletePowerShelf: crates/api-core/src/handlers/switch.rs and
// power_shelf.rs, with the queries of crates/api-db/src/switch.rs and
// power_shelf.rs.

// findQuery is the part of sqlx::QueryBuilder the find_ids queries use.
type findQuery struct {
	sql  strings.Builder
	args []any
}

func (b *findQuery) push(s string) *findQuery { b.sql.WriteString(s); return b }

func (b *findQuery) pushBind(arg any) *findQuery {
	b.args = append(b.args, arg)
	fmt.Fprintf(&b.sql, "$%d", len(b.args))
	return b
}

// optMAC is `filter.bmc_mac.and_then(|m| m.parse::<MacAddress>().ok())`: a
// MAC that does not parse is no filter.
func optMAC(s *string) *mac {
	if s == nil {
		return nil
	}
	m, err := parseMAC(*s)
	if err != nil {
		return nil
	}
	return &m
}

func scanStrings(rows *sql.Rows, err error) ([]string, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// FindSwitchIds is handlers::switch::find_ids (switch.rs:265) with
// db::switch::find_ids (api-db switch.rs:231).
func (s *Server) FindSwitchIds(ctx context.Context, req *pb.SwitchSearchFilter) (*pb.SwitchIdList, error) {
	bmcMac, nvosMac := optMAC(req.BmcMac), optMAC(req.NvosMac)

	qb := &findQuery{}
	qb.push("SELECT DISTINCT s.id FROM switches s")
	if bmcMac != nil {
		qb.push(" JOIN machine_interfaces mi ON mi.switch_id = s.id")
	}
	if nvosMac != nil {
		qb.push(" JOIN expected_switch_nvos_interfaces es_nvos ON es_nvos.bmc_mac_address = s.bmc_mac_address")
	}
	qb.push(" WHERE TRUE")
	if req.RackId != nil {
		qb.push(" AND s.rack_id = ").pushBind(req.RackId.GetId())
	}
	// model::DeletedFilter::from(i32): 1 is Only, 2 is Include, else Exclude.
	switch int32(req.GetDeleted()) {
	case 1:
		qb.push(" AND s.deleted IS NOT NULL")
	case 2:
	default:
		qb.push(" AND s.deleted IS NULL")
	}
	if req.ControllerState != nil {
		qb.push(" AND s.controller_state->>'state' = ").pushBind(*req.ControllerState)
	}
	if bmcMac != nil {
		qb.push(" AND mi.mac_address = ").pushBind(bmcMac.hw())
	}
	if nvosMac != nil {
		qb.push(" AND ").pushBind(nvosMac.hw()).push(" = es_nvos.mac_address")
	}
	if req.OnlyWithHealthAlert != nil {
		qb.push(" AND health_reports->'merges' ? ").pushBind(*req.OnlyWithHealthAlert)
		qb.push(" AND jsonb_array_length(health_reports->'merges'->").pushBind(*req.OnlyWithHealthAlert)
		qb.push("->'alerts') > 0")
	}

	ids, err := scanStrings(s.db.QueryContext(ctx, qb.sql.String(), qb.args...))
	if err != nil {
		return nil, dbErr(err)
	}
	out := &pb.SwitchIdList{}
	for _, id := range ids {
		// SwitchId's sqlx Decode parses the stored text.
		if _, err := explorermodel.ParseSwitchID(id); err != nil {
			return nil, dbErr(err)
		}
		out.Ids = append(out.Ids, &pb.SwitchId{Id: id})
	}
	return out, nil
}

// FindPowerShelfIds is handlers::power_shelf::find_ids (power_shelf.rs:139)
// with db::power_shelf::find_ids (api-db power_shelf.rs:224).
func (s *Server) FindPowerShelfIds(ctx context.Context, req *pb.PowerShelfSearchFilter) (*pb.PowerShelfIdList, error) {
	bmcMac := optMAC(req.BmcMac)

	qb := &findQuery{}
	qb.push("SELECT DISTINCT ps.id FROM power_shelves ps")
	if bmcMac != nil {
		qb.push(" JOIN machine_interfaces mi ON mi.power_shelf_id = ps.id")
	}
	qb.push(" WHERE TRUE")
	if req.RackId != nil {
		qb.push(" AND ps.rack_id = ").pushBind(req.RackId.GetId())
	}
	switch int32(req.GetDeleted()) {
	case 1:
		qb.push(" AND ps.deleted IS NOT NULL")
	case 2:
	default:
		qb.push(" AND ps.deleted IS NULL")
	}
	if req.ControllerState != nil {
		qb.push(" AND ps.controller_state->>'state' = ").pushBind(*req.ControllerState)
	}
	if bmcMac != nil {
		qb.push(" AND mi.mac_address = ").pushBind(bmcMac.hw())
	}

	ids, err := scanStrings(s.db.QueryContext(ctx, qb.sql.String(), qb.args...))
	if err != nil {
		return nil, dbErr(err)
	}
	out := &pb.PowerShelfIdList{}
	for _, id := range ids {
		if _, err := explorermodel.ParsePowerShelfID(id); err != nil {
			return nil, dbErr(err)
		}
		out.Ids = append(out.Ids, &pb.PowerShelfId{Id: id})
	}
	return out, nil
}

// --- rows read by column name -------------------------------------------------

// queryNamedRows runs a query and returns each row as column name to value.
// The force-delete handlers read two or three columns of Core's wide switch,
// power shelf and expected switch selects; the other columns are fetched, as
// in Core, and not decoded.
func queryNamedRows(ctx context.Context, q querier, query string, args ...any) ([]map[string]any, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	for rows.Next() {
		values := make([]any, len(columns))
		targets := make([]any, len(columns))
		for i := range values {
			targets[i] = &values[i]
		}
		if err := rows.Scan(targets...); err != nil {
			return nil, err
		}
		row := make(map[string]any, len(columns))
		for i, name := range columns {
			row[name] = values[i]
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// columnText is a text, macaddr or json column as text; ok false is NULL.
func columnText(v any) (string, bool) {
	switch t := v.(type) {
	case nil:
		return "", false
	case string:
		return t, true
	case []byte:
		return string(t), true
	}
	return fmt.Sprint(v), true
}

// columnMAC is an `Option<MacAddress>` column.
func columnMAC(v any) (*mac, error) {
	text, ok := columnText(v)
	if !ok {
		return nil, nil
	}
	m, err := mustMAC(text)
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// --- machine_interface::delete -------------------------------------------------

// deleteMachineInterface is db::machine_interface::delete
// (crates/api-db/src/machine_interface.rs:4669).
func deleteMachineInterface(ctx context.Context, tx *sql.Tx, interfaceID string, releaseReservedAddresses bool) error {
	// machine_interface_address::lock_interface_for_deletion
	// (machine_interface_address.rs:199)
	lockInterface := func() error {
		rows, err := tx.QueryContext(ctx, "SELECT id FROM machine_interfaces WHERE id = $1 FOR UPDATE", interfaceID)
		if err != nil {
			return err
		}
		return errors.Join(rows.Err(), rows.Close())
	}
	if !releaseReservedAddresses {
		// machine_interface_address::park_reserved (:475)
		if err := lockInterface(); err != nil {
			return err
		}
		if _, err := scanStrings(tx.QueryContext(ctx, `UPDATE machine_interface_addresses
        SET interface_id = NULL
        WHERE interface_id = $1 AND reserved_by_mac IS NOT NULL
        RETURNING address`, interfaceID)); err != nil {
			return err
		}
	}
	// machine_interface_address::delete (:183)
	if err := lockInterface(); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM machine_interface_addresses WHERE interface_id = $1", interfaceID); err != nil {
		return err
	}
	// dhcp_entry::delete (dhcp_entry.rs:78)
	if _, err := tx.ExecContext(ctx, "\nDELETE FROM dhcp_entries WHERE machine_interface_id=$1::uuid", interfaceID); err != nil {
		return err
	}
	// machine_boot_override::clear (machine_boot_override.rs:100)
	if _, err := tx.ExecContext(ctx, "DELETE FROM machine_boot_override WHERE machine_interface_id = $1", interfaceID); err != nil {
		return err
	}
	var (
		macText         string
		bootInterfaceID sql.NullString
	)
	err := tx.QueryRowContext(ctx, "DELETE FROM machine_interfaces WHERE id=$1 RETURNING mac_address, boot_interface_id", interfaceID).
		Scan(&macText, &bootInterfaceID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return err
	case bootInterfaceID.Valid:
		m, err := mustMAC(macText)
		if err != nil {
			return err
		}
		// retained_boot_interface::upsert (retained_boot_interface.rs:61)
		if _, err := tx.ExecContext(ctx, "INSERT INTO retained_boot_interfaces (mac_address, boot_interface_id) "+
			"VALUES ($1, $2) "+
			"ON CONFLICT (mac_address) "+
			"DO UPDATE SET boot_interface_id = EXCLUDED.boot_interface_id, recorded_at = NOW()", m.hw(), bootInterfaceID.String); err != nil {
			return err
		}
	}
	// machine_interface::record_deletion (:4709)
	_, err = tx.ExecContext(ctx, "UPDATE machine_interfaces_deletion SET last_deletion=NOW() WHERE id = 1")
	return err
}

func netMACs(ms []mac) []nettype.MAC {
	out := make([]nettype.MAC, len(ms))
	for i, m := range ms {
		out[i] = nettype.MAC(m)
	}
	return out
}

// --- AdminForceDeleteSwitch ----------------------------------------------------

// associatedSwitchMacs is associated_switch_macs (handlers/switch.rs:44): the
// switch BMC MAC and the NVOS MACs its expected switch declares, primary
// first, then by MAC.
func associatedSwitchMacs(ctx context.Context, tx *sql.Tx, bmcMac *mac) ([]mac, error) {
	if bmcMac == nil {
		return nil, nil
	}
	macs := []mac{*bmcMac}
	// expected_switch::find_by_bmc_mac_address (expected_switch.rs:55)
	rows, err := queryNamedRows(ctx, tx, "SELECT "+expectedSwitchColumnsSQL+" FROM expected_switches WHERE bmc_mac_address=$1", bmcMac.hw())
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return macs, nil
	}
	text, _ := columnText(rows[0]["nvos_interfaces"])
	var interfaces []struct {
		MacAddress string `json:"mac_address"`
		IsPrimary  bool   `json:"is_primary"`
	}
	if err := json.Unmarshal([]byte(text), &interfaces); err != nil {
		return nil, fmt.Errorf("expected_switches.nvos_interfaces: %w", err)
	}
	type nvos struct {
		mac     mac
		primary bool
	}
	var parsed []nvos
	for _, i := range interfaces {
		m, err := mustMAC(i.MacAddress)
		if err != nil {
			return nil, err
		}
		parsed = append(parsed, nvos{m, i.IsPrimary})
	}
	// ExpectedSwitch::nvos_mac_addresses (api-model expected_switch.rs:121):
	// sort_by_key(|i| (!i.is_primary, i.mac_address)).
	sort.SliceStable(parsed, func(a, b int) bool {
		if parsed[a].primary != parsed[b].primary {
			return parsed[a].primary
		}
		return string(parsed[a].mac[:]) < string(parsed[b].mac[:])
	})
	for _, p := range parsed {
		macs = append(macs, p.mac)
	}
	return macs, nil
}

// AdminForceDeleteSwitch is handlers::switch::admin_force_delete_switch
// (switch.rs:508).
//
// Core rejects an unparsable switch id while it decodes the request; here it
// is InvalidArgument with the parse error, as for machine ids.
func (s *Server) AdminForceDeleteSwitch(ctx context.Context, req *pb.AdminForceDeleteSwitchRequest) (*pb.AdminForceDeleteSwitchResponse, error) {
	if req.GetSwitchId() == nil {
		return nil, invalidArg("switch_id is required")
	}
	parsed, err := explorermodel.ParseSwitchID(req.GetSwitchId().GetId())
	if err != nil {
		return nil, invalidArg("%s", err)
	}
	switchID := parsed.String()

	var interfacesDeleted uint32
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		// db_switch::find_by(ObjectColumnFilter::One(IdColumn, &switch_id))
		rows, err := queryNamedRows(ctx, tx, switchesWithBmcInfoSQL+" WHERE id=$1", switchID)
		if err != nil {
			return dbErr(err)
		}
		if len(rows) == 0 {
			return notFound("switch", switchID)
		}
		bmcMac, err := columnMAC(rows[0]["bmc_mac_address"])
		if err != nil {
			return dbErr(err)
		}

		var macs []mac
		if req.GetDeleteInterfaces() || req.GetDeleteBmcSuppressions() {
			if macs, err = associatedSwitchMacs(ctx, tx, bmcMac); err != nil {
				return dbErr(err)
			}
		}

		// machine_interface::find_by(ObjectColumnFilter::One(SwitchIdColumn, &switch_id))
		interfaces, err := scanInterfaces(tx.QueryContext(ctx, interfaceSnapshotSQL+" WHERE mi.switch_id=$1", switchID))
		if err != nil {
			return dbErr(err)
		}
		if err := exploredb.DeleteMany(ctx, tx, bmcInterfaceAddresses(interfaces)); err != nil {
			return dbErr(err)
		}

		if req.GetDeleteInterfaces() {
			ids := map[string]struct{}{}
			for _, i := range interfaces {
				ids[i.ID] = struct{}{}
			}
			for _, m := range macs {
				found, err := interfacesByMAC(ctx, tx, m)
				if err != nil {
					return dbErr(err)
				}
				for _, i := range found {
					ids[i.ID] = struct{}{}
				}
			}
			// Core walks a HashSet; a fixed order keeps the row locks ordered.
			for _, id := range sortedKeys(ids) {
				if err := deleteMachineInterface(ctx, tx, id, false); err != nil {
					return dbErr(err)
				}
			}
			interfacesDeleted = uint32(len(ids))
		}

		if req.GetDeleteBmcSuppressions() {
			for _, subsystem := range []exploredb.BmcSuppressionSubsystem{exploredb.SubsystemDhcp, exploredb.SubsystemSiteExplorer} {
				if _, err := exploredb.SuppressionDeleteMany(ctx, tx, netMACs(macs), subsystem); err != nil {
					return dbErr(err)
				}
			}
		}

		// db_switch::final_delete (api-db switch.rs:725)
		var deleted string
		if err := tx.QueryRowContext(ctx, "DELETE FROM switches WHERE id = $1 RETURNING id", switchID).Scan(&deleted); err != nil {
			return dbErr(err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &pb.AdminForceDeleteSwitchResponse{SwitchId: switchID, InterfacesDeleted: interfacesDeleted}, nil
}

func sortedKeys(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// bmcInterfaceAddresses is the addresses of the Bmc-typed interfaces.
func bmcInterfaceAddresses(interfaces []ifaceSnap) []netip.Addr {
	out := []netip.Addr{}
	for _, i := range interfaces {
		if i.InterfaceType == "Bmc" {
			out = append(out, i.Addresses...)
		}
	}
	return out
}

// --- AdminForceDeletePowerShelf ------------------------------------------------

// AdminForceDeletePowerShelf is
// handlers::power_shelf::admin_force_delete_power_shelf (power_shelf.rs:239).
//
// Core rejects an unparsable power shelf id while it decodes the request;
// here it is InvalidArgument with the parse error, as for machine ids.
func (s *Server) AdminForceDeletePowerShelf(ctx context.Context, req *pb.AdminForceDeletePowerShelfRequest) (*pb.AdminForceDeletePowerShelfResponse, error) {
	if req.GetPowerShelfId() == nil {
		return nil, invalidArg("power_shelf_id is required")
	}
	parsed, err := explorermodel.ParsePowerShelfID(req.GetPowerShelfId().GetId())
	if err != nil {
		return nil, invalidArg("%s", err)
	}
	powerShelfID := parsed.String()

	var interfacesDeleted uint32
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		// db_power_shelf::find_by_id (api-db power_shelf.rs:177)
		rows, err := queryNamedRows(ctx, tx, powerShelvesWithBmcInfoSQL+" WHERE id=$1", powerShelfID)
		if err != nil {
			return dbErr(err)
		}
		switch len(rows) {
		case 0:
			return notFound("power_shelf", powerShelfID)
		case 1:
		default:
			return dbErr(fmt.Errorf("searching for PowerShelf %s returned multiple results", powerShelfID))
		}
		shelf := rows[0]

		// machine_interface::find_by(ObjectColumnFilter::One(PowerShelfIdColumn, &power_shelf_id))
		interfaces, err := scanInterfaces(tx.QueryContext(ctx, interfaceSnapshotSQL+" WHERE mi.power_shelf_id=$1", powerShelfID))
		if err != nil {
			return dbErr(err)
		}
		if err := exploredb.DeleteMany(ctx, tx, bmcInterfaceAddresses(interfaces)); err != nil {
			return dbErr(err)
		}

		if req.GetDeleteInterfaces() {
			for _, i := range interfaces {
				if err := deleteMachineInterface(ctx, tx, i.ID, false); err != nil {
					return dbErr(err)
				}
			}
			interfacesDeleted = uint32(len(interfaces))
		}

		if req.GetDeleteBmcSuppressions() {
			// power_shelf.bmc_info.and_then(|info| info.mac).or(power_shelf.bmc_mac_address)
			var bmcMac *mac
			if text, ok := columnText(shelf["bmc_info"]); ok {
				var info struct {
					Mac *string `json:"mac"`
				}
				if err := json.Unmarshal([]byte(text), &info); err != nil {
					return dbErr(fmt.Errorf("power_shelves.bmc_info: %w", err))
				}
				if info.Mac != nil {
					m, err := mustMAC(*info.Mac)
					if err != nil {
						return dbErr(err)
					}
					bmcMac = &m
				}
			}
			if bmcMac == nil {
				if bmcMac, err = columnMAC(shelf["bmc_mac_address"]); err != nil {
					return dbErr(err)
				}
			}
			if bmcMac == nil {
				return failedPrecondition("power shelf %s has no BMC MAC address; cannot delete BMC suppressions", powerShelfID)
			}
			for _, subsystem := range []exploredb.BmcSuppressionSubsystem{exploredb.SubsystemSiteExplorer, exploredb.SubsystemDhcp} {
				if _, err := exploredb.SuppressionDeleteMany(ctx, tx, []nettype.MAC{nettype.MAC(*bmcMac)}, subsystem); err != nil {
					return dbErr(err)
				}
			}
		}

		// db_power_shelf::final_delete (api-db power_shelf.rs:660)
		var deleted string
		if err := tx.QueryRowContext(ctx, "DELETE FROM power_shelves WHERE id = $1 RETURNING id", powerShelfID).Scan(&deleted); err != nil {
			return dbErr(err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &pb.AdminForceDeletePowerShelfResponse{PowerShelfId: powerShelfID, InterfacesDeleted: interfacesDeleted}, nil
}
