package core

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/netip"
	"strings"
)

// Startup seeding of the admin VPC of an FNN site (`fnn.admin_vpc.enabled`):
// setup.rs:2030-2039 and crates/api-core/src/db_init.rs.
//
// Ported: the global pass `create_configured_admin_vpc` with its helpers, the
// standalone retained-state audit of a site without admin FNN, and the SVI
// address pass `update_network_segments_svi_ip`.
//
// Not ported, answered with Unimplemented: whole-batch seeding while an
// Admin segment awaits deletion (`configured_admin_vpc`,
// `waits_for_admin_replacement`, `select_initial_admin_target`), the
// IndependentAttachment purpose of `reconcile_admin_vpc` (reached only from
// the externally prepared path, which is not ported either), and the SVI
// address of a tenant segment prefix that reserves fewer than three
// addresses (`instance_address::allocate_svi_ip`).

// admvpcColumns is `Vpc::db_table_columns()`
// (crates/api-model/src/vpc/mod.rs:192).
const admvpcColumns = "id, version, organization_id, network_security_group_id, network_virtualization_type, " +
	"routing_profile_type, routing_profile_overrides, power_resource_group, slaac_enabled, vni, status, name, " +
	"description, labels, created, updated, deleted"

// admvpcVirtualizationFnn is VpcVirtualizationType::Fnn in its database form.
const admvpcVirtualizationFnn = "fnn"

// admvpcVpc is the part of model::vpc::Vpc admin VPC seeding and the DPU
// network config read.
type admvpcVpc struct {
	ID             string
	Name           string
	Virtualization string // network_virtualization_type_t label
	ConfigVni      *int32 // vpcs.vni: the requested VNI
	StatusVni      *int32 // vpcs.status->vni: the allocated VNI
}

// admvpcScan decodes rows of admvpcColumns.
func admvpcScan(rows *sql.Rows, err error) ([]admvpcVpc, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []admvpcVpc
	for rows.Next() {
		var (
			v                                     admvpcVpc
			vni                                   sql.NullInt32
			statusJSON                            string
			version, org, nsg, profile, overrides any
			power, slaac, description, labels     any
			created, updated, deleted             any
			status                                struct {
				Vni *int32 `json:"vni"`
			}
		)
		if err := rows.Scan(&v.ID, &version, &org, &nsg, &v.Virtualization, &profile, &overrides, &power, &slaac,
			&vni, &statusJSON, &v.Name, &description, &labels, &created, &updated, &deleted); err != nil {
			return nil, err
		}
		if vni.Valid {
			v.ConfigVni = &vni.Int32
		}
		if err := json.Unmarshal([]byte(statusJSON), &status); err != nil {
			return nil, fmt.Errorf("vpc %s status: %w", v.ID, err)
		}
		v.StatusVni = status.Vni
		out = append(out, v)
	}
	return out, rows.Err()
}

// admvpcSegment is the part of model::network_segment::NetworkSegment the
// admin VPC and SVI passes read.
type admvpcSegment struct {
	ID         string
	SegType    string
	VpcID      *string
	CanStretch *bool
	Deleted    bool // is_marked_as_deleted
	Prefixes   []netPrefix
}

// admvpcScanSegments decodes rows of network_segment_snapshot_query!().
func admvpcScanSegments(rows *sql.Rows, err error) ([]admvpcSegment, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []admvpcSegment
	for rows.Next() {
		var (
			seg                                  admvpcSegment
			vpc                                  sql.NullString
			stretch                              sql.NullBool
			deleted                              sql.NullTime
			prefixes                             string
			name, subdomain, mtu, version, state any
			stateVersion, outcome, vlan, vni     any
			strategy, slaac, created, updated    any
		)
		if err := rows.Scan(&seg.ID, &name, &subdomain, &vpc, &mtu, &version, &state, &stateVersion, &outcome,
			&vlan, &vni, &seg.SegType, &stretch, &strategy, &slaac, &created, &updated, &deleted, &prefixes); err != nil {
			return nil, err
		}
		seg.VpcID = strPtr(vpc)
		if stretch.Valid {
			seg.CanStretch = &stretch.Bool
		}
		seg.Deleted = deleted.Valid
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
			if p.SviIP, err = optIP(j.SviIP); err != nil {
				return nil, err
			}
			seg.Prefixes = append(seg.Prefixes, p)
		}
		out = append(out, seg)
	}
	return out, rows.Err()
}

// admvpcHasDrainingAdminSegment is network_segment::has_draining_admin_segment
// (crates/api-db/src/network_segment.rs:1283).
func admvpcHasDrainingAdminSegment(ctx context.Context, q seedQuerier) (bool, error) {
	var draining bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM network_segments
                 WHERE network_segment_type = 'admin' AND deleted IS NOT NULL)`).Scan(&draining)
	if err != nil {
		return false, dbErr(err)
	}
	return draining, nil
}

// admvpcTextArray is a Postgres text[] literal; nil is NULL.
func admvpcTextArray(values []*string) string {
	parts := make([]string, len(values))
	for i, v := range values {
		if v == nil {
			parts[i] = "NULL"
			continue
		}
		parts[i] = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(*v) + `"`
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// admvpcPendingAdminVpcNames is network_segment::pending_admin_vpc_names
// (network_segment.rs:581): the VPC names global startup still has to leave
// available for configured Admin segments.
func admvpcPendingAdminVpcNames(ctx context.Context, q seedQuerier, networks map[string]NetworkDefinition, independentAttachment bool) ([]string, error) {
	var names, targets []*string
	for _, name := range seedSortedKeys(networks) {
		def := networks[name]
		if segmentType, _ := seedSegmentType(def.Type); segmentType != seedSegmentAdmin {
			continue
		}
		names = append(names, &name)
		targets = append(targets, def.VpcName)
	}
	if len(names) == 0 {
		return nil, nil
	}
	// A retiring snapshot still belongs to the old segment. Its replacement uses the
	// current TOML target. A live snapshot keeps its saved target when TOML changes.
	rows, err := q.QueryContext(ctx, `SELECT DISTINCT pending.target FROM (
        SELECT CASE WHEN owner.id IS NULL THEN cfg.target ELSE nd.definition->>'vpc_name' END AS target
        FROM unnest($1::text[], $2::text[]) cfg(name, target)
        LEFT JOIN network_def nd ON nd.name = cfg.name
        LEFT JOIN network_segments owner ON owner.id = nd.segment_id AND owner.deleted IS NULL
        WHERE (owner.id IS NULL AND (
            NOT EXISTS (SELECT 1 FROM network_segments s WHERE s.name = cfg.name AND s.deleted IS NULL)
            OR EXISTS (SELECT 1 FROM network_segments s WHERE s.name = cfg.name AND s.deleted IS NOT NULL)
        )) OR ($3 AND owner.network_segment_type = 'admin' AND owner.vpc_id IS NULL)
    ) pending WHERE pending.target IS NOT NULL`, admvpcTextArray(names), admvpcTextArray(targets), independentAttachment)
	if err != nil {
		return nil, dbErr(err)
	}
	var out []string
	for rows.Next() {
		var target string
		if err := rows.Scan(&target); err != nil {
			rows.Close()
			return nil, dbErr(err)
		}
		out = append(out, target)
	}
	return out, seedCloseRows(rows)
}

// admvpcConfiguredAdminVni is db_init::configured_admin_vni (db_init.rs:1480)
// for the Startup purpose: the configured VNI, after the inline routing
// profile resolved with it.
func (s *Server) admvpcConfiguredAdminVni(vpcVni *uint32) (int32, error) {
	if vpcVni == nil {
		return 0, internalf("no VNI is configured for admin VPC")
	}
	// Resolve the policy with the VNI reconciliation will store before changing VPCs or segments.
	if admin := s.enabledAdminFnn(); admin != nil {
		if _, err := admin.RoutingProfile.ToRPC(vpcVni); err != nil {
			return 0, failedPrecondition("%s", err)
		}
	}
	// `vpc_vni as i32`
	return int32(*vpcVni), nil
}

// admvpcUnique is itertools `unique`: the values in first-seen order.
func admvpcUnique(values []string) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, v := range values {
		if _, ok := seen[v]; !ok {
			seen[v] = struct{}{}
			out = append(out, v)
		}
	}
	return out
}

// admvpcConfiguredAdminVpcID is db_init::configured_admin_vpc_id
// (db_init.rs:1533) for the Startup purpose (no explicit VPC, no required
// VNI). ready false is AdminVpcTarget::WaitForDrain.
func admvpcConfiguredAdminVpcID(segments []admvpcSegment) (target *string, ready bool, err error) {
	var attached, retiring []string
	for _, segment := range segments {
		if segment.VpcID == nil {
			continue
		}
		if segment.Deleted {
			retiring = append(retiring, *segment.VpcID)
		} else {
			attached = append(attached, *segment.VpcID)
		}
	}
	attached, retiring = admvpcUnique(attached), admvpcUnique(retiring)
	switch len(attached) {
	case 0:
	case 1:
		target = &attached[0]
	default:
		return nil, false, internalf("admin network segments are attached to multiple VPCs: %s", strings.Join(attached, ", "))
	}
	// During a rename, the draining segment can be the site's last attachment.
	// The Integrated batch lets global startup update that VPC's VNI.
	if target == nil && len(retiring) == 1 {
		target = &retiring[0]
	}
	for _, id := range retiring {
		if target == nil || *target != id {
			slog.Info("Deferring Admin VPC selection until segment deletion finishes", "retiring", retiring)
			return nil, false, nil
		}
	}
	return target, true, nil
}

// admvpcFindByVni is vpc::find_by_vni (crates/api-db/src/vpc.rs:289).
func admvpcFindByVni(ctx context.Context, tx *sql.Tx, vni int32) ([]admvpcVpc, error) {
	vpcs, err := admvpcScan(tx.QueryContext(ctx,
		"SELECT "+admvpcColumns+" from vpcs WHERE (status->>'vni')::integer = $1 AND DELETED IS NULL", vni))
	if err != nil {
		return nil, dbErr(err)
	}
	return vpcs, nil
}

// admvpcNewUUID is uuid::Uuid::new_v4.
func admvpcNewUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// admvpcReconcileAdminVpc is db_init::reconcile_admin_vpc (db_init.rs:1609)
// for the Startup purpose: the VPC every live Admin segment belongs to,
// created when the site has none; nil when the choice is deferred.
func (s *Server) admvpcReconcileAdminVpc(ctx context.Context, tx *sql.Tx, configuredVni int32, segments []admvpcSegment,
	networks map[string]NetworkDefinition) (*admvpcVpc, error) {
	// Global startup can update the VNI on the site's last attached VPC.
	target, ready, err := admvpcConfiguredAdminVpcID(segments)
	if err != nil || !ready {
		return nil, err
	}
	// If seeding deferred a named Admin segment, the global pass cannot use an
	// unrelated retiring VPC or create an implicit VPC for its unassigned siblings.
	var pendingTargets []string
	liveAttached := false
	for _, segment := range segments {
		if !segment.Deleted && segment.VpcID != nil {
			liveAttached = true
		}
	}
	if networks != nil && !liveAttached {
		if pendingTargets, err = admvpcPendingAdminVpcNames(ctx, tx, networks, seedRequiresExternalPreparation(s, seedSegmentAdmin)); err != nil {
			return nil, err
		}
	}
	if target != nil {
		// VPC mutation and deletion both lock the VPC before checking its pool assignments.
		// vpc::find_by_with_lock(IdColumn, VpcRowLock::Mutation) (vpc.rs:229).
		vpcs, err := admvpcScan(tx.QueryContext(ctx,
			"SELECT "+admvpcColumns+" FROM vpcs WHERE id=$1 AND deleted IS NULL FOR NO KEY UPDATE", *target))
		if err != nil {
			return nil, dbErr(err)
		}
		if len(vpcs) == 0 {
			return nil, internalf("admin network segment references missing VPC %s", *target)
		}
		existing := vpcs[len(vpcs)-1]
		for _, name := range pendingTargets {
			if name != existing.Name {
				return nil, nil
			}
		}
		existingVni := existing.StatusVni
		// Global startup has historically updated the VPC while retaining its old pool reservation.
		if existingVni == nil || *existingVni != configuredVni || existing.ConfigVni == nil || *existing.ConfigVni != configuredVni {
			conflicts, err := admvpcFindByVni(ctx, tx, configuredVni)
			if err != nil {
				return nil, err
			}
			for _, conflict := range conflicts {
				if conflict.ID != existing.ID {
					return nil, internalf("configured admin VPC VNI %d is already used by VPC %s, but admin network segments are attached to VPC %s",
						configuredVni, conflict.ID, existing.ID)
				}
			}
			// vpc::set_vni (vpc.rs:304).
			updated, err := admvpcScan(tx.QueryContext(ctx, `UPDATE vpcs
            SET vni=$1, status=jsonb_set(status, '{vni}', to_jsonb($1::integer), true), updated=NOW()
            WHERE id=$2 AND deleted is null
            RETURNING `+admvpcColumns, configuredVni, existing.ID))
			if err != nil {
				return nil, dbErr(err)
			}
			if len(updated) == 0 {
				return nil, dbErr(sql.ErrNoRows)
			}
			existing = updated[0]
			previous := any(nil)
			if existingVni != nil {
				previous = *existingVni
			}
			slog.Info("Saving admin VPC VNI from FNN config", "vpc_id", existing.ID, "previous_vni", previous, "configured_vni", configuredVni)
		}
		return &existing, nil
	}

	// DBDelete may have removed the retiring attachment since the batch deferred
	// its replacement. Let that declaration establish its VPC on the next pass.
	if len(pendingTargets) != 0 {
		return nil, nil
	}
	// First-time implicit seeding must not adopt a tenant occupying the VNI.
	conflicts, err := admvpcFindByVni(ctx, tx, configuredVni)
	if err != nil {
		return nil, err
	}
	if len(conflicts) != 0 {
		return nil, internalf("configured admin VPC VNI %d is already used by VPC %s, but no admin VPC is attached to admin network segments",
			configuredVni, conflicts[len(conflicts)-1].ID)
	}

	// Let's create admin vpc: vpc::persist (vpc.rs:74) of a NewVpc named
	// "admin" with the label kind=admin, owned by "carbide_internal". The
	// admin routing profile is defined in-line in the FNN config, so the VPC
	// names none.
	status, _ := json.Marshal(struct {
		Vni int32 `json:"vni"`
	}{configuredVni})
	created, err := admvpcScan(tx.QueryContext(ctx, `INSERT INTO vpcs (id, name, organization_id, network_security_group_id, version, network_virtualization_type,
                description,
                labels, routing_profile_type, routing_profile_overrides, vni, status, power_resource_group,
                slaac_enabled)
                VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
                RETURNING `+admvpcColumns,
		admvpcNewUUID(), "admin", "carbide_internal", nil, seedConfigVersionInitial(), admvpcVirtualizationFnn, "",
		`{"kind":"admin"}`, nil, nil, configuredVni, string(status), nil, false))
	if err != nil {
		return nil, dbErr(err)
	}
	if len(created) == 0 {
		return nil, dbErr(sql.ErrNoRows)
	}
	return &created[0], nil
}

// CreateConfiguredAdminVpc is db_init::create_configured_admin_vpc
// (db_init.rs:1425): it attaches the existing Admin segments to the site's
// admin VPC after configured network seeding, creating the VPC with the
// configured VNI (`fnn.admin_vpc.vpc_vni`) when the site has none. Core calls
// it at startup when `fnn.admin_vpc.enabled` is set (setup.rs:2030).
//
// seeded is whether CreateInitialNetworks ran and returned true; the
// configured networks are Core's `seeded_networks` only then.
func (s *Server) CreateConfiguredAdminVpc(ctx context.Context, cfg InitialNetworkConfig, seeded bool) error {
	var (
		networks map[string]NetworkDefinition
		vpcVni   *uint32
	)
	if seeded {
		networks = cfg.Networks
	}
	if fnn := s.cfg.DpuNetwork.Fnn; fnn != nil && fnn.AdminVpc != nil {
		vpcVni = fnn.AdminVpc.VpcVni
	}
	configuredVni, err := s.admvpcConfiguredAdminVni(vpcVni)
	if err != nil {
		return err
	}
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if err := seedLockChecks(ctx, tx); err != nil {
			return err
		}
		// network_segment::admin (network_segment.rs:1293): no Admin
		// segment at all is RowNotFound.
		segments, err := admvpcScanSegments(tx.QueryContext(ctx, dpunetAdminSegmentsSQL))
		if err != nil {
			return dbErr(err)
		}
		if len(segments) == 0 {
			// DBDelete can remove the last Admin between seeding and this pass.
			if networks == nil {
				return dbErr(sql.ErrNoRows)
			}
			pending, err := admvpcPendingAdminVpcNames(ctx, tx, networks, false)
			if err != nil {
				return err
			}
			if len(pending) == 0 {
				return dbErr(sql.ErrNoRows)
			}
		}
		live := false
		for _, segment := range segments {
			live = live || !segment.Deleted
		}
		if live {
			vpc, err := s.admvpcReconcileAdminVpc(ctx, tx, configuredVni, segments, networks)
			if err != nil {
				return err
			}
			if vpc != nil {
				// Target selection already checked every live attachment. Other live
				// segments can now join that VPC without touching a retiring segment.
				for _, segment := range segments {
					if segment.Deleted || segment.VpcID != nil {
						continue
					}
					// network_segment::set_vpc_id_and_can_stretch (network_segment.rs:1086).
					if _, err := tx.ExecContext(ctx, `UPDATE network_segments SET vpc_id=$1, can_stretch=true WHERE id=$2`, vpc.ID, segment.ID); err != nil {
						return dbErr(err)
					}
				}
			}
		}
		return seedValidateRetainedState(ctx, tx, cfg)
	})
}

// ValidateRetainedState is
// handlers::tenant_prefix_overlap::validate_retained_state (startup.rs:34):
// the audit of saved routing Core runs at startup on a site without admin
// FNN (setup.rs:2036), under the shared routing lock.
func (s *Server) ValidateRetainedState(ctx context.Context, cfg InitialNetworkConfig) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, dpunetLockConfigSQL); err != nil {
			return dbErr(err)
		}
		return seedValidateRetainedState(ctx, tx, cfg)
	})
}

// UpdateNetworkSegmentsSviIP is db_init::update_network_segments_svi_ip
// (db_init.rs:1325): every stretchable segment attached to an FNN VPC gets an
// SVI address on each of its prefixes. A segment whose allocation fails is
// logged and left for the next startup, as in Core.
func (s *Server) UpdateNetworkSegmentsSviIP(ctx context.Context) error {
	// network_segment::find_by(All) (network_segment.rs:898).
	all, err := admvpcScanSegments(s.db.QueryContext(ctx, segmentSnapshotSQL+" WHERE true"))
	if err != nil {
		return dbErr(err)
	}
	var (
		segments []admvpcSegment
		vpcIDs   []string
	)
	for _, segment := range all {
		if segment.CanStretch == nil || !*segment.CanStretch {
			continue
		}
		segments = append(segments, segment)
		if segment.VpcID != nil {
			vpcIDs = append(vpcIDs, *segment.VpcID)
		}
	}
	// vpc::find_by(List(IdColumn)) (vpc.rs:237).
	vpcs, err := admvpcScan(s.db.QueryContext(ctx, "SELECT "+admvpcColumns+" FROM vpcs WHERE id=ANY($1) AND deleted IS NULL",
		adminrecUUIDArray(vpcIDs)))
	if err != nil {
		return dbErr(err)
	}
	byID := map[string]admvpcVpc{}
	for _, vpc := range vpcs {
		byID[vpc.ID] = vpc
	}

	// Allocate SVI IP for the segments attached to a FNN VPC.
	for i := range segments {
		segment := &segments[i]
		if segment.VpcID == nil {
			continue
		}
		vpc, ok := byID[*segment.VpcID]
		if !ok {
			continue
		}
		// SVI IP is needed only for FNN.
		if vpc.Virtualization != admvpcVirtualizationFnn {
			continue
		}
		// Already SVI IP is allocated for every prefix. Prefixless segments
		// still fall through so allocate_svi_ip reports the invalid state.
		allocated := len(segment.Prefixes) != 0
		for _, prefix := range segment.Prefixes {
			allocated = allocated && prefix.SviIP != nil
		}
		if allocated {
			continue
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return internalf("Database error: %v", err)
		}
		if _, err := admvpcAllocateSviIP(ctx, tx, segment); err != nil {
			slog.Error("Failed to update SVI IP", "network_segment_id", segment.ID, "error", err)
			if err := tx.Rollback(); err != nil {
				return dbErr(err)
			}
			continue
		}
		if err := tx.Commit(); err != nil {
			return internalf("Failed to commit transaction: %v", err)
		}
	}
	return nil
}

// admvpcNth is `IpNetwork::iter().nth(n)`: the n-th address of the prefix,
// counted from its network address.
func admvpcNth(prefix netip.Prefix, n int) (netip.Addr, bool) {
	addr := prefix.Masked().Addr()
	for i := 0; i < n; i++ {
		addr = addr.Next()
		if !addr.IsValid() || !prefix.Contains(addr) {
			return netip.Addr{}, false
		}
	}
	return addr, true
}

// admvpcAllocateSviIP is network_segment::allocate_svi_ip
// (network_segment.rs:1358): an SVI address for every prefix of the segment
// that has none; the first prefix's SVI address is returned.
func admvpcAllocateSviIP(ctx context.Context, tx *sql.Tx, segment *admvpcSegment) (netip.Addr, error) {
	var first *netip.Addr
	isTenant := segment.SegType == "tenant" || segment.SegType == seedSegmentHostInband
	for i := range segment.Prefixes {
		prefix := &segment.Prefixes[i]
		if isTenant && prefix.SviIP == nil && prefix.NumReserved < 3 {
			return netip.Addr{}, seedUnimplemented("SVI address of a tenant segment prefix with fewer than three reserved addresses (instance_address::allocate_svi_ip)")
		}
	}
	for i := range segment.Prefixes {
		prefix := &segment.Prefixes[i]
		if prefix.SviIP != nil {
			if first == nil {
				first = prefix.SviIP
			}
			continue
		}
		// For prefixes with num_reserved >= 3, the 3rd IP is guaranteed reserved
		// and safe to use as the SVI IP. For smaller prefixes, the 3rd IP may
		// already be allocated, so the IP allocator finds the next free
		// address in this specific prefix.
		var sviIP netip.Addr
		if prefix.NumReserved >= 3 {
			var ok bool
			if sviIP, ok = admvpcNth(prefix.Prefix, 2); !ok {
				return netip.Addr{}, fmt.Errorf("Prefix %s does not have 3 valid IPs.", prefix.ID)
			}
		} else {
			var err error
			if sviIP, err = admvpcAllocateMachineInterfaceSviIP(ctx, tx, segment.ID, prefix); err != nil {
				return netip.Addr{}, err
			}
		}
		// network_prefix::set_svi_ip (crates/api-db/src/network_prefix.rs:398).
		// fetch_one: a prefix that is gone is RowNotFound.
		result, err := tx.ExecContext(ctx, `UPDATE network_prefixes SET svi_ip=$1::inet WHERE id=$2
        RETURNING `+seedNetworkPrefixColumns, sviIP.String(), prefix.ID)
		if err != nil {
			return netip.Addr{}, err
		}
		if n, err := result.RowsAffected(); err != nil {
			return netip.Addr{}, err
		} else if n == 0 {
			return netip.Addr{}, sql.ErrNoRows
		}
		if first == nil {
			first = &sviIP
		}
	}
	if first == nil {
		return netip.Addr{}, fmt.Errorf("prefix not found: %s", segment.ID)
	}
	return *first, nil
}

// admvpcAllocateMachineInterfaceSviIP is machine_interface::allocate_svi_ip
// (crates/api-db/src/machine_interface.rs:2777) on a single-prefix view of
// the segment: the lowest address of the prefix the IpAllocator
// (crates/api-db/src/ip_allocator.rs) still considers free under
// AddressSelectionStrategy::NextAvailableIp. Allocated are the gateway when
// the prefix contains it, the first `num_reserved` addresses, the network and
// broadcast addresses of a prefix large enough to have them, and every
// machine interface address inside the segment's prefixes
// (UsedAdminNetworkIpResolver::used_ips, machine_interface.rs:4755).
//
// Every allocated network is a single host address, so walking the prefix
// one address at a time is next_available_prefix's aligned search for a /32
// or /128.
func admvpcAllocateMachineInterfaceSviIP(ctx context.Context, tx *sql.Tx, segmentID string, prefix *netPrefix) (netip.Addr, error) {
	// lock_network_segments_exclusive (machine_interface.rs:2608): prevent
	// other allocations from happening concurrently in this network segment.
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1::text, 0))`, "network_segment."+segmentID); err != nil {
		return netip.Addr{}, err
	}
	rows, err := tx.QueryContext(ctx, `
SELECT mia.address
FROM network_prefixes np
JOIN machine_interface_addresses mia
  ON mia.address BETWEEN host(network(np.prefix))::inet
                     AND host(broadcast(np.prefix))::inet
WHERE np.segment_id = $1::uuid`, segmentID)
	if err != nil {
		return netip.Addr{}, err
	}
	allocated := map[netip.Addr]struct{}{}
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			rows.Close()
			return netip.Addr{}, err
		}
		addr, err := dbIP(text)
		if err != nil {
			rows.Close()
			return netip.Addr{}, err
		}
		if prefix.Prefix.Contains(addr) {
			allocated[addr] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return netip.Addr{}, err
	}
	if err := rows.Close(); err != nil {
		return netip.Addr{}, err
	}

	// build_allocated_networks (ip_allocator.rs:302).
	if prefix.NumReserved < 0 {
		return netip.Addr{}, fmt.Errorf("failed to get allocated IPs for prefix: %s (err: network prefix %s has negative reservation count %d)",
			prefix.Prefix, prefix.ID, prefix.NumReserved)
	}
	if prefix.Gateway != nil && prefix.Prefix.Contains(*prefix.Gateway) {
		allocated[*prefix.Gateway] = struct{}{}
	}
	network := prefix.Prefix.Masked().Addr()
	reserved := network
	for i := int32(0); i < prefix.NumReserved && reserved.IsValid() && prefix.Prefix.Contains(reserved); i++ {
		allocated[reserved] = struct{}{}
		reserved = reserved.Next()
	}
	width := network.BitLen()
	broadcast := admvpcBroadcast(prefix.Prefix)
	// IPv4: /30 or larger. IPv6: /126 or larger.
	if prefix.Prefix.Bits() < width-1 {
		allocated[network] = struct{}{}
		allocated[broadcast] = struct{}{}
	}

	// next_available_prefix (ip_allocator.rs:481).
	if prefix.Prefix.Bits() == width {
		if width == 128 {
			// An IPv6 /128 can allocate its single host address.
			if _, used := allocated[network]; !used {
				return network, nil
			}
			return netip.Addr{}, fmt.Errorf("prefix: %s has exhausted all address space", prefix.Prefix.Addr())
		}
		return netip.Addr{}, fmt.Errorf("failed to get next available for prefix: %s (err: requested prefix length (%d) must be greater than the network segment prefix length (%d))",
			prefix.Prefix, width, prefix.Prefix.Bits())
	}
	for candidate := network; candidate.IsValid() && prefix.Prefix.Contains(candidate); candidate = candidate.Next() {
		if _, used := allocated[candidate]; !used {
			return candidate, nil
		}
		if candidate == broadcast {
			break
		}
	}
	return netip.Addr{}, fmt.Errorf("prefix: %s has exhausted all address space", prefix.Prefix.Addr())
}

// admvpcBroadcast is `IpNetwork::broadcast`: the last address of the prefix.
func admvpcBroadcast(prefix netip.Prefix) netip.Addr {
	bytes := prefix.Masked().Addr().AsSlice()
	for bit := prefix.Bits(); bit < len(bytes)*8; bit++ {
		bytes[bit/8] |= 1 << (7 - bit%8)
	}
	addr, _ := netip.AddrFromSlice(bytes)
	return addr
}
