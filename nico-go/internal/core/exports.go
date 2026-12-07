package core

import (
	"context"
	"database/sql"
	"log/slog"
	"net/netip"
	"os"
	"slices"

	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// Exported entry points to the machine-interface and expected-machine ports
// in this package, for the site explorer and the machine creator, which run
// in the same process and must share them (crates/site-explorer/src/lib.rs
// calls the same `db::machine_interface` functions as the DHCP handler).
// Nothing here adds behaviour: each function calls the unexported port.

// --- admin-lock admission gate ----------------------------------------------

// AdmissionGate is the process-wide admin-lock admission gate
// (`machine_interface::admin_lock_admission`). DHCP, DiscoverMachine and
// machine creation take their permits from the one gate of the Server.
type AdmissionGate struct{ s *Server }

// AdminLockAdmission returns the Server's admission gate.
func (s *Server) AdminLockAdmission() *AdmissionGate { return &AdmissionGate{s: s} }

// Acquire is `admin_lock_admission`: wait for a permit; release returns it.
func (g *AdmissionGate) Acquire(ctx context.Context) (release func(), err error) {
	return g.s.admitAdminLock(ctx)
}

// Permits is `admin_lock_admission_permits`.
func (g *AdmissionGate) Permits() int {
	g.s.initAdmission()
	return cap(g.s.admission)
}

// initAdmission builds the gate on first use (the body of admitAdminLock's
// once).
func (s *Server) initAdmission() {
	s.admissionOnce.Do(func() {
		environment, set := os.LookupEnv("ADMIN_LOCK_ADMISSION")
		s.admission = make(chan struct{}, adminLockAdmissionPermitCount(s.cfg.AdminLockAdmissionPermits, environment, set))
	})
}

// --- admin address repair ---------------------------------------------------

// ReconcileAdminAddressesAfterCommit is
// `machine_interface::reconcile_admin_addresses_after_commit`: normalize a
// host's admin address ownership in its own transaction. It reports whether
// the externally visible active admin config changed.
func (s *Server) ReconcileAdminAddressesAfterCommit(ctx context.Context, hostMachineID string) (bool, error) {
	return s.reconcileAdminAddressesAfterCommit(ctx, hostMachineID)
}

// --- fixed-address preallocation --------------------------------------------

// PreallocateMachineInterface is
// `machine_interface::preallocate_machine_interface`.
func (s *Server) PreallocateMachineInterface(ctx context.Context, tx *sql.Tx, macAddress nettype.MAC, staticIP netip.Addr) error {
	return s.preallocateMachineInterface(ctx, tx, mac(macAddress), staticIP)
}

// PreallocateBmcMachineInterface is
// `machine_interface::preallocate_bmc_machine_interface`
// (crates/api-db/src/machine_interface.rs:1686).
func (s *Server) PreallocateBmcMachineInterface(ctx context.Context, tx *sql.Tx, macAddress nettype.MAC, staticIP netip.Addr) error {
	primary := false
	return s.preallocateMachineInterfaceWithOptions(ctx, tx, mac(macAddress), staticIP, preallocationOptions{
		interfaceType: "Bmc",
		primary:       &primary,
	})
}

// ExpectedInterface is `model::expected_machine::ExpectedInterface` with its
// enums by their serde names: Role is "host", "dpu_os", "dpu_bmc",
// "host_bmc" or "dpu_loopback"; IPAllocation is "" (None), "dynamic",
// "fixed" or "retained"; NetworkSegmentType is "tenant", "admin", "underlay"
// or "host_inband".
type ExpectedInterface struct {
	MacAddress         *nettype.MAC
	PhysicalIfname     *string
	LogicalIfname      *string
	Role               string
	IPAllocation       string
	NetworkSegmentType *string
	NicType            *string
	FixedIP            *netip.Addr
	FixedMask          *string
	FixedGateway       *netip.Addr
	Primary            *bool
}

func (e *ExpectedInterface) toModel() (expIface, bool) {
	i := expIface{PhysicalIfname: e.PhysicalIfname, LogicalIfname: e.LogicalIfname, NicType: e.NicType,
		FixedIP: e.FixedIP, FixedMask: e.FixedMask, FixedGateway: e.FixedGateway, Primary: e.Primary}
	if e.MacAddress != nil {
		m := mac(*e.MacAddress)
		i.MAC = &m
	}
	role := indexOf(roleNames[:], e.Role)
	alloc := indexOf(ipAllocNames[:], e.IPAllocation)
	if role < 0 || alloc < 0 {
		return i, false
	}
	i.Role, i.Alloc = ifaceRole(role), ipAlloc(alloc)
	if e.NetworkSegmentType != nil {
		k := indexOf(segTypeJSON[:], *e.NetworkSegmentType)
		if k < 0 {
			return i, false
		}
		v := int32(k)
		i.SegType = &v
	}
	return i, true
}

func ptrEq[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// expIfaceEqual is the derived `PartialEq` of `ExpectedInterface`.
func expIfaceEqual(a, b expIface) bool {
	return ptrEq(a.MAC, b.MAC) && ptrEq(a.PhysicalIfname, b.PhysicalIfname) && ptrEq(a.LogicalIfname, b.LogicalIfname) &&
		a.Role == b.Role && a.Alloc == b.Alloc && ptrEq(a.SegType, b.SegType) && ptrEq(a.NicType, b.NicType) &&
		ptrEq(a.FixedIP, b.FixedIP) && ptrEq(a.FixedMask, b.FixedMask) && ptrEq(a.FixedGateway, b.FixedGateway) &&
		ptrEq(a.Primary, b.Primary)
}

// expectedMachineFindForUpdateByID is `db::expected_machine::find_for_update`
// (crates/api-db/src/expected_machine.rs:469) with an id selector: the table
// lock, the row lock, then the loopback reservations hydrated as interfaces.
func expectedMachineFindForUpdateByID(ctx context.Context, tx *sql.Tx, id string) (*emData, error) {
	if _, err := tx.ExecContext(ctx, `LOCK TABLE expected_machines IN ROW EXCLUSIVE MODE`); err != nil {
		return nil, err
	}
	// The trailing column keeps scanExpectedMachine's row shape; Core reads
	// the reservations with the second query below.
	rows, err := tx.QueryContext(ctx, `SELECT id, bmc_mac_address, bmc_username, bmc_password, serial_number,
                fallback_dpu_serial_numbers, metadata_name, metadata_description, metadata_labels,
                sku_id, host_nics, rack_id, default_pause_ingestion_and_poweron, dpf_enabled,
                bmc_ip_address, bmc_retain_credentials, dpu_mode, bmc_ip_allocation,
                host_lifecycle_profile, server_name, '[]'::text
                FROM expected_machines WHERE id=$1::uuid FOR UPDATE`, id)
	if err != nil {
		return nil, err
	}
	var machine *emData
	if rows.Next() {
		if machine, err = scanExpectedMachine(rows); err != nil {
			rows.Close()
			return nil, err
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if machine == nil {
		return nil, nil
	}

	// expected_dpu_loopback_reservation::find_for_machine, then
	// `DpuLoopbackReservation::interfaces` (IPv4 before IPv6).
	reservations, err := tx.QueryContext(ctx, `SELECT dpu_oob_net0_mac_address, loopback_ipv4, loopback_ipv6 FROM expected_dpu_loopback_reservations WHERE host_bmc_mac_address = $1 ORDER BY dpu_oob_net0_mac_address`, machine.BmcMAC.hw())
	if err != nil {
		return nil, err
	}
	defer reservations.Close()
	for reservations.Next() {
		var m string
		var v4, v6 sql.NullString
		if err := reservations.Scan(&m, &v4, &v6); err != nil {
			return nil, err
		}
		dpuMAC, err := mustMAC(m)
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
			mm := dpuMAC
			machine.Ifaces = append(machine.Ifaces, expIface{MAC: &mm, Role: roleDpuLoopback, Alloc: allocFixed, FixedIP: &a})
		}
	}
	return machine, reservations.Err()
}

// TryPreallocateOne is `try_preallocate_one`
// (crates/site-explorer/src/lib.rs:3353): reconcile one generic
// fixed-address reservation in its own transaction. interfaceType is "Bmc"
// or "Data". A failure is logged and does not stop the caller's pass.
func (s *Server) TryPreallocateOne(ctx context.Context, macAddress nettype.MAC, ip netip.Addr, interfaceType, kind string) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		slog.Warn("Site-explorer preallocation: txn_begin failed", "error", err,
			"mac_address", macAddress.String(), "ip_address", ip.String(), "kind", kind)
		return
	}
	if interfaceType == "Bmc" {
		err = s.PreallocateBmcMachineInterface(ctx, tx, macAddress, ip)
	} else {
		err = s.PreallocateMachineInterface(ctx, tx, macAddress, ip)
	}
	if err != nil {
		_ = tx.Rollback()
		slog.Warn("Site-explorer preallocation skipped", "error", err,
			"mac_address", macAddress.String(), "ip_address", ip.String(), "kind", kind)
		return
	}
	if err := tx.Commit(); err != nil {
		slog.Warn("Site-explorer preallocation: commit failed", "error", err,
			"mac_address", macAddress.String(), "ip_address", ip.String(), "kind", kind)
	}
}

// TryApplyExpectedInterface is `try_apply_expected_interface`
// (crates/site-explorer/src/lib.rs:3432) after its two early returns, which
// the caller has taken (the interface has a MAC and resolves to Fixed): in
// one transaction, lock the stored expected machine, skip unless the
// declaration captured by the caller is still the current one, then
// `preallocate_expected_machine_interface`. expectedMachineID and
// bmcMacAddress identify the expected machine the caller read.
func (s *Server) TryApplyExpectedInterface(ctx context.Context, expectedMachineID *string, bmcMacAddress nettype.MAC, declared *ExpectedInterface) {
	if declared.MacAddress == nil {
		return
	}
	macAddress := declared.MacAddress.String()
	expected, ok := declared.toModel()
	if !ok {
		slog.Warn("Site-explorer expected-interface allocation skipped",
			"error", "expected interface has an unknown role, ip_allocation or network_segment_type", "mac_address", macAddress)
		return
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		slog.Warn("Site-explorer expected-interface allocation: txn_begin failed", "error", err, "mac_address", macAddress)
		return
	}
	rollback := func(reason string) {
		if err := tx.Rollback(); err != nil {
			slog.Warn("transaction rollback failed", "error", err, "reason", reason)
		}
	}

	// `find_for_update` with neither an id nor a BMC MAC is an
	// InvalidArgument error in Core.
	if expectedMachineID == nil {
		slog.Warn("Site-explorer expected-interface allocation: configuration lookup failed",
			"error", "either id or bmc_mac_address must be provided", "mac_address", macAddress)
		rollback("expected interface allocation lookup failed")
		return
	}
	current, err := expectedMachineFindForUpdateByID(ctx, tx, *expectedMachineID)
	if err != nil {
		slog.Warn("Site-explorer expected-interface allocation: configuration lookup failed",
			"error", err, "expected_machine_id", *expectedMachineID, "mac_address", macAddress)
		rollback("expected interface allocation lookup failed")
		return
	}
	if current == nil {
		rollback("expected machine deleted before allocation")
		return
	}

	var declarationMatches bool
	if mac(*declared.MacAddress) == current.BmcMAC {
		declarationMatches = expIfaceEqual(current.effectiveHostBmc(), expected)
	} else {
		declarationMatches = slices.ContainsFunc(current.Ifaces, func(i expIface) bool { return expIfaceEqual(i, expected) })
	}
	// Replace-all can reuse an ID for a different BMC MAC. That must not
	// authorize a declaration captured for the previous owner.
	if current.BmcMAC != mac(bmcMacAddress) || !declarationMatches {
		slog.Debug("Site-explorer expected-interface allocation: owner or declaration changed, skipping",
			"expected_machine_id", *expectedMachineID, "mac_address", macAddress)
		rollback("expected owner or interface declaration changed before allocation")
		return
	}

	if err := s.preallocateExpectedMachineInterface(ctx, tx, &expected); err != nil {
		_ = tx.Rollback()
		slog.Warn("Site-explorer expected-interface allocation skipped", "error", err, "mac_address", macAddress)
		return
	}
	if err := tx.Commit(); err != nil {
		slog.Warn("Site-explorer expected-interface allocation: commit failed", "error", err, "mac_address", macAddress)
	}
}
