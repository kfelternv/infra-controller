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

	"github.com/jackc/pgx/v5/pgconn"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Shared pieces of the DHCP and PXE ports: Core's interface and segment
// snapshot queries, the DatabaseError variants the Rust control flow matches
// on, savepoints and the segment advisory locks.

// --- DatabaseError variants (crates/api-db/src/lib.rs) -----------------------

// errTryAgain is DatabaseError::TryAgain.
var errTryAgain = errors.New("host address allocation failed and can be retried")

// errOnePrimaryInterface is DatabaseError::OnePrimaryInterface.
var errOnePrimaryInterface = errors.New("only one interface per machine can be marked as primary")

// errMaxOneAssociation is DatabaseError::MaxOneInterfaceAssociation.
var errMaxOneAssociation = errors.New("maximum one association per interface")

// resourceExhaustedError is DatabaseError::ResourceExhausted.
type resourceExhaustedError struct{ msg string }

func (e *resourceExhaustedError) Error() string { return e.msg }

// duplicateMACError is DatabaseError::NetworkSegmentDuplicateMacAddress.
type duplicateMACError struct{ mac mac }

func (e *duplicateMACError) Error() string {
	return "duplicate MAC address for network: " + e.mac.String()
}

// findOneNoResultsError is DatabaseError::FindOneReturnedNoResultsError.
type findOneNoResultsError struct{ id string }

func (e *findOneNoResultsError) Error() string {
	return "find one returned no results but should return one for uuid - " + e.id
}

// findOneManyResultsError is DatabaseError::FindOneReturnedManyResultsError.
type findOneManyResultsError struct{ id string }

func (e *findOneManyResultsError) Error() string {
	return "find one returned many results but should return one for uuid - " + e.id
}

// addressInUseError is AddressAlreadyInUseError
// (crates/api-db/src/machine_interface_address.rs:44).
type addressInUseError struct {
	address     netip.Addr
	mac         string
	segmentID   *string
	interfaceID *string
}

func (e *addressInUseError) Error() string {
	s := fmt.Sprintf("address already in use: %s by %s", e.address, e.mac)
	if e.segmentID != nil {
		s += " in network segment " + *e.segmentID
	}
	if e.interfaceID != nil {
		return s + " (interface: " + *e.interfaceID + ")"
	}
	return s + " (reserved address)"
}

// violatesConstraint is DatabaseError::violates_constraint: any Postgres
// error that names the constraint.
func violatesConstraint(err error, name string) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.ConstraintName == name
}

// coreStatus maps an error from the ported api-db functions to the gRPC
// status Core returns: `From<DatabaseError> for CarbideError` then
// `From<CarbideError> for tonic::Status` (crates/api-core/src/errors.rs:465,
// :848). Errors that already are a status pass through.
func coreStatus(err error) error {
	if err == nil {
		return nil
	}
	var (
		exhausted *resourceExhaustedError
		dup       *duplicateMACError
		none      *findOneNoResultsError
		many      *findOneManyResultsError
		inUse     *addressInUseError
	)
	switch {
	case errors.Is(err, errTryAgain):
		return internalf("%s", errTryAgain)
	case errors.Is(err, errOnePrimaryInterface), errors.Is(err, errMaxOneAssociation):
		return status.Error(codes.Internal, err.Error())
	case errors.As(err, &exhausted):
		return status.Error(codes.ResourceExhausted, exhausted.msg)
	case errors.As(err, &dup):
		return status.Error(codes.Internal, dup.Error())
	case errors.As(err, &none):
		return status.Error(codes.Internal, none.Error())
	case errors.As(err, &many):
		return status.Error(codes.Internal, many.Error())
	case errors.As(err, &inUse):
		return status.Error(codes.FailedPrecondition, inUse.Error())
	}
	return dbErr(err)
}

func unimplemented(format string, a ...any) error {
	return status.Error(codes.Unimplemented, fmt.Sprintf(format, a...))
}

// --- queries run on a transaction or on the pool -----------------------------

type querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// --- savepoints (sqlx nested transactions) -----------------------------------

// sqlx names the savepoint of a transaction nested one level under BEGIN
// `_sqlx_savepoint_1`. None of the ported paths nest deeper.
const (
	savepointBegin    = "SAVEPOINT _sqlx_savepoint_1"
	savepointRelease  = "RELEASE SAVEPOINT _sqlx_savepoint_1"
	savepointRollback = "ROLLBACK TO SAVEPOINT _sqlx_savepoint_1"
)

func execOnly(ctx context.Context, tx *sql.Tx, query string) error {
	_, err := tx.ExecContext(ctx, query)
	return err
}

// --- network segments (crates/api-db/src/network_segment.rs) -----------------

type netPrefix struct {
	ID          string
	SegmentID   string
	Prefix      netip.Prefix
	Gateway     *netip.Addr
	LinkAddress *netip.Addr // dhcpv6_link_address
	NumReserved int32
	SviIP       *netip.Addr
}

type netSegment struct {
	ID                 string
	Name               string
	SubdomainID        *string
	MTU                int32
	SegType            string // network_segment_type_t: tenant, admin, underlay, host_inband
	AllocationStrategy string // dynamic, reserved
	Prefixes           []netPrefix
}

// segTypeLabel is `Display for NetworkSegmentType`, which prints underlay as
// "tor".
func segTypeLabel(dbName string) string {
	if dbName == "underlay" {
		return "tor"
	}
	return dbName
}

func (s *netSegment) hasLinkAddress(a netip.Addr) bool {
	for _, p := range s.Prefixes {
		if p.LinkAddress != nil && *p.LinkAddress == a {
			return true
		}
	}
	return false
}

// segmentSnapshotSQL is network_segment_snapshot_query!() (:70).
const segmentSnapshotSQL = `
     SELECT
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
`

// segmentsForRelaySQL is for_relay_all (:328).
const segmentsForRelaySQL = segmentSnapshotSQL + `
                WHERE EXISTS (
                    SELECT 1
                    FROM network_prefixes
                    WHERE network_prefixes.segment_id = ns.id
                    AND (
                        -- Relay candidates match either normal prefix containment...
                        EXISTS (
                            SELECT 1 FROM unnest($1::inet[]) AS ip
                            WHERE ip <<= network_prefixes.prefix
                        )
                        -- ...or exact DHCPv6 link-address metadata.
                        OR network_prefixes.dhcpv6_link_address = ANY($1::inet[])
                    )
                )
                -- Exact DHCPv6 link-address matches sort first so callers see
                -- the authoritative segment before prefix fallback candidates.
                ORDER BY EXISTS (
                    SELECT 1
                    FROM network_prefixes
                    WHERE network_prefixes.segment_id = ns.id
                    AND network_prefixes.dhcpv6_link_address = ANY($1::inet[])
                ) DESC,
                ns.id`

// segmentForPrefixContainingSQL is for_prefix_containing_address (:245).
const segmentForPrefixContainingSQL = segmentSnapshotSQL + `
                WHERE EXISTS (
                    SELECT 1
                    FROM network_prefixes
                    WHERE network_prefixes.segment_id = ns.id
                    -- Static address ownership uses managed prefix containment only.
                    AND $1::inet <<= network_prefixes.prefix
                )
                ORDER BY ns.id`

const staticAssignmentsSegmentName = "static-assignments"

type prefixJSON struct {
	ID          string  `json:"id"`
	SegmentID   string  `json:"segment_id"`
	Prefix      string  `json:"prefix"`
	Gateway     *string `json:"gateway"`
	LinkAddress *string `json:"dhcpv6_link_address"`
	NumReserved int32   `json:"num_reserved"`
	SviIP       *string `json:"svi_ip"`
}

func optIP(s *string) (*netip.Addr, error) {
	if s == nil {
		return nil, nil
	}
	a, err := dbIP(*s)
	if err != nil {
		return nil, err
	}
	return &a, nil
}

func scanSegments(rows *sql.Rows, err error) ([]netSegment, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []netSegment
	for rows.Next() {
		var (
			s                             netSegment
			subdomain                     sql.NullString
			prefixes                      string
			vpc, version, state, stateVer any
			outcome, vlan, vni, stretch   any
			slaac, created, updated, del  any
		)
		if err := rows.Scan(&s.ID, &s.Name, &subdomain, &vpc, &s.MTU, &version, &state, &stateVer, &outcome,
			&vlan, &vni, &s.SegType, &stretch, &s.AllocationStrategy, &slaac, &created, &updated, &del,
			&prefixes); err != nil {
			return nil, err
		}
		s.SubdomainID = strPtr(subdomain)
		var list []*prefixJSON
		if err := json.Unmarshal([]byte(prefixes), &list); err != nil {
			return nil, err
		}
		for _, j := range list {
			if j == nil {
				continue
			}
			p := netPrefix{ID: j.ID, SegmentID: j.SegmentID, NumReserved: j.NumReserved}
			if p.Prefix, err = netip.ParsePrefix(j.Prefix); err != nil {
				return nil, fmt.Errorf("network prefix %q from database: %w", j.Prefix, err)
			}
			if p.Gateway, err = optIP(j.Gateway); err != nil {
				return nil, err
			}
			if p.LinkAddress, err = optIP(j.LinkAddress); err != nil {
				return nil, err
			}
			if p.SviIP, err = optIP(j.SviIP); err != nil {
				return nil, err
			}
			s.Prefixes = append(s.Prefixes, p)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// segmentsForRelays is for_relay_all.
func segmentsForRelays(ctx context.Context, q querier, relays []netip.Addr) ([]netSegment, error) {
	return scanSegments(q.QueryContext(ctx, segmentsForRelaySQL, relays))
}

// segmentForRelay is for_relay (:212).
func segmentForRelay(ctx context.Context, q querier, relay netip.Addr) (*netSegment, error) {
	segs, err := segmentsForRelays(ctx, q, []netip.Addr{relay})
	if err != nil {
		return nil, err
	}
	switch len(segs) {
	case 0:
		return nil, nil
	case 1:
		return &segs[0], nil
	}
	for i := range segs {
		if segs[i].hasLinkAddress(relay) {
			return &segs[i], nil
		}
	}
	return nil, internalf("Multiple network segments defined for relay address %s", relay)
}

// segmentByID is network_segment::find_by(IdColumn).
func segmentByID(ctx context.Context, q querier, id string) (*netSegment, error) {
	segs, err := scanSegments(q.QueryContext(ctx, segmentSnapshotSQL+" WHERE id=$1", id))
	if err != nil || len(segs) == 0 {
		return nil, err
	}
	return &segs[len(segs)-1], nil
}

// staticAssignmentsSegment is network_segment::static_assignments (:1278). A
// missing row is (nil, nil); Core reports it as sqlx RowNotFound, which
// callers either tolerate (`is_not_found`) or surface as a database error.
func staticAssignmentsSegment(ctx context.Context, q querier) (*netSegment, error) {
	segs, err := scanSegments(q.QueryContext(ctx, segmentSnapshotSQL+" WHERE name = $1", staticAssignmentsSegmentName))
	if err != nil || len(segs) == 0 {
		return nil, err
	}
	return &segs[0], nil
}

// errRowNotFound stands for sqlx::Error::RowNotFound, which Core maps to
// "internal database error".
var errRowNotFound = errors.New("no rows returned by a query that expected to return at least one row")

// segmentForPrefixContaining is for_prefix_containing_address (:245).
func segmentForPrefixContaining(ctx context.Context, q querier, address netip.Addr) (*netSegment, error) {
	segs, err := scanSegments(q.QueryContext(ctx, segmentForPrefixContainingSQL, address))
	if err != nil {
		return nil, err
	}
	switch len(segs) {
	case 0:
		return nil, nil
	case 1:
		return &segs[0], nil
	}
	return nil, internalf("Multiple network segments contain address %s", address)
}

// segmentForStaticAddress is for_static_address (:314).
func segmentForStaticAddress(ctx context.Context, q querier, address netip.Addr) (*netSegment, error) {
	seg, err := segmentForPrefixContaining(ctx, q, address)
	if err != nil || seg != nil {
		return seg, err
	}
	seg, err = staticAssignmentsSegment(ctx, q)
	if err != nil {
		return nil, err
	}
	if seg == nil {
		return nil, errRowNotFound
	}
	return seg, nil
}

// segmentForManagedStaticAddress is for_managed_static_address (:281).
// guard is a network_segment_type_t value or "".
func segmentForManagedStaticAddress(ctx context.Context, q querier, address netip.Addr, guard string) (*netSegment, error) {
	seg, err := segmentForPrefixContaining(ctx, q, address)
	if err != nil {
		return nil, err
	}
	if seg == nil {
		if guard != "" {
			return nil, invalidArg("fixed IP %s is not within a configured %s network segment", address, segTypeLabel(guard))
		}
		return nil, invalidArg("fixed IP %s is not within a configured network segment", address)
	}
	if guard != "" && seg.SegType != guard {
		return nil, invalidArg("fixed IP %s belongs to %s network segment %s, not the expected %s segment type",
			address, segTypeLabel(seg.SegType), seg.Name, segTypeLabel(guard))
	}
	return seg, nil
}

// --- segment advisory locks (crates/api-db/src/machine_interface.rs:2608) ----

func sortedUnique(ids []string) []string {
	out := append([]string(nil), ids...)
	sort.Strings(out)
	n := 0
	for i, id := range out {
		if i == 0 || id != out[i-1] {
			out[n] = id
			n++
		}
	}
	return out[:n]
}

// lockSegments is lock_network_segments_shared / _exclusive. Segment ids are
// lowercase hyphenated uuids, whose string order is the uuid byte order Rust
// sorts by.
func lockSegments(ctx context.Context, tx *sql.Tx, ids []string, shared bool) error {
	query := "SELECT pg_advisory_xact_lock(hashtextextended($1::text, 0))"
	if shared {
		query = "SELECT pg_advisory_xact_lock_shared(hashtextextended($1::text, 0))"
	}
	for _, id := range sortedUnique(ids) {
		if _, err := tx.ExecContext(ctx, query, "network_segment."+id); err != nil {
			return err
		}
	}
	return nil
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// --- machine interfaces (crates/api-db/src/machine_interface.rs) -------------

// ifaceSnap is MachineInterfaceSnapshot, less the fields no ported path reads.
type ifaceSnap struct {
	ID              string
	AttachedDpuID   *string
	MachineID       *string
	SegmentID       string
	DomainID        *string
	Hostname        string
	InterfaceType   string // Data, Bmc
	MAC             mac
	BootInterfaceID *string
	Primary         bool
	PowerShelfID    *string
	SwitchID        *string
	AssociationType string // None, Machine, PowerShelf, Switch
	Addresses       []netip.Addr
	SegType         string
}

// unassociated is interface_is_unassociated (:1306).
func (i *ifaceSnap) unassociated() bool {
	return i.AssociationType == "None" && i.MachineID == nil && i.AttachedDpuID == nil &&
		i.SwitchID == nil && i.PowerShelfID == nil
}

// interfaceSnapshotSQL is machine_interface_snapshot_query!() (:187).
const interfaceSnapshotSQL = `
    SELECT
        mi.id, mi.attached_dpu_machine_id, mi.machine_id, mi.segment_id,
        mi.domain_id, mi.hostname, mi.interface_type, mi.mac_address, mi.boot_interface_id,
        mi.primary_interface, mi.created, mi.last_dhcp, mi.power_shelf_id, mi.switch_id,
        mi.association_type,
        COALESCE(addresses_agg.json, '[]'::json) AS addresses,
        COALESCE(vendors_agg.json, '[]'::json) AS vendors,
        ns.network_segment_type
    FROM machine_interfaces mi
    JOIN network_segments ns ON ns.id = mi.segment_id
    LEFT JOIN LATERAL (
        SELECT a.interface_id,
            json_agg(a.address) AS json
        FROM machine_interface_addresses a
        WHERE a.interface_id = mi.id
        GROUP BY a.interface_id
    ) AS addresses_agg ON true
    LEFT JOIN LATERAL (
        SELECT d.machine_interface_id,
            json_agg(d.vendor_string) AS json
        FROM dhcp_entries d
        WHERE d.machine_interface_id = mi.id
        GROUP BY d.machine_interface_id
    ) AS vendors_agg ON true`

// interfaceByIPSQL is find_by_ip (:740).
const interfaceByIPSQL = interfaceSnapshotSQL + ` INNER JOIN machine_interface_addresses mia on mia.interface_id=mi.id
        WHERE mia.address = $1::inet`

func scanInterfaces(rows *sql.Rows, err error) ([]ifaceSnap, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ifaceSnap
	for rows.Next() {
		var (
			i                                       ifaceSnap
			dpu, machine, domain, boot, shelf, sw   sql.NullString
			macText, addresses                      string
			created, lastDhcp, vendors              any
			association, interfaceType, segmentType sql.NullString
		)
		if err := rows.Scan(&i.ID, &dpu, &machine, &i.SegmentID, &domain, &i.Hostname, &interfaceType, &macText,
			&boot, &i.Primary, &created, &lastDhcp, &shelf, &sw, &association, &addresses, &vendors,
			&segmentType); err != nil {
			return nil, err
		}
		i.AttachedDpuID, i.MachineID, i.DomainID = strPtr(dpu), strPtr(machine), strPtr(domain)
		i.BootInterfaceID, i.PowerShelfID, i.SwitchID = strPtr(boot), strPtr(shelf), strPtr(sw)
		i.InterfaceType, i.AssociationType, i.SegType = interfaceType.String, association.String, segmentType.String
		if i.MAC, err = mustMAC(macText); err != nil {
			return nil, err
		}
		var list []string
		if err := json.Unmarshal([]byte(addresses), &list); err != nil {
			return nil, err
		}
		for _, s := range list {
			a, err := dbIP(s)
			if err != nil {
				return nil, err
			}
			i.Addresses = append(i.Addresses, a)
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

// interfacesByMAC is machine_interface::find_by_mac_address (:526).
func interfacesByMAC(ctx context.Context, q querier, m mac) ([]ifaceSnap, error) {
	return scanInterfaces(q.QueryContext(ctx, interfaceSnapshotSQL+" WHERE mi.mac_address=$1", m.hw()))
}

// interfacesByID is machine_interface::find_by(IdColumn).
func interfacesByID(ctx context.Context, q querier, id string) ([]ifaceSnap, error) {
	return scanInterfaces(q.QueryContext(ctx, interfaceSnapshotSQL+" WHERE mi.id=$1", id))
}

// interfaceFindOne is machine_interface::find_one (:899).
func interfaceFindOne(ctx context.Context, q querier, id string) (*ifaceSnap, error) {
	list, err := interfacesByID(ctx, q, id)
	if err != nil {
		return nil, err
	}
	switch len(list) {
	case 0:
		return nil, &findOneNoResultsError{id}
	case 1:
		return &list[0], nil
	}
	return nil, &findOneManyResultsError{id}
}

// interfaceByIP is machine_interface::find_by_ip (:740): the first row, if any.
func interfaceByIP(ctx context.Context, q querier, ip netip.Addr) (*ifaceSnap, error) {
	list, err := scanInterfaces(q.QueryContext(ctx, interfaceByIPSQL, ip))
	if err != nil || len(list) == 0 {
		return nil, err
	}
	return &list[0], nil
}

// lockForAddressAssignment is lock_for_address_assignment (:921). It returns
// the interface's current segment.
func lockForAddressAssignment(ctx context.Context, tx *sql.Tx, interfaceID string) (string, error) {
	var segmentID string
	err := tx.QueryRowContext(ctx, "SELECT segment_id FROM machine_interfaces WHERE id = $1 FOR UPDATE", interfaceID).Scan(&segmentID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", &findOneNoResultsError{interfaceID}
	}
	return segmentID, err
}

// canApplyExpectedAllocation is can_apply_expected_allocation (:223).
//
// One deviation from Core's text: `CASE $2 WHEN 4` is written
// `CASE $2::int4 WHEN 4`. sqlx declares $2 as int4 when it prepares the
// statement. database/sql with pgx cannot declare parameter types, and
// Postgres then resolves the untyped CASE operand to text and rejects the
// statement ("operator does not exist: text = integer"). The cast declares
// the same type in the statement instead.
func canApplyExpectedAllocation(ctx context.Context, q querier, interfaceID string, family int32) (bool, error) {
	var ok bool
	err := q.QueryRowContext(ctx, `SELECT NOT CASE $2::int4 WHEN 4 THEN mi.ipv4_allocation_removed
                ELSE mi.ipv6_allocation_removed END
            AND NOT EXISTS (
                SELECT 1 FROM machine_interface_addresses mia
                WHERE mia.interface_id = mi.id AND family(mia.address) = $2
                    AND mia.allocation_type IN ('dhcp', 'static')
            )
        FROM machine_interfaces mi WHERE mi.id = $1`, interfaceID, family).Scan(&ok)
	if errors.Is(err, sql.ErrNoRows) {
		return false, errRowNotFound
	}
	return ok, err
}

// addrFamily is IpAddressFamily::pg_family.
func addrFamily(a netip.Addr) int32 {
	if a.Is4() {
		return 4
	}
	return 6
}

func joinIDs(segs []netSegment) string {
	ids := make([]string, len(segs))
	for i := range segs {
		ids[i] = segs[i].ID
	}
	return strings.Join(ids, ", ")
}

func joinAddrs(addrs []netip.Addr) string {
	parts := make([]string, len(addrs))
	for i, a := range addrs {
		parts[i] = a.String()
	}
	return strings.Join(parts, ", ")
}

// --- ExpectedInterface helpers (crates/api-model/src/expected_machine.rs) ----

// interfaceType is ExpectedInterfaceRole::interface_type (:263).
func (i expIface) interfaceType() string {
	if i.Role == roleDpuBmc || i.Role == roleHostBmc {
		return "Bmc"
	}
	return "Data"
}

// primaryOverride is ExpectedInterfaceRole::primary_interface_override (:276).
func (i expIface) primaryOverride() *bool {
	var v bool
	switch i.Role {
	case roleHost:
		return nil
	case roleDpuOs:
		v = true
	}
	return &v
}

// segmentTypeGuard is segment_type_guard (:622), as a network_segment_type_t
// value or "".
func (i expIface) segmentTypeGuard() string {
	if i.SegType == nil || (i.Role == roleHost && i.Alloc == allocNone) {
		return ""
	}
	return segTypeJSON[*i.SegType]
}

// resolvedSegmentType is resolved_network_segment_type (:633).
func (i expIface) resolvedSegmentType() string {
	if i.SegType != nil {
		return segTypeJSON[*i.SegType]
	}
	if i.NicType == nil {
		return ""
	}
	switch strings.ToLower(*i.NicType) {
	case "bf3", "dpu", "onboard":
		return "admin"
	case "bmc", "oob":
		return "underlay"
	}
	return ""
}

// allowsStaticAssignmentsFallback is allows_static_assignments_fallback (:609).
func (i expIface) allowsStaticAssignmentsFallback() bool {
	return i.Alloc == allocNone && (i.Role == roleHost || (i.Role == roleHostBmc && i.SegType == nil))
}

// fixedReservationIP is fixed_reservation_ip (:586). The error is the bare
// message.
func (i expIface) fixedReservationIP() (netip.Addr, error) {
	if err := i.validateIPAllocation(); err != nil {
		return netip.Addr{}, err
	}
	if i.resolved() != allocFixed {
		return netip.Addr{}, errors.New("expected interface does not use fixed IP allocation")
	}
	if i.FixedIP == nil {
		return netip.Addr{}, errors.New("ip_allocation=fixed requires fixed_ip")
	}
	return *i.FixedIP, nil
}

// interfaceForInitialAllocation is interface_for_initial_allocation (:742).
func (d *emData) interfaceForInitialAllocation(m mac, family int32) *expIface {
	if m == d.BmcMAC {
		hb := d.effectiveHostBmc()
		return &hb
	}
	var matching []expIface
	for _, n := range d.Ifaces {
		if n.Role != roleDpuLoopback && n.MAC != nil && *n.MAC == m {
			matching = append(matching, n)
		}
	}
	for k := range matching {
		if matching[k].FixedIP != nil && addrFamily(*matching[k].FixedIP) == family {
			return &matching[k]
		}
	}
	for k := range matching {
		if matching[k].FixedIP == nil {
			return &matching[k]
		}
	}
	if len(matching) > 0 {
		return &matching[0]
	}
	return nil
}

// declaredPrimaryMAC is declared_primary_mac (:1105).
func (d *emData) declaredPrimaryMAC() *mac {
	for _, n := range d.Ifaces {
		if n.Role == roleHost && n.Primary != nil && *n.Primary {
			return n.MAC
		}
	}
	return nil
}
