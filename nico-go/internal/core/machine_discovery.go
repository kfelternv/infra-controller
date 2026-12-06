package core

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/asn1"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// DiscoverMachine is handlers::machine_discovery::discover_machine
// (crates/api-core/src/handlers/machine_discovery.rs:50).
//
// Not ported, answered Unimplemented before anything is written:
//   - attestation_enabled for a host (the attest-key bind challenge of
//     handlers::measured_boot),
//   - a DPU reporting LLDP switch data (dpu_to_network_device_map),
//   - resource pools bound to a remote provider (machine_discovery_pools.go).

// discSQLStateError is a gRPC status that keeps the SQLSTATE of the Postgres
// error it came from, for the `pg_sqlstate() == "55P03"` checks.
type discSQLStateError struct {
	st       error
	sqlstate string
}

func (e *discSQLStateError) Error() string              { return e.st.Error() }
func (e *discSQLStateError) GRPCStatus() *status.Status { s, _ := status.FromError(e.st); return s }

// discDbErr is dbErr keeping the SQLSTATE.
func discDbErr(err error) error {
	if err == nil {
		return nil
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return &discSQLStateError{st: dbErr(err), sqlstate: pg.Code}
	}
	return dbErr(err)
}

func discIsLockNotAvailable(err error) bool {
	var e *discSQLStateError
	return errors.As(err, &e) && e.sqlstate == "55P03"
}

// discStatus maps errors of the ported api-db functions and of machinedb.
func discStatus(err error) error {
	if err == nil {
		return nil
	}
	var pg *pgconn.PgError
	if _, isStatus := status.FromError(err); !isStatus && errors.As(err, &pg) {
		return &discSQLStateError{st: machineStatus(err), sqlstate: pg.Code}
	}
	return machineStatus(err)
}

func discDebugOptionIP(ip *netip.Addr) string {
	if ip == nil {
		return "None"
	}
	return "Some(" + ip.String() + ")"
}

// discDebugInterfaceID is `{:?}` of a MachineInterfaceId.
func discDebugInterfaceID(id string) string {
	return "MachineInterfaceId { uuid: " + id + " }"
}

func discSourceOwnerError() error {
	return permissionDenied("discovery source IP and selected interface do not identify one host")
}

func discNotAuthorized() error {
	return permissionDenied("machine discovery is not authorized for the selected interface")
}

func discBoolOr(v *bool, def bool) bool {
	if v == nil {
		return def
	}
	return *v
}

// discMachineID parses an interface's machine id column.
func discMachineID(id *string) (*machinemodel.MachineID, error) {
	if id == nil {
		return nil, nil
	}
	parsed, err := machinemodel.ParseMachineID(*id)
	if err != nil {
		return nil, internalf("%s", err)
	}
	return &parsed, nil
}

// discInterfaceModel is the part of the snapshot machine::get_or_create reads.
func discInterfaceModel(i *ifaceSnap) (machinemodel.MachineInterfaceSnapshot, error) {
	machineID, err := discMachineID(i.MachineID)
	if err != nil {
		return machinemodel.MachineInterfaceSnapshot{}, err
	}
	return machinemodel.MachineInterfaceSnapshot{
		ID:               machinemodel.UUID(i.ID),
		Hostname:         i.Hostname,
		PrimaryInterface: i.Primary,
		MacAddress:       machinemodel.MAC(i.MAC),
		BootInterfaceID:  i.BootInterfaceID,
		MachineID:        machineID,
		SegmentID:        machinemodel.UUID(i.SegmentID),
	}, nil
}

// --- expected DPU loopback reservations ----------------------------------------------

// discLoopbackReservation is DpuLoopbackReservation.
type discLoopbackReservation struct {
	MAC          mac
	LoopbackIPv4 *netip.Addr
	LoopbackIPv6 *netip.Addr
}

func discSameAddr(a, b *netip.Addr) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func discSameReservation(a, b *discLoopbackReservation) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.MAC == b.MAC && discSameAddr(a.LoopbackIPv4, b.LoopbackIPv4) && discSameAddr(a.LoopbackIPv6, b.LoopbackIPv6)
}

// discScanReservation is reservation_from_row
// (crates/api-db/src/expected_dpu_loopback_reservation.rs:36).
func discScanReservation(row *sql.Row) (*discLoopbackReservation, error) {
	var macText string
	var v4, v6 sql.NullString
	err := row.Scan(&macText, &v4, &v6)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r discLoopbackReservation
	if r.MAC, err = mustMAC(macText); err != nil {
		return nil, err
	}
	if v4.Valid {
		a, err := dbIP(v4.String)
		if err != nil {
			return nil, err
		}
		if !a.Is4() {
			return nil, fmt.Errorf("loopback_ipv4 holds a non-IPv4 address: %s", a)
		}
		r.LoopbackIPv4 = &a
	}
	if v6.Valid {
		a, err := dbIP(v6.String)
		if err != nil {
			return nil, err
		}
		if a.Is4() {
			return nil, fmt.Errorf("loopback_ipv6 holds a non-IPv6 address: %s", a)
		}
		r.LoopbackIPv6 = &a
	}
	return &r, nil
}

// discFindReservation is find_by_dpu_oob_net0_mac (:98).
func discFindReservation(ctx context.Context, q querier, m mac) (*discLoopbackReservation, error) {
	return discScanReservation(q.QueryRowContext(ctx, "SELECT dpu_oob_net0_mac_address, loopback_ipv4, loopback_ipv6 "+
		"FROM expected_dpu_loopback_reservations "+
		"WHERE dpu_oob_net0_mac_address = $1", m.hw()))
}

// discFindReservationForUpdate is find_by_dpu_oob_net0_mac_for_update (:131).
func discFindReservationForUpdate(ctx context.Context, tx *sql.Tx, m mac) (*discLoopbackReservation, error) {
	// lock_inventory (:172)
	if err := execOnly(ctx, tx, "LOCK TABLE expected_machines IN ROW EXCLUSIVE MODE"); err != nil {
		return nil, err
	}
	return discScanReservation(tx.QueryRowContext(ctx, "SELECT dpu_oob_net0_mac_address, loopback_ipv4, loopback_ipv6 "+
		"FROM expected_dpu_loopback_reservations "+
		"WHERE dpu_oob_net0_mac_address = $1 "+
		"FOR UPDATE", m.hw()))
}

// --- the caller interface ----------------------------------------------------------------

// discFindOptionalForUpdateByIP is machine_interface::find_optional_for_update_by_ip
// (crates/api-db/src/machine_interface.rs:2807).
func discFindOptionalForUpdateByIP(ctx context.Context, tx *sql.Tx, remoteIP netip.Addr) (*ifaceSnap, error) {
	rows, err := tx.QueryContext(ctx, `
        SELECT mi.id
        FROM machine_interface_addresses mia
        JOIN machine_interfaces mi ON mi.id = mia.interface_id
        WHERE mia.address = $1::inet
        FOR UPDATE OF mi
    `, remoteIP)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	switch len(ids) {
	case 0:
		return nil, nil
	case 1:
		var owner string
		err := tx.QueryRowContext(ctx, `SELECT interface_id FROM machine_interface_addresses
                WHERE interface_id = $1 AND address = $2::inet FOR UPDATE`, ids[0], remoteIP).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return interfaceFindOne(ctx, tx, ids[0])
	}
	return nil, internalf("multiple machine interfaces map to discovery IP %s", remoteIP)
}

// discFindForUpdateIfMatchesInstanceIP is
// machine_interface::find_for_update_if_matches_instance_ip (:2881).
func discFindForUpdateIfMatchesInstanceIP(ctx context.Context, tx *sql.Tx, interfaceID string, remoteIP netip.Addr) (*ifaceSnap, error) {
	list, err := scanInterfaces(tx.QueryContext(ctx, interfaceSnapshotSQL+`
        JOIN instances i ON i.machine_id = mi.machine_id
        WHERE mi.id = $1
          AND EXISTS (
              SELECT 1
              FROM instance_addresses matching_address
              WHERE matching_address.instance_id = i.id
                AND matching_address.address = $2::inet
          )
          AND NOT EXISTS (
              SELECT 1
              FROM instance_addresses owner
              WHERE owner.address = $2::inet
                AND owner.instance_id != i.id
          )
        FOR UPDATE OF mi, i
        `, interfaceID, remoteIP))
	if err != nil {
		return nil, err
	}
	switch len(list) {
	case 0:
		return nil, nil
	case 1:
		return &list[0], nil
	}
	return nil, internalf("multiple instances map discovery IP %s to interface %s", remoteIP, interfaceID)
}

// discDiscoveryInterface is discovery_interface (:890).
func discDiscoveryInterface(ctx context.Context, tx *sql.Tx, secureRemoteIP *netip.Addr, directInterfaceID, machineInterfaceID *string) (*ifaceSnap, error) {
	if secureRemoteIP != nil {
		if directInterfaceID != nil {
			iface, err := discFindOptionalForUpdateByIP(ctx, tx, *secureRemoteIP)
			if err != nil {
				return nil, discStatus(err)
			}
			if iface == nil || iface.ID != *directInterfaceID {
				slog.Warn("discovery source interface changed during authentication",
					"machine_interface_id", *directInterfaceID, "remote_ip", secureRemoteIP.String())
				return nil, discSourceOwnerError()
			}
			return iface, nil
		}
		if machineInterfaceID == nil {
			return nil, invalidArg("no machine_interface found for client IP address, and no machine_interface_id was provided")
		}
		iface, err := discFindForUpdateIfMatchesInstanceIP(ctx, tx, *machineInterfaceID, *secureRemoteIP)
		if err != nil {
			return nil, discStatus(err)
		}
		if iface == nil {
			slog.Error("potential machine impersonation attempt: caller-provided machine_interface_id does not belong to this remote IP, or the IP has ambiguous overlay ownership",
				"machine_interface_id", *machineInterfaceID, "remote_ip", secureRemoteIP.String())
			return nil, discSourceOwnerError()
		}
		return iface, nil
	}
	if machineInterfaceID == nil {
		return nil, invalidArg("machine_interface_id is required for insecure discovery")
	}
	iface, err := interfaceFindOne(ctx, tx, *machineInterfaceID)
	if err != nil {
		return nil, discStatus(err)
	}
	slog.Warn("Allowing insecure discovery: trusting caller-provided machine_interface_id. This is for integration tests only and must not be done in production.",
		"machine_interface_id", *machineInterfaceID)
	return iface, nil
}

// discDiscoveryAuthorized is discovery_authorized (:951).
func discDiscoveryAuthorized(callerMachineID *machinemodel.MachineID, stable machinemodel.MachineID, isDpu, createMachine, siteExplorerCreatesMachines bool) bool {
	switch {
	case callerMachineID != nil && *callerMachineID == stable:
		return true
	case callerMachineID != nil && callerMachineID.MachineType().IsPredictedHost() && stable.MachineType().IsHost():
		return true
	case callerMachineID == nil && isDpu && createMachine:
		return !siteExplorerCreatesMachines
	}
	return false
}

// --- admin segment locks --------------------------------------------------------------------

type discAdminSegmentLocks int

const (
	discLocksNone discAdminSegmentLocks = iota
	discLocksAllocation
	discLocksExclusive
)

// discAdminSegmentLocksForDiscovery is admin_segment_locks_for_discovery (:1010).
func (s *Server) discAdminSegmentLocksForDiscovery(ctx context.Context, hw *explorermodel.HardwareInfo, callerMachineID *machinemodel.MachineID, siteExplorerCreatesMachines bool) (discAdminSegmentLocks, error) {
	if hw.IsDpu() {
		hostMAC, err := hw.FactoryMacAddress()
		if err != nil {
			return discLocksNone, nil
		}
		// machine_interface::mac_address_has_machine (:379)
		var attached bool
		if err := s.db.QueryRowContext(ctx,
			"SELECT EXISTS(SELECT 1 FROM machine_interfaces WHERE mac_address = $1 AND machine_id IS NOT NULL)",
			mac(hostMAC).hw()).Scan(&attached); err != nil {
			return discLocksNone, discDbErr(err)
		}
		switch {
		case attached:
			return discLocksNone, nil
		case siteExplorerCreatesMachines:
			return discLocksAllocation, nil
		}
		return discLocksExclusive, nil
	}
	if callerMachineID != nil {
		switch callerMachineID.MachineType() {
		case machinemodel.MachineTypeHost:
			return discLocksNone, nil
		case machinemodel.MachineTypePredictedHost:
			return discLocksAllocation, nil
		}
	}
	return discLocksExclusive, nil
}

// --- the DPU-backed host interface -----------------------------------------------------------

// discCreateHostMachineDpuInterfaceProactively is
// machine_interface::create_host_machine_dpu_interface_proactively (:3209).
func (s *Server) discCreateHostMachineDpuInterfaceProactively(ctx context.Context, tx *sql.Tx, hw *explorermodel.HardwareInfo, dpuID machinemodel.MachineID, adminFnnEnabled bool) (*ifaceSnap, error) {
	// network_segment::admin (network_segment.rs:1293)
	adminNetworks, err := scanSegments(tx.QueryContext(ctx, segmentSnapshotSQL+" WHERE network_segment_type = 'admin' ORDER BY ns.id"))
	if err != nil {
		return nil, discStatus(err)
	}
	if len(adminNetworks) == 0 {
		return nil, dbErr(sql.ErrNoRows)
	}
	adminNetworks = retainSegments(adminNetworks, func(network *netSegment) bool {
		if len(network.Prefixes) == 0 {
			return false
		}
		anyV4 := false
		for i := range network.Prefixes {
			p := &network.Prefixes[i]
			if p.Prefix.Addr().Is4() {
				anyV4 = true
				if p.Gateway == nil {
					return false
				}
			}
		}
		return adminFnnEnabled || anyV4
	})
	if len(adminNetworks) == 0 {
		// DatabaseError::AdminNetworkNotConfigured
		return nil, status.Error(codes.Internal, "admin network is not configured")
	}

	factoryMAC, err := hw.FactoryMacAddress()
	if err != nil {
		return nil, status.Error(codes.Internal, "hardware info error: "+err.Error())
	}
	hostMAC := mac(factoryMAC)

	interfaces, err := interfacesByMAC(ctx, tx, hostMAC)
	if err != nil {
		return nil, discStatus(err)
	}
	var machineInterface *ifaceSnap
	switch len(interfaces) {
	case 0:
		for i := range adminNetworks {
			// validate_dynamic_allocation (:1635)
			if adminNetworks[i].AllocationStrategy == "reserved" {
				return nil, reservedSegmentError(&adminNetworks[i], hostMAC)
			}
		}
		// create (:2090): Automatic, InterfaceType::Data, AllocationType::Dhcp
		created, err := s.createDynamic(ctx, tx, adminNetworks, hostMAC, true, "Data", "dhcp")
		if err != nil {
			return nil, discStatus(err)
		}
		if machineInterface, err = s.restoreRetainedBootInterface(ctx, tx, created); err != nil {
			return nil, discStatus(err)
		}
	case 1:
		machineInterface = &interfaces[0]
		if err := reconcileInterfaceSegmentCandidates(ctx, tx, machineInterface, adminNetworks); err != nil {
			return nil, discStatus(err)
		}
	default:
		slog.Warn("Unexpected number of host admin interfaces for DPU topology MAC",
			"mac_address", hostMAC.String(), "matching_interface_count", len(interfaces), "expected_interface_count", 1)
		return nil, discStatus(&duplicateMACError{hostMAC})
	}
	if err := discAssociateInterfaceWithDpuMachine(ctx, tx, machineInterface.ID, dpuID); err != nil {
		return nil, err
	}
	return machineInterface, nil
}

// discAssociateInterfaceWithDpuMachine is
// machine_interface::associate_interface_with_dpu_machine (:411).
func discAssociateInterfaceWithDpuMachine(ctx context.Context, tx *sql.Tx, interfaceID string, dpuID machinemodel.MachineID) error {
	var id string
	err := tx.QueryRowContext(ctx,
		"UPDATE machine_interfaces SET attached_dpu_machine_id=$1 where id=$2::uuid RETURNING id",
		dpuID.String(), interfaceID).Scan(&id)
	return discDbErr(err)
}

// discHostHasPrimary is `find_by_machine_ids(..)[id].any(primary_interface)`
// (:791): a non-BMC primary interface of the machine.
func discHostHasPrimary(ctx context.Context, tx *sql.Tx, machineID machinemodel.MachineID) (bool, error) {
	list, err := scanInterfaces(tx.QueryContext(ctx, interfaceSnapshotSQL+" WHERE mi.machine_id=ANY($1)", "{"+machineID.String()+"}"))
	if err != nil {
		return false, err
	}
	for i := range list {
		if list[i].InterfaceType != "Bmc" && list[i].Primary {
			return true, nil
		}
	}
	return false, nil
}

// --- EK certificate status ------------------------------------------------------------------

const discEkStatusColumns = "ek_sha256, serial_num, signing_ca_found, issuer, issuer_access_info, machine_id"

// discRawSerialAsString is X509Certificate::raw_serial_as_string: the bytes
// of the serial INTEGER as lower-case hex joined with ':'.
func discRawSerialAsString(cert *x509.Certificate) string {
	var tbs asn1.RawValue
	if _, err := asn1.Unmarshal(cert.RawTBSCertificate, &tbs); err != nil {
		return ""
	}
	rest := tbs.Bytes
	var field asn1.RawValue
	var err error
	if rest, err = asn1.Unmarshal(rest, &field); err != nil {
		return ""
	}
	if field.Class == asn1.ClassContextSpecific && field.Tag == 0 {
		// the explicit version; the serial follows
		if _, err = asn1.Unmarshal(rest, &field); err != nil {
			return ""
		}
	}
	parts := make([]string, len(field.Bytes))
	for i, b := range field.Bytes {
		parts[i] = fmt.Sprintf("%02x", b)
	}
	return strings.Join(parts, ":")
}

// discMatchInsertNewEkCertStatusAgainstCA is
// attestation::match_insert_new_ek_cert_status_against_ca
// (crates/api-core/src/attestation/tpm_ca_cert.rs:51). Certificates are
// parsed and the signature is checked with crypto/x509 where Core uses
// x509-parser, so the text after "could not parse EK cert: " and the set of
// accepted signature algorithms are Go's.
func discMatchInsertNewEkCertStatusAgainstCA(ctx context.Context, tx *sql.Tx, ekCertDER []byte, machineID machinemodel.MachineID) error {
	ekCert, err := x509.ParseCertificate(ekCertDER)
	if err != nil {
		return invalidArg("could not parse EK cert: %s", err)
	}
	foundSigningCA := false
	var caID *int32

	// tpm_ca_certs::get_by_subject
	var (
		id                     int32
		notBefore, notAfter    any
		caCertDER, certSubject []byte
	)
	err = tx.QueryRowContext(ctx,
		"SELECT id, not_valid_before, not_valid_after, ca_cert_der, cert_subject FROM tpm_ca_certs WHERE cert_subject = ($1)",
		ekCert.RawIssuer).Scan(&id, &notBefore, &notAfter, &caCertDER, &certSubject)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		slog.Info("No CA certificate found for EK certificate", "ek_certificate_serial", discRawSerialAsString(ekCert))
	case err != nil:
		return discDbErr(err)
	default:
		caCert, perr := x509.ParseCertificate(caCertDER)
		if perr != nil {
			return invalidArg("could not parse CA cert: %s", perr)
		}
		if verr := caCert.CheckSignature(ekCert.SignatureAlgorithm, ekCert.RawTBSCertificate, ekCert.Signature); verr == nil {
			foundSigningCA = true
			caID = &id
		} else {
			slog.Error("Could not verify signature for EK certificate",
				"ek_certificate_serial", discRawSerialAsString(ekCert), "error", verr)
		}
	}

	sum := sha256.Sum256(ekCertDER)
	var caIDArg any
	if caID != nil {
		caIDArg = *caID
	}

	// ek_cert_verification_status::get_by_ek_sha256
	rows, err := tx.QueryContext(ctx,
		"SELECT "+discEkStatusColumns+" FROM ek_cert_verification_status WHERE ek_sha256 = ($1)", sum[:])
	if err != nil {
		return discDbErr(err)
	}
	exists := rows.Next()
	if err := seedCloseRows(rows); err != nil {
		return err
	}
	if exists {
		// update_ca_verification_status
		rows, err := tx.QueryContext(ctx,
			"UPDATE ek_cert_verification_status SET signing_ca_found=$1, ca_id=$2 WHERE ek_sha256=$3 RETURNING "+discEkStatusColumns,
			foundSigningCA, caIDArg, sum[:])
		if err != nil {
			return discDbErr(err)
		}
		return seedCloseRows(rows)
	}

	accessInfo := "Authority Information Access X.509 Extension (1.3.6.1.5.5.7.1.1) URI is not present in the EK certificate"
	if n := len(ekCert.IssuingCertificateURL); n > 0 {
		accessInfo = ekCert.IssuingCertificateURL[n-1]
	}
	// insert
	rows, err = tx.QueryContext(ctx,
		"INSERT INTO ek_cert_verification_status VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING "+discEkStatusColumns,
		sum[:], discRawSerialAsString(ekCert), foundSigningCA, caIDArg, ekCert.RawIssuer, accessInfo, machineID.String())
	if err != nil {
		return discDbErr(err)
	}
	return seedCloseRows(rows)
}

// --- the handler ---------------------------------------------------------------------------

func (s *Server) DiscoverMachine(ctx context.Context, req *pb.MachineDiscoveryInfo) (*pb.MachineDiscoveryResult, error) {
	cfg := s.cfg.Discovery
	remoteIP := callerFrom(ctx).RemoteIP
	reporter := req.GetDiscoveryReporter()

	discoveryData := req.GetInfo()
	if discoveryData == nil {
		return nil, invalidArg("discovery data is not populated")
	}
	attestKeyInfo := discoveryData.GetAttestKeyInfo()
	hardware, err := discHardwareFromProto(discoveryData)
	if err != nil {
		return nil, err
	}
	hw := hardware.Info
	isDpu := hw.IsDpu()

	if cfg.AttestationEnabled && !isDpu && attestKeyInfo == nil {
		return nil, invalidArg("AttestKeyInfo is not populated")
	}

	stableExplorerID, err := explorermodel.MachineIDFromHardwareInfo(hw)
	if err != nil {
		return nil, invalidArg("insufficient HardwareInfo to derive a stable machine ID from DiscoverMachine call by %s: %s",
			discDebugOptionIP(remoteIP), err)
	}
	stableMachineID, err := machinemodel.ParseMachineID(stableExplorerID.String())
	if err != nil {
		return nil, internalf("%s", err)
	}

	// Unported paths are refused here, before any write.
	if cfg.AttestationEnabled && !isDpu {
		return nil, unimplemented("DiscoverMachine: attestation_enabled for a host (measured_boot::create_attest_key_bind_challenge) is not ported")
	}
	if isDpu && hw.DpuInfo != nil && len(hw.DpuInfo.Switches) > 0 {
		return nil, unimplemented("DiscoverMachine: DPU LLDP switch data (dpu_to_network_device_map::create_dpu_network_device_association) is not ported")
	}

	nvlinkInfo := ""
	if hardware.mnnvlCapable && len(hardware.GpuPlatformInfos) > 0 && cfg.NvlinkEnabled {
		if nvlinkInfo, err = discNvlinkInfoFromGpuPlatformInfos(hardware.GpuPlatformInfos); err != nil {
			return nil, internalf("%s", err)
		}
	}

	var secureRemoteIP *netip.Addr
	if !cfg.AllowInsecureDiscovery {
		if remoteIP == nil {
			return nil, invalidArg("could not determine client IP address for discovery")
		}
		secureRemoteIP = remoteIP
	}

	var requestInterfaceID *string
	if id := req.GetMachineInterfaceId(); id != nil {
		parsed, ok := parseUUID(id.GetValue())
		if !ok {
			return nil, invalidArg("invalid machine_interface_id: %s", id.GetValue())
		}
		requestInterfaceID = &parsed
	}

	// db::machine_interface::admin_lock_admission
	releaseAdmission, err := s.admitAdminLock(ctx)
	if err != nil {
		return nil, err
	}
	admitted := true
	release := func() {
		if admitted {
			releaseAdmission()
			admitted = false
		}
	}
	defer release()

	var directInterface *ifaceSnap
	if secureRemoteIP != nil {
		err := s.inTx(ctx, func(tx *sql.Tx) error {
			iface, err := interfaceByIP(ctx, tx, *secureRemoteIP)
			if err != nil {
				return discStatus(err)
			}
			if iface != nil {
				owner, err := findOverlayAddressOwner(ctx, tx, *secureRemoteIP)
				switch {
				case errors.Is(err, errOverlayAmbiguous):
					slog.Warn("discovery source IP matches unrelated underlay and overlay owners",
						"machine_interface_id", iface.ID, "remote_ip", secureRemoteIP.String())
					return discSourceOwnerError()
				case err != nil:
					return discStatus(err)
				case owner != nil && !isSameHostInbandInterface(iface, owner):
					slog.Warn("discovery source IP matches unrelated underlay and overlay owners",
						"machine_interface_id", iface.ID, "remote_ip", secureRemoteIP.String())
					return discSourceOwnerError()
				}
			}
			directInterface = iface
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	var directInterfaceID *string
	if directInterface != nil {
		directInterfaceID = &directInterface.ID
	}

	siteExplorerCreatesMachines := discBoolOr(cfg.SiteExplorerCreateMachines, true)

	var callerMachineIDText *string
	switch {
	case directInterface != nil:
		callerMachineIDText = directInterface.MachineID
	case requestInterfaceID != nil:
		iface, err := interfaceFindOne(ctx, s.db, *requestInterfaceID)
		var none *findOneNoResultsError
		switch {
		case errors.As(err, &none):
		case err != nil:
			return nil, discStatus(err)
		default:
			callerMachineIDText = iface.MachineID
		}
	}
	callerMachineID, err := discMachineID(callerMachineIDText)
	if err != nil {
		return nil, err
	}
	var predictedHostID *machinemodel.HostMachineID
	if !isDpu && callerMachineID != nil && callerMachineID.MachineType().IsPredictedHost() {
		predictedHostID = &machinemodel.HostMachineID{MachineID: *callerMachineID}
	}

	var (
		dpuLoopback    *discPreparedLoopback
		dpuAsn         *discPreparedAsn
		loopbackIntent *discLoopbackIntent
	)
	if isDpu {
		var interfaceMAC mac
		var reservation *discLoopbackReservation
		err := s.inTx(ctx, func(preflight *sql.Tx) error {
			iface, err := discDiscoveryInterface(ctx, preflight, secureRemoteIP, directInterfaceID, requestInterfaceID)
			if err != nil {
				return err
			}
			ifaceMachineID, err := discMachineID(iface.MachineID)
			if err != nil {
				return err
			}
			if !discDiscoveryAuthorized(ifaceMachineID, stableMachineID, true, req.GetCreateMachine(), siteExplorerCreatesMachines) {
				return discNotAuthorized()
			}
			if _, err := hw.FactoryMacAddress(); err != nil {
				return status.Error(codes.Internal, "hardware info error: "+err.Error())
			}
			if siteExplorerCreatesMachines || !req.GetCreateMachine() {
				dpuID, err := stableMachineID.AsDpu()
				if err != nil {
					return status.Error(codes.Internal, err.Error())
				}
				found, err := machinedb.FindDpuID(ctx, preflight, dpuID)
				if err != nil {
					return discStatus(err)
				}
				if !found {
					if siteExplorerCreatesMachines {
						return invalidArg("machine id %s was not discovered by site-explorer", stableMachineID)
					}
					return invalidArg("machine id %s not found", stableMachineID)
				}
			}
			if req.GetCreateMachine() {
				if reservation, err = discFindReservation(ctx, preflight, iface.MAC); err != nil {
					return discStatus(err)
				}
			}
			interfaceMAC = iface.MAC
			return nil
		})
		if err != nil {
			return nil, err
		}
		release()

		var requestedV4, requestedV6 *netip.Addr
		if reservation != nil {
			requestedV4, requestedV6 = reservation.LoopbackIPv4, reservation.LoopbackIPv6
		}
		// Core runs the two preparations concurrently. Integrated
		// preparation reserves nothing, so there is nothing to cancel when
		// one of them fails.
		loopback, loopbackErr := s.discPrepareLoopback(ctx, stableMachineID, requestedV4, requestedV6)
		asn, asnErr := s.discPrepareAsn(ctx, stableMachineID)
		if loopbackErr != nil {
			if discIsLockNotAvailable(loopbackErr) {
				return nil, unavailable("machine network group for %s is busy; retry discovery", stableMachineID)
			}
			return nil, loopbackErr
		}
		if asnErr != nil {
			return nil, asnErr
		}
		dpuLoopback, dpuAsn = loopback, asn
		if req.GetCreateMachine() {
			loopbackIntent = &discLoopbackIntent{mac: interfaceMAC, reservation: reservation}
		}
	}

	if !admitted {
		// acquire_admin_admission: Integrated preparation holds no provider
		// reservation, so the wait is unbounded.
		if releaseAdmission, err = s.admitAdminLock(ctx); err != nil {
			return nil, err
		}
		admitted = true
	}

	adminSegmentLocks, err := s.discAdminSegmentLocksForDiscovery(ctx, hw, callerMachineID, siteExplorerCreatesMachines)
	if err != nil {
		return nil, err
	}

	var (
		callerInterface  *ifaceSnap
		machineID        machinemodel.MachineID
		dpuHostMachineID *machinemodel.MachineID
	)
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		if loopbackIntent != nil {
			current, err := discFindReservationForUpdate(ctx, tx, loopbackIntent.mac)
			if err != nil {
				return discStatus(err)
			}
			if !discSameReservation(current, loopbackIntent.reservation) {
				return failedPrecondition("DPU loopback reservation changed during preparation; retry")
			}
		}

		switch adminSegmentLocks {
		case discLocksAllocation:
			if _, err := adminrecLoadAndLockAllAdminSegments(ctx, tx); err != nil {
				return discStatus(err)
			}
		case discLocksExclusive:
			if err := primifLockAllAdminSegments(ctx, tx); err != nil {
				return discStatus(err)
			}
		}
		if predictedHostID != nil {
			if err := machinedb.LockRowsForStableIDSync(ctx, tx, *predictedHostID); err != nil {
				return discStatus(err)
			}
		}

		var err error
		if callerInterface, err = discDiscoveryInterface(ctx, tx, secureRemoteIP, directInterfaceID, requestInterfaceID); err != nil {
			return err
		}
		if loopbackIntent != nil && callerInterface.MAC != loopbackIntent.mac {
			return failedPrecondition("DPU discovery interface MAC changed during preparation; retry")
		}
		currentMachineID, err := discMachineID(callerInterface.MachineID)
		if err != nil {
			return err
		}
		if !isDpu && currentMachineID != nil && currentMachineID.MachineType().IsPredictedHost() &&
			(predictedHostID == nil || predictedHostID.MachineID != *currentMachineID) {
			return failedPrecondition("machine id of InterfaceId %s changed during discovery; retry", discDebugInterfaceID(callerInterface.ID))
		}

		if !discDiscoveryAuthorized(currentMachineID, stableMachineID, isDpu, req.GetCreateMachine(), siteExplorerCreatesMachines) {
			return discNotAuthorized()
		}

		if dpuLoopback != nil {
			if err := dpuLoopback.checkIdentity(ctx, tx); err != nil {
				return err
			}
		}
		if dpuAsn != nil {
			if err := dpuAsn.checkIdentity(ctx, tx); err != nil {
				return err
			}
		}

		hasEkCert := hw.TpmEkCertificate != nil
		if !isDpu && !hasEkCert && discBoolOr(cfg.TpmRequired, true) {
			return invalidArg("ignoring DiscoverMachine request for non-tpm enabled host with InterfaceId %s", discDebugInterfaceID(callerInterface.ID))
		} else if !isDpu && hasEkCert {
			if err := discMatchInsertNewEkCertStatusAgainstCA(ctx, tx, hw.TpmEkCertificate, stableMachineID); err != nil {
				return err
			}
		}

		if !isDpu && !hasEkCert && stableMachineID.Source() == machinemodel.MachineIDSourceProductBoardChassisSerial &&
			currentMachineID != nil && currentMachineID.Source() == machinemodel.MachineIDSourceTpm &&
			currentMachineID.MachineType().IsHost() {
			return failedPrecondition("TPM EK certificate missing for host discovery on InterfaceId %s; refusing to derive serial-based machine id %s for existing TPM-derived machine id %s",
				discDebugInterfaceID(callerInterface.ID), stableMachineID, currentMachineID)
		}

		if isDpu {
			withDpus := machinedb.MachineSearchConfig{IncludeDpus: true}
			if siteExplorerCreatesMachines {
				existing, err := machinedb.FindOne(ctx, tx, stableMachineID, withDpus)
				if err != nil {
					return discStatus(err)
				}
				if existing == nil {
					return invalidArg("machine id %s was not discovered by site-explorer", stableMachineID)
				}
			}
			var dbMachine *machinemodel.Machine
			if req.GetCreateMachine() {
				ifaceModel, err := discInterfaceModel(callerInterface)
				if err != nil {
					return err
				}
				if dbMachine, err = machinedb.GetOrCreate(ctx, tx, nil, stableMachineID, ifaceModel); err != nil {
					return discStatus(err)
				}
				if err := discAssociateInterfaceWithDpuMachine(ctx, tx, callerInterface.ID, stableMachineID); err != nil {
					return err
				}
			} else {
				if dbMachine, err = machinedb.FindOne(ctx, tx, stableMachineID, withDpus); err != nil {
					return discStatus(err)
				}
				if dbMachine == nil {
					return invalidArg("machine id %s not found", stableMachineID)
				}
			}
			machineID = dbMachine.ID
		} else {
			stableHostID, err := stableMachineID.AsHost()
			if err != nil || !stableHostID.IsStable() {
				return invalidArg("machine id %s is not a stable host machine id", stableMachineID)
			}
			var currentHostID *machinemodel.HostMachineID
			if currentMachineID != nil {
				host, err := currentMachineID.AsHost()
				if err != nil {
					return internalf("%s", err)
				}
				currentHostID = &host
			}
			synced, err := machinedb.TrySyncStableIDWithCurrentMachineIDForHost(ctx, tx, currentHostID, stableHostID)
			if err != nil {
				return discStatus(err)
			}
			machineID = synced.MachineID
		}

		if _, err := machinedb.CreateOrUpdateTopologyWithBomValidation(ctx, tx, stableMachineID, hw, cfg.BomValidationEnabled); err != nil {
			return discStatus(err)
		}

		if machineID.IsDpu() {
			dpuMachineID, err := machineID.AsDpu()
			if err != nil {
				return internalf("%s", err)
			}
			machineInterface, err := s.discCreateHostMachineDpuInterfaceProactively(ctx, tx, hw, machineID, cfg.FnnAdminVpcEnabled)
			if err != nil {
				return err
			}

			if dpuLoopback != nil {
				if err := s.discAttachLoopback(ctx, tx, dpuLoopback); err != nil {
					if discIsLockNotAvailable(err) {
						slog.Warn("discovery network group write is busy", "dpu_machine_id", dpuMachineID.String(), "error", err)
						return unavailable("machine network group for %s is busy; retry discovery", dpuMachineID)
					}
					return err
				}
			}
			if dpuAsn != nil {
				if err := s.discAttachAsn(ctx, tx, dpuAsn); err != nil {
					return err
				}
			}

			var hostMachineID machinemodel.MachineID
			if existing, err := discMachineID(machineInterface.MachineID); err != nil {
				return err
			} else if existing != nil {
				hostMachineID = *existing
			} else {
				predictedExplorerID, err := explorermodel.HostIDFromDpuHardwareInfo(hw)
				if err != nil {
					return invalidArg("hardware info missing: %s", err)
				}
				predictedMachineID, err := machinemodel.ParseMachineID(predictedExplorerID.String())
				if err != nil {
					return internalf("%s", err)
				}
				hostHasPrimary, err := discHostHasPrimary(ctx, tx, predictedMachineID)
				if err != nil {
					return discStatus(err)
				}
				if hostHasPrimary && machineInterface.Primary {
					if err := setPrimaryInterface(ctx, tx, machineInterface.ID, false); err != nil {
						return discStatus(err)
					}
				}
				ifaceModel, err := discInterfaceModel(machineInterface)
				if err != nil {
					return err
				}
				// Core passes the common pools here; machine creation only
				// uses them for a DPU, and this machine is a predicted host.
				proactive, err := machinedb.GetOrCreate(ctx, tx, nil, predictedMachineID, ifaceModel)
				if err != nil {
					return discStatus(err)
				}
				proactiveHostID, err := proactive.ID.AsHost()
				if err != nil {
					return internalf("%s", err)
				}
				locked, err := machinedb.TryLockByIDForNoKeyUpdate(ctx, tx, proactiveHostID.MachineID)
				if err != nil {
					return discStatus(err)
				}
				if !locked {
					return unavailable("discovery state for host %s is busy or missing; retry discovery", proactiveHostID)
				}
				if locked, err = machinedb.TryLockMachineStateHistory(ctx, tx, proactiveHostID.MachineID); err != nil {
					return discStatus(err)
				}
				if !locked {
					return unavailable("discovery state history for host %s is busy; retry discovery", proactiveHostID)
				}
				state := machinemodel.ManagedHostStateDPUInit{DpuStates: machinemodel.DpuInitStates{
					States: map[machinemodel.DpuMachineID]machinemodel.DpuInitState{dpuMachineID: machinemodel.DpuInitStateInit{}},
				}}
				if err := machinedb.UpdateState(ctx, tx, proactiveHostID, state); err != nil {
					return discStatus(err)
				}
				slog.Info("Created host machine proactively",
					"machine_interface_id", machineInterface.ID, "machine_id", proactive.ID.String())
				hostMachineID = proactive.ID
			}
			dpuHostMachineID = &hostMachineID
		}

		if nvlinkInfo != "" {
			if err := machinedb.UpdateNvlinkInfo(ctx, tx, machineID, nvlinkInfo); err != nil {
				return discStatus(err)
			}
		}
		if reporter == pb.MachineDiscoveryReporter_MACHINE_DISCOVERY_REPORTER_SCOUT && req.DiscoveryReporterVersion != nil &&
			*req.DiscoveryReporterVersion != "" {
			if err := machinedb.UpdateLastScoutObservedVersion(ctx, tx, stableMachineID, *req.DiscoveryReporterVersion); err != nil {
				return discStatus(err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// The reconcile runs in a transaction of its own after the commit; its
	// failure never rejects the committed discovery.
	var reconciledHostMachineID *machinemodel.MachineID
	switch {
	case dpuHostMachineID != nil:
		reconciledHostMachineID = dpuHostMachineID
	case predictedHostID != nil:
		reconciledHostMachineID = &machineID
	}
	if reconciledHostMachineID != nil {
		if _, err := s.reconcileAdminAddressesAfterCommit(ctx, reconciledHostMachineID.String()); err != nil {
			// HostAdminAddressReconcileFailed (the metric is not ported)
			slog.Warn("Could not reconcile host admin addresses after discovery",
				"host_machine_id", reconciledHostMachineID.String(), "error", err)
		}
	}
	release()

	if reporter == pb.MachineDiscoveryReporter_MACHINE_DISCOVERY_REPORTER_SCOUT && !isDpu {
		hostID, err := stableMachineID.AsHost()
		if err != nil || !hostID.IsStable() {
			slog.Warn("Could not derive a stable host ID for scout boot interface selection after discovery",
				"machine_id", stableMachineID.String())
		} else if reconciliationNeeded, err := s.updatePrimaryInterfaceFromScout(ctx, hostID, hw); err != nil {
			slog.Warn("Could not apply the scout boot interface selection after discovery",
				"machine_id", stableMachineID.String(), "error", err)
		} else if reconciliationNeeded {
			// enqueue_boot_interface_reconciliation (utils.rs:161)
			if _, err := s.enqueueMachine(ctx, hostID.MachineID); err != nil {
				slog.Warn("state handler wakeup failed", "trigger", "boot_interface_intent",
					"machine_id", stableMachineID.String(), "error", err)
			}
		}
	}

	var machineCertificate *pb.MachineCertificate
	if _, set := os.LookupEnv("UNSUPPORTED_CERTIFICATE_PROVIDER"); set {
		machineCertificate = &pb.MachineCertificate{}
	} else {
		certificate, err := s.getCertificate(ctx, stableMachineID.String(), nil, nil)
		if err != nil {
			// CarbideError::ClientCertificateError
			return nil, status.Error(codes.Internal, "failed to generate client certificate: "+err.Error())
		}
		machineCertificate = &pb.MachineCertificate{
			PublicKey:  certificate.PublicKey,
			PrivateKey: certificate.PrivateKey,
			IssuingCa:  certificate.IssuingCA,
		}
	}

	// create_dpu_network_device_association: with no LLDP switch data it
	// writes nothing; a request carrying switch data was refused above.
	return &pb.MachineDiscoveryResult{
		MachineId:          &pb.MachineId{Id: stableMachineID.String()},
		MachineCertificate: machineCertificate,
		MachineInterfaceId: &pb.MachineInterfaceId{Value: callerInterface.ID},
	}, nil
}

// discLoopbackIntent is `loopback_intent`: the caller interface MAC and the
// reservation read before preparation.
type discLoopbackIntent struct {
	mac         mac
	reservation *discLoopbackReservation
}
