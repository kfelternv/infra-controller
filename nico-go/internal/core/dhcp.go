package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// DiscoverDhcp: the port of crates/api-core/src/dhcp/discover.rs for DHCPv4.
// DHCPv6 requests are validated as Core validates them and then answered
// Unimplemented; so are the DPA (ewethers) path and the tenant DHCP values of
// a zero-DPU host that has an instance.

// --- admission gate (crates/api-db/src/machine_interface.rs:2693) ------------

const (
	adminLockAdmissionMin     = 1
	adminLockAdmissionMax     = 256
	adminLockAdmissionDefault = 16
)

// adminLockAdmissionPermitCount is admin_lock_admission_permit_count (:2711).
func adminLockAdmissionPermitCount(configured *int, environment string, environmentSet bool) int {
	var permits uint64
	switch {
	case configured != nil:
		if *configured < adminLockAdmissionMin {
			return adminLockAdmissionMin
		}
		permits = uint64(*configured)
	case environmentSet:
		// `usize::from_str`: digits with an optional leading '+'.
		v, err := strconv.ParseUint(strings.TrimPrefix(environment, "+"), 10, 64)
		if err != nil || strings.HasPrefix(environment, "++") {
			return adminLockAdmissionDefault
		}
		permits = v
	default:
		return adminLockAdmissionDefault
	}
	if permits < adminLockAdmissionMin {
		return adminLockAdmissionMin
	}
	if permits > adminLockAdmissionMax {
		return adminLockAdmissionMax
	}
	return int(permits)
}

// admitAdminLock is admin_lock_admission (:2768): it takes one permit and
// returns the function that gives it back. Core's gate is one per process;
// here it is one per Server.
func (s *Server) admitAdminLock(ctx context.Context) (func(), error) {
	s.admissionOnce.Do(func() {
		environment, set := os.LookupEnv("ADMIN_LOCK_ADMISSION")
		s.admission = make(chan struct{}, adminLockAdmissionPermitCount(s.cfg.AdminLockAdmissionPermits, environment, set))
	})
	select {
	case s.admission <- struct{}{}:
		return func() { <-s.admission }, nil
	case <-ctx.Done():
		return nil, status.FromContextError(ctx.Err()).Err()
	}
}

// --- request validation (discover.rs:65) -------------------------------------

type dhcpMessageKind int

const (
	dhcpKindNone dhcpMessageKind = iota // legacy caller, no message_kind
	dhcpKindV4Discover
	dhcpKindV6Solicit
	dhcpKindV6Request
	dhcpKindV6InfoRequest
)

// parseDiscoveryProtocol is parse_discovery_protocol. inferred is 4 or 6.
func parseDiscoveryProtocol(addressFamily *pb.AddressFamily, messageKind *pb.MessageKind, inferred int32, duid []byte) (int32, dhcpMessageKind, error) {
	if addressFamily == nil && messageKind == nil {
		// Legacy callers omit both fields and are IPv4-only.
		if inferred == 6 {
			return 0, 0, invalidArg("address_family and message_kind are required for DHCPv6")
		}
		if duid != nil {
			return 0, 0, invalidArg("duid is invalid for DHCPv4 requests")
		}
		return inferred, dhcpKindNone, nil
	}
	if addressFamily == nil || messageKind == nil {
		return 0, 0, invalidArg("address_family and message_kind must be provided together")
	}
	family, kind := *addressFamily, *messageKind
	if family < 0 || family > pb.AddressFamily_ADDRESS_FAMILY_V6 || kind < 0 || kind > pb.MessageKind_MESSAGE_KIND_V6_INFO_REQUEST {
		return 0, 0, invalidArg("unknown address_family or message_kind")
	}
	if family == pb.AddressFamily_ADDRESS_FAMILY_UNSPECIFIED || kind == pb.MessageKind_MESSAGE_KIND_UNSPECIFIED {
		return 0, 0, invalidArg("address_family and message_kind must be specified")
	}
	declared := int32(4)
	if family == pb.AddressFamily_ADDRESS_FAMILY_V6 {
		declared = 6
	}
	if declared != inferred {
		return 0, 0, invalidArg("address_family must match relay/link-address family")
	}
	if family == pb.AddressFamily_ADDRESS_FAMILY_V4 {
		if kind != pb.MessageKind_MESSAGE_KIND_V4_DISCOVER {
			return 0, 0, invalidArg("ADDRESS_FAMILY_V4 requires MESSAGE_KIND_V4_DISCOVER")
		}
		if duid != nil {
			return 0, 0, invalidArg("duid is invalid for DHCPv4 requests")
		}
		return 4, dhcpKindV4Discover, nil
	}
	var out dhcpMessageKind
	switch kind {
	case pb.MessageKind_MESSAGE_KIND_V6_SOLICIT:
		out = dhcpKindV6Solicit
	case pb.MessageKind_MESSAGE_KIND_V6_REQUEST:
		out = dhcpKindV6Request
	case pb.MessageKind_MESSAGE_KIND_V6_INFO_REQUEST:
		out = dhcpKindV6InfoRequest
	default:
		return 0, 0, invalidArg("ADDRESS_FAMILY_V6 requires a DHCPv6 message_kind")
	}
	// require_dhcpv6_duid (:161): MissingArgument("duid").
	if len(duid) == 0 {
		return 0, 0, invalidArg("duid")
	}
	return 6, out, nil
}

func addressParseError() error {
	return status.Error(codes.Internal, "unable to parse string into IP address: invalid IP address syntax")
}

// --- SQL ---------------------------------------------------------------------

// findExistingMachineSQL is machine::find_existing_machine
// (crates/api-db/src/machine.rs:461).
const findExistingMachineSQL = `
    -- Start from machines already associated with the observed MAC.
    SELECT m.id FROM
    machines m
    INNER JOIN machine_interfaces mi
        ON m.id = mi.machine_id
    INNER JOIN network_segments ns
        ON mi.segment_id = ns.id
    WHERE
        mi.mac_address = $1::macaddr
        AND
        -- BMC interfaces are not host identity for DHCP discovery.
        mi.interface_type != 'Bmc'
        AND
        -- Keep segments that own the relay address.
        EXISTS (
            SELECT 1
            FROM network_prefixes np
            WHERE np.segment_id = ns.id
            AND (
                -- Accept this candidate segment when one of its own prefixes
                -- has the exact DHCPv6 relay link-address.
                np.dhcpv6_link_address = $2::inet
                OR (
                    -- This check is intentionally global, not redundant:
                    -- prefix fallback is allowed only when no segment anywhere
                    -- has an exact DHCPv6 link-address claim for this relay.
                    NOT EXISTS (
                        SELECT 1
                        FROM network_prefixes exact_np
                        WHERE exact_np.dhcpv6_link_address = $2::inet
                    )
                    -- With no exact claim, IPv4/v6 prefix containment can match
                    -- the segment that owns the relay address.
                    AND $2::inet <<= np.prefix
                )
            )
        )`

// selectExpectedMachineSQL is select_expected_machine!("")
// (crates/api-db/src/expected_machine.rs:53).
const selectExpectedMachineSQL = "SELECT id, bmc_mac_address, bmc_username, bmc_password, serial_number, " +
	"fallback_dpu_serial_numbers, metadata_name, metadata_description, metadata_labels, " +
	"sku_id, host_nics, rack_id, default_pause_ingestion_and_poweron, dpf_enabled, " +
	"bmc_ip_address, bmc_retain_credentials, dpu_mode, bmc_ip_allocation, " +
	"host_lifecycle_profile, server_name, " +
	"(SELECT COALESCE(json_agg(json_build_object(" +
	"'dpu_oob_net0_mac_address', r.dpu_oob_net0_mac_address, " +
	"'loopback_ipv4', host(r.loopback_ipv4), " +
	"'loopback_ipv6', host(r.loopback_ipv6)) ORDER BY r.dpu_oob_net0_mac_address), '[]'::json) " +
	"FROM expected_dpu_loopback_reservations r " +
	"WHERE r.host_bmc_mac_address = expected_machines.bmc_mac_address) AS dpu_loopback_reservations " +
	"FROM expected_machines "

// expectedMachineForUpdateSQL is the row-locking select of find_for_update
// (:501); the filter follows.
const expectedMachineForUpdateSQL = `SELECT id, bmc_mac_address, bmc_username, bmc_password, serial_number,
                fallback_dpu_serial_numbers, metadata_name, metadata_description, metadata_labels,
                sku_id, host_nics, rack_id, default_pause_ingestion_and_poweron, dpf_enabled,
                bmc_ip_address, bmc_retain_credentials, dpu_mode, bmc_ip_allocation,
                host_lifecycle_profile, server_name
                FROM expected_machines WHERE `

// expectedSwitchByBmcSQL is expected_switch::find_by_bmc_mac_address
// (crates/api-db/src/expected_switch.rs:72).
const expectedSwitchByBmcSQL = `SELECT expected_switch_id, bmc_mac_address, bmc_username, bmc_password, serial_number,
        bmc_ip_address, metadata_name, metadata_description, metadata_labels, rack_id,
        nvos_username, nvos_password, bmc_retain_credentials, nvos_ip_address,
        COALESCE((
            SELECT jsonb_agg(
                       jsonb_build_object('mac_address', i.mac_address, 'is_primary', i.is_primary)
                       ORDER BY i.is_primary DESC, i.mac_address)
            FROM expected_switch_nvos_interfaces i
            WHERE i.bmc_mac_address = expected_switches.bmc_mac_address
        ), '[]'::jsonb) AS nvos_interfaces FROM expected_switches WHERE bmc_mac_address=$1`

// dhcpRecordSQL is dhcp_record::find_by_mac_address
// (crates/api-db/src/dhcp_record.rs:33).
const dhcpRecordSQL = `SELECT machine_id, segment_id, machine_interface_id, subdomain_id, fqdn, mac_address, address, mtu, prefix, gateway, last_invalidation_time FROM machine_dhcp_records
        WHERE mac_address = $1::macaddr AND segment_id = $2::uuid AND family(address) = $3`

// --- expected machine lookup -------------------------------------------------

func firstExpectedMachine(ctx context.Context, tx *sql.Tx, query string, arg any) (*emData, error) {
	rows, err := tx.QueryContext(ctx, query, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	return scanExpectedMachine(rows)
}

// scanExpectedMachineLocked decodes the 20 columns of find_for_update, which
// carry no loopback reservations.
func scanExpectedMachineLocked(row *sql.Row) (*emData, error) {
	var (
		d                                    emData
		id, sku, rack, bmcIP, server         sql.NullString
		bmcMAC, labels, nics, dpuMode, alloc string
		lifecycle                            string
		pause, retain                        bool
		dpf                                  sql.NullBool
		serials                              pgtype.FlatArray[string]
	)
	err := row.Scan(&id, &bmcMAC, &d.BmcUsername, &d.BmcPassword, &d.Serial, pgTypes.SQLScanner(&serials),
		&d.Metadata.Name, &d.Metadata.Description, &labels, &sku, &nics, &rack, &pause, &dpf, &bmcIP,
		&retain, &dpuMode, &alloc, &lifecycle, &server)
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
		return nil, errors.New("unknown dpu_mode or bmc_ip_allocation")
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
	return &d, nil
}

// findExpectedMachineForDhcp is find_expected_machine_for_dhcp (discover.rs:383)
// with expected_machine::find_for_update (crates/api-db/src/expected_machine.rs:469).
func findExpectedMachineForDhcp(ctx context.Context, tx *sql.Tx, m mac) (*emData, error) {
	expected, err := firstExpectedMachine(ctx, tx, selectExpectedMachineSQL+"WHERE bmc_mac_address=$1", m.hw())
	if err != nil {
		return nil, err
	}
	if expected == nil {
		filter, err := json.Marshal([]map[string]string{{"mac_address": m.String()}})
		if err != nil {
			return nil, err
		}
		if expected, err = firstExpectedMachine(ctx, tx, selectExpectedMachineSQL+"WHERE host_nics @> $1::jsonb", string(filter)); err != nil {
			return nil, err
		}
	}
	if expected == nil {
		return nil, nil
	}

	if _, err := tx.ExecContext(ctx, "LOCK TABLE expected_machines IN ROW EXCLUSIVE MODE"); err != nil {
		return nil, err
	}
	var row *sql.Row
	if expected.ID != nil {
		row = tx.QueryRowContext(ctx, expectedMachineForUpdateSQL+"id=$1 FOR UPDATE", *expected.ID)
	} else {
		row = tx.QueryRowContext(ctx, expectedMachineForUpdateSQL+"bmc_mac_address=$1 FOR UPDATE", expected.BmcMAC.hw())
	}
	locked, err := scanExpectedMachineLocked(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	// expected_dpu_loopback_reservation::find_for_machine (:73)
	rows, err := tx.QueryContext(ctx, "SELECT dpu_oob_net0_mac_address, loopback_ipv4, loopback_ipv6 "+
		"FROM expected_dpu_loopback_reservations "+
		"WHERE host_bmc_mac_address = $1 "+
		"ORDER BY dpu_oob_net0_mac_address", locked.BmcMAC.hw())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			macText string
			v4, v6  sql.NullString
		)
		if err := rows.Scan(&macText, &v4, &v6); err != nil {
			return nil, err
		}
		dpu, err := mustMAC(macText)
		if err != nil {
			return nil, err
		}
		for _, v := range []sql.NullString{v4, v6} {
			if !v.Valid {
				continue
			}
			a, err := dbIP(v.String)
			if err != nil {
				return nil, err
			}
			owner := dpu
			locked.Ifaces = append(locked.Ifaces, expIface{MAC: &owner, Role: roleDpuLoopback, Alloc: allocFixed, FixedIP: &a})
		}
	}
	return locked, rows.Err()
}

// expectedSwitchNvosIP is expected_switch::find_by_nvos_mac_address
// (crates/api-db/src/expected_switch.rs:89), reduced to the one field the
// DHCP handler reads: the owning switch's nvos_ip_address.
func expectedSwitchNvosIP(ctx context.Context, tx *sql.Tx, m mac) (*netip.Addr, error) {
	var bmcMAC string
	err := tx.QueryRowContext(ctx, `SELECT bmc_mac_address
         FROM expected_switch_nvos_interfaces
         WHERE mac_address = $1`, m.hw()).Scan(&bmcMAC)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	bmc, err := mustMAC(bmcMAC)
	if err != nil {
		return nil, err
	}
	var (
		ignored [13]any
		nvosIP  sql.NullString
		ports   any
	)
	dest := make([]any, 0, 15)
	for i := range ignored {
		dest = append(dest, &ignored[i])
	}
	dest = append(dest, &nvosIP, &ports)
	err = tx.QueryRowContext(ctx, expectedSwitchByBmcSQL, bmc.hw()).Scan(dest...)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !nvosIP.Valid) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	a, err := dbIP(nvosIP.String)
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// --- ensure_dhcp_address_for_family (discover.rs:262) ------------------------

func (s *Server) ensureDhcpAddressForFamily(ctx context.Context, tx *sql.Tx, iface *ifaceSnap, segment *netSegment, m mac, family int32,
	lockedSegmentIDs []string, expected *expIface) error {
	existing, err := findAllocationTypeForFamily(ctx, tx, iface.ID, family)
	if err != nil {
		return err
	}
	// Fixed preallocation may already have assigned an authoritative address.
	if familyIsStateful(existing) {
		return nil
	}
	if !contains(lockedSegmentIDs, segment.ID) {
		return failedPrecondition("network segment %s changed during DHCP interface reconciliation", segment.ID)
	}
	current, err := lockForAddressAssignment(ctx, tx, iface.ID)
	if err != nil {
		return err
	}
	if existing, err = findAllocationTypeForFamily(ctx, tx, iface.ID, family); err != nil {
		return err
	}
	if current != segment.ID && (existing == "" || existing == "slaac") {
		return failedPrecondition("network segment changed for interface %s during DHCP allocation", iface.ID)
	}
	switch {
	case existing == "":
	case existing == "slaac" && family == 6:
		if err := deleteByInterfaceFamily(ctx, tx, iface.ID, family, "slaac"); err != nil {
			return err
		}
	default:
		return nil
	}

	// If the segment only allows static reservations, don't dynamically
	// allocate. The device has no reservation.
	if segment.AllocationStrategy == "reserved" {
		return reservedSegmentError(segment, m)
	}
	initial, err := canApplyExpectedAllocation(ctx, tx, iface.ID, family)
	if err != nil {
		return err
	}
	if initial && expected != nil {
		if guard := expected.segmentTypeGuard(); guard != "" && segment.SegType != guard {
			return failedPrecondition("expected interface %s must allocate on a %s segment, not %s", m, segTypeLabel(guard), segTypeLabel(segment.SegType))
		}
	}
	allocationType := "dhcp"
	if initial && expected != nil && expected.resolved() == allocRetained {
		allocationType = "static"
	}
	return s.allocateAddressForFamily(ctx, tx, iface.ID, segment, family, allocationType)
}

// --- handler -----------------------------------------------------------------

// DiscoverDhcp ports discover_dhcp (crates/api-core/src/dhcp/discover.rs:609).
func (s *Server) DiscoverDhcp(ctx context.Context, req *pb.DhcpDiscovery) (*pb.DhcpRecord, error) {
	// Admission permit before the first transaction, held until the record
	// has been read back after commit.
	release, err := s.admitAdminLock(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, dbErr(err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	commit := func() error {
		committed = true
		if err := tx.Commit(); err != nil {
			return dbErr(err)
		}
		return nil
	}

	iface, family, err := s.discoverDhcpInTx(ctx, tx, req, commit)
	if err != nil {
		return nil, coreStatus(err)
	}
	if err := commit(); err != nil {
		return nil, err
	}

	// The record is read on the pool, outside the transaction.
	record, err := dhcpRecordByMAC(ctx, s.db, iface.MAC, iface.SegmentID, family)
	if err != nil {
		return nil, coreStatus(err)
	}
	if record == nil {
		return nil, notFound("DHCP record", describeRecordKey(iface.MAC, iface.SegmentID, family))
	}
	record.NtpServers = make([]string, len(s.cfg.NtpServers))
	for i, server := range s.cfg.NtpServers {
		record.NtpServers[i] = server.String()
	}
	// apply_dhcp_overrides with the default (empty) DhcpOverrides.
	record.Booturl, record.DnsServers = nil, []string{}
	return record, nil
}

// discoverDhcpInTx is the transaction body of discover_dhcp. It returns the
// interface the request resolved to. commit is called here only on the
// suppression path, which commits and then fails.
func (s *Server) discoverDhcpInTx(ctx context.Context, tx *sql.Tx, req *pb.DhcpDiscovery, commit func() error) (*ifaceSnap, int32, error) {
	// DHCPv6 uses the Relay-Forward link-address when present.
	relayText := req.GetRelayAddress()
	if req.LinkAddress != nil {
		relayText = *req.LinkAddress
	}
	relay, ok := parseIP(relayText)
	if !ok {
		return nil, 0, addressParseError()
	}
	family, _, err := parseDiscoveryProtocol(req.AddressFamily, req.MessageKind, addrFamily(relay), req.Duid)
	if err != nil {
		return nil, 0, err
	}
	m, err := parseMAC(req.GetMacAddress())
	if err != nil {
		return nil, 0, status.Error(codes.Internal, "unable to parse string into mac address: "+err.Error())
	}
	if family == 6 {
		return nil, 0, unimplemented("DiscoverDhcp for DHCPv6 (address family V6) is not ported")
	}
	relays := []netip.Addr{relay}

	// If DHCP is suppressed for this BMC MAC, acknowledge and refuse.
	res, err := tx.ExecContext(ctx, `UPDATE bmc_suppressions SET
        acknowledged_at = COALESCE(acknowledged_at, statement_timestamp())
    WHERE bmc_mac_address = $1 AND subsystem = $2`, m.hw(), "dhcp")
	if err != nil {
		return nil, 0, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return nil, 0, err
	} else if n > 0 {
		if err := commit(); err != nil {
			return nil, 0, err
		}
		return nil, 0, failedPrecondition("dhcp suppressed for bmc mac %s", m)
	}

	if req.DesiredAddress != nil {
		if _, ok := parseIP(*req.DesiredAddress); !ok {
			return nil, 0, addressParseError()
		}
	}

	var existingMachineID *string
	{
		var id string
		err := tx.QueryRowContext(ctx, findExistingMachineSQL, m.hw(), relay).Scan(&id)
		switch {
		case err == nil:
			existingMachineID = &id
		case !errors.Is(err, sql.ErrNoRows):
			return nil, 0, err
		}
	}
	var predicted *predictedIface
	if existingMachineID == nil {
		if predicted, err = predictedInterfaceByMAC(ctx, tx, m); err != nil {
			return nil, 0, err
		}
	}

	// handle_dhcp_from_dpa (:496)
	if existingMachineID == nil && predicted == nil && s.cfg.EwethersEnabled {
		rows, err := tx.QueryContext(ctx, "SELECT row_to_json(m.*) from (select * from dpa_interfaces WHERE deleted is NULL AND mac_address = $1) m", m.hw())
		if err != nil {
			return nil, 0, err
		}
		count := 0
		for rows.Next() {
			count++
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, 0, err
		}
		if err := rows.Close(); err != nil {
			return nil, 0, err
		}
		if count == 1 {
			return nil, 0, unimplemented("DiscoverDhcp for a DPA interface (ewethers) is not ported")
		}
	}

	interfaces, err := interfacesByMAC(ctx, tx, m)
	if err != nil {
		return nil, 0, err
	}
	initialFamilyAllocation := true
	if len(interfaces) > 0 {
		if initialFamilyAllocation, err = canApplyExpectedAllocation(ctx, tx, interfaces[0].ID, family); err != nil {
			return nil, 0, err
		}
	}

	// ExpectedMachine updates lock the owning row before allocation. Keep
	// that order before acquiring the segment and interface locks below.
	var expected *emData
	if initialFamilyAllocation || existingMachineID == nil {
		if expected, err = findExpectedMachineForDhcp(ctx, tx, m); err != nil {
			return nil, 0, err
		}
	}
	var (
		expectedInterface      *expIface
		hostPrimaryDeclaration *bool
	)
	if expected != nil {
		expectedInterface = expected.interfaceForInitialAllocation(m, family)
		if expectedInterface != nil && expectedInterface.Role == roleHost {
			if primaryMAC := expected.declaredPrimaryMAC(); primaryMAC != nil {
				isPrimary := *primaryMAC == m
				hostPrimaryDeclaration = &isPrimary
			}
		}
	}
	var expectedFixedIP *netip.Addr
	if expectedInterface != nil && initialFamilyAllocation && expectedInterface.FixedIP != nil &&
		addrFamily(*expectedInterface.FixedIP) == family {
		expectedFixedIP = expectedInterface.FixedIP
	}

	// Take the allocator locks before any interface row is updated.
	var lockedSegmentIDs []string
	{
		relaySegments, err := segmentsForRelays(ctx, tx, relays)
		if err != nil {
			return nil, 0, err
		}
		for i := range relaySegments {
			lockedSegmentIDs = append(lockedSegmentIDs, relaySegments[i].ID)
		}
		byMAC, err := interfacesByMAC(ctx, tx, m)
		if err != nil {
			return nil, 0, err
		}
		for i := range byMAC {
			lockedSegmentIDs = append(lockedSegmentIDs, byMAC[i].SegmentID)
		}
		if expectedFixedIP != nil {
			segment, err := segmentForStaticAddress(ctx, tx, *expectedFixedIP)
			if err != nil {
				return nil, 0, err
			}
			lockedSegmentIDs = append(lockedSegmentIDs, segment.ID)
		}
		if predicted != nil {
			// network_segment::list_segment_ids (:427)
			rows, err := tx.QueryContext(ctx, "SELECT id FROM network_segments where network_segment_type=$1", "admin")
			if err != nil {
				return nil, 0, err
			}
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					rows.Close()
					return nil, 0, err
				}
				lockedSegmentIDs = append(lockedSegmentIDs, id)
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return nil, 0, err
			}
			if err := rows.Close(); err != nil {
				return nil, 0, err
			}
		}
		// DHCPv4 creation needs only shared locks. Fixed preallocation and
		// prediction promotion require exclusive locks from the start.
		shared := predicted == nil && expectedFixedIP == nil
		if err := lockSegments(ctx, tx, lockedSegmentIDs, shared); err != nil {
			return nil, 0, err
		}
	}

	if expectedFixedIP != nil {
		if err := s.preallocateExpectedMachineInterface(ctx, tx, expectedInterface); err != nil {
			return nil, 0, err
		}
	} else if expected == nil && existingMachineID == nil && predicted == nil {
		nvosIP, err := expectedSwitchNvosIP(ctx, tx, m)
		if err != nil {
			return nil, 0, err
		}
		if nvosIP != nil && addrFamily(*nvosIP) == family {
			if err := s.preallocateMachineInterface(ctx, tx, m, *nvosIP); err != nil {
				return nil, 0, err
			}
		}
	}

	if predicted != nil {
		if err := s.movePredictedInterfaceToMachine(ctx, tx, predicted, relay, lockedSegmentIDs); err != nil {
			return nil, 0, err
		}
		existingMachineID = &predicted.MachineID
	}

	iface, err := s.findOrCreateMachineInterfaceForFamily(ctx, tx, existingMachineID, m, relays, expectedInterface,
		hostPrimaryDeclaration, family, lockedSegmentIDs)
	if err != nil {
		return nil, 0, err
	}

	// Use the interface's actual segment, not only relay context, so
	// dormant admin interfaces cannot keep serving stale DHCP leases.
	segment, err := segmentByID(ctx, tx, iface.SegmentID)
	if err != nil {
		return nil, 0, err
	}
	if segment == nil {
		return nil, 0, notFound("network_segment", iface.SegmentID)
	}

	// Only DPU-backed host admin links are dormant when non-primary.
	dpuBackedHostAdmin := iface.AttachedDpuID != nil && (iface.MachineID == nil || *iface.MachineID != *iface.AttachedDpuID)
	if dpuBackedHostAdmin && !iface.Primary && segment.SegType == "admin" {
		return nil, 0, failedPrecondition("DHCP request received on dormant non-primary admin interface %s. ignoring", iface.ID)
	}

	if err := s.ensureDhcpAddressForFamily(ctx, tx, iface, segment, m, family, lockedSegmentIDs, expectedInterface); err != nil {
		return nil, 0, err
	}

	if iface.InterfaceType != "Bmc" && iface.MachineID != nil && machineIDType(*iface.MachineID) == 'h' {
		var instanceID string
		err := tx.QueryRowContext(ctx, "SELECT id from instances WHERE machine_id = $1", *iface.MachineID).Scan(&instanceID)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return nil, 0, err
		default:
			// A host with DPUs has them proxy DHCP; reject its direct request.
			dpus, err := findDpusByHostMachineID(ctx, tx, *iface.MachineID)
			if err != nil {
				return nil, 0, err
			}
			if len(dpus) > 0 {
				return nil, 0, internalf("DHCP request received for instance: %s. ignoring", instanceID)
			}
			return nil, 0, unimplemented("DiscoverDhcp for a zero-DPU host with an instance (tenant DHCP option overrides) is not ported")
		}
	}

	// update_last_dhcp (crates/api-db/src/machine_interface.rs:4618)
	if _, err := tx.ExecContext(ctx, "UPDATE machine_interfaces SET last_dhcp = $1::TIMESTAMPTZ WHERE id=$2::uuid",
		time.Now().UTC().Format("2006-01-02T15:04:05.999999999-07:00"), iface.ID); err != nil {
		return nil, 0, err
	}

	// Save the vendor string. Core logs a failure here and carries on.
	if req.VendorString != nil {
		_, _ = tx.ExecContext(ctx, `
INSERT INTO dhcp_entries (machine_interface_id, vendor_string)
VALUES ($1::uuid, $2::varchar)
ON CONFLICT DO NOTHING`, iface.ID, *req.VendorString)
	}
	return iface, family, nil
}

// dhcpRecordByMAC is dhcp_record::find_by_mac_address with the conversion of
// crates/rpc/src/model/dhcp_record.rs.
func dhcpRecordByMAC(ctx context.Context, q querier, m mac, segmentID string, family int32) (*pb.DhcpRecord, error) {
	rows, err := q.QueryContext(ctx, dhcpRecordSQL, m.hw(), segmentID, family)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	var (
		machineID, subdomainID, gateway     sql.NullString
		segment, interfaceID, fqdn, macText string
		address, prefix                     string
		mtu                                 int32
		lastInvalidation                    time.Time
	)
	if err := rows.Scan(&machineID, &segment, &interfaceID, &subdomainID, &fqdn, &macText, &address, &mtu, &prefix,
		&gateway, &lastInvalidation); err != nil {
		return nil, err
	}
	recordMAC, err := mustMAC(macText)
	if err != nil {
		return nil, err
	}
	ip, err := dbIP(address)
	if err != nil {
		return nil, err
	}
	network, err := netip.ParsePrefix(prefix)
	if err != nil {
		return nil, err
	}
	record := &pb.DhcpRecord{
		MachineInterfaceId:   &pb.MachineInterfaceId{Value: interfaceID},
		SegmentId:            &pb.NetworkSegmentId{Value: segment},
		Fqdn:                 fqdn,
		MacAddress:           recordMAC.String(),
		Address:              ip.String(),
		Mtu:                  mtu,
		Prefix:               network.String(),
		LastInvalidationTime: timestamppb.New(lastInvalidation),
	}
	if machineID.Valid {
		record.MachineId = &pb.MachineId{Id: machineID.String}
	}
	if subdomainID.Valid {
		record.SubdomainId = &pb.DomainId{Value: subdomainID.String}
	}
	if gateway.Valid {
		gw, err := dbIP(gateway.String)
		if err != nil {
			return nil, err
		}
		text := gw.String()
		record.Gateway = &text
	}
	return record, nil
}
