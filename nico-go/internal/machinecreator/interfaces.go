package machinecreator

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"sort"
	"strings"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// The machine_interface, network_segment and host_naming functions machine
// creation calls (crates/api-db/src/machine_interface.rs and friends).
//
// The declarations between the two "from internal/core" markers are copies
// of the unexported ports in internal/core (dhcp_model.go, dhcp_alloc.go,
// dhcp_iface.go), which this package may not import for them and tests
// cannot reach. They carry Core's SQL unchanged. The only edits are the
// transaction type (Querier in place of *sql.Tx), the MAC type, the error
// types of this package, and the Server receiver replaced by parameters. The
// integrator should export the originals and delete these copies.

func strPtr(s sql.NullString) *string {
	if !s.Valid {
		return nil
	}
	return &s.String
}

func nullable(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func failedPreconditionf(format string, a ...any) error {
	return &FailedPreconditionError{fmt.Sprintf(format, a...)}
}

// ==== from internal/core: begin ====

// ---- from core/dhcp_model.go ----

// sqlx names the savepoint of a transaction nested one level under BEGIN
// `_sqlx_savepoint_1`. None of the ported paths nest deeper.
const (
	savepointBegin    = "SAVEPOINT _sqlx_savepoint_1"
	savepointRelease  = "RELEASE SAVEPOINT _sqlx_savepoint_1"
	savepointRollback = "ROLLBACK TO SAVEPOINT _sqlx_savepoint_1"
)

func execOnly(ctx context.Context, tx Querier, query string) error {
	_, err := tx.ExecContext(ctx, query)
	return err
}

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
	a, err := nettype.DBIP(*s)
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

// staticAssignmentsSegment is network_segment::static_assignments (:1278). A
// missing row is (nil, nil); Core reports it as sqlx RowNotFound, which
// callers either tolerate (`is_not_found`) or surface as a database error.
func staticAssignmentsSegment(ctx context.Context, q Querier) (*netSegment, error) {
	segs, err := scanSegments(q.QueryContext(ctx, segmentSnapshotSQL+" WHERE name = $1", staticAssignmentsSegmentName))
	if err != nil || len(segs) == 0 {
		return nil, err
	}
	return &segs[0], nil
}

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
func lockSegments(ctx context.Context, tx Querier, ids []string, shared bool) error {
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

// ifaceSnap is MachineInterfaceSnapshot, less the fields no ported path reads.
type ifaceSnap struct {
	ID              string
	AttachedDpuID   *string
	MachineID       *string
	SegmentID       string
	DomainID        *string
	Hostname        string
	InterfaceType   string // Data, Bmc
	MAC             nettype.MAC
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
		if i.MAC, err = nettype.ParseMAC(macText); err != nil {
			return nil, err
		}
		var list []string
		if err := json.Unmarshal([]byte(addresses), &list); err != nil {
			return nil, err
		}
		for _, s := range list {
			a, err := nettype.DBIP(s)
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
func interfacesByMAC(ctx context.Context, q Querier, m nettype.MAC) ([]ifaceSnap, error) {
	return scanInterfaces(q.QueryContext(ctx, interfaceSnapshotSQL+" WHERE mi.mac_address=$1", m.HW()))
}

// interfacesByID is machine_interface::find_by(IdColumn).
func interfacesByID(ctx context.Context, q Querier, id string) ([]ifaceSnap, error) {
	return scanInterfaces(q.QueryContext(ctx, interfaceSnapshotSQL+" WHERE mi.id=$1", id))
}

// interfaceFindOne is machine_interface::find_one (:899).
func interfaceFindOne(ctx context.Context, q Querier, id string) (*ifaceSnap, error) {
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
func interfaceByIP(ctx context.Context, q Querier, ip netip.Addr) (*ifaceSnap, error) {
	list, err := scanInterfaces(q.QueryContext(ctx, interfaceByIPSQL, ip))
	if err != nil || len(list) == 0 {
		return nil, err
	}
	return &list[0], nil
}

// lockForAddressAssignment is lock_for_address_assignment (:921). It returns
// the interface's current segment.
func lockForAddressAssignment(ctx context.Context, tx Querier, interfaceID string) (string, error) {
	var segmentID string
	err := tx.QueryRowContext(ctx, "SELECT segment_id FROM machine_interfaces WHERE id = $1 FOR UPDATE", interfaceID).Scan(&segmentID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", &findOneNoResultsError{interfaceID}
	}
	return segmentID, err
}

// addrFamily is IpAddressFamily::pg_family.
func addrFamily(a netip.Addr) int32 {
	if a.Is4() {
		return 4
	}
	return 6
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

// ---- from core/dhcp_alloc.go ----

const (
	hostAllocationMaxAttempts = 128 // HOST_ALLOCATION_MAX_ATTEMPTS
	hostCandidateMaxScans     = 128 // HOST_CANDIDATE_MAX_SCANS
	hostCandidateBatchSize    = 32  // HOST_CANDIDATE_BATCH_SIZE
)

// hostnameFor is host_naming::hostname_for under the IpAddress strategy, the
// default: the IPv4 address (else the first address) with dashes, or the
// dormant `noip-<MAC>` placeholder. The other strategies are not ported.
func hostnameFor(m nettype.MAC, addresses []netip.Addr) (string, error) {
	var preferred *netip.Addr
	for i := range addresses {
		if addresses[i].Is4() {
			preferred = &addresses[i]
			break
		}
	}
	if preferred == nil && len(addresses) > 0 {
		preferred = &addresses[0]
	}
	if preferred == nil {
		return fmt.Sprintf("noip-%02X-%02X-%02X-%02X-%02X-%02X", m[0], m[1], m[2], m[3], m[4], m[5]), nil
	}
	if preferred.Is4() {
		b := preferred.As4()
		return fmt.Sprintf("%d-%d-%d-%d", b[0], b[1], b[2], b[3]), nil
	}
	b := preferred.As16()
	groups := make([]string, 8)
	for i := range groups {
		groups[i] = fmt.Sprintf("%02x%02x", b[2*i], b[2*i+1])
	}
	return strings.Join(groups, "-"), nil
}

// lockLiveDomainForReference is dns::domain::lock_live_for_reference.
func lockLiveDomainForReference(ctx context.Context, tx Querier, domainID string) error {
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(
                          hashtextextended('domains:id:' || $1::text, 0)
                      )`, domainID); err != nil {
		return err
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM domains WHERE id = $1 AND deleted IS NULL)", domainID).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return &NotFoundError{Kind: "domain", ID: domainID}
	}
	return nil
}

// hostCandidates is HostAddressCandidates for an IPv4 prefix. Addresses are
// held as numbers, which never leave the u32 range inside `rangeOK`.
type hostCandidates struct {
	prefix *netPrefix
	first  uint64
	last   uint64
}

func v4Number(a netip.Addr) uint64 {
	b := a.As4()
	return uint64(b[0])<<24 | uint64(b[1])<<16 | uint64(b[2])<<8 | uint64(b[3])
}

func v4Address(n uint64) netip.Addr {
	return netip.AddrFrom4([4]byte{byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)})
}

// newHostCandidates is HostAddressCandidates::new.
func newHostCandidates(p *netPrefix) (*hostCandidates, error) {
	if !p.Prefix.Addr().Is4() {
		return nil, &UnportedError{fmt.Sprintf("host address allocation from IPv6 prefix %s (IpAllocator over an IPv6 prefix)", p.Prefix)}
	}
	// IPv4 reserves the second address when no gateway is configured, and
	// always excludes the final address, including /31 and /32.
	reserved := int64(2)
	if p.Gateway != nil {
		reserved = 1
	}
	if int64(p.NumReserved) > reserved {
		reserved = int64(p.NumReserved)
	}
	network := v4Number(p.Prefix.Masked().Addr())
	broadcast := network | (uint64(1)<<(32-p.Prefix.Bits()) - 1)
	last := broadcast
	if last > 0 {
		last--
	}
	return &hostCandidates{prefix: p, first: network + uint64(reserved), last: last}, nil
}

// rangeOK is HostAddressCandidates::range.
func (c *hostCandidates) rangeOK() (netip.Addr, netip.Addr, bool) {
	if c.first > c.last {
		return netip.Addr{}, netip.Addr{}, false
	}
	return v4Address(c.first), v4Address(c.last), true
}

// leadingGapThreshold is HostAddressCandidates::leading_gap_threshold.
func (c *hostCandidates) leadingGapThreshold(limit int) any {
	threshold := c.first + uint64(limit) + 2
	if threshold <= c.last {
		return v4Address(threshold)
	}
	return nil
}

type occupiedAddress struct {
	address netip.Addr
	next    *netip.Addr
}

// selectCandidates is HostAddressCandidates::select.
func (c *hostCandidates) selectCandidates(occupied []occupiedAddress, limit int) []netip.Addr {
	var candidates []netip.Addr
	extend := func(next uint64, before *uint64) {
		for ; ; next++ {
			if next > c.last || (before != nil && next >= *before) || len(candidates) == limit {
				return
			}
			address := v4Address(next)
			if (c.prefix.Gateway == nil || *c.prefix.Gateway != address) &&
				(c.prefix.SviIP == nil || *c.prefix.SviIP != address) {
				candidates = append(candidates, address)
			}
		}
	}
	var before *uint64
	if len(occupied) > 0 {
		n := v4Number(occupied[0].address)
		before = &n
	}
	extend(c.first, before)
	for _, row := range occupied {
		var before *uint64
		if row.next != nil {
			n := v4Number(*row.next)
			before = &n
		}
		extend(v4Number(row.address)+1, before)
	}
	return candidates
}

// occupiedGapsSQL is the query of allocate_next_ip_with_retry (:2523).
const occupiedGapsSQL = `SELECT address, next_address FROM (
                    SELECT address,
                        lead(address) OVER (ORDER BY address) AS next_address,
                        row_number() OVER (ORDER BY address) AS position
                    FROM machine_interface_addresses
                    WHERE address BETWEEN $1::inet AND $2::inet
                ) AS occupied
                WHERE position = 1 OR next_address IS NULL
                    OR CASE WHEN address < $2::inet
                        THEN address + 1 < next_address ELSE false END
                ORDER BY address
                LIMIT CASE WHEN (
                    SELECT address FROM machine_interface_addresses
                    WHERE address BETWEEN $1::inet AND $2::inet
                    ORDER BY address LIMIT 1
                ) >= $4::inet THEN 1 ELSE $3::bigint END`

// allocateNextIP is allocate_next_ip_with_retry (:2508).
func allocateNextIP(ctx context.Context, tx Querier, segment *netSegment, prefix *netPrefix) (netip.Addr, error) {
	selector, err := newHostCandidates(prefix)
	if err != nil {
		return netip.Addr{}, err
	}
	for scan := 0; scan < hostCandidateMaxScans; scan++ {
		var candidates []netip.Addr
		if first, last, ok := selector.rangeOK(); ok {
			occupied, err := queryOccupied(ctx, tx, first, last, selector.leadingGapThreshold(hostCandidateBatchSize))
			if err != nil {
				return netip.Addr{}, err
			}
			candidates = selector.selectCandidates(occupied, hostCandidateBatchSize)
		}
		if len(candidates) == 0 {
			if scan > 0 {
				return netip.Addr{}, ErrTryAgain
			}
			return netip.Addr{}, &ResourceExhaustedError{fmt.Sprintf("No IP addresses left in prefix %s", prefix.Prefix)}
		}
		// Try to lock an IP (in case multiple allocation requests are happening at once)
		for _, candidate := range candidates {
			var locked bool
			// try_lock_ip_candidate (:2581)
			if err := tx.QueryRowContext(ctx, "SELECT pg_try_advisory_xact_lock(hashtextextended($1::text, 0))",
				fmt.Sprintf("%s:%s", segment.ID, candidate)).Scan(&locked); err != nil {
				return netip.Addr{}, err
			}
			if locked {
				return candidate, nil
			}
		}
		// advance_past
		selector.first = v4Number(candidates[len(candidates)-1]) + 1
	}
	return netip.Addr{}, ErrTryAgain
}

func queryOccupied(ctx context.Context, tx Querier, first, last netip.Addr, threshold any) ([]occupiedAddress, error) {
	rows, err := tx.QueryContext(ctx, occupiedGapsSQL, first, last, int64(hostCandidateBatchSize+3), threshold)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []occupiedAddress
	for rows.Next() {
		var (
			address string
			next    sql.NullString
			row     occupiedAddress
		)
		if err := rows.Scan(&address, &next); err != nil {
			return nil, err
		}
		if row.address, err = nettype.DBIP(address); err != nil {
			return nil, err
		}
		if next.Valid {
			n, err := nettype.DBIP(next.String)
			if err != nil {
				return nil, err
			}
			row.next = &n
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

type addressWithType struct {
	Address        netip.Addr
	AllocationType string
}

// findAddressesForInterface is find_for_interface (:214).
func findAddressesForInterface(ctx context.Context, q Querier, interfaceID string) ([]addressWithType, error) {
	rows, err := q.QueryContext(ctx, "SELECT address, allocation_type FROM machine_interface_addresses WHERE interface_id = $1", interfaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []addressWithType
	for rows.Next() {
		var (
			text string
			a    addressWithType
		)
		if err := rows.Scan(&text, &a.AllocationType); err != nil {
			return nil, err
		}
		if a.Address, err = nettype.DBIP(text); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// insertAddress is machine_interface_address::insert (:309).
func insertAddress(ctx context.Context, tx Querier, interfaceID string, address netip.Addr, allocationType string) error {
	var inserted string
	err := tx.QueryRowContext(ctx, `INSERT INTO machine_interface_addresses (interface_id, address, allocation_type)
        VALUES ($1::uuid, $2::inet, $3)
        ON CONFLICT DO NOTHING
        RETURNING interface_id`, interfaceID, address, allocationType).Scan(&inserted)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	// find_address_owner (:146)
	var (
		ownerInterface, ownerMAC, ownerSegment sql.NullString
		ownerAllocation                        string
	)
	err = tx.QueryRowContext(ctx, `SELECT mia.interface_id,
                COALESCE(mi.mac_address, mia.reserved_by_mac) AS mac_address,
                mi.segment_id, mia.allocation_type
            FROM machine_interface_addresses mia
            LEFT JOIN machine_interfaces mi ON mi.id = mia.interface_id
            WHERE mia.address = $1::inet`, address).Scan(&ownerInterface, &ownerMAC, &ownerSegment, &ownerAllocation)
	if errors.Is(err, sql.ErrNoRows) {
		existing, err := findAddressesForInterface(ctx, tx, interfaceID)
		if err != nil {
			return err
		}
		for _, candidate := range existing {
			if addrFamily(candidate.Address) == addrFamily(address) {
				return failedPreconditionf("interface %s already has address %s in the same family as %s",
					interfaceID, candidate.Address, address)
			}
		}
		return internalf("address %s could not be assigned to interface %s, and no conflicting assignment was found", address, interfaceID)
	}
	if err != nil {
		return err
	}
	if ownerInterface.Valid && ownerInterface.String == interfaceID && ownerAllocation == allocationType {
		return nil
	}
	owner, err := nettype.ParseMAC(ownerMAC.String)
	if err != nil {
		return err
	}
	return &addressInUseError{address: address, mac: owner.String(), segmentID: strPtr(ownerSegment), interfaceID: strPtr(ownerInterface)}
}

const (
	violationDuplicateMAC      = "machine_interfaces_segment_id_mac_address_key"
	violationOnePrimary        = "one_primary_interface_per_machine"
	violationMaxOneAssociation = "chk_max_one_association"
	violationFqdn              = "fqdn_must_be_unique"
)

// insertMachineInterface is insert_machine_interface (:2925).
func insertMachineInterface(ctx context.Context, tx Querier, segmentID string, m nettype.MAC, hostname string, domainID *string, primary bool, interfaceType string) (string, error) {
	if domainID != nil {
		if err := lockLiveDomainForReference(ctx, tx, *domainID); err != nil {
			return "", err
		}
	}
	var id string
	err := tx.QueryRowContext(ctx, `INSERT INTO machine_interfaces
        (segment_id, mac_address, hostname, domain_id, primary_interface, interface_type)
        VALUES
        ($1::uuid, $2::macaddr, $3::varchar, $4::uuid, $5::bool, $6::interface_type) RETURNING id`,
		segmentID, m.HW(), hostname, nullable(domainID), primary, interfaceType).Scan(&id)
	switch {
	case err == nil:
		return id, nil
	case violatesConstraint(err, violationDuplicateMAC):
		return "", &DuplicateMacError{m.String()}
	case violatesConstraint(err, violationOnePrimary):
		return "", ErrOnePrimaryInterface
	}
	return "", err
}

func joinPrefixes(prefixes []netPrefix) string {
	parts := make([]string, len(prefixes))
	for i := range prefixes {
		parts[i] = prefixes[i].Prefix.String()
	}
	return strings.Join(parts, ", ")
}

// createInner is create_inner (:2445).
func createInner(ctx context.Context, tx Querier, segment *netSegment, m nettype.MAC, domainID *string, primary bool,
	addresses []netip.Addr, allocationType, interfaceType string) (string, error) {
	if len(addresses) == 0 {
		return "", &ResourceExhaustedError{fmt.Sprintf("No IP addresses left in network segment (prefixes: %s)", joinPrefixes(segment.Prefixes))}
	}
	hostname, err := hostnameFor(m, addresses)
	if err != nil {
		return "", err
	}
	id, err := insertMachineInterface(ctx, tx, segment.ID, m, hostname, domainID, primary, interfaceType)
	if err != nil {
		return "", err
	}
	for _, address := range addresses {
		if err := insertAddress(ctx, tx, id, address, allocationType); err != nil {
			return "", err
		}
	}
	return id, nil
}

// takeRetainedBootInterface is retained_boot_interface::take_by_mac (:130).
func takeRetainedBootInterface(ctx context.Context, tx Querier, m nettype.MAC, retainedWindow *time.Duration) (*string, error) {
	var window any
	if retainedWindow != nil {
		window = int64(retainedWindow.Seconds())
	}
	var (
		bootInterfaceID string
		applicable      bool
	)
	err := tx.QueryRowContext(ctx, "DELETE FROM retained_boot_interfaces WHERE mac_address = $1 "+
		"RETURNING boot_interface_id, "+
		"($2::bigint IS NULL OR recorded_at > NOW() - ($2::bigint * INTERVAL '1 second')) AS applicable",
		m.HW(), window).Scan(&bootInterfaceID, &applicable)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !applicable {
		return nil, nil
	}
	return &bootInterfaceID, nil
}

// setBootInterfaceID is machine_interface::set_boot_interface_id (:395).
func setBootInterfaceID(ctx context.Context, tx Querier, m nettype.MAC, bootInterfaceID string) error {
	_, err := tx.ExecContext(ctx, "UPDATE machine_interfaces SET boot_interface_id=$1 "+
		"WHERE mac_address=$2 AND boot_interface_id IS DISTINCT FROM $1", bootInterfaceID, m.HW())
	return err
}

// restoreRetainedBootInterface is restore_retained_boot_interface (:2169).
func restoreRetainedBootInterface(ctx context.Context, tx Querier, snapshot *ifaceSnap, retainedWindow *time.Duration) (*ifaceSnap, error) {
	if snapshot.BootInterfaceID != nil {
		return snapshot, nil
	}
	bootInterfaceID, err := takeRetainedBootInterface(ctx, tx, snapshot.MAC, retainedWindow)
	if err != nil || bootInterfaceID == nil {
		return snapshot, err
	}
	if err := setBootInterfaceID(ctx, tx, snapshot.MAC, *bootInterfaceID); err != nil {
		return nil, err
	}
	snapshot.BootInterfaceID = bootInterfaceID
	return snapshot, nil
}

// segmentNeedsExclusiveLock is segment_lock_mode (:2663).
func segmentNeedsExclusiveLock(prefixes []netPrefix) bool {
	for i := range prefixes {
		if prefixes[i].Prefix.Addr().Is6() {
			return true
		}
	}
	return false
}

// createDynamic is create_dynamic (:2193).
func createDynamic(ctx context.Context, tx Querier, segments []netSegment, m nettype.MAC, primary bool, interfaceType, allocationType string) (*ifaceSnap, error) {
	encounteredContention := false
	for idx := range segments {
		segment := &segments[idx]
		lastSegment := idx == len(segments)-1
		for attempt := 0; attempt < hostAllocationMaxAttempts; attempt++ {
			if err := execOnly(ctx, tx, savepointBegin); err != nil {
				return nil, err
			}
			if err := lockSegments(ctx, tx, []string{segment.ID}, !segmentNeedsExclusiveLock(segment.Prefixes)); err != nil {
				return nil, err
			}

			// try_create_dynamic (:2359) and allocate_addresses_from_segment (:2388)
			var (
				id        string
				addresses []netip.Addr
				err       error
			)
			for p := range segment.Prefixes {
				var address netip.Addr
				if address, err = allocateNextIP(ctx, tx, segment, &segment.Prefixes[p]); err != nil {
					break
				}
				addresses = append(addresses, address)
			}
			if err == nil {
				id, err = createInner(ctx, tx, segment, m, segment.SubdomainID, primary, addresses, allocationType, interfaceType)
			}

			var (
				inUse     *addressInUseError
				exhausted *ResourceExhaustedError
			)
			tryNextSegment := false
			switch {
			case err == nil:
				if err := execOnly(ctx, tx, savepointRelease); err != nil {
					return nil, err
				}
				return interfaceFindOne(ctx, tx, id)
			case violatesConstraint(err, violationFqdn):
				// Another simultaneous create got the same FQDN, try again.
			case errors.As(err, &inUse):
				// Another writer committed an address after selection.
			case errors.Is(err, ErrTryAgain) && !lastSegment:
				encounteredContention = true
				tryNextSegment = true
			case errors.As(err, &exhausted) && !lastSegment:
				tryNextSegment = true
			case errors.As(err, &exhausted) && encounteredContention:
				if err := execOnly(ctx, tx, savepointRollback); err != nil {
					return nil, err
				}
				return nil, internalf("host address allocation can be retried after earlier lock contention; final segment `%s` (%s) is exhausted: %s",
					segment.Name, segment.ID, exhausted.Resource)
			default:
				if rollbackErr := execOnly(ctx, tx, savepointRollback); rollbackErr != nil {
					return nil, rollbackErr
				}
				return nil, err
			}
			if err := execOnly(ctx, tx, savepointRollback); err != nil {
				return nil, err
			}
			if tryNextSegment {
				break
			}
		}
	}
	list := make([]string, len(segments))
	for i := range segments {
		list[i] = fmt.Sprintf("`%s` (%s)", segments[i].Name, segments[i].ID)
	}
	return nil, internalf("ownership or hostname retries exhausted while allocating machine interface addresses from segments %s", strings.Join(list, ", "))
}

// validateDomainReferenceUpdate is validate_domain_reference_update (:4255).
func validateDomainReferenceUpdate(ctx context.Context, tx Querier, interfaceID string, domainID *string) error {
	if domainID == nil {
		return nil
	}
	var current sql.NullString
	err := tx.QueryRowContext(ctx, "SELECT domain_id FROM machine_interfaces WHERE id = $1 FOR UPDATE", interfaceID).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !current.Valid || current.String != *domainID {
		return lockLiveDomainForReference(ctx, tx, *domainID)
	}
	return nil
}

// updateSegmentID is update_segment_id (:4376).
func updateSegmentID(ctx context.Context, tx Querier, interfaceID, segmentID string, domainID *string) error {
	if err := validateDomainReferenceUpdate(ctx, tx, interfaceID, domainID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE machine_interfaces SET segment_id = $1, domain_id = $2
                 WHERE id = $3
                   AND (segment_id IS DISTINCT FROM $1 OR domain_id IS DISTINCT FROM $2)`, segmentID, nullable(domainID), interfaceID)
	return err
}

// ---- from core/dhcp_iface.go ----

// reconcileInterfaceSegmentCandidates is
// reconcile_interface_segment_candidates (:4436).
func reconcileInterfaceSegmentCandidates(ctx context.Context, tx Querier, existing *ifaceSnap, segments []netSegment) error {
	authoritative := make([]string, len(segments))
	for i := range segments {
		authoritative[i] = segments[i].ID
	}
	if contains(authoritative, existing.SegmentID) {
		return nil
	}
	static, err := staticAssignmentsSegment(ctx, tx)
	if err != nil {
		return err
	}
	onStatic := func() bool { return static != nil && existing.SegmentID == static.ID }

	if onStatic() && len(existing.Addresses) == 0 {
		if _, err := lockForAddressAssignment(ctx, tx, existing.ID); err != nil {
			return err
		}
		current, err := interfaceFindOne(ctx, tx, existing.ID)
		if err != nil {
			return err
		}
		*existing = *current
		if contains(authoritative, existing.SegmentID) {
			return nil
		}
	}

	switch {
	case onStatic() && len(existing.Addresses) == 0:
		if len(segments) != 1 {
			return internalf("cannot move interface from static-assignments with multiple candidate segments: %s", strings.Join(authoritative, ", "))
		}
		segment := &segments[0]
		if err := updateSegmentID(ctx, tx, existing.ID, segment.ID, segment.SubdomainID); err != nil {
			return err
		}
		existing.SegmentID = segment.ID
	case onStatic():
		// The static assignment takes priority; leave it as is.
	default:
		return internalf("Network segment mismatch for existing MAC address: %s stored segment: %s discovery candidates: %s",
			existing.MAC, existing.SegmentID, strings.Join(authoritative, ", "))
	}
	return nil
}

// ==== from internal/core: end ====
