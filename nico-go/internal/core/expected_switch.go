package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/netip"
	"sort"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

const notSingleInterface = "must not be an unspecified, multicast or IPv4 limited-broadcast address"

type nvosPort struct {
	MAC     mac
	Primary bool
}

// AddExpectedSwitch ports crates/api-core/src/handlers/expected_switch.rs:182
// and crates/api-db/src/expected_switch.rs:272.
func (s *Server) AddExpectedSwitch(ctx context.Context, req *pb.ExpectedSwitch) (*emptypb.Empty, error) {
	// Conversion (crates/rpc/src/model/expected_switch.rs:63).
	bmcMAC, err := parseMAC(req.GetBmcMacAddress())
	if err != nil {
		return nil, invalidArg("MAC address %s is not valid", req.GetBmcMacAddress())
	}
	var ports []nvosPort
	for _, p := range req.GetNvosInterfaces() {
		m, err := parseMAC(p.GetMacAddress())
		if err != nil {
			return nil, invalidArg("MAC address %s is not valid", p.GetMacAddress())
		}
		ports = append(ports, nvosPort{m, p.GetIsPrimary()})
	}
	id := newUUID()
	if req.ExpectedSwitchId != nil {
		v, ok := parseUUID(req.ExpectedSwitchId.GetValue())
		if !ok {
			return nil, invalidArg("argument is invalid: %s", req.ExpectedSwitchId.GetValue())
		}
		id = v
	}
	md, err := metadataFromProto(req.GetMetadata())
	if err != nil {
		return nil, err
	}
	var bmcIP, nvosIP *netip.Addr
	if v := req.GetBmcIpAddress(); v != "" {
		a, ok := parseIP(v)
		if !ok {
			return nil, invalidArg("IP address %s is not valid", v)
		}
		bmcIP = &a
	}
	if v := req.GetNvosIpAddress(); v != "" {
		a, ok := parseIP(v)
		if !ok {
			return nil, invalidArg("argument is invalid: %s", v)
		}
		nvosIP = &a
	}

	// validate_expected_switch (:166).
	if len(ports) == 0 {
		return nil, invalidArg("a switch must declare at least one NVOS ethernet port")
	}
	seen := map[mac]bool{}
	primaries := 0
	for _, p := range ports {
		if seen[p.MAC] {
			return nil, invalidArg("duplicate NVOS ethernet port MAC address: %s", p.MAC)
		}
		seen[p.MAC] = true
		if p.Primary {
			primaries++
		}
	}
	if len(ports) == 1 {
		ports[0].Primary = true
	} else if primaries != 1 {
		return nil, invalidArg("exactly one NVOS ethernet port must be marked primary when more than one port is defined")
	}
	if nvosIP != nil && len(ports) != 1 {
		return nil, invalidArg("nvos_ip_address requires exactly one nvos_interfaces entry, got %d", len(ports))
	}
	switch u, p := req.NvosUsername, req.NvosPassword; {
	case u != nil && p != nil && *u == "":
		return nil, invalidArg("nvos_username must not be empty")
	case u != nil && p != nil && *p == "":
		return nil, invalidArg("nvos_password must not be empty")
	case (u == nil) != (p == nil):
		return nil, invalidArg("nvos_username and nvos_password must be set together")
	}
	if bmcIP != nil && !identifiesSingleInterface(*bmcIP) {
		return nil, invalidArg("bmc_ip_address %s %s", bmcIP, notSingleInterface)
	}
	if nvosIP != nil && !identifiesSingleInterface(*nvosIP) {
		return nil, invalidArg("nvos_ip_address %s %s", nvosIP, notSingleInterface)
	}
	var rackID *string
	if req.RackId != nil {
		v := req.RackId.GetId()
		rackID = &v
	}

	err = s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('expected_switches:write', 0))`); err != nil {
			return dbErr(err)
		}
		candidates := append([]nvosPort(nil), ports...)
		sort.SliceStable(candidates, func(a, b int) bool {
			if candidates[a].Primary != candidates[b].Primary {
				return candidates[a].Primary
			}
			return string(candidates[a].MAC[:]) < string(candidates[b].MAC[:])
		})
		macs := make([]mac, len(candidates))
		for k, c := range candidates {
			macs[k] = c.MAC
		}
		var claimed string
		err := tx.QueryRowContext(ctx, `SELECT mac_address
         FROM expected_switch_nvos_interfaces
         WHERE mac_address = ANY($1) AND bmc_mac_address != $2
         LIMIT 1`, hwList(macs), bmcMAC.hw()).Scan(&claimed)
		if err == nil {
			m, err := mustMAC(claimed)
			if err != nil {
				return dbErr(err)
			}
			return failedPrecondition("NVOS MAC address is already claimed by another expected switch: %s", m)
		}
		if err != sql.ErrNoRows {
			return dbErr(err)
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO expected_switches
             (expected_switch_id, bmc_mac_address, bmc_username, bmc_password, serial_number, bmc_ip_address, metadata_name, metadata_description, rack_id, metadata_labels, nvos_username, nvos_password, bmc_retain_credentials, nvos_ip_address)
             VALUES
             ($1::uuid, $2::macaddr, $3::varchar, $4::varchar, $5::varchar, $6::inet, $7::varchar, $8::varchar, $9::varchar, $10::jsonb, $11::varchar, $12::varchar, $13, $14::inet)
             RETURNING expected_switch_id, bmc_mac_address, bmc_username, bmc_password, serial_number,
                 bmc_ip_address, metadata_name, metadata_description, metadata_labels, rack_id,
                 nvos_username, nvos_password, bmc_retain_credentials,
                 nvos_ip_address`,
			id, bmcMAC.hw(), req.GetBmcUsername(), req.GetBmcPassword(), req.GetSwitchSerialNumber(), ipArg(bmcIP),
			md.Name, md.Description, nullable(rackID), md.labelsJSON(), nullable(req.NvosUsername),
			nullable(req.NvosPassword), req.GetBmcRetainCredentials(), ipArg(nvosIP))
		if err != nil {
			if c, _ := uniqueViolation(err); c == "expected_switches_bmc_mac_address_key" {
				return status.Errorf(codes.AlreadyExists, "duplicate MAC address for expected host BMC interface: %s", bmcMAC)
			}
			return dbErr(err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM expected_switch_nvos_interfaces WHERE bmc_mac_address = $1`, bmcMAC.hw()); err != nil {
			return dbErr(err)
		}
		for _, p := range ports {
			if _, err := tx.ExecContext(ctx, `INSERT INTO expected_switch_nvos_interfaces (mac_address, bmc_mac_address, is_primary)
         VALUES ($1, $2, $3)`, p.MAC.hw(), bmcMAC.hw(), p.Primary); err != nil {
				return dbErr(err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, nil
}

// GetAllExpectedSwitches ports handlers/expected_switch.rs:484 and
// crates/api-db/src/expected_switch.rs:187.
func (s *Server) GetAllExpectedSwitches(ctx context.Context, _ *emptypb.Empty) (*pb.ExpectedSwitchList, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT expected_switch_id, bmc_mac_address, bmc_username, bmc_password, serial_number,
        bmc_ip_address, metadata_name, metadata_description, metadata_labels, rack_id,
        nvos_username, nvos_password, bmc_retain_credentials, nvos_ip_address,
        COALESCE((
            SELECT jsonb_agg(
                       jsonb_build_object('mac_address', i.mac_address, 'is_primary', i.is_primary)
                       ORDER BY i.is_primary DESC, i.mac_address)
            FROM expected_switch_nvos_interfaces i
            WHERE i.bmc_mac_address = expected_switches.bmc_mac_address
        ), '[]'::jsonb) AS nvos_interfaces FROM expected_switches`)
	if err != nil {
		return nil, dbErr(err)
	}
	defer rows.Close()
	out := &pb.ExpectedSwitchList{}
	for rows.Next() {
		var id, bmcMAC, user, pass, serial, name, desc, labels, portsJSON string
		var bmcIP, rack, nvosUser, nvosPass, nvosIP sql.NullString
		var retain bool
		if err := rows.Scan(&id, &bmcMAC, &user, &pass, &serial, &bmcIP, &name, &desc, &labels, &rack,
			&nvosUser, &nvosPass, &retain, &nvosIP, &portsJSON); err != nil {
			return nil, dbErr(err)
		}
		m, err := mustMAC(bmcMAC)
		if err != nil {
			return nil, dbErr(err)
		}
		md, err := metadataToProto(name, desc, labels)
		if err != nil {
			return nil, dbErr(err)
		}
		sw := &pb.ExpectedSwitch{
			ExpectedSwitchId: &pb.UUID{Value: id}, BmcMacAddress: m.String(), BmcUsername: user, BmcPassword: pass,
			SwitchSerialNumber: serial, NvosUsername: strPtr(nvosUser), NvosPassword: strPtr(nvosPass),
			Metadata: md, RackId: rackIDPtr(rack),
		}
		if a, err := linkedAddr(bmcIP); err != nil {
			return nil, dbErr(err)
		} else if a != nil {
			sw.BmcIpAddress = *a
		}
		if sw.NvosIpAddress, err = linkedAddr(nvosIP); err != nil {
			return nil, dbErr(err)
		}
		if retain {
			sw.BmcRetainCredentials = &retain
		}
		var ports []struct {
			MAC     string `json:"mac_address"`
			Primary bool   `json:"is_primary"`
		}
		if err := json.Unmarshal([]byte(portsJSON), &ports); err != nil {
			return nil, dbErr(err)
		}
		for _, p := range ports {
			pm, err := mustMAC(p.MAC)
			if err != nil {
				return nil, dbErr(err)
			}
			sw.NvosInterfaces = append(sw.NvosInterfaces, &pb.ExpectedNvosInterface{MacAddress: pm.String(), IsPrimary: p.Primary})
		}
		out.ExpectedSwitches = append(out.ExpectedSwitches, sw)
	}
	if err := rows.Err(); err != nil {
		return nil, dbErr(err)
	}
	return out, nil
}

// GetAllExpectedSwitchesLinked ports handlers/expected_switch.rs:563 and
// crates/api-db/src/expected_switch.rs:208.
func (s *Server) GetAllExpectedSwitchesLinked(ctx context.Context, _ *emptypb.Empty) (*pb.LinkedExpectedSwitchList, error) {
	rows, err := s.db.QueryContext(ctx, `  SELECT
  es.serial_number,
  es.bmc_mac_address,
  s.id AS switch_id,
  es.expected_switch_id,
  ee.address AS address,
  es.rack_id
 FROM expected_switches es
  LEFT JOIN switches s ON es.bmc_mac_address = s.bmc_mac_address
  LEFT JOIN machine_interfaces mi ON es.bmc_mac_address = mi.mac_address
  LEFT JOIN machine_interface_addresses mia ON mi.id = mia.interface_id
  LEFT JOIN explored_endpoints ee ON mia.address = ee.address
  ORDER BY es.bmc_mac_address`)
	if err != nil {
		return nil, dbErr(err)
	}
	defer rows.Close()
	out := &pb.LinkedExpectedSwitchList{}
	for rows.Next() {
		var serial, bmcMAC, id string
		var switchID, addr, rack sql.NullString
		if err := rows.Scan(&serial, &bmcMAC, &switchID, &id, &addr, &rack); err != nil {
			return nil, dbErr(err)
		}
		m, err := mustMAC(bmcMAC)
		if err != nil {
			return nil, dbErr(err)
		}
		l := &pb.LinkedExpectedSwitch{SwitchSerialNumber: serial, BmcMacAddress: m.String(),
			ExpectedSwitchId: &pb.UUID{Value: id}, RackId: rackIDPtr(rack)}
		if switchID.Valid {
			l.SwitchId = &pb.SwitchId{Id: switchID.String}
		}
		if l.ExploredEndpointAddress, err = linkedAddr(addr); err != nil {
			return nil, dbErr(err)
		}
		out.ExpectedSwitches = append(out.ExpectedSwitches, l)
	}
	if err := rows.Err(); err != nil {
		return nil, dbErr(err)
	}
	return out, nil
}

// AddExpectedPowerShelf ports crates/api-core/src/handlers/expected_power_shelf.rs:38
// and crates/api-db/src/expected_power_shelf.rs:181.
func (s *Server) AddExpectedPowerShelf(ctx context.Context, req *pb.ExpectedPowerShelf) (*emptypb.Empty, error) {
	bmcMAC, err := parseMAC(req.GetBmcMacAddress())
	if err != nil {
		return nil, invalidArg("MAC address %s is not valid", req.GetBmcMacAddress())
	}
	id := newUUID()
	if req.ExpectedPowerShelfId != nil {
		v, ok := parseUUID(req.ExpectedPowerShelfId.GetValue())
		if !ok {
			return nil, invalidArg("argument is invalid: %s", req.ExpectedPowerShelfId.GetValue())
		}
		id = v
	}
	var bmcIP *netip.Addr
	if v := req.GetBmcIpAddress(); v != "" {
		a, ok := parseIP(v)
		if !ok {
			return nil, invalidArg("IP address %s is not valid", v)
		}
		bmcIP = &a
	}
	md, err := metadataFromProto(req.GetMetadata())
	if err != nil {
		return nil, err
	}
	if bmcIP != nil && !identifiesSingleInterface(*bmcIP) {
		return nil, invalidArg("bmc_ip_address %s %s", bmcIP, notSingleInterface)
	}
	var rackID *string
	if req.RackId != nil {
		v := req.RackId.GetId()
		rackID = &v
	}
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO expected_power_shelves
            (expected_power_shelf_id, bmc_mac_address, bmc_username, bmc_password, serial_number, bmc_ip_address, metadata_name, metadata_description, metadata_labels, rack_id, bmc_retain_credentials)
            VALUES
            ($1::uuid, $2::macaddr, $3::varchar, $4::varchar, $5::varchar, $6::inet, $7, $8, $9::jsonb, $10, $11)
            RETURNING expected_power_shelf_id, bmc_mac_address, bmc_username, bmc_password,
                serial_number, bmc_ip_address, metadata_name, metadata_description,
                metadata_labels, rack_id, bmc_retain_credentials`,
			id, bmcMAC.hw(), req.GetBmcUsername(), req.GetBmcPassword(), req.GetShelfSerialNumber(), ipArg(bmcIP),
			md.Name, md.Description, md.labelsJSON(), nullable(rackID), req.GetBmcRetainCredentials())
		if err != nil {
			if c, _ := uniqueViolation(err); c == "expected_power_shelves_bmc_mac_address_key" {
				return status.Errorf(codes.AlreadyExists, "duplicate MAC address for expected host BMC interface: %s", bmcMAC)
			}
			return dbErr(err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, nil
}

// GetAllExpectedPowerShelves ports handlers/expected_power_shelf.rs:243 and
// crates/api-db/src/expected_power_shelf.rs:123.
func (s *Server) GetAllExpectedPowerShelves(ctx context.Context, _ *emptypb.Empty) (*pb.ExpectedPowerShelfList, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT expected_power_shelf_id, bmc_mac_address, bmc_username, bmc_password,
        serial_number, bmc_ip_address, metadata_name, metadata_description,
        metadata_labels, rack_id, bmc_retain_credentials
        FROM expected_power_shelves`)
	if err != nil {
		return nil, dbErr(err)
	}
	defer rows.Close()
	out := &pb.ExpectedPowerShelfList{}
	for rows.Next() {
		var id, bmcMAC, user, pass, serial, name, desc, labels string
		var bmcIP, rack sql.NullString
		var retain bool
		if err := rows.Scan(&id, &bmcMAC, &user, &pass, &serial, &bmcIP, &name, &desc, &labels, &rack, &retain); err != nil {
			return nil, dbErr(err)
		}
		m, err := mustMAC(bmcMAC)
		if err != nil {
			return nil, dbErr(err)
		}
		md, err := metadataToProto(name, desc, labels)
		if err != nil {
			return nil, dbErr(err)
		}
		ps := &pb.ExpectedPowerShelf{
			ExpectedPowerShelfId: &pb.UUID{Value: id}, BmcMacAddress: m.String(), BmcUsername: user,
			BmcPassword: pass, ShelfSerialNumber: serial, Metadata: md, RackId: rackIDPtr(rack),
		}
		if a, err := linkedAddr(bmcIP); err != nil {
			return nil, dbErr(err)
		} else if a != nil {
			ps.BmcIpAddress = *a
		}
		if retain {
			ps.BmcRetainCredentials = &retain
		}
		out.ExpectedPowerShelves = append(out.ExpectedPowerShelves, ps)
	}
	if err := rows.Err(); err != nil {
		return nil, dbErr(err)
	}
	return out, nil
}

// GetAllExpectedPowerShelvesLinked ports handlers/expected_power_shelf.rs:318
// and crates/api-db/src/expected_power_shelf.rs:155.
func (s *Server) GetAllExpectedPowerShelvesLinked(ctx context.Context, _ *emptypb.Empty) (*pb.LinkedExpectedPowerShelfList, error) {
	rows, err := s.db.QueryContext(ctx, ` SELECT
 eps.serial_number,
 eps.bmc_mac_address,
 ps.id AS power_shelf_id,
 eps.expected_power_shelf_id,
 ee.address AS address,
 eps.rack_id
FROM expected_power_shelves eps
 LEFT JOIN power_shelves ps ON eps.bmc_mac_address = ps.bmc_mac_address
 LEFT JOIN machine_interfaces mi ON eps.bmc_mac_address = mi.mac_address
 LEFT JOIN machine_interface_addresses mia ON mi.id = mia.interface_id
 LEFT JOIN explored_endpoints ee ON mia.address = ee.address
 ORDER BY eps.bmc_mac_address`)
	if err != nil {
		return nil, dbErr(err)
	}
	defer rows.Close()
	out := &pb.LinkedExpectedPowerShelfList{}
	for rows.Next() {
		var serial, bmcMAC, id string
		var shelfID, addr, rack sql.NullString
		if err := rows.Scan(&serial, &bmcMAC, &shelfID, &id, &addr, &rack); err != nil {
			return nil, dbErr(err)
		}
		m, err := mustMAC(bmcMAC)
		if err != nil {
			return nil, dbErr(err)
		}
		l := &pb.LinkedExpectedPowerShelf{ShelfSerialNumber: serial, BmcMacAddress: m.String(),
			ExpectedPowerShelfId: &pb.UUID{Value: id}, RackId: rackIDPtr(rack)}
		if shelfID.Valid {
			l.PowerShelfId = &pb.PowerShelfId{Id: shelfID.String}
		}
		if l.ExploredEndpointAddress, err = linkedAddr(addr); err != nil {
			return nil, dbErr(err)
		}
		out.ExpectedPowerShelves = append(out.ExpectedPowerShelves, l)
	}
	if err := rows.Err(); err != nil {
		return nil, dbErr(err)
	}
	return out, nil
}
