package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"
	"strings"
)

// Finding, creating and reconciling the machine interface of a DHCP client:
// the port of the non-allocator half of
// crates/api-db/src/machine_interface.rs. IPv4 only; the handler rejects
// DHCPv6 before any of this runs.

func boolArg(b *bool) any {
	if b == nil {
		return nil
	}
	return *b
}

func debugAddrs(addrs []netip.Addr) string {
	return "[" + joinAddrs(addrs) + "]"
}

// --- single-row updates ------------------------------------------------------

// queryID runs an `UPDATE … RETURNING id` that Core reads with fetch_one.
func queryID(ctx context.Context, tx *sql.Tx, query string, args ...any) error {
	var id string
	err := tx.QueryRowContext(ctx, query, args...).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return errRowNotFound
	}
	return err
}

// setPrimaryInterface is set_primary_interface (:269).
func setPrimaryInterface(ctx context.Context, tx *sql.Tx, interfaceID string, primary bool) error {
	return queryID(ctx, tx, "UPDATE machine_interfaces SET primary_interface=$1 WHERE id=$2::uuid RETURNING id", primary, interfaceID)
}

// setInterfaceType is set_interface_type (:474).
func setInterfaceType(ctx context.Context, tx *sql.Tx, interfaceID, interfaceType string) error {
	return queryID(ctx, tx, "UPDATE machine_interfaces SET interface_type=$1 WHERE id=$2::uuid RETURNING id", interfaceType, interfaceID)
}

// associateInterfaceWithMachine is associate_interface_with_machine (:488)
// for MachineInterfaceAssociation::Machine.
func associateInterfaceWithMachine(ctx context.Context, tx *sql.Tx, interfaceID, machineID string) error {
	err := queryID(ctx, tx, "UPDATE machine_interfaces SET machine_id=$1, association_type=$2::association_type where id=$3::uuid RETURNING id",
		machineID, "Machine", interfaceID)
	switch {
	case violatesConstraint(err, violationOnePrimary):
		return errOnePrimaryInterface
	case violatesConstraint(err, violationMaxOneAssociation):
		return errMaxOneAssociation
	}
	return err
}

// updateUnassociatedExpectedInterfaceSettings is
// update_unassociated_expected_interface_settings (:1220). interfaceType is
// "" for None.
func updateUnassociatedExpectedInterfaceSettings(ctx context.Context, tx *sql.Tx, interfaceID, interfaceType string, primary *bool) (bool, error) {
	if interfaceType == "" && primary == nil {
		return false, nil
	}
	var typeArg any
	if interfaceType != "" {
		typeArg = interfaceType
	}
	res, err := tx.ExecContext(ctx, `
UPDATE machine_interfaces
SET interface_type = COALESCE($1::interface_type, interface_type),
    primary_interface = COALESCE($2::boolean, primary_interface)
WHERE id = $3::uuid
  AND association_type = 'None'::association_type
  AND machine_id IS NULL
  AND attached_dpu_machine_id IS NULL
  AND switch_id IS NULL
  AND power_shelf_id IS NULL
  AND (
      ($1::interface_type IS NOT NULL AND interface_type IS DISTINCT FROM $1::interface_type)
      OR ($2::boolean IS NOT NULL AND primary_interface IS DISTINCT FROM $2::boolean)
  )
`, typeArg, boolArg(primary), interfaceID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// reconcileUnassociatedExpectedInterfaceSettings is
// reconcile_unassociated_expected_interface_settings (:1260).
func reconcileUnassociatedExpectedInterfaceSettings(ctx context.Context, tx *sql.Tx, iface *ifaceSnap, interfaceType string, primary *bool) error {
	if !iface.unassociated() {
		return nil
	}
	if interfaceType == iface.InterfaceType {
		interfaceType = ""
	}
	if primary != nil && *primary == iface.Primary {
		primary = nil
	}
	if interfaceType == "" && primary == nil {
		return nil
	}
	changed, err := updateUnassociatedExpectedInterfaceSettings(ctx, tx, iface.ID, interfaceType, primary)
	if err != nil {
		return err
	}
	if changed {
		if interfaceType != "" {
			iface.InterfaceType = interfaceType
		}
		if primary != nil {
			iface.Primary = *primary
		}
		return nil
	}
	current, err := interfaceFindOne(ctx, tx, iface.ID)
	if err != nil {
		return err
	}
	*iface = *current
	return nil
}

// applyPrimaryDeclaration is apply_primary_declaration (:1321).
func applyPrimaryDeclaration(ctx context.Context, tx *sql.Tx, iface *ifaceSnap, isPrimary *bool) error {
	if !iface.unassociated() || isPrimary == nil || *isPrimary == iface.Primary {
		return nil
	}
	changed, err := updateUnassociatedExpectedInterfaceSettings(ctx, tx, iface.ID, "", isPrimary)
	if err != nil {
		return err
	}
	if changed {
		iface.Primary = *isPrimary
		return nil
	}
	current, err := interfaceFindOne(ctx, tx, iface.ID)
	if err != nil {
		return err
	}
	*iface = *current
	return nil
}

// --- relay segments ----------------------------------------------------------

// exactLinkAddressSegmentIDs is exact_dhcpv6_link_address_segment_ids (:1405).
func exactLinkAddressSegmentIDs(segments []netSegment, relays []netip.Addr) []string {
	var ids []string
	for i := range segments {
		for _, relay := range relays {
			if segments[i].hasLinkAddress(relay) {
				ids = append(ids, segments[i].ID)
				break
			}
		}
	}
	return ids
}

func retainSegments(segments []netSegment, keep func(*netSegment) bool) []netSegment {
	var out []netSegment
	for i := range segments {
		if keep(&segments[i]) {
			out = append(out, segments[i])
		}
	}
	return out
}

// segmentsForDhcpRelays is network_segments_for_dhcp_relays (:1349).
func segmentsForDhcpRelays(ctx context.Context, q querier, relays []netip.Addr, expected *expIface) ([]netSegment, error) {
	var selected, guarded string
	if expected != nil {
		selected, guarded = expected.resolvedSegmentType(), expected.segmentTypeGuard()
	}
	segments, err := segmentsForRelays(ctx, q, relays)
	if err != nil {
		return nil, err
	}
	if exact := exactLinkAddressSegmentIDs(segments, relays); len(exact) > 0 {
		exactSegments := retainSegments(segments, func(s *netSegment) bool { return contains(exact, s.ID) })
		if guarded != "" {
			exactSegments = retainSegments(exactSegments, func(s *netSegment) bool { return s.SegType == guarded })
			if len(exactSegments) == 0 {
				return nil, failedPrecondition("DHCPv6 relay addresses %s do not identify the expected %s network segment type",
					joinAddrs(relays), segTypeLabel(guarded))
			}
		}
		return exactSegments, nil
	}
	if selected == "" {
		return segments, nil
	}
	matching := retainSegments(segments, func(s *netSegment) bool { return s.SegType == selected })
	if guarded != "" && len(matching) == 0 {
		return nil, failedPrecondition("DHCP relay addresses %s do not identify the expected %s network segment type",
			joinAddrs(relays), segTypeLabel(selected))
	}
	return matching, nil
}

// reconcileInterfaceSegment is reconcile_interface_segment (:4398).
func reconcileInterfaceSegment(ctx context.Context, tx *sql.Tx, existing *ifaceSnap, relays []netip.Addr, expected *expIface) error {
	var (
		relaySegments []netSegment
		err           error
	)
	if expected != nil && expected.segmentTypeGuard() != "" {
		relaySegments, err = segmentsForDhcpRelays(ctx, tx, relays, expected)
	} else {
		relaySegments, err = segmentsForRelays(ctx, tx, relays)
	}
	if err != nil {
		return err
	}
	if len(relaySegments) == 0 {
		return failedPrecondition("No network segment defined for DHCP relay addresses: %s", joinAddrs(relays))
	}
	if exact := exactLinkAddressSegmentIDs(relaySegments, relays); len(exact) > 0 {
		relaySegments = retainSegments(relaySegments, func(s *netSegment) bool { return contains(exact, s.ID) })
	}
	return reconcileInterfaceSegmentCandidates(ctx, tx, existing, relaySegments)
}

// reconcileInterfaceSegmentCandidates is
// reconcile_interface_segment_candidates (:4436).
func reconcileInterfaceSegmentCandidates(ctx context.Context, tx *sql.Tx, existing *ifaceSnap, segments []netSegment) error {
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

// --- find or create ----------------------------------------------------------

func reservedSegmentError(segment *netSegment, m mac) error {
	return internalf("segment %s configured for static DHCP leases only; no static reservation for MAC %s", segment.Name, m)
}

// findOrCreateMachineInterfaceForFamily is
// find_or_create_machine_interface_for_family (:1001) with its inner (:1022).
// machineID is nil when no machine is known for the MAC.
func (s *Server) findOrCreateMachineInterfaceForFamily(ctx context.Context, tx *sql.Tx, machineID *string, m mac, relays []netip.Addr,
	expected *expIface, isPrimary *bool, family int32, lockedSegmentIDs []string) (*ifaceSnap, error) {
	if machineID == nil {
		iface, err := s.validateExistingMACAndCreate(ctx, tx, m, relays, expected, family, lockedSegmentIDs)
		if err != nil {
			return nil, err
		}
		if err := applyPrimaryDeclaration(ctx, tx, iface, isPrimary); err != nil {
			return nil, err
		}
		return iface, nil
	}
	list, err := interfacesByMAC(ctx, tx, m)
	if err != nil {
		return nil, err
	}
	if len(list) != 1 {
		return nil, &duplicateMACError{m}
	}
	return &list[0], nil
}

// validateExistingMACAndCreate is validate_existing_mac_and_create_inner
// (:1446) with `address_family` and `locked_segment_ids` both present, as the
// DHCP handler always passes them.
func (s *Server) validateExistingMACAndCreate(ctx context.Context, tx *sql.Tx, m mac, relays []netip.Addr, expected *expIface,
	family int32, lockedSegmentIDs []string) (*ifaceSnap, error) {
	expectedType := ""
	var expectedPrimary *bool
	if expected != nil {
		expectedType, expectedPrimary = expected.interfaceType(), expected.primaryOverride()
	}
	interfaceType := "Data"
	if expectedType != "" {
		interfaceType = expectedType
	}
	existing, err := interfacesByMAC(ctx, tx, m)
	if err != nil {
		return nil, err
	}
	switch len(existing) {
	case 0:
		segments, err := segmentsForDhcpRelays(ctx, tx, relays, expected)
		if err != nil {
			return nil, err
		}
		if len(segments) == 0 {
			return nil, failedPrecondition("No network segment defined for relay addresses: %s", debugAddrs(relays))
		}
		exact := exactLinkAddressSegmentIDs(segments, relays)
		for i := range segments {
			if (len(exact) == 0 || contains(exact, segments[i].ID)) && segments[i].AllocationStrategy == "reserved" {
				return nil, reservedSegmentError(&segments[i], m)
			}
		}
		if len(exact) > 0 {
			segments = retainSegments(segments, func(s *netSegment) bool { return contains(exact, s.ID) })
		}

		candidateIDs := joinIDs(segments)
		var withFamily []netSegment
		for i := range segments {
			segment := segments[i]
			var prefixes []netPrefix
			for _, p := range segment.Prefixes {
				if addrFamily(p.Prefix.Addr()) == family {
					prefixes = append(prefixes, p)
				}
			}
			if len(prefixes) > 0 {
				segment.Prefixes = prefixes
				withFamily = append(withFamily, segment)
			}
		}
		segments = withFamily
		if len(segments) == 0 {
			label := "IPv6"
			if family == 4 {
				label = "IPv4"
			}
			return nil, failedPrecondition("DHCP request received for candidate network segments %s without an %s prefix", candidateIDs, label)
		}
		for i := range segments {
			if !contains(lockedSegmentIDs, segments[i].ID) {
				return nil, failedPrecondition("network segment %s was not locked before DHCP interface reconciliation", segments[i].ID)
			}
		}
		allocationType := "dhcp"
		if expected != nil && expected.resolved() == allocRetained {
			allocationType = "static"
		}
		primary := true
		if expectedPrimary != nil {
			primary = *expectedPrimary
		}
		iface, err := s.createDynamic(ctx, tx, segments, m, primary, interfaceType, allocationType)
		if err != nil {
			return nil, err
		}
		return s.restoreRetainedBootInterface(ctx, tx, iface)

	case 1:
		iface := &existing[0]
		allocationType, err := findAllocationTypeForFamily(ctx, tx, iface.ID, family)
		if err != nil {
			return nil, err
		}
		if !familyIsStateful(allocationType) {
			current, err := lockForAddressAssignment(ctx, tx, iface.ID)
			if err != nil {
				return nil, err
			}
			if !contains(lockedSegmentIDs, current) {
				return nil, failedPrecondition("network segment %s was not locked before DHCP interface reconciliation", current)
			}
			if iface, err = interfaceFindOne(ctx, tx, iface.ID); err != nil {
				return nil, err
			}
		}
		apply, err := canApplyExpectedAllocation(ctx, tx, iface.ID, family)
		if err != nil {
			return nil, err
		}
		guard := expected
		if !apply {
			guard = nil
		}
		if err := reconcileInterfaceSegment(ctx, tx, iface, relays, guard); err != nil {
			return nil, err
		}
		if err := reconcileUnassociatedExpectedInterfaceSettings(ctx, tx, iface, expectedType, expectedPrimary); err != nil {
			return nil, err
		}
		return iface, nil
	}
	return nil, &duplicateMACError{m}
}

// --- fixed-address preallocation (:1664-2086) --------------------------------

// preallocationOptions is PreallocationOptions (:1751).
type preallocationOptions struct {
	interfaceType        string
	primary              *bool
	segmentTypeGuard     string
	requireManagedPrefix bool
	fromExpectedMachine  bool
}

// preallocateExpectedMachineInterface is
// preallocate_expected_machine_interface (:1713).
func (s *Server) preallocateExpectedMachineInterface(ctx context.Context, tx *sql.Tx, expected *expIface) error {
	if expected.MAC == nil {
		return invalidArg("expected interface has no MAC address; Cerebro name resolution is not implemented")
	}
	staticIP, err := expected.fixedReservationIP()
	if err != nil {
		return invalidArg("expected interface %s: %s", expected.identity(), err)
	}
	return s.preallocateMachineInterfaceWithOptions(ctx, tx, *expected.MAC, staticIP, preallocationOptions{
		interfaceType:        expected.interfaceType(),
		primary:              expected.primaryOverride(),
		segmentTypeGuard:     expected.segmentTypeGuard(),
		requireManagedPrefix: !expected.allowsStaticAssignmentsFallback(),
		fromExpectedMachine:  true,
	})
}

// preallocateMachineInterface is preallocate_machine_interface (:1664).
func (s *Server) preallocateMachineInterface(ctx context.Context, tx *sql.Tx, m mac, staticIP netip.Addr) error {
	return s.preallocateMachineInterfaceWithOptions(ctx, tx, m, staticIP, preallocationOptions{interfaceType: "Data"})
}

func allocatedElsewhereError(staticIP netip.Addr, owner *addressSearchResult) error {
	return invalidArg("IP address %s is already allocated to interface %s on segment %s; use 'machine-interfaces assign-address' to reassign it",
		staticIP, owner.InterfaceID, owner.SegmentName)
}

func segmentMoveError(m mac, from string, staticIP netip.Addr, to string) error {
	return invalidArg("a machine interface already exists for MAC %s on segment %s; fixed IP %s belongs to segment %s; use update to change the segment",
		m, from, staticIP, to)
}

// reconcileExistingPreallocation is reconcile_existing_preallocation (:1774).
func (s *Server) reconcileExistingPreallocation(ctx context.Context, tx *sql.Tx, m mac, staticIP netip.Addr, options preallocationOptions,
	knownTarget *netSegment) (bool, error) {
	existing, err := interfacesByMAC(ctx, tx, m)
	if err != nil {
		return false, err
	}
	if len(existing) == 0 {
		return false, nil
	}
	iface := &existing[0]
	family := addrFamily(staticIP)

	if !options.fromExpectedMachine {
		if _, err := lockForAddressAssignment(ctx, tx, iface.ID); err != nil {
			return false, err
		}
		if iface, err = interfaceFindOne(ctx, tx, iface.ID); err != nil {
			return false, err
		}
		if err := s.reconcileExistingPreallocationAddress(ctx, tx, iface, staticIP, knownTarget); err != nil {
			return false, err
		}
		if iface.InterfaceType != options.interfaceType {
			if err := setInterfaceType(ctx, tx, iface.ID, options.interfaceType); err != nil {
				return false, err
			}
		}
		if options.primary != nil && iface.Primary != *options.primary {
			if err := setPrimaryInterface(ctx, tx, iface.ID, *options.primary); err != nil {
				return false, err
			}
		}
		return true, nil
	}

	if knownTarget != nil && iface.SegmentID != knownTarget.ID {
		address, err := findByAddress(ctx, tx, staticIP)
		if err != nil {
			return false, err
		}
		if address != nil && address.InterfaceID == iface.ID && address.AllocationType == "static" && address.SegmentID != knownTarget.ID {
			return false, segmentMoveError(m, address.SegmentID, staticIP, knownTarget.ID)
		}
	}
	apply, err := canApplyExpectedAllocation(ctx, tx, iface.ID, family)
	if err != nil {
		return false, err
	}
	if apply {
		if err := execOnly(ctx, tx, savepointBegin); err != nil {
			return false, err
		}
		target := knownTarget
		if target == nil {
			if target, err = segmentForStaticAddress(ctx, tx, staticIP); err != nil {
				return false, err
			}
		}
		if err := lockSegments(ctx, tx, []string{iface.SegmentID, target.ID}, false); err != nil {
			return false, err
		}
		if _, err := lockForAddressAssignment(ctx, tx, iface.ID); err != nil {
			return false, err
		}
		locked, err := interfaceFindOne(ctx, tx, iface.ID)
		if err != nil {
			return false, err
		}
		stillApplies, err := canApplyExpectedAllocation(ctx, tx, iface.ID, family)
		if err != nil {
			return false, err
		}
		if stillApplies {
			if err := s.reconcileExistingPreallocationAddress(ctx, tx, locked, staticIP, target); err != nil {
				return false, err
			}
			if err := execOnly(ctx, tx, savepointRelease); err != nil {
				return false, err
			}
		} else if err := execOnly(ctx, tx, savepointRollback); err != nil {
			return false, err
		}
	}
	if _, err := updateUnassociatedExpectedInterfaceSettings(ctx, tx, iface.ID, options.interfaceType, options.primary); err != nil {
		return false, err
	}
	return true, nil
}

// reconcileExistingPreallocationAddress is
// reconcile_existing_preallocation_address (:1874).
func (s *Server) reconcileExistingPreallocationAddress(ctx context.Context, tx *sql.Tx, iface *ifaceSnap, staticIP netip.Addr, knownTarget *netSegment) error {
	family := addrFamily(staticIP)
	addresses, err := findAddressesForInterface(ctx, tx, iface.ID)
	if err != nil {
		return err
	}
	var sameFamily *addressWithType
	for i := range addresses {
		if addrFamily(addresses[i].Address) == family {
			sameFamily = &addresses[i]
			break
		}
	}
	ensureTargetSegment := func(target *netSegment) error {
		if iface.SegmentID == target.ID {
			return nil
		}
		return segmentMoveError(iface.MAC, iface.SegmentID, staticIP, target.ID)
	}
	if sameFamily != nil && sameFamily.AllocationType == "static" {
		if sameFamily.Address != staticIP {
			return invalidArg("a machine interface already exists for MAC %s with addresses %s; use update to change the IP address",
				iface.MAC, debugAddrs(iface.Addresses))
		}
		if knownTarget != nil {
			return ensureTargetSegment(knownTarget)
		}
		return nil
	}
	owner, err := findByAddress(ctx, tx, staticIP)
	if err != nil {
		return err
	}
	if owner != nil && owner.InterfaceID != iface.ID {
		return allocatedElsewhereError(staticIP, owner)
	}
	target := knownTarget
	if target == nil {
		if target, err = segmentForStaticAddress(ctx, tx, staticIP); err != nil {
			return err
		}
	}
	if err := ensureTargetSegment(target); err != nil {
		return err
	}
	if err := assignStatic(ctx, tx, iface.ID, staticIP); err != nil {
		return err
	}
	return s.syncHostnameAfterAddressAssignment(ctx, tx, iface.ID, target.SubdomainID)
}

// preallocateMachineInterfaceWithOptions is
// preallocate_machine_interface_with_options (:1968).
func (s *Server) preallocateMachineInterfaceWithOptions(ctx context.Context, tx *sql.Tx, m mac, staticIP netip.Addr, options preallocationOptions) error {
	var (
		resolved *netSegment
		err      error
	)
	if options.requireManagedPrefix {
		if resolved, err = segmentForManagedStaticAddress(ctx, tx, staticIP, options.segmentTypeGuard); err != nil {
			return err
		}
	}
	done, err := s.reconcileExistingPreallocation(ctx, tx, m, staticIP, options, resolved)
	if err != nil || done {
		return err
	}
	owner, err := findByAddress(ctx, tx, staticIP)
	if err != nil {
		return err
	}
	if owner != nil {
		return allocatedElsewhereError(staticIP, owner)
	}
	segment := resolved
	if segment == nil {
		if segment, err = segmentForStaticAddress(ctx, tx, staticIP); err != nil {
			return err
		}
	}
	primary := options.interfaceType != "Bmc"
	if options.primary != nil {
		primary = *options.primary
	}
	// create_with_type (:2126) with AddressSelectionStrategy::StaticAddress
	create := func() error {
		snapshot, err := s.createStaticPath(ctx, tx, []netSegment{*segment}, m, primary, staticIP, options.interfaceType)
		if err != nil {
			return err
		}
		_, err = s.restoreRetainedBootInterface(ctx, tx, snapshot)
		return err
	}
	if options.fromExpectedMachine {
		if err := execOnly(ctx, tx, savepointBegin); err != nil {
			return err
		}
		if err := lockSegments(ctx, tx, []string{segment.ID}, false); err != nil {
			return err
		}
		err = create()
		end := savepointRelease
		if err != nil {
			end = savepointRollback
		}
		if endErr := execOnly(ctx, tx, end); endErr != nil {
			return endErr
		}
	} else {
		err = create()
	}
	var duplicate *duplicateMACError
	if !errors.As(err, &duplicate) {
		return err
	}
	// Lost a race with another inserter: reconcile against its row.
	done, err = s.reconcileExistingPreallocation(ctx, tx, m, staticIP, options, segment)
	if err != nil {
		return err
	}
	if !done {
		return internalf("duplicate-MAC error for %s, but could not reconcile", m)
	}
	return nil
}

// --- predicted interfaces ----------------------------------------------------

// predictedIface is PredictedMachineInterface
// (crates/api-model/src/predicted_machine_interface.rs:27).
type predictedIface struct {
	ID              string
	MachineID       string
	MAC             mac
	SegType         string
	BootInterfaceID *string
	Primary         bool
}

// predictedInterfaceByMAC is predicted_machine_interface::find_by_mac_address.
func predictedInterfaceByMAC(ctx context.Context, q querier, m mac) (*predictedIface, error) {
	rows, err := q.QueryContext(ctx, "SELECT id, machine_id, mac_address, expected_network_segment_type, boot_interface_id, primary_interface FROM predicted_machine_interfaces WHERE mac_address=$1", m.hw())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var first *predictedIface
	for rows.Next() {
		var (
			p       predictedIface
			macText string
			boot    sql.NullString
		)
		if err := rows.Scan(&p.ID, &p.MachineID, &macText, &p.SegType, &boot, &p.Primary); err != nil {
			return nil, err
		}
		if p.MAC, err = mustMAC(macText); err != nil {
			return nil, err
		}
		p.BootInterfaceID = strPtr(boot)
		if first == nil {
			first = &p
		}
	}
	return first, rows.Err()
}

// movePredictedInterfaceToMachine is
// move_predicted_machine_interface_to_machine (:3010).
func (s *Server) movePredictedInterfaceToMachine(ctx context.Context, tx *sql.Tx, predicted *predictedIface, relay netip.Addr, lockedSegmentIDs []string) error {
	segment, err := segmentForRelay(ctx, tx, relay)
	if err != nil {
		return err
	}
	if segment == nil {
		return failedPrecondition("No network segment defined for relay address: %s", relay)
	}
	if segment.SegType != predicted.SegType {
		return internalf("Got DHCP for predicted interface with MAC address %s on network segment %s, which is not of the expected type %s",
			predicted.MAC, segment.ID, segTypeLabel(predicted.SegType))
	}
	if !contains(lockedSegmentIDs, segment.ID) {
		return failedPrecondition("network segment %s changed before predicted interface promotion", segment.ID)
	}
	byMAC, err := interfacesByMAC(ctx, tx, predicted.MAC)
	if err != nil {
		return err
	}
	var existing *ifaceSnap
	for i := range byMAC {
		if byMAC[i].SegmentID == segment.ID {
			existing = &byMAC[i]
			break
		}
	}
	if existing != nil && existing.MachineID != nil && *existing.MachineID != predicted.MachineID {
		return &duplicateMACError{predicted.MAC}
	}

	createdHere := existing == nil
	if createdHere {
		if existing, err = s.createWithoutAddresses(ctx, tx, segment, predicted.MAC, predicted.Primary, "Data"); err != nil {
			return err
		}
	}
	interfaceID, currentBoot := existing.ID, existing.BootInterfaceID

	if existing.Primary != predicted.Primary {
		if err := setPrimaryInterface(ctx, tx, interfaceID, predicted.Primary); err != nil {
			return err
		}
	}
	if predicted.Primary {
		// demote_primary_interfaces_for_machine (:343)
		if _, err := tx.ExecContext(ctx, "UPDATE machine_interfaces SET primary_interface=false WHERE machine_id=$1 AND primary_interface=true", predicted.MachineID); err != nil {
			return err
		}
	}
	if err := associateInterfaceWithMachine(ctx, tx, interfaceID, predicted.MachineID); err != nil {
		return err
	}
	if machineIDType(predicted.MachineID) == 'd' {
		// associate_interface_with_dpu_machine (:411)
		if err := queryID(ctx, tx, "UPDATE machine_interfaces SET attached_dpu_machine_id=$1 where id=$2::uuid RETURNING id", predicted.MachineID, interfaceID); err != nil {
			return err
		}
	}

	var retained *string
	if !createdHere {
		if retained, err = s.takeRetainedBootInterface(ctx, tx, predicted.MAC); err != nil {
			return err
		}
	}
	resolved := predicted.BootInterfaceID
	if resolved == nil {
		resolved = currentBoot
	}
	if resolved == nil {
		resolved = retained
	}
	if resolved != nil && (currentBoot == nil || *currentBoot != *resolved) {
		if err := setBootInterfaceID(ctx, tx, predicted.MAC, *resolved); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM predicted_machine_interfaces WHERE id = $1", predicted.ID)
	return err
}

// machineIDType returns the type letter of a machine id ("fm100h…" host,
// "fm100d…" DPU, "fm100p…" predicted host), or 0.
func machineIDType(id string) byte {
	if len(id) > 5 && strings.HasPrefix(id, "fm100") {
		return id[5]
	}
	return 0
}

func describeRecordKey(m mac, segmentID string, family int32) string {
	return fmt.Sprintf("%s (segment %s, %s)", m, segmentID, familyDebug(family))
}
