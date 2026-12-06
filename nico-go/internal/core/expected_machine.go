package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/netip"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

var chassisSerialRE = regexp.MustCompile(`^[A-Za-z0-9_-]{4,32}$`)

var pgTypes = pgtype.NewMap()

func bmcAllocFromProto(v pb.BmcIpAllocationType) (bmcAlloc, error) {
	switch v {
	case 0, 1:
		return bmcAuto, nil
	case 2, 3, 4:
		return bmcAlloc(v - 1), nil
	}
	return 0, fmt.Errorf("argument is invalid: Invalid bmc_ip_allocation: %d", int32(v))
}

// parseExpectedMachine is parse_expected_machine_for_insert
// (crates/api-core/src/handlers/expected_machine.rs:101) plus the
// ExpectedMachineData conversion (crates/rpc/src/model/expected_machine.rs:481).
func parseExpectedMachine(req *pb.ExpectedMachine) (*emData, hostBmcOverrides, error) {
	var ov hostBmcOverrides
	seen := map[string]bool{}
	for _, s := range req.GetFallbackDpuSerialNumbers() {
		if seen[s] {
			return nil, ov, invalidArg("duplicate dpu serial number found")
		}
		seen[s] = true
	}
	if !chassisSerialRE.MatchString(req.GetChassisSerialNumber()) {
		return nil, ov, invalidArg("chassis serial is not formatted properly %s", req.GetChassisSerialNumber())
	}
	bmcMAC, err := parseMAC(req.GetBmcMacAddress())
	if err != nil {
		// Core has no InvalidArgument arm for this error.
		return nil, ov, status.Errorf(codes.Internal, "unable to parse string into mac address: %s", err)
	}
	d := &emData{
		BmcMAC: bmcMAC, BmcUsername: req.GetBmcUsername(), BmcPassword: req.GetBmcPassword(),
		Serial: req.GetChassisSerialNumber(), FallbackSerials: req.GetFallbackDpuSerialNumbers(),
		SkuID: req.SkuId, PauseIngestion: req.DefaultPauseIngestionAndPoweron,
		DpfEnabled: req.IsDpfEnabled, RetainCreds: req.BmcRetainCredentials,
		ServerName: req.ServerName, ReplaceLoopbacks: req.GetReplaceDpuLoopbacks(),
	}
	if req.Id != nil {
		id, ok := parseUUID(req.Id.GetValue())
		if !ok {
			return nil, ov, invalidArg("invalid expected_machine id")
		}
		d.ID = &id
	}

	parseBmcIP := func() (*netip.Addr, error) {
		if req.GetBmcIpAddress() == "" {
			return nil, nil
		}
		a, ok := parseIP(req.GetBmcIpAddress())
		if !ok {
			return nil, invalidArg("argument is invalid: Invalid BMC IP address: %s", req.GetBmcIpAddress())
		}
		return &a, nil
	}

	// LegacyHostBmcOverrides.
	if req.BmcIpAddress != nil {
		ov.ipSet = true
		if ov.ip, err = parseBmcIP(); err != nil {
			return nil, ov, err
		}
	}
	if req.BmcIpAllocation != nil {
		a, err := bmcAllocFromProto(*req.BmcIpAllocation)
		if err != nil {
			return nil, ov, invalidArg("%s", err)
		}
		ov.alloc = &a
	} else {
		for _, n := range req.GetHostNics() {
			if n.Role != nil && *n.Role == pb.ExpectedInterfaceRole_EXPECTED_INTERFACE_ROLE_HOST_BMC &&
				n.IpAllocation != nil && *n.IpAllocation == 0 {
				a := bmcAuto
				ov.alloc = &a
				break
			}
		}
	}
	ov.replace = req.GetReplaceHostNics()

	// ExpectedMachineData.
	if d.Metadata, err = metadataFromProto(req.GetMetadata()); err != nil {
		return nil, ov, err
	}
	if err := d.Metadata.validate(); err != nil {
		return nil, ov, invalidArg("argument is invalid: invalid value: %s", err)
	}
	for _, n := range req.GetHostNics() {
		i, err := ifaceFromProto(n)
		if err != nil {
			return nil, ov, invalidArg("%s", err)
		}
		d.Ifaces = append(d.Ifaces, i)
	}
	if d.BmcIP, err = parseBmcIP(); err != nil {
		return nil, ov, err
	}
	if req.BmcIpAllocation != nil {
		if d.BmcAlloc, err = bmcAllocFromProto(*req.BmcIpAllocation); err != nil {
			return nil, ov, invalidArg("%s", err)
		}
	}
	switch req.GetDpuMode() {
	case pb.DpuMode_NIC_MODE:
		d.DpuPolicy = dpuNic
	case pb.DpuMode_NO_DPU:
		d.DpuPolicy = dpuIgnore
	}
	if p := req.GetHostLifecycleProfile(); p != nil {
		d.Lifecycle = lifecycleProfile{DisableLockdown: p.DisableLockdown, RetainHbnConfigOnBoot: p.RetainHbnConfigOnBoot}
	}
	if req.RackId != nil {
		id := req.RackId.GetId()
		d.RackID = &id
	}

	if err := validateHostBmcDeclaration(d); err != nil {
		return nil, ov, err
	}
	// validate_bmc_identity_role with no previous row.
	for _, n := range d.Ifaces {
		if n.MAC != nil && *n.MAC == d.BmcMAC && n.Role != roleHostBmc {
			return nil, ov, invalidArg("expected machine BMC MAC %s may only be configured with role=host_bmc, got role=%s", d.BmcMAC, n.Role)
		}
	}
	if err := d.normalizeHostBmc(ov); err != nil {
		return nil, ov, invalidArg("host BMC: %s", err)
	}
	return d, ov, nil
}

// validateHostBmcDeclaration is handlers/expected_machine.rs:1150.
func validateHostBmcDeclaration(d *emData) error {
	var hb []expIface
	for _, n := range d.Ifaces {
		if n.Role == roleHostBmc {
			hb = append(hb, n)
		}
	}
	if len(hb) > 1 {
		return invalidArg("at most one role=host_bmc interface may be configured, got %d", len(hb))
	}
	for _, n := range hb {
		if n.MAC != nil && *n.MAC != d.BmcMAC {
			return invalidArg("role=host_bmc interface MAC %s must match expected machine BMC MAC %s", n.identity(), d.BmcMAC)
		}
		if n.Primary != nil && *n.Primary {
			return invalidArg("role=host_bmc interface %s cannot set primary=true", n.identity())
		}
	}
	return nil
}

// validateExpectedMachineForInsert is handlers/expected_machine.rs:172.
func validateExpectedMachineForInsert(d *emData) ([]loopbackReservation, error) {
	roles := map[mac]ifaceRole{}
	var primaries []string
	for _, n := range d.Ifaces {
		if err := n.validateIdentity(); err != nil {
			return nil, invalidArg("%s", err)
		}
		if err := n.validateIPAllocation(); err != nil {
			return nil, invalidArg("interfaces entry %s: %s", n.identity(), err)
		}
		if n.Primary != nil && n.Role != roleHost && !(n.Role == roleHostBmc && !*n.Primary) {
			return nil, invalidArg("only a role=host interface may set primary; %s has role %s", n.identity(), n.Role)
		}
		if n.MAC != nil {
			if prev, ok := roles[*n.MAC]; ok && prev != n.Role {
				pair := prev == roleDpuOs && n.Role == roleDpuLoopback || prev == roleDpuLoopback && n.Role == roleDpuOs
				if !pair {
					return nil, invalidArg("interfaces entries for MAC %s must use the same role except DpuOs/DpuLoopback; found %s and %s", n.MAC, prev, n.Role)
				}
			} else if !ok {
				roles[*n.MAC] = n.Role
			}
		}
		if n.Primary != nil && *n.Primary {
			primaries = append(primaries, n.identity())
		}
	}
	if len(primaries) > 1 {
		return nil, invalidArg("at most one role=host interface may be flagged primary=true, got %d: %s", len(primaries), strings.Join(primaries, ", "))
	}
	if err := validateHostBmcDeclaration(d); err != nil {
		return nil, err
	}
	reservations, err := d.dpuLoopbackReservations()
	if err != nil {
		return nil, invalidArg("%s", err)
	}
	if err := d.BmcAlloc.validate(d.BmcIP != nil); err != nil {
		return nil, invalidArg("%s", err)
	}
	const notSingle = "must not be an unspecified, multicast or IPv4 limited-broadcast address"
	if d.BmcIP != nil && !identifiesSingleInterface(*d.BmcIP) {
		return nil, invalidArg("bmc_ip_address %s %s", d.BmcIP, notSingle)
	}
	for _, n := range d.Ifaces {
		if n.FixedIP != nil && !identifiesSingleInterface(*n.FixedIP) {
			return nil, invalidArg("interfaces entry %s: fixed_ip %s %s", n.identity(), n.FixedIP, notSingle)
		}
	}
	if d.Lifecycle.RetainHbnConfigOnBoot != nil && *d.Lifecycle.RetainHbnConfigOnBoot {
		if hb := d.effectiveHostBmc(); hb.resolved() == allocDynamic {
			return nil, invalidArg("host bmc %s: a control-plane machine requires a fixed or retained ip_allocation on every host_bmc interface, not dynamic", hb.identity())
		}
		if d.DpuPolicy != dpuIgnore {
			for _, want := range []ifaceRole{roleDpuBmc, roleDpuOs} {
				found := false
				for _, n := range d.Ifaces {
					found = found || n.Role == want
				}
				if !found {
					return nil, invalidArg("a control-plane machine must declare a %s interface with a fixed or retained ip_allocation, because an undeclared one uses dynamic", want)
				}
			}
			for _, n := range d.Ifaces {
				if (n.Role == roleDpuBmc || n.Role == roleDpuOs) && n.resolved() == allocDynamic {
					return nil, invalidArg("interfaces entry %s: a control-plane machine requires a fixed or retained ip_allocation on every %s interface, not dynamic", n.identity(), n.Role)
				}
			}
		}
	}
	return reservations, nil
}

type changedLoopback struct {
	dpuMAC mac
	ip     netip.Addr
}

// changedLoopbacksForUpdate is handlers/expected_machine.rs:382.
func changedLoopbacksForUpdate(ctx context.Context, tx *sql.Tx, d *emData, incoming []loopbackReservation) ([]changedLoopback, error) {
	if _, err := tx.ExecContext(ctx, `LOCK TABLE expected_machines IN ROW EXCLUSIVE MODE`); err != nil {
		return nil, dbErr(err)
	}
	if _, err := tx.ExecContext(ctx, `SELECT 1 FROM expected_dpu_loopback_reservations WHERE host_bmc_mac_address = $1 FOR UPDATE`, d.BmcMAC.hw()); err != nil {
		return nil, dbErr(err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT dpu_oob_net0_mac_address, loopback_ipv4, loopback_ipv6 FROM expected_dpu_loopback_reservations WHERE host_bmc_mac_address = $1 ORDER BY dpu_oob_net0_mac_address`, d.BmcMAC.hw())
	if err != nil {
		return nil, dbErr(err)
	}
	defer rows.Close()
	stored := map[mac][2]*netip.Addr{}
	for rows.Next() {
		var m string
		var v4, v6 sql.NullString
		if err := rows.Scan(&m, &v4, &v6); err != nil {
			return nil, dbErr(err)
		}
		k, err := mustMAC(m)
		if err != nil {
			return nil, dbErr(err)
		}
		var pair [2]*netip.Addr
		for j, v := range []sql.NullString{v4, v6} {
			if v.Valid {
				a, err := dbIP(v.String)
				if err != nil {
					return nil, dbErr(err)
				}
				pair[j] = &a
			}
		}
		stored[k] = pair
	}
	if err := rows.Err(); err != nil {
		return nil, dbErr(err)
	}
	var changed []changedLoopback
	for _, r := range incoming {
		old := stored[r.DpuMAC]
		if r.V4 != nil && !addrEq(r.V4, old[0]) {
			changed = append(changed, changedLoopback{r.DpuMAC, *r.V4})
		}
		if r.V6 != nil && !addrEq(r.V6, old[1]) {
			changed = append(changed, changedLoopback{r.DpuMAC, *r.V6})
		}
	}
	return changed, nil
}

// validateLoopbackOwnership is handlers/expected_machine.rs:418.
func validateLoopbackOwnership(ctx context.Context, tx *sql.Tx, changed []changedLoopback) error {
	for _, c := range changed {
		pool := "lo-ip"
		if c.ip.Is6() {
			pool = "lo-ip-v6"
		}
		var autoAssign bool
		var stateJSON string
		err := tx.QueryRowContext(ctx, `SELECT auto_assign, state FROM resource_pool WHERE name = $1 AND value = $2`, pool, c.ip.String()).Scan(&autoAssign, &stateJSON)
		if err == sql.ErrNoRows {
			return invalidArg("loopback address %s is not a member of the %s pool", c.ip, pool)
		}
		if err != nil {
			return dbErr(err)
		}
		if autoAssign {
			return invalidArg("loopback address %s is auto-assignable in the %s pool; reserve it from a non-auto-assign range", c.ip, pool)
		}
		var st struct {
			State string `json:"state"`
			Owner string `json:"owner"`
		}
		if err := json.Unmarshal([]byte(stateJSON), &st); err != nil {
			return dbErr(err)
		}
		if st.State == "free" {
			continue
		}
		owns := false
		if isDpuMachineID(st.Owner) {
			err := tx.QueryRowContext(ctx, `SELECT COALESCE(
        bool_and(machine_id IS NOT DISTINCT FROM $2) AND bool_or(interface_type = 'Data'),
        EXISTS (SELECT 1 FROM predicted_machine_interfaces
                WHERE mac_address = $1 AND machine_id = $2 AND expected_network_segment_type = 'underlay')
    )
    FROM machine_interfaces
    WHERE mac_address = $1
      AND (machine_id IS NOT NULL OR switch_id IS NOT NULL OR power_shelf_id IS NOT NULL)`, c.dpuMAC.hw(), st.Owner).Scan(&owns)
			if err != nil {
				return dbErr(err)
			}
		}
		if !owns {
			return failedPrecondition("cannot verify that the DPU with OS/admin MAC %s owns allocated loopback address %s", c.dpuMAC, c.ip)
		}
	}
	return nil
}

// isDpuMachineID reports whether s has the shape of a DPU machine id:
// "fm100d", a source letter, then 52 base32 characters.
func isDpuMachineID(s string) bool {
	if len(s) != 59 || !strings.HasPrefix(s, "fm100d") {
		return false
	}
	for i := 7; i < len(s); i++ {
		if !strings.ContainsRune("0123456789abcdefghijklmnopqrstuv", rune(s[i])) {
			return false
		}
	}
	return true
}

const segmentsContainingAddressSQL = `SELECT
        ns.id, ns.name, ns.subdomain_id, ns.vpc_id, ns.mtu, ns.version,
        ns.controller_state, ns.controller_state_version, ns.controller_state_outcome,
        ns.vlan_id, ns.vni_id, ns.network_segment_type, ns.can_stretch,
        ns.allocation_strategy, ns.infer_slaac_eui64_addresses,
        ns.created, ns.updated, ns.deleted,
        COALESCE(prefixes_agg.json, '[]'::json) AS prefixes
     FROM network_segments ns
     LEFT JOIN LATERAL (
        SELECT np.segment_id,
            json_agg(np.*) AS json
        FROM network_prefixes np
        WHERE np.segment_id = ns.id
        GROUP BY np.segment_id
     ) AS prefixes_agg ON true
                WHERE EXISTS (
                    SELECT 1
                    FROM network_prefixes
                    WHERE network_prefixes.segment_id = ns.id
                    -- Static address ownership uses managed prefix containment only.
                    AND $1::inet <<= network_prefixes.prefix
                )
                ORDER BY ns.id`

// validateFixedAddressSegments is handlers/expected_machine.rs:337 with the
// declarations of interface_preallocator.rs:38.
func validateFixedAddressSegments(ctx context.Context, tx *sql.Tx, d *emData) error {
	decls := []expIface{d.effectiveHostBmc()}
	for _, n := range d.Ifaces {
		if n.Role != roleDpuLoopback && n.MAC != nil && *n.MAC != d.BmcMAC {
			decls = append(decls, n)
		}
	}
	for _, n := range decls {
		if n.FixedIP == nil {
			continue
		}
		if n.Alloc == allocNone && (n.Role == roleHost || n.Role == roleHostBmc && n.SegType == nil) {
			continue // static-assignments fallback
		}
		type seg struct{ name, typ string }
		var segs []seg
		rows, err := tx.QueryContext(ctx, segmentsContainingAddressSQL, *n.FixedIP)
		if err != nil {
			return dbErr(err)
		}
		for rows.Next() {
			cols := make([]any, 19)
			for k := range cols {
				cols[k] = new(any)
			}
			var s seg
			cols[1], cols[11] = &s.name, &s.typ
			if err := rows.Scan(cols...); err != nil {
				rows.Close()
				return dbErr(err)
			}
			segs = append(segs, s)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return dbErr(err)
		}
		guard := ""
		if n.SegType != nil {
			guard = segTypeDisplay[*n.SegType]
		}
		switch {
		case len(segs) == 0 && guard != "":
			return invalidArg("fixed IP %s is not within a configured %s network segment", n.FixedIP, guard)
		case len(segs) == 0:
			return invalidArg("fixed IP %s is not within a configured network segment", n.FixedIP)
		case len(segs) > 1:
			return internalf("Multiple network segments contain address %s", n.FixedIP)
		}
		typ := segs[0].typ
		if typ == "underlay" {
			typ = "tor"
		}
		if guard != "" && typ != guard {
			return invalidArg("fixed IP %s belongs to %s network segment %s, not the expected %s segment type", n.FixedIP, typ, segs[0].name, guard)
		}
	}
	return nil
}

const expectedMachineColumns = `id, bmc_mac_address, bmc_username, bmc_password, serial_number, fallback_dpu_serial_numbers, metadata_name, metadata_description, metadata_labels, sku_id, host_nics, rack_id, default_pause_ingestion_and_poweron, dpf_enabled, bmc_ip_address, bmc_retain_credentials, dpu_mode, bmc_ip_allocation, host_lifecycle_profile, server_name`

// replaceLoopbacksForMachine is expected_dpu_loopback_reservation.rs:185.
func replaceLoopbacksForMachine(ctx context.Context, tx *sql.Tx, host mac, rs []loopbackReservation) error {
	if _, err := tx.ExecContext(ctx, `LOCK TABLE expected_machines IN ROW EXCLUSIVE MODE`); err != nil {
		return dbErr(err)
	}
	macs := make([]mac, len(rs))
	for k, r := range rs {
		macs[k] = r.DpuMAC
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM expected_dpu_loopback_reservations WHERE host_bmc_mac_address = $1 AND NOT (dpu_oob_net0_mac_address = ANY($2))`, host.hw(), hwList(macs)); err != nil {
		return dbErr(err)
	}
	if len(rs) == 0 {
		return nil
	}
	const keys = `expected_dpu_loopback_reservations_loopback_ipv4_key, expected_dpu_loopback_reservations_loopback_ipv6_key`
	if _, err := tx.ExecContext(ctx, `SET CONSTRAINTS `+keys+` DEFERRED`); err != nil {
		return dbErr(err)
	}
	var q strings.Builder
	q.WriteString(`INSERT INTO expected_dpu_loopback_reservations (host_bmc_mac_address, dpu_oob_net0_mac_address, loopback_ipv4, loopback_ipv6) VALUES `)
	var args []any
	for k, r := range rs {
		if k > 0 {
			q.WriteString(", ")
		}
		fmt.Fprintf(&q, "($%d, $%d, $%d, $%d)", 4*k+1, 4*k+2, 4*k+3, 4*k+4)
		args = append(args, host.hw(), r.DpuMAC.hw(), ipArg(r.V4), ipArg(r.V6))
	}
	q.WriteString(`  ON CONFLICT (dpu_oob_net0_mac_address) DO UPDATE SET loopback_ipv4 = EXCLUDED.loopback_ipv4, loopback_ipv6 = EXCLUDED.loopback_ipv6 WHERE expected_dpu_loopback_reservations.host_bmc_mac_address = EXCLUDED.host_bmc_mac_address`)
	res, err := tx.ExecContext(ctx, q.String(), args...)
	if err == nil {
		_, err = tx.ExecContext(ctx, `SET CONSTRAINTS `+keys+` IMMEDIATE`)
	}
	if err != nil {
		switch c, _ := uniqueViolation(err); c {
		case "expected_dpu_loopback_reservations_dpu_oob_net0_mac_address_key":
			return failedPrecondition("DPU OS/admin MAC is already declared by another reservation")
		case "expected_dpu_loopback_reservations_loopback_ipv4_key":
			return failedPrecondition("IPv4 loopback address is already reserved for another DPU")
		case "expected_dpu_loopback_reservations_loopback_ipv6_key":
			return failedPrecondition("IPv6 loopback address is already reserved for another DPU")
		}
		return dbErr(err)
	}
	if n, _ := res.RowsAffected(); n != int64(len(rs)) {
		return failedPrecondition("DPU OS/admin MAC is already declared by another reservation")
	}
	return nil
}

// AddExpectedMachine ports crates/api-core/src/handlers/expected_machine.rs:76.
func (s *Server) AddExpectedMachine(ctx context.Context, req *pb.ExpectedMachine) (*emptypb.Empty, error) {
	d, _, err := parseExpectedMachine(req)
	if err != nil {
		return nil, err
	}
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		reservations, err := validateExpectedMachineForInsert(d)
		if err != nil {
			return err
		}
		var changed []changedLoopback
		if d.ReplaceLoopbacks || len(reservations) > 0 {
			if changed, err = changedLoopbacksForUpdate(ctx, tx, d, reservations); err != nil {
				return err
			}
		}
		if err := validateLoopbackOwnership(ctx, tx, changed); err != nil {
			return err
		}
		if err := validateFixedAddressSegments(ctx, tx, d); err != nil {
			return err
		}
		for _, n := range d.Ifaces {
			if err := n.validateIdentity(); err != nil {
				return invalidArg("%s", err)
			}
			if err := n.validateIfnames(); err != nil {
				return invalidArg("%s", err)
			}
		}
		id := newUUID()
		if d.ID != nil {
			id = *d.ID
		}
		lifecycle, _ := json.Marshal(d.Lifecycle)
		serials := d.FallbackSerials
		if serials == nil {
			serials = []string{}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO expected_machines
            (id, bmc_mac_address, bmc_username, bmc_password, serial_number, fallback_dpu_serial_numbers, metadata_name, metadata_description, metadata_labels, sku_id, host_nics, rack_id, default_pause_ingestion_and_poweron, dpf_enabled, bmc_ip_address, bmc_retain_credentials, dpu_mode, bmc_ip_allocation, host_lifecycle_profile, server_name)
            VALUES
            ($1::uuid, $2::macaddr, $3::varchar, $4::varchar, $5::varchar, $6::text[], $7, $8, $9::jsonb, $10::varchar, $11::jsonb, $12, $13, $14, $15::inet, $16, $17, $18, $19::jsonb, $20::varchar)
            RETURNING `+expectedMachineColumns,
			id, d.BmcMAC.hw(), d.BmcUsername, d.BmcPassword, d.Serial, serials,
			d.Metadata.Name, d.Metadata.Description, d.Metadata.labelsJSON(), nullable(d.SkuID),
			d.hostNicsJSON(), nullable(d.RackID), d.PauseIngestion != nil && *d.PauseIngestion,
			d.DpfEnabled == nil || *d.DpfEnabled, ipArg(d.BmcIP), d.RetainCreds != nil && *d.RetainCreds,
			dpuModeNames[d.DpuPolicy], bmcAllocNames[d.BmcAlloc], string(lifecycle), nullable(d.ServerName))
		if err != nil {
			if c, _ := uniqueViolation(err); c == "expected_machines_bmc_mac_address_key" {
				return status.Errorf(codes.AlreadyExists, "duplicate MAC address for expected host BMC interface: %s", d.BmcMAC)
			}
			return dbErr(err)
		}
		if err := replaceLoopbacksForMachine(ctx, tx, d.BmcMAC, reservations); err != nil {
			return err
		}
		return validateLoopbackOwnership(ctx, tx, changed)
	})
	if err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, nil
}

// GetAllExpectedMachines ports handlers/expected_machine.rs:1019 and
// crates/api-db/src/expected_machine.rs:213.
func (s *Server) GetAllExpectedMachines(ctx context.Context, _ *emptypb.Empty) (*pb.ExpectedMachineList, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+expectedMachineColumns+`, (SELECT COALESCE(json_agg(json_build_object('dpu_oob_net0_mac_address', r.dpu_oob_net0_mac_address, 'loopback_ipv4', host(r.loopback_ipv4), 'loopback_ipv6', host(r.loopback_ipv6)) ORDER BY r.dpu_oob_net0_mac_address), '[]'::json) FROM expected_dpu_loopback_reservations r WHERE r.host_bmc_mac_address = expected_machines.bmc_mac_address) AS dpu_loopback_reservations FROM expected_machines `)
	if err != nil {
		return nil, dbErr(err)
	}
	defer rows.Close()
	out := &pb.ExpectedMachineList{}
	for rows.Next() {
		d, err := scanExpectedMachine(rows)
		if err != nil {
			return nil, dbErr(err)
		}
		m, err := d.toProto()
		if err != nil {
			return nil, dbErr(err)
		}
		out.ExpectedMachines = append(out.ExpectedMachines, m)
	}
	if err := rows.Err(); err != nil {
		return nil, dbErr(err)
	}
	return out, nil
}

// scanExpectedMachine is `FromRow for ExpectedMachine` (model :1138).
func scanExpectedMachine(rows *sql.Rows) (*emData, error) {
	var (
		d                                    emData
		id, sku, rack, bmcIP, server         sql.NullString
		bmcMAC, labels, nics, dpuMode, alloc string
		lifecycle, loopbacks                 string
		pause, retain                        bool
		dpf                                  sql.NullBool
		serials                              pgtype.FlatArray[string]
	)
	err := rows.Scan(&id, &bmcMAC, &d.BmcUsername, &d.BmcPassword, &d.Serial, pgTypes.SQLScanner(&serials),
		&d.Metadata.Name, &d.Metadata.Description, &labels, &sku, &nics, &rack, &pause, &dpf, &bmcIP,
		&retain, &dpuMode, &alloc, &lifecycle, &server, &loopbacks)
	if err != nil {
		return nil, err
	}
	if d.BmcMAC, err = mustMAC(bmcMAC); err != nil {
		return nil, err
	}
	d.ID, d.SkuID, d.RackID, d.ServerName = strPtr(id), strPtr(sku), strPtr(rack), strPtr(server)
	d.FallbackSerials = []string(serials)
	d.PauseIngestion, d.RetainCreds = &pause, &retain
	if dpf.Valid {
		d.DpfEnabled = &dpf.Bool
	}
	if bmcIP.Valid {
		a, err := dbIP(bmcIP.String)
		if err != nil {
			return nil, err
		}
		d.BmcIP = &a
	}
	if err := json.Unmarshal([]byte(labels), &d.Metadata.Labels); err != nil {
		return nil, err
	}
	d.DpuPolicy = dpuPolicy(indexOf(dpuModeNames[:], dpuMode))
	d.BmcAlloc = bmcAlloc(indexOf(bmcAllocNames[:], alloc))
	if d.DpuPolicy < 0 || d.BmcAlloc < 0 {
		return nil, fmt.Errorf("unknown dpu_mode %q or bmc_ip_allocation %q", dpuMode, alloc)
	}
	if err := json.Unmarshal([]byte(lifecycle), &d.Lifecycle); err != nil {
		return nil, err
	}
	var js []ifaceJSON
	if err := json.Unmarshal([]byte(nics), &js); err != nil {
		return nil, err
	}
	for _, j := range js {
		n, err := j.toModel()
		if err != nil {
			return nil, err
		}
		d.Ifaces = append(d.Ifaces, n)
	}
	var lbs []struct {
		MAC string  `json:"dpu_oob_net0_mac_address"`
		V4  *string `json:"loopback_ipv4"`
		V6  *string `json:"loopback_ipv6"`
	}
	if err := json.Unmarshal([]byte(loopbacks), &lbs); err != nil {
		return nil, err
	}
	for _, lb := range lbs {
		m, err := mustMAC(lb.MAC)
		if err != nil {
			return nil, err
		}
		for _, v := range []*string{lb.V4, lb.V6} {
			if v == nil {
				continue
			}
			a, err := dbIP(*v)
			if err != nil {
				return nil, err
			}
			mm := m
			d.Ifaces = append(d.Ifaces, expIface{MAC: &mm, Role: roleDpuLoopback, Alloc: allocFixed, FixedIP: &a})
		}
	}
	return &d, nil
}

// GetAllExpectedMachinesLinked ports handlers/expected_machine.rs:1034 and
// crates/api-db/src/expected_machine.rs:255.
func (s *Server) GetAllExpectedMachinesLinked(ctx context.Context, _ *emptypb.Empty) (*pb.LinkedExpectedMachineList, error) {
	rows, err := s.db.QueryContext(ctx, ` SELECT
 em.serial_number,
 em.bmc_mac_address,
 mi.id AS interface_id,
 ee.address AS address,
 mi.machine_id,
 em.id AS expected_machine_id
FROM expected_machines em
 LEFT JOIN machine_interfaces mi ON em.bmc_mac_address = mi.mac_address
 LEFT JOIN machine_interface_addresses mia ON mi.id = mia.interface_id
 LEFT JOIN explored_endpoints ee ON mia.address = ee.address
 ORDER BY em.bmc_mac_address`)
	if err != nil {
		return nil, dbErr(err)
	}
	defer rows.Close()
	out := &pb.LinkedExpectedMachineList{}
	for rows.Next() {
		var serial, bmcMAC string
		var ifaceID, addr, machineID, emID sql.NullString
		if err := rows.Scan(&serial, &bmcMAC, &ifaceID, &addr, &machineID, &emID); err != nil {
			return nil, dbErr(err)
		}
		m, err := mustMAC(bmcMAC)
		if err != nil {
			return nil, dbErr(err)
		}
		l := &pb.LinkedExpectedMachine{ChassisSerialNumber: serial, BmcMacAddress: m.String(), InterfaceId: strPtr(ifaceID)}
		if l.ExploredEndpointAddress, err = linkedAddr(addr); err != nil {
			return nil, dbErr(err)
		}
		if machineID.Valid {
			l.MachineId = &pb.MachineId{Id: machineID.String}
		}
		if emID.Valid {
			l.ExpectedMachineId = &pb.UUID{Value: emID.String}
		}
		out.ExpectedMachines = append(out.ExpectedMachines, l)
	}
	if err := rows.Err(); err != nil {
		return nil, dbErr(err)
	}
	return out, nil
}

// linkedAddr turns an explored_endpoints.address read as text into the IP string.
func linkedAddr(v sql.NullString) (*string, error) {
	if !v.Valid {
		return nil, nil
	}
	a, err := dbIP(v.String)
	if err != nil {
		return nil, err
	}
	s := a.String()
	return &s, nil
}
