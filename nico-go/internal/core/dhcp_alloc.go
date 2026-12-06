package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"
	"sort"
	"strings"
)

// Host address allocation for machine interfaces: the port of the allocator
// half of crates/api-db/src/machine_interface.rs, of
// machine_interface/host_address_candidates.rs and of
// machine_interface_address.rs. Functions return the DatabaseError variants
// of dhcp_model.go, a gRPC status, or the raw SQL error; coreStatus maps them.

const (
	hostAllocationMaxAttempts = 128 // HOST_ALLOCATION_MAX_ATTEMPTS
	hostCandidateMaxScans     = 128 // HOST_CANDIDATE_MAX_SCANS
	hostCandidateBatchSize    = 32  // HOST_CANDIDATE_BATCH_SIZE
)

// --- host naming (crates/api-db/src/host_naming/mod.rs) ----------------------

// hostnameFor is host_naming::hostname_for under the IpAddress strategy, the
// default: the IPv4 address (else the first address) with dashes, or the
// dormant `noip-<MAC>` placeholder. The other strategies are not ported.
func (s *Server) hostnameFor(m mac, addresses []netip.Addr) (string, error) {
	switch s.cfg.HostNamingStrategy {
	case "", "ip_address":
	default:
		return "", unimplemented("host naming strategy %q is not ported; only ip_address is", s.cfg.HostNamingStrategy)
	}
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

// --- domains (crates/api-db/src/dns/domain.rs:285) ---------------------------

// lockLiveDomainForReference is dns::domain::lock_live_for_reference.
func lockLiveDomainForReference(ctx context.Context, tx *sql.Tx, domainID string) error {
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
		return notFound("domain", domainID)
	}
	return nil
}

// --- candidate selection (host_address_candidates.rs) ------------------------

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
		return nil, unimplemented("host address allocation from IPv6 prefix %s is not ported", p.Prefix)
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
func allocateNextIP(ctx context.Context, tx *sql.Tx, segment *netSegment, prefix *netPrefix) (netip.Addr, error) {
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
				return netip.Addr{}, errTryAgain
			}
			return netip.Addr{}, &resourceExhaustedError{fmt.Sprintf("No IP addresses left in prefix %s", prefix.Prefix)}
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
	return netip.Addr{}, errTryAgain
}

func queryOccupied(ctx context.Context, tx *sql.Tx, first, last netip.Addr, threshold any) ([]occupiedAddress, error) {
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
		if row.address, err = dbIP(address); err != nil {
			return nil, err
		}
		if next.Valid {
			n, err := dbIP(next.String)
			if err != nil {
				return nil, err
			}
			row.next = &n
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// --- machine_interface_addresses (machine_interface_address.rs) --------------

// addressSearchResult is the part of MachineInterfaceSearchResult the ported
// paths read.
type addressSearchResult struct {
	InterfaceID    string
	SegmentID      string
	SegmentName    string
	AllocationType string
}

// findByAddress is machine_interface_address::find_by_address (:113).
func findByAddress(ctx context.Context, q querier, address netip.Addr) (*addressSearchResult, error) {
	var (
		r                                addressSearchResult
		machineID, switchID              sql.NullString
		interfaceType, macText, segmType string
	)
	err := q.QueryRowContext(ctx, `SELECT mi.id, mi.machine_id, mi.switch_id, mi.interface_type,
                mi.mac_address, mi.segment_id,
                ns.name, ns.network_segment_type, mia.allocation_type
            FROM machine_interface_addresses mia
            INNER JOIN machine_interfaces mi ON mi.id = mia.interface_id
            INNER JOIN network_segments ns ON ns.id = mi.segment_id
            WHERE mia.address = $1::inet
        `, address).Scan(&r.InterfaceID, &machineID, &switchID, &interfaceType, &macText, &r.SegmentID,
		&r.SegmentName, &segmType, &r.AllocationType)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

type addressWithType struct {
	Address        netip.Addr
	AllocationType string
}

// findAddressesForInterface is find_for_interface (:214).
func findAddressesForInterface(ctx context.Context, q querier, interfaceID string) ([]addressWithType, error) {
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
		if a.Address, err = dbIP(text); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// findAllocationTypeForFamily is find_allocation_type_for_family (:229): the
// allocation type, or "" when the interface has no address in the family.
func findAllocationTypeForFamily(ctx context.Context, q querier, interfaceID string, family int32) (string, error) {
	var allocationType string
	err := q.QueryRowContext(ctx, "SELECT allocation_type FROM machine_interface_addresses WHERE interface_id = $1 AND family(address) = $2",
		interfaceID, family).Scan(&allocationType)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return allocationType, err
}

func familyIsStateful(allocationType string) bool {
	return allocationType == "dhcp" || allocationType == "static"
}

// deleteByInterfaceFamily is delete_by_interface_family (:247).
func deleteByInterfaceFamily(ctx context.Context, tx *sql.Tx, interfaceID string, family int32, allocationType string) error {
	// lock_interface_for_deletion (:200)
	if _, err := tx.ExecContext(ctx, "SELECT id FROM machine_interfaces WHERE id = $1 FOR UPDATE", interfaceID); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, "DELETE FROM machine_interface_addresses WHERE interface_id = $1 AND family(address) = $2 AND allocation_type = $3",
		interfaceID, family, allocationType)
	if err != nil {
		return err
	}
	removed, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if removed > 0 && allocationType != "slaac" {
		// record_allocation_removal (machine_interface.rs:247)
		query := "UPDATE machine_interfaces SET ipv6_allocation_removed = TRUE WHERE id = $1 AND NOT ipv6_allocation_removed"
		if family == 4 {
			query = "UPDATE machine_interfaces SET ipv4_allocation_removed = TRUE WHERE id = $1 AND NOT ipv4_allocation_removed"
		}
		if _, err := tx.ExecContext(ctx, query, interfaceID); err != nil {
			return err
		}
	}
	return nil
}

// insertAddress is machine_interface_address::insert (:309).
func insertAddress(ctx context.Context, tx *sql.Tx, interfaceID string, address netip.Addr, allocationType string) error {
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
				return failedPrecondition("interface %s already has address %s in the same family as %s",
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
	owner, err := mustMAC(ownerMAC.String)
	if err != nil {
		return err
	}
	return &addressInUseError{address: address, mac: owner.String(), segmentID: strPtr(ownerSegment), interfaceID: strPtr(ownerInterface)}
}

// assignStatic is machine_interface_address::assign_static (:624).
func assignStatic(ctx context.Context, tx *sql.Tx, interfaceID string, address netip.Addr) error {
	if _, err := lockForAddressAssignment(ctx, tx, interfaceID); err != nil {
		return err
	}
	family := addrFamily(address)
	existing, err := findAllocationTypeForFamily(ctx, tx, interfaceID, family)
	if err != nil {
		return err
	}
	if existing != "" {
		if err := deleteByInterfaceFamily(ctx, tx, interfaceID, family, existing); err != nil {
			return err
		}
	}
	return insertAddress(ctx, tx, interfaceID, address, "static")
}

// --- interface rows (machine_interface.rs) -----------------------------------

const (
	violationDuplicateMAC      = "machine_interfaces_segment_id_mac_address_key"
	violationOnePrimary        = "one_primary_interface_per_machine"
	violationMaxOneAssociation = "chk_max_one_association"
	violationFqdn              = "fqdn_must_be_unique"
)

// insertMachineInterface is insert_machine_interface (:2925).
func insertMachineInterface(ctx context.Context, tx *sql.Tx, segmentID string, m mac, hostname string, domainID *string, primary bool, interfaceType string) (string, error) {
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
		segmentID, m.hw(), hostname, nullable(domainID), primary, interfaceType).Scan(&id)
	switch {
	case err == nil:
		return id, nil
	case violatesConstraint(err, violationDuplicateMAC):
		return "", &duplicateMACError{m}
	case violatesConstraint(err, violationOnePrimary):
		return "", errOnePrimaryInterface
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
func (s *Server) createInner(ctx context.Context, tx *sql.Tx, segment *netSegment, m mac, domainID *string, primary bool,
	addresses []netip.Addr, allocationType, interfaceType string) (string, error) {
	if len(addresses) == 0 {
		return "", &resourceExhaustedError{fmt.Sprintf("No IP addresses left in network segment (prefixes: %s)", joinPrefixes(segment.Prefixes))}
	}
	hostname, err := s.hostnameFor(m, addresses)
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

// createWithoutAddresses is create_without_addresses (:2403).
func (s *Server) createWithoutAddresses(ctx context.Context, tx *sql.Tx, segment *netSegment, m mac, primary bool, interfaceType string) (*ifaceSnap, error) {
	hostname, err := s.hostnameFor(m, nil)
	if err != nil {
		return nil, err
	}
	id, err := insertMachineInterface(ctx, tx, segment.ID, m, hostname, segment.SubdomainID, primary, interfaceType)
	if err != nil {
		return nil, err
	}
	snapshot, err := interfaceFindOne(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	return s.restoreRetainedBootInterface(ctx, tx, snapshot)
}

// takeRetainedBootInterface is retained_boot_interface::take_by_mac (:130).
func (s *Server) takeRetainedBootInterface(ctx context.Context, tx *sql.Tx, m mac) (*string, error) {
	var window any
	if s.cfg.RetainedBootInterfaceWindow != nil {
		window = int64(s.cfg.RetainedBootInterfaceWindow.Seconds())
	}
	var (
		bootInterfaceID string
		applicable      bool
	)
	err := tx.QueryRowContext(ctx, "DELETE FROM retained_boot_interfaces WHERE mac_address = $1 "+
		"RETURNING boot_interface_id, "+
		"($2::bigint IS NULL OR recorded_at > NOW() - ($2::bigint * INTERVAL '1 second')) AS applicable",
		m.hw(), window).Scan(&bootInterfaceID, &applicable)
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
func setBootInterfaceID(ctx context.Context, tx *sql.Tx, m mac, bootInterfaceID string) error {
	_, err := tx.ExecContext(ctx, "UPDATE machine_interfaces SET boot_interface_id=$1 "+
		"WHERE mac_address=$2 AND boot_interface_id IS DISTINCT FROM $1", bootInterfaceID, m.hw())
	return err
}

// restoreRetainedBootInterface is restore_retained_boot_interface (:2169).
func (s *Server) restoreRetainedBootInterface(ctx context.Context, tx *sql.Tx, snapshot *ifaceSnap) (*ifaceSnap, error) {
	if snapshot.BootInterfaceID != nil {
		return snapshot, nil
	}
	bootInterfaceID, err := s.takeRetainedBootInterface(ctx, tx, snapshot.MAC)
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
func (s *Server) createDynamic(ctx context.Context, tx *sql.Tx, segments []netSegment, m mac, primary bool, interfaceType, allocationType string) (*ifaceSnap, error) {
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
				id, err = s.createInner(ctx, tx, segment, m, segment.SubdomainID, primary, addresses, allocationType, interfaceType)
			}

			var (
				inUse     *addressInUseError
				exhausted *resourceExhaustedError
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
			case errors.Is(err, errTryAgain) && !lastSegment:
				encounteredContention = true
				tryNextSegment = true
			case errors.As(err, &exhausted) && !lastSegment:
				tryNextSegment = true
			case errors.As(err, &exhausted) && encounteredContention:
				if err := execOnly(ctx, tx, savepointRollback); err != nil {
					return nil, err
				}
				return nil, internalf("host address allocation can be retried after earlier lock contention; final segment `%s` (%s) is exhausted: %s",
					segment.Name, segment.ID, exhausted.msg)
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

// createStaticPath is create_static_path (:2300).
func (s *Server) createStaticPath(ctx context.Context, tx *sql.Tx, segments []netSegment, m mac, primary bool, address netip.Addr, interfaceType string) (*ifaceSnap, error) {
	var segment *netSegment
	for i := range segments {
		for _, p := range segments[i].Prefixes {
			if p.Prefix.Contains(address) {
				segment = &segments[i]
				break
			}
		}
		if segment != nil {
			break
		}
	}
	if segment == nil {
		for i := range segments {
			if segments[i].Name == staticAssignmentsSegmentName {
				segment = &segments[i]
				break
			}
		}
	}
	if segment == nil {
		return nil, internalf("unable to find network segment that contains requested IP %s in network segments: %s", address, joinIDs(segments))
	}
	existing, err := interfaceByIP(ctx, tx, address)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		if existing.MAC == m {
			return existing, nil
		}
		return nil, &addressInUseError{address: address, mac: existing.MAC.String(), segmentID: &existing.SegmentID, interfaceID: &existing.ID}
	}
	id, err := s.createInner(ctx, tx, segment, m, segment.SubdomainID, primary, []netip.Addr{address}, "static", interfaceType)
	if err != nil {
		return nil, err
	}
	return interfaceFindOne(ctx, tx, id)
}

// --- hostname and domain sync (machine_interface.rs:4255) --------------------

// updateHostnameAndDomain is update_hostname_and_domain (:4276).
func updateHostnameAndDomain(ctx context.Context, tx *sql.Tx, interfaceID, hostname string, domainID *string) error {
	if err := validateDomainReferenceUpdate(ctx, tx, interfaceID, domainID); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `
UPDATE machine_interfaces
SET hostname = $1, domain_id = $2
WHERE id = $3
  AND (hostname IS DISTINCT FROM $1 OR domain_id IS DISTINCT FROM $2)
RETURNING id`, hostname, nullable(domainID), interfaceID)
	if err != nil {
		return err
	}
	for rows.Next() {
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	return rows.Close()
}

// validateDomainReferenceUpdate is validate_domain_reference_update (:4255).
func validateDomainReferenceUpdate(ctx context.Context, tx *sql.Tx, interfaceID string, domainID *string) error {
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

// syncHostnameAfterAddressAssignment is sync_hostname_after_address_assignment
// (:4331).
func (s *Server) syncHostnameAfterAddressAssignment(ctx context.Context, tx *sql.Tx, interfaceID string, domainID *string) error {
	snapshot, err := interfaceFindOne(ctx, tx, interfaceID)
	if err != nil {
		return err
	}
	sort.Slice(snapshot.Addresses, func(i, j int) bool { return snapshot.Addresses[i].Less(snapshot.Addresses[j]) })
	if len(snapshot.Addresses) == 0 {
		domainID = nil
	}
	hostname, err := s.hostnameFor(snapshot.MAC, snapshot.Addresses)
	if err != nil {
		return err
	}
	return updateHostnameAndDomain(ctx, tx, interfaceID, hostname, domainID)
}

// updateSegmentID is update_segment_id (:4376).
func updateSegmentID(ctx context.Context, tx *sql.Tx, interfaceID, segmentID string, domainID *string) error {
	if err := validateDomainReferenceUpdate(ctx, tx, interfaceID, domainID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE machine_interfaces SET segment_id = $1, domain_id = $2
                 WHERE id = $3
                   AND (segment_id IS DISTINCT FROM $1 OR domain_id IS DISTINCT FROM $2)`, segmentID, nullable(domainID), interfaceID)
	return err
}

// --- allocation for one family (machine_interface.rs:4527) -------------------

func familyDebug(family int32) string {
	if family == 4 {
		return "Ipv4"
	}
	return "Ipv6"
}

// allocateAddressForFamily is allocate_address_for_family (:4527).
func (s *Server) allocateAddressForFamily(ctx context.Context, tx *sql.Tx, interfaceID string, segment *netSegment, family int32, allocationType string) error {
	for attempt := 0; attempt < hostAllocationMaxAttempts; attempt++ {
		if err := execOnly(ctx, tx, savepointBegin); err != nil {
			return err
		}
		addresses, err := tryAllocateAddressForFamily(ctx, tx, interfaceID, segment, family, allocationType)
		if err == nil {
			if err := execOnly(ctx, tx, savepointRelease); err != nil {
				return err
			}
			if len(addresses) > 0 {
				return s.syncHostnameAfterAddressAssignment(ctx, tx, interfaceID, segment.SubdomainID)
			}
			return nil
		}
		if rollbackErr := execOnly(ctx, tx, savepointRollback); rollbackErr != nil {
			return rollbackErr
		}
		var inUse *addressInUseError
		if !errors.As(err, &inUse) {
			return err
		}
	}
	return internalf("unable to allocate %s addresses for interface %s within %d attempts", familyDebug(family), interfaceID, hostAllocationMaxAttempts)
}

// tryAllocateAddressForFamily is try_allocate_address_for_family (:4576).
func tryAllocateAddressForFamily(ctx context.Context, tx *sql.Tx, interfaceID string, segment *netSegment, family int32, allocationType string) ([]netip.Addr, error) {
	if err := lockSegments(ctx, tx, []string{segment.ID}, family != 6); err != nil {
		return nil, err
	}
	current, err := lockForAddressAssignment(ctx, tx, interfaceID)
	if err != nil {
		return nil, err
	}
	if current != segment.ID {
		return nil, failedPrecondition("interface %s belongs to segment %s, not allocation segment %s", interfaceID, current, segment.ID)
	}
	var allocated []netip.Addr
	for p := range segment.Prefixes {
		prefix := &segment.Prefixes[p]
		if addrFamily(prefix.Prefix.Addr()) != family {
			continue
		}
		address, err := allocateNextIP(ctx, tx, segment, prefix)
		if err != nil {
			return nil, err
		}
		if err := insertAddress(ctx, tx, interfaceID, address, allocationType); err != nil {
			return nil, err
		}
		allocated = append(allocated, address)
	}
	return allocated, nil
}
