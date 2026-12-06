package core

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"

	"github.com/NVIDIA/infra-controller/nico-go/internal/db"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// The DiscoverMachine tests run on a database of their own
// (seedTestIsolatedServer): a DPU's first discovery allocates its host link
// from every admin segment of the site, so the result depends on which admin
// segments exist. The database has one admin segment 10.97.1.0/24, one
// underlay segment 10.97.2.0/24, the lo-ip pool 10.98.0.1-10.98.0.8 and the
// fnn-asn pool 65100-65107. MACs are 02:61:….

var (
	discTestOnce   sync.Once
	discTestBase   *Server
	discTestAdmin  dhcpTestSegment
	discTestUnder  dhcpTestSegment
	discTestCACert *x509.Certificate
	discTestCA     *X509CertificateProvider
)

func discTestKeyPair(t *testing.T, subject string, parent *x509.Certificate, parentKey *ecdsa.PrivateKey, isCA bool) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: subject},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  isCA,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	signer, signerKey := template, key
	if parent != nil {
		signer, signerKey = parent, parentKey
	}
	der, err := x509.CreateCertificate(rand.Reader, template, signer, &key.PublicKey, signerKey)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, key
}

// discTestServer returns a Server on the isolated database with the given
// discovery config and the test certificate authority.
func discTestServer(t *testing.T, cfg DiscoveryConfig) *Server {
	t.Helper()
	discTestOnce.Do(func() {
		s := discTestOpenDatabase(t)
		ctx := context.Background()
		discTestAdmin = newDhcpTestSegment(t, s, "disc-admin", "admin", "10.97.1.0/24", "10.97.1.1", "dynamic")
		discTestUnder = newDhcpTestSegment(t, s, "disc-underlay", "underlay", "10.97.2.0/24", "10.97.2.1", "dynamic")
		var loopbacks, asns []string
		for i := 1; i <= 8; i++ {
			loopbacks = append(loopbacks, fmt.Sprintf("10.98.0.%d", i))
			asns = append(asns, fmt.Sprint(65099+i))
		}
		err := s.inTx(ctx, func(tx *sql.Tx) error {
			if err := seedPopulatePool(ctx, tx, "lo-ip", "ipv4", loopbacks, true); err != nil {
				return err
			}
			return seedPopulatePool(ctx, tx, "fnn-asn", "integer", asns, true)
		})
		if err != nil {
			t.Fatal(err)
		}
		caCert, caKey := discTestKeyPair(t, "disc test machine CA", nil, nil, true)
		keyDER, err := x509.MarshalECPrivateKey(caKey)
		if err != nil {
			t.Fatal(err)
		}
		provider, err := NewX509CertificateProvider(
			pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caCert.Raw}),
			pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
		if err != nil {
			t.Fatal(err)
		}
		discTestBase, discTestCACert, discTestCA = s, caCert, provider
	})
	if discTestBase == nil {
		t.Skip("the DiscoverMachine test database is not available")
	}
	config := discTestBase.cfg
	config.Discovery = cfg
	s := New(discTestBase.db, config)
	s.SetCertificateProvider(discTestCA)
	return s
}

// discTestOpenDatabase is seedTestIsolatedServer without closing the pool
// when the first test ends: the DiscoverMachine tests share the database.
func discTestOpenDatabase(t *testing.T) *Server {
	t.Helper()
	base := os.Getenv("NICO_GO_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("NICO_GO_TEST_DATABASE_URL is not set; start dev/ram-postgres.sh and point it there")
	}
	ctx := context.Background()
	admin, err := db.Open(ctx, base, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	var suffix [6]byte
	_, _ = rand.Read(suffix[:])
	name := "nico_go_core_disc_" + hex.EncodeToString(suffix[:])
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	pool, err := db.Open(ctx, u.String(), 8)
	if err != nil {
		t.Fatal(err)
	}
	dir := os.Getenv("NICO_GO_MIGRATIONS_DIR")
	if dir == "" {
		dir = "../../../crates/api-db/migrations"
	}
	if _, err := db.Migrate(ctx, pool, dir); err != nil {
		t.Fatal(err)
	}
	return New(pool, DefaultConfig())
}

func discTestInsecure() DiscoveryConfig { return DiscoveryConfig{AllowInsecureDiscovery: true} }

func discTestScalar[T any](t *testing.T, s *Server, query string, args ...any) T {
	t.Helper()
	var v T
	if err := s.db.QueryRowContext(context.Background(), query, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return v
}

// discTestDpuInfo is the DiscoveryInfo machine-a-tron sends for a
// BlueField-3 DPU (crates/machine-a-tron/src/discovery_info.rs:116).
func discTestDpuInfo(serial, factoryMAC string) *pb.DiscoveryInfo {
	return &pb.DiscoveryInfo{
		CpuInfo:      []*pb.CpuInfo{{Model: "Cortex-A78AE", Vendor: "ARM", Sockets: 1, Cores: 16, Threads: 16}},
		BlockDevices: []*pb.BlockDevice{{Model: "KBG40ZPZ128G TOSHIBA MEMORY", Revision: "AEGA0103", Serial: "FAKESERNUM0", DeviceType: "disk"}},
		MachineType:  "aarch64",
		DmiData: &pb.DmiData{
			BoardName: "Bluefield-3 DPU", BoardVersion: "AG", BiosVersion: "4.13.0-26-g337fea6bfd", BiosDate: "Nov  3 2025",
			ProductSerial: serial, BoardSerial: "Unspecified Base Board Serial Number",
			ChassisSerial: "Unspecified Chassis Board Serial Number", ProductName: "BlueField-3 DPU", SysVendor: "Nvidia",
		},
		DpuInfo: &pb.DpuData{
			PartNumber: "900-9D3B6-00CV-AA0", PartDescription: "BlueField-3 DPU", ProductVersion: "1",
			FactoryMacAddress: factoryMAC, FirmwareVersion: "32.39.2048", FirmwareDate: "1.1.2024",
		},
	}
}

// discTestHostInfo is the DiscoveryInfo machine-a-tron sends for a Dell host
// (discovery_info.rs:210), with the TPM EK certificate api_client.rs:304
// adds. ekCert nil leaves it out.
func discTestHostInfo(serial string, ekCert []byte) *pb.DiscoveryInfo {
	info := &pb.DiscoveryInfo{
		CpuInfo:     []*pb.CpuInfo{{Model: "Intel(R) Xeon(R) Gold 6354 CPU @ 3.00GHz", Vendor: "GenuineIntel", Sockets: 2, Cores: 18, Threads: 36}},
		MachineType: "x86_64",
		DmiData: &pb.DmiData{
			BoardName: "01J4WF", BoardVersion: "A05", BiosVersion: "1.13.2", BiosDate: "12/19/2023",
			ProductSerial: serial, BoardSerial: "." + serial + ".FAKESERNUM2.", ChassisSerial: serial,
			ProductName: "PowerEdge R750", SysVendor: "Dell Inc.",
		},
	}
	if ekCert != nil {
		info.TpmEkCertificate = ptr(base64.StdEncoding.EncodeToString(ekCert))
	}
	return info
}

func discTestStableID(t *testing.T, info *pb.DiscoveryInfo) machinemodel.MachineID {
	t.Helper()
	hw, err := discHardwareFromProto(info)
	if err != nil {
		t.Fatal(err)
	}
	id, err := explorermodel.MachineIDFromHardwareInfo(hw.Info)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := machinemodel.ParseMachineID(id.String())
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func discTestRequest(interfaceID string, info *pb.DiscoveryInfo, reporter pb.MachineDiscoveryReporter) *pb.MachineDiscoveryInfo {
	req := &pb.MachineDiscoveryInfo{
		DiscoveryData:     &pb.MachineDiscoveryInfo_Info{Info: info},
		CreateMachine:     true,
		DiscoveryReporter: reporter,
	}
	if interfaceID != "" {
		req.MachineInterfaceId = &pb.MachineInterfaceId{Value: interfaceID}
	}
	return req
}

const (
	discTestScout    = pb.MachineDiscoveryReporter_MACHINE_DISCOVERY_REPORTER_SCOUT
	discTestDpuAgent = pb.MachineDiscoveryReporter_MACHINE_DISCOVERY_REPORTER_DPU_AGENT
)

// discTestOobInterface inserts a DPU's oob interface on the underlay segment
// with one address. machineID "" leaves it unassociated.
func discTestOobInterface(t *testing.T, s *Server, macAddr, address, machineID string) string {
	t.Helper()
	var id string
	if machineID == "" {
		id = discTestScalar[string](t, s,
			`INSERT INTO machine_interfaces (segment_id, mac_address, hostname, domain_id, primary_interface)
			 VALUES ($1, $2::macaddr, $3, $4, true) RETURNING id`,
			discTestUnder.ID, macAddr, "disc-"+strings.ReplaceAll(address, ".", "-"), discTestUnder.DomainID)
	} else {
		id = discTestScalar[string](t, s,
			`INSERT INTO machine_interfaces (segment_id, mac_address, hostname, domain_id, primary_interface, machine_id, attached_dpu_machine_id, association_type)
			 VALUES ($1, $2::macaddr, $3, $4, true, $5, $5, 'Machine') RETURNING id`,
			discTestUnder.ID, macAddr, "disc-"+strings.ReplaceAll(address, ".", "-"), discTestUnder.DomainID, machineID)
	}
	if _, err := s.db.ExecContext(context.Background(),
		`INSERT INTO machine_interface_addresses (interface_id, address) VALUES ($1, $2::inet)`, id, address); err != nil {
		t.Fatal(err)
	}
	return id
}

// discTestCheckCertificate checks the returned certificate: issued by the
// test CA for the machine's SPIFFE id, with the matching private key.
func discTestCheckCertificate(t *testing.T, got *pb.MachineCertificate, machineID string) {
	t.Helper()
	if got == nil {
		t.Fatal("no machine certificate")
	}
	block, _ := pem.Decode(got.PublicKey)
	if block == nil || block.Type != "CERTIFICATE" {
		t.Fatalf("public_key is not a PEM certificate: %q", got.PublicKey)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(discTestCACert)
	if _, err := cert.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		t.Fatalf("certificate does not verify against the CA: %v", err)
	}
	wantURI := "spiffe://nico.local/forge-system/machine/" + machineID
	if len(cert.URIs) != 1 || cert.URIs[0].String() != wantURI {
		t.Fatalf("URI SANs = %v, want %s", cert.URIs, wantURI)
	}
	if machineIDFromSpiffe(cert.URIs[0].String()) != machineID {
		t.Fatalf("the SPIFFE URI does not parse back to %s", machineID)
	}
	lifetime := cert.NotAfter.Sub(time.Now())
	if lifetime < 431*time.Hour || lifetime > 720*time.Hour {
		t.Fatalf("lifetime = %s, want within [432h, 720h)", lifetime)
	}
	keyBlock, _ := pem.Decode(got.PrivateKey)
	if keyBlock == nil {
		t.Fatal("private_key is not PEM")
	}
	key, err := x509.ParseECPrivateKey(keyBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if !key.PublicKey.Equal(cert.PublicKey) {
		t.Fatal("the private key does not belong to the certificate")
	}
	caBlock, _ := pem.Decode(got.IssuingCa)
	if caBlock == nil || string(caBlock.Bytes) != string(discTestCACert.Raw) {
		t.Fatal("issuing_ca is not the CA certificate")
	}
}

// TestDiscDpuThenHost is the path a managed host takes: the DPU agent's
// DiscoverMachine for a DPU site explorer created, then scout's
// DiscoverMachine for the host.
func TestDiscDpuThenHost(t *testing.T) {
	s := discTestServer(t, discTestInsecure())
	ctx := context.Background()

	const factoryMAC = "02:61:00:00:01:02"
	dpuInfo := discTestDpuInfo("DISCDPU0001", factoryMAC)
	dpuID := discTestStableID(t, dpuInfo)
	if !dpuID.IsDpu() {
		t.Fatalf("stable id %s is not a DPU id", dpuID)
	}
	// What site explorer's machine creator leaves: the DPU machine and its
	// oob interface.
	if _, err := machinedb.Create(ctx, s.db, nil, dpuID, machinemodel.ManagedHostStateCreated{}, nil, machinemodel.CurrentStateModelVersion); err != nil {
		t.Fatal(err)
	}
	oobID := discTestOobInterface(t, s, "02:61:00:00:01:01", "10.97.2.10", dpuID.String())

	resp, err := s.DiscoverMachine(ctx, discTestRequest(oobID, dpuInfo, discTestDpuAgent))
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetMachineId().GetId() != dpuID.String() || resp.GetMachineInterfaceId().GetValue() != oobID || resp.AttestKeyChallenge != nil {
		t.Fatalf("response = %v", resp)
	}
	discTestCheckCertificate(t, resp.MachineCertificate, dpuID.String())

	// topology
	if got := discTestScalar[string](t, s,
		`SELECT topology->'discovery_data'->'Info'->'dmi_data'->>'product_serial' FROM machine_topologies WHERE machine_id = $1`, dpuID.String()); got != "DISCDPU0001" {
		t.Fatalf("topology product_serial = %q", got)
	}
	if got := discTestScalar[string](t, s,
		`SELECT topology->'discovery_data'->'Info'->'dpu_info'->>'factory_mac_address' FROM machine_topologies WHERE machine_id = $1`, dpuID.String()); !strings.EqualFold(got, factoryMAC) {
		t.Fatalf("topology factory_mac_address = %q", got)
	}

	// loopback and ASN
	loopback := discTestScalar[string](t, s, `SELECT network_config->>'loopback_ip' FROM machines WHERE id = $1`, dpuID.String())
	if addr, err := netip.ParseAddr(loopback); err != nil || !netip.MustParsePrefix("10.98.0.0/28").Contains(addr) {
		t.Fatalf("loopback_ip = %q, want a lo-ip pool value", loopback)
	}
	if got := discTestScalar[string](t, s, `SELECT state::text FROM resource_pool WHERE name = 'lo-ip' AND value = $1`, loopback); !strings.Contains(got, dpuID.String()) || !strings.Contains(got, `"allocated"`) {
		t.Fatalf("lo-ip row state = %s", got)
	}
	if n := discTestScalar[int](t, s, `SELECT count(*) FROM resource_pool WHERE name = 'lo-ip' AND state->>'owner' = $1`, dpuID.String()); n != 1 {
		t.Fatalf("lo-ip values owned by the DPU = %d", n)
	}
	// A machine that existed before preparation keeps the ASN decision its
	// creator made (PreparedDpuAsn: BestEffort on an existing machine).
	if got := discTestScalar[sql.NullInt64](t, s, `SELECT asn FROM machines WHERE id = $1`, dpuID.String()); got.Valid {
		t.Fatalf("asn = %d, want none for a DPU that site explorer created without one", got.Int64)
	}

	// the proactively created host link and predicted host
	var (
		hostIfaceID, hostMachine, attached, segment string
		primary                                     bool
	)
	if err := s.db.QueryRowContext(ctx,
		`SELECT id, machine_id, attached_dpu_machine_id, segment_id, primary_interface FROM machine_interfaces WHERE mac_address = $1::macaddr`,
		factoryMAC).Scan(&hostIfaceID, &hostMachine, &attached, &segment, &primary); err != nil {
		t.Fatal(err)
	}
	predictedID, err := machinemodel.ParseMachineID(hostMachine)
	if err != nil {
		t.Fatal(err)
	}
	if !predictedID.MachineType().IsPredictedHost() || attached != dpuID.String() || segment != discTestAdmin.ID || !primary {
		t.Fatalf("host link: machine %s attached %s segment %s primary %v", hostMachine, attached, segment, primary)
	}
	hostAddress := discTestScalar[string](t, s, `SELECT host(address) FROM machine_interface_addresses WHERE interface_id = $1`, hostIfaceID)
	if addr, err := netip.ParseAddr(hostAddress); err != nil || !netip.MustParsePrefix("10.97.1.0/24").Contains(addr) {
		t.Fatalf("host link address = %q", hostAddress)
	}
	predicted, err := machinedb.FindOne(ctx, s.db, predictedID, machinedb.MachineSearchConfig{IncludePredictedHost: true})
	if err != nil || predicted == nil {
		t.Fatalf("predicted host %s: %v %v", predictedID, predicted, err)
	}
	dpuInit, ok := predicted.State.Value.(machinemodel.ManagedHostStateDPUInit)
	if !ok {
		t.Fatalf("predicted host state = %#v, want DPUInit", predicted.State.Value)
	}
	dpuTyped, _ := dpuID.AsDpu()
	if _, isInit := dpuInit.DpuStates.States[dpuTyped].(machinemodel.DpuInitStateInit); !isInit || len(dpuInit.DpuStates.States) != 1 {
		t.Fatalf("DPUInit states = %#v", dpuInit.DpuStates.States)
	}
	if n := discTestScalar[int](t, s, `SELECT count(*) FROM machine_state_history WHERE object_id = $1`, predictedID.String()); n < 2 {
		t.Fatalf("predicted host state history rows = %d, want the Created and DPUInit rows", n)
	}
	if got := discTestScalar[sql.NullString](t, s, `SELECT last_scout_observed_version FROM machines WHERE id = $1`, dpuID.String()); got.Valid {
		t.Fatalf("last_scout_observed_version = %q after a DPU agent discovery", got.String)
	}

	// A repeat DPU discovery changes nothing.
	if _, err := s.DiscoverMachine(ctx, discTestRequest(oobID, dpuInfo, discTestDpuAgent)); err != nil {
		t.Fatal(err)
	}
	if got := discTestScalar[string](t, s, `SELECT network_config->>'loopback_ip' FROM machines WHERE id = $1`, dpuID.String()); got != loopback {
		t.Fatalf("loopback_ip changed to %s", got)
	}
	if n := discTestScalar[int](t, s, `SELECT count(*) FROM machine_interfaces WHERE mac_address = $1::macaddr`, factoryMAC); n != 1 {
		t.Fatalf("host link rows = %d", n)
	}
	if n := discTestScalar[int](t, s, `SELECT count(*) FROM machine_topologies WHERE machine_id = $1`, dpuID.String()); n != 1 {
		t.Fatalf("topology rows = %d", n)
	}
	if got := discTestScalar[string](t, s, `SELECT machine_id FROM machine_interfaces WHERE id = $1`, hostIfaceID); got != predictedID.String() {
		t.Fatalf("host link machine after repeat = %s", got)
	}

	// --- the host's first discovery: a TPM-less report is refused first ---
	_, err = s.DiscoverMachine(ctx, discTestRequest(hostIfaceID, discTestHostInfo("DISCHOST0001", nil), discTestScout))
	wantStatus(t, err, codes.InvalidArgument,
		"ignoring DiscoverMachine request for non-tpm enabled host with InterfaceId MachineInterfaceId { uuid: "+hostIfaceID+" }")
	if got := discTestScalar[string](t, s, `SELECT machine_id FROM machine_interfaces WHERE id = $1`, hostIfaceID); got != predictedID.String() {
		t.Fatalf("refused discovery renamed the host to %s", got)
	}

	// The EK certificate is signed by a CA the site knows.
	ekCA, ekCAKey := discTestKeyPair(t, "disc test TPM CA", nil, nil, true)
	ekCert, _ := discTestKeyPair(t, "disc test EK", ekCA, ekCAKey, false)
	caRowID := discTestScalar[int32](t, s,
		`INSERT INTO tpm_ca_certs (not_valid_before, not_valid_after, ca_cert_der, cert_subject) VALUES ($1, $2, $3, $4) RETURNING id`,
		ekCA.NotBefore, ekCA.NotAfter, ekCA.Raw, ekCA.RawSubject)
	hostInfo := discTestHostInfo("DISCHOST0001", ekCert.Raw)
	hostID := discTestStableID(t, hostInfo)
	if hostID.MachineType() != machinemodel.MachineTypeHost || !strings.HasPrefix(hostID.String(), "fm100h") {
		t.Fatalf("stable host id = %s", hostID)
	}
	req := discTestRequest(hostIfaceID, hostInfo, discTestScout)
	req.DiscoveryReporterVersion = ptr("v2026.12.1")
	resp, err = s.DiscoverMachine(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetMachineId().GetId() != hostID.String() || resp.GetMachineInterfaceId().GetValue() != hostIfaceID {
		t.Fatalf("response = %v", resp)
	}
	discTestCheckCertificate(t, resp.MachineCertificate, hostID.String())

	// The predicted id is gone everywhere and the stable id took its place.
	if n := discTestScalar[int](t, s, `SELECT count(*) FROM machines WHERE id = $1`, predictedID.String()); n != 0 {
		t.Fatalf("predicted machine rows = %d", n)
	}
	if n := discTestScalar[int](t, s, `SELECT count(*) FROM machines WHERE id = $1`, hostID.String()); n != 1 {
		t.Fatalf("stable machine rows = %d", n)
	}
	if got := discTestScalar[string](t, s, `SELECT machine_id FROM machine_interfaces WHERE id = $1`, hostIfaceID); got != hostID.String() {
		t.Fatalf("host link machine = %s", got)
	}
	if n := discTestScalar[int](t, s, `SELECT count(*) FROM machine_state_history WHERE object_id = $1`, predictedID.String()); n != 0 {
		t.Fatalf("state history rows under the predicted id = %d", n)
	}
	if n := discTestScalar[int](t, s, `SELECT count(*) FROM machine_state_history WHERE object_id = $1`, hostID.String()); n < 2 {
		t.Fatalf("state history rows under the stable id = %d", n)
	}
	if got := discTestScalar[string](t, s,
		`SELECT topology->'discovery_data'->'Info'->'dmi_data'->>'product_serial' FROM machine_topologies WHERE machine_id = $1`, hostID.String()); got != "DISCHOST0001" {
		t.Fatalf("host topology product_serial = %q", got)
	}
	if got := discTestScalar[string](t, s, `SELECT last_scout_observed_version FROM machines WHERE id = $1`, hostID.String()); got != "v2026.12.1" {
		t.Fatalf("last_scout_observed_version = %q", got)
	}
	stable, err := machinedb.FindOne(ctx, s.db, hostID, machinedb.MachineSearchConfig{})
	if err != nil || stable == nil {
		t.Fatalf("stable host: %v %v", stable, err)
	}
	if _, ok := stable.State.Value.(machinemodel.ManagedHostStateDPUInit); !ok {
		t.Fatalf("stable host state = %#v, want the DPUInit state carried over", stable.State.Value)
	}

	// EK certificate status
	sum := sha256.Sum256(ekCert.Raw)
	var (
		found        bool
		caID         sql.NullInt32
		serial, mach string
		issuer       []byte
		access       string
	)
	if err := s.db.QueryRowContext(ctx,
		`SELECT signing_ca_found, ca_id, serial_num, machine_id, issuer, issuer_access_info FROM ek_cert_verification_status WHERE ek_sha256 = $1`,
		sum[:]).Scan(&found, &caID, &serial, &mach, &issuer, &access); err != nil {
		t.Fatal(err)
	}
	wantSerial := make([]string, 0)
	for _, b := range ekCert.SerialNumber.Bytes() {
		wantSerial = append(wantSerial, fmt.Sprintf("%02x", b))
	}
	if !found || !caID.Valid || caID.Int32 != caRowID || mach != hostID.String() || string(issuer) != string(ekCert.RawIssuer) ||
		!strings.HasSuffix(serial, strings.Join(wantSerial, ":")) ||
		access != "Authority Information Access X.509 Extension (1.3.6.1.5.5.7.1.1) URI is not present in the EK certificate" {
		t.Fatalf("ek status: found %v ca %v serial %q machine %s access %q", found, caID, serial, mach, access)
	}

	// A repeat host discovery keeps the stable id and the one status row.
	resp, err = s.DiscoverMachine(ctx, discTestRequest(hostIfaceID, hostInfo, discTestScout))
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetMachineId().GetId() != hostID.String() {
		t.Fatalf("repeat response = %v", resp)
	}
	if n := discTestScalar[int](t, s, `SELECT count(*) FROM ek_cert_verification_status WHERE machine_id = $1`, hostID.String()); n != 1 {
		t.Fatalf("ek status rows = %d", n)
	}
	if n := discTestScalar[int](t, s, `SELECT count(*) FROM machine_topologies WHERE machine_id = $1`, hostID.String()); n != 1 {
		t.Fatalf("host topology rows = %d", n)
	}

	// Another host's hardware on this interface is refused.
	otherEK, _ := discTestKeyPair(t, "disc other EK", nil, nil, false)
	_, err = s.DiscoverMachine(ctx, discTestRequest(hostIfaceID, discTestHostInfo("DISCHOST0002", otherEK.Raw), discTestScout))
	wantStatus(t, err, codes.PermissionDenied, "machine discovery is not authorized for the selected interface")

	// A serial-derived id must not replace the TPM-derived one.
	tpmOptional := discTestInsecure()
	tpmOptional.TpmRequired = ptr(false)
	hostNoTpm := discTestHostInfo("DISCHOST0001", nil)
	_, err = discTestServer(t, tpmOptional).DiscoverMachine(ctx, discTestRequest(hostIfaceID, hostNoTpm, discTestScout))
	wantStatus(t, err, codes.PermissionDenied, "machine discovery is not authorized for the selected interface")

	// Secure discovery: the caller is identified by its address.
	secure := discTestServer(t, DiscoveryConfig{})
	_, err = secure.DiscoverMachine(ctx, discTestRequest(oobID, dpuInfo, discTestDpuAgent))
	wantStatus(t, err, codes.InvalidArgument, "could not determine client IP address for discovery")
	oobAddr := netip.MustParseAddr("10.97.2.10")
	resp, err = secure.DiscoverMachine(WithCaller(ctx, Caller{RemoteIP: &oobAddr}), discTestRequest("", dpuInfo, discTestDpuAgent))
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetMachineId().GetId() != dpuID.String() || resp.GetMachineInterfaceId().GetValue() != oobID {
		t.Fatalf("secure response = %v", resp)
	}
	// The DPU's address cannot be used to discover as the host.
	_, err = secure.DiscoverMachine(WithCaller(ctx, Caller{RemoteIP: &oobAddr}), discTestRequest(hostIfaceID, hostInfo, discTestScout))
	wantStatus(t, err, codes.PermissionDenied, "machine discovery is not authorized for the selected interface")
	unknown := netip.MustParseAddr("10.97.2.200")
	_, err = secure.DiscoverMachine(WithCaller(ctx, Caller{RemoteIP: &unknown}), discTestRequest("", dpuInfo, discTestDpuAgent))
	wantStatus(t, err, codes.InvalidArgument, "no machine_interface found for client IP address, and no machine_interface_id was provided")
	_, err = secure.DiscoverMachine(WithCaller(ctx, Caller{RemoteIP: &unknown}), discTestRequest(oobID, dpuInfo, discTestDpuAgent))
	wantStatus(t, err, codes.PermissionDenied, "discovery source IP and selected interface do not identify one host")
}

// TestDiscDpuCreatesMachine is DPU discovery where site explorer does not
// create machines: the DPU's first DiscoverMachine creates its machine.
func TestDiscDpuCreatesMachine(t *testing.T) {
	cfg := discTestInsecure()
	cfg.SiteExplorerCreateMachines = ptr(false)
	s := discTestServer(t, cfg)
	ctx := context.Background()

	dpuInfo := discTestDpuInfo("DISCDPU0002", "02:61:00:00:02:02")
	dpuID := discTestStableID(t, dpuInfo)
	oobID := discTestOobInterface(t, s, "02:61:00:00:02:01", "10.97.2.20", "")

	// Without create_machine the machine must already exist.
	req := discTestRequest(oobID, dpuInfo, discTestDpuAgent)
	req.CreateMachine = false
	_, err := s.DiscoverMachine(ctx, req)
	wantStatus(t, err, codes.PermissionDenied, "machine discovery is not authorized for the selected interface")

	// Where site explorer creates machines, an unknown DPU is refused.
	_, err = discTestServer(t, discTestInsecure()).DiscoverMachine(ctx, discTestRequest(oobID, dpuInfo, discTestDpuAgent))
	wantStatus(t, err, codes.PermissionDenied, "machine discovery is not authorized for the selected interface")
	if n := discTestScalar[int](t, s, `SELECT count(*) FROM machines WHERE id = $1`, dpuID.String()); n != 0 {
		t.Fatalf("refused discoveries created %d machine rows", n)
	}

	resp, err := s.DiscoverMachine(ctx, discTestRequest(oobID, dpuInfo, discTestDpuAgent))
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetMachineId().GetId() != dpuID.String() {
		t.Fatalf("response = %v", resp)
	}
	var machineID, attached, association string
	if err := s.db.QueryRowContext(ctx, `SELECT machine_id, attached_dpu_machine_id, association_type FROM machine_interfaces WHERE id = $1`, oobID).
		Scan(&machineID, &attached, &association); err != nil {
		t.Fatal(err)
	}
	if machineID != dpuID.String() || attached != dpuID.String() || association != "Machine" {
		t.Fatalf("oob interface: machine %s attached %s association %s", machineID, attached, association)
	}
	dpu, err := machinedb.FindOne(ctx, s.db, dpuID, machinedb.MachineSearchConfig{IncludeDpus: true})
	if err != nil || dpu == nil {
		t.Fatalf("DPU machine: %v %v", dpu, err)
	}
	if dpu.NetworkConfig.Value.LoopbackIP == nil {
		t.Fatal("the created DPU has no loopback")
	}
	asn := discTestScalar[int64](t, s, `SELECT asn FROM machines WHERE id = $1`, dpuID.String())
	if asn < 65100 || asn > 65107 {
		t.Fatalf("asn = %d, want a fnn-asn pool value", asn)
	}
	if got := discTestScalar[string](t, s, `SELECT state->>'owner' FROM resource_pool WHERE name = 'fnn-asn' AND value = $1`, fmt.Sprint(asn)); got != dpuID.String() {
		t.Fatalf("fnn-asn owner = %q", got)
	}
	if n := discTestScalar[int](t, s, `SELECT count(*) FROM resource_pool_allocations WHERE owner_id = $1 AND state = 'attached'`, dpuID.String()); n != 2 {
		t.Fatalf("attached allocation rows for the DPU = %d, want the loopback and the ASN", n)
	}
	if n := discTestScalar[int](t, s, `SELECT count(*) FROM machine_interfaces WHERE mac_address = '02:61:00:00:02:02' AND attached_dpu_machine_id = $1`, dpuID.String()); n != 1 {
		t.Fatalf("host link rows = %d", n)
	}
}

func TestDiscRejections(t *testing.T) {
	s := discTestServer(t, discTestInsecure())
	ctx := context.Background()

	_, err := s.DiscoverMachine(ctx, &pb.MachineDiscoveryInfo{CreateMachine: true})
	wantStatus(t, err, codes.InvalidArgument, "discovery data is not populated")

	dpuInfo := discTestDpuInfo("DISCDPU0003", "02:61:00:00:03:02")
	dpuID := discTestStableID(t, dpuInfo)

	_, err = s.DiscoverMachine(ctx, discTestRequest("", dpuInfo, discTestDpuAgent))
	wantStatus(t, err, codes.InvalidArgument, "machine_interface_id is required for insecure discovery")

	missing := "6a3ccd2c-1d0e-4f6b-8f65-000000000061"
	_, err = s.DiscoverMachine(ctx, discTestRequest(missing, dpuInfo, discTestDpuAgent))
	wantStatus(t, err, codes.Internal, "find one returned no results but should return one for uuid - "+missing)

	// An interface that already belongs to the DPU id, with no machine row:
	// site explorer did not discover it.
	other := discTestDpuInfo("DISCDPU0004", "02:61:00:00:04:02")
	otherID := discTestStableID(t, other)
	if _, err := machinedb.Create(ctx, s.db, nil, otherID, machinemodel.ManagedHostStateCreated{}, nil, machinemodel.CurrentStateModelVersion); err != nil {
		t.Fatal(err)
	}
	oobID := discTestOobInterface(t, s, "02:61:00:00:04:01", "10.97.2.40", otherID.String())
	// A different DPU's hardware on that interface.
	_, err = s.DiscoverMachine(ctx, discTestRequest(oobID, dpuInfo, discTestDpuAgent))
	wantStatus(t, err, codes.PermissionDenied, "machine discovery is not authorized for the selected interface")
	if n := discTestScalar[int](t, s, `SELECT count(*) FROM machine_topologies WHERE machine_id IN ($1, $2)`, dpuID.String(), otherID.String()); n != 0 {
		t.Fatalf("refused discovery wrote %d topology rows", n)
	}

	// Unported paths.
	lldp := discTestDpuInfo("DISCDPU0004", "02:61:00:00:04:02")
	lldp.DpuInfo.Switches = []*pb.LldpSwitchData{{Name: "tor1", LocalPort: "p0", RemotePort: "swp1"}}
	_, err = s.DiscoverMachine(ctx, discTestRequest(oobID, lldp, discTestDpuAgent))
	wantStatus(t, err, codes.Unimplemented,
		"DiscoverMachine: DPU LLDP switch data (dpu_to_network_device_map::create_dpu_network_device_association) is not ported")
	attest := discTestInsecure()
	attest.AttestationEnabled = true
	ek, _ := discTestKeyPair(t, "disc attest EK", nil, nil, false)
	hostInfo := discTestHostInfo("DISCHOST0003", ek.Raw)
	_, err = discTestServer(t, attest).DiscoverMachine(ctx, discTestRequest(oobID, hostInfo, discTestScout))
	wantStatus(t, err, codes.InvalidArgument, "AttestKeyInfo is not populated")
	hostInfo.AttestKeyInfo = &pb.AttestKeyInfo{}
	_, err = discTestServer(t, attest).DiscoverMachine(ctx, discTestRequest(oobID, hostInfo, discTestScout))
	wantStatus(t, err, codes.Unimplemented,
		"DiscoverMachine: attestation_enabled for a host (measured_boot::create_attest_key_bind_challenge) is not ported")

	// Request conversion.
	bad := discTestHostInfo("DISCHOST0004", nil)
	bad.TpmEkCertificate = ptr("not base64!")
	_, err = s.DiscoverMachine(ctx, discTestRequest(oobID, bad, discTestScout))
	wantStatus(t, err, codes.InvalidArgument, "field tpm_ek_certificate is not valid base64")
	garbage := discTestHostInfo("DISCHOST0004", []byte("not a certificate"))
	_, err = s.DiscoverMachine(ctx, discTestRequest(oobID, garbage, discTestScout))
	wantStatus(t, err, codes.PermissionDenied, "machine discovery is not authorized for the selected interface")

	// Certificates: the environment switch, and no provider.
	if _, err := s.DiscoverMachine(ctx, discTestRequest(oobID, other, discTestDpuAgent)); err != nil {
		t.Fatal(err)
	}
	noProvider := New(s.db, s.cfg)
	_, err = noProvider.DiscoverMachine(ctx, discTestRequest(oobID, other, discTestDpuAgent))
	wantStatus(t, err, codes.Internal, "failed to generate client certificate: no certificate provider is configured")
	t.Setenv("UNSUPPORTED_CERTIFICATE_PROVIDER", "1")
	resp, err := noProvider.DiscoverMachine(ctx, discTestRequest(oobID, other, discTestDpuAgent))
	if err != nil {
		t.Fatal(err)
	}
	if c := resp.MachineCertificate; c == nil || len(c.PublicKey)+len(c.PrivateKey)+len(c.IssuingCa) != 0 {
		t.Fatalf("certificate with UNSUPPORTED_CERTIFICATE_PROVIDER = %v", c)
	}
}

// TestDiscLoopbackPoolExhausted: a DPU that needs a loopback when the pool
// has no free value is refused and nothing of the discovery is kept.
func TestDiscLoopbackPoolExhausted(t *testing.T) {
	s := discTestServer(t, discTestInsecure())
	ctx := context.Background()
	dpuInfo := discTestDpuInfo("DISCDPU0009", "02:61:00:00:09:02")
	dpuID := discTestStableID(t, dpuInfo)
	if _, err := machinedb.Create(ctx, s.db, nil, dpuID, machinemodel.ManagedHostStateCreated{}, nil, machinemodel.CurrentStateModelVersion); err != nil {
		t.Fatal(err)
	}
	oobID := discTestOobInterface(t, s, "02:61:00:00:09:01", "10.97.2.90", dpuID.String())

	// Hold every free value in another session's transaction is not needed:
	// mark them allocated to another owner, then give them back.
	held := `{"state":"allocated","owner":"disc-test-holder","owner_type":"machine"}`
	if _, err := s.db.ExecContext(ctx, `UPDATE resource_pool SET state = $1::jsonb WHERE name = 'lo-ip' AND state = '{"state":"free"}'::jsonb`, held); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = s.db.ExecContext(context.Background(), `UPDATE resource_pool SET state = '{"state":"free"}'::jsonb WHERE name = 'lo-ip' AND state = $1::jsonb`, held)
	})
	_, err := s.DiscoverMachine(ctx, discTestRequest(oobID, dpuInfo, discTestDpuAgent))
	wantStatus(t, err, codes.ResourceExhausted, "pool lo-ip")
	if n := discTestScalar[int](t, s, `SELECT count(*) FROM machine_topologies WHERE machine_id = $1`, dpuID.String()); n != 0 {
		t.Fatalf("topology rows after a failed discovery = %d", n)
	}
	if n := discTestScalar[int](t, s, `SELECT count(*) FROM machine_interfaces WHERE mac_address = '02:61:00:00:09:02'`); n != 0 {
		t.Fatalf("host link rows after a failed discovery = %d", n)
	}
}
