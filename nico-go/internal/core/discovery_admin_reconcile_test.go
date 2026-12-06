package core

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"google.golang.org/grpc/codes"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

// Tests of reconcileAdminAddressesAfterCommit. They share the migrated
// database of core_test.go: every test owns an admin segment inside
// 10.86.0.0/16 named adminrec-*, MAC addresses under 02:5F and its own
// machines. Other tests create admin segments too, and the reconcile loads
// and locks all of them, so assertions are on this test's own rows only.

func adminrecTestMachine(t *testing.T, s *Server, tag string, ty machinemodel.MachineType) string {
	t.Helper()
	id := machinemodel.NewMachineID(machinemodel.MachineIDSourceTpm, sha256.Sum256([]byte("adminrec-"+tag)), ty)
	if _, err := machinedb.Create(context.Background(), s.db, nil, id, machinemodel.ManagedHostStateCreated{}, nil,
		machinemodel.CurrentStateModelVersion); err != nil {
		t.Fatal(err)
	}
	return id.String()
}

// adminrecTestHost creates a host machine and dpus DPU machines.
func adminrecTestHost(t *testing.T, s *Server, tag string, dpus int) (string, []string) {
	t.Helper()
	host := adminrecTestMachine(t, s, tag+"-host", machinemodel.MachineTypeHost)
	var dpuIDs []string
	for i := 0; i < dpus; i++ {
		dpuIDs = append(dpuIDs, adminrecTestMachine(t, s, fmt.Sprintf("%s-dpu%d", tag, i), machinemodel.MachineTypeDpu))
	}
	return host, dpuIDs
}

type adminrecTestLinkSpec struct {
	MAC       string
	DpuID     string // "" for a host NIC that no DPU backs
	Primary   bool
	Hostname  string
	Domain    bool   // carries the segment's subdomain
	Address   string // "" for none
	AllocType string // allocation type of Address; "" is dhcp
	Type      string // interface_type; "" is Data
}

// adminrecTestLink inserts a host-owned interface row as the machine creator
// and DHCP leave it, and returns its id.
func adminrecTestLink(t *testing.T, s *Server, seg dhcpTestSegment, hostID string, spec adminrecTestLinkSpec) string {
	t.Helper()
	ctx := context.Background()
	var domain, dpu any
	if spec.Domain {
		domain = seg.DomainID
	}
	if spec.DpuID != "" {
		dpu = spec.DpuID
	}
	interfaceType := spec.Type
	if interfaceType == "" {
		interfaceType = "Data"
	}
	var id string
	if err := s.db.QueryRowContext(ctx,
		`INSERT INTO machine_interfaces (segment_id, mac_address, hostname, domain_id, primary_interface, machine_id,
		                                 attached_dpu_machine_id, association_type, interface_type)
		 VALUES ($1, $2::macaddr, $3, $4, $5, $6, $7, 'Machine'::association_type, $8::interface_type) RETURNING id`,
		seg.ID, spec.MAC, spec.Hostname, domain, spec.Primary, hostID, dpu, interfaceType).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if spec.Address != "" {
		allocationType := spec.AllocType
		if allocationType == "" {
			allocationType = "dhcp"
		}
		if _, err := s.db.ExecContext(ctx,
			`INSERT INTO machine_interface_addresses (interface_id, address, allocation_type) VALUES ($1, $2::inet, $3)`,
			id, spec.Address, allocationType); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

// adminrecTestRow is every column of an interface the reconcile may write,
// with its address rows as "address allocation_type row-id".
type adminrecTestRow struct {
	Primary               bool
	Hostname              string
	DomainID              sql.NullString
	SegmentID             string
	V4Removed, V6Removed  bool
	Xmin                  string
	Addresses             []string
	AddressesWithoutRowID []string
}

func adminrecTestLoad(t *testing.T, s *Server, interfaceID string) adminrecTestRow {
	t.Helper()
	ctx := context.Background()
	var r adminrecTestRow
	if err := s.db.QueryRowContext(ctx,
		`SELECT primary_interface, hostname, domain_id, segment_id, ipv4_allocation_removed, ipv6_allocation_removed, xmin::text
		 FROM machine_interfaces WHERE id = $1`, interfaceID).Scan(&r.Primary, &r.Hostname, &r.DomainID, &r.SegmentID,
		&r.V4Removed, &r.V6Removed, &r.Xmin); err != nil {
		t.Fatal(err)
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT host(address) || ' ' || allocation_type, id::text FROM machine_interface_addresses WHERE interface_id = $1 ORDER BY address`,
		interfaceID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var address, id string
		if err := rows.Scan(&address, &id); err != nil {
			t.Fatal(err)
		}
		r.Addresses = append(r.Addresses, address+" "+id)
		r.AddressesWithoutRowID = append(r.AddressesWithoutRowID, address)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return r
}

// adminrecTestVersion returns the machine's network_config_version, the
// network_config column and the row's xmin.
func adminrecTestVersion(t *testing.T, s *Server, machineID string) (configversion.ConfigVersion, string, string) {
	t.Helper()
	var (
		version      configversion.ConfigVersion
		config, xmin string
	)
	if err := s.db.QueryRowContext(context.Background(),
		`SELECT network_config_version, network_config::text, xmin::text FROM machines WHERE id = $1`, machineID).Scan(&version, &config, &xmin); err != nil {
		t.Fatal(err)
	}
	return version, config, xmin
}

func adminrecTestWantRow(t *testing.T, what string, got, want adminrecTestRow) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s:\n got %+v\nwant %+v", what, got, want)
	}
}

func adminrecTestWantStrings(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: got %v, want %v", what, got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("%s: got %v, want %v", what, got, want)
		}
	}
}

func adminrecTestReconcile(t *testing.T, s *Server, hostID string) bool {
	t.Helper()
	changed, err := s.reconcileAdminAddressesAfterCommit(context.Background(), hostID)
	if err != nil {
		t.Fatalf("reconcile of %s: %v", hostID, err)
	}
	return changed
}

// adminrecTestBmc gives the host a BMC interface with an address and an
// explored endpoint for it, and returns the endpoint address.
func adminrecTestBmc(t *testing.T, s *Server, hostID, name, prefix, macAddr, address string) string {
	t.Helper()
	seg := newDhcpTestSegment(t, s, name, "underlay", prefix, "", "dynamic")
	adminrecTestLink(t, s, seg, hostID, adminrecTestLinkSpec{MAC: macAddr, Hostname: strings.ReplaceAll(address, ".", "-"),
		Domain: true, Address: address, Type: "Bmc"})
	if _, err := s.db.ExecContext(context.Background(),
		`INSERT INTO explored_endpoints (address, exploration_report, version) VALUES ($1::inet, '{}'::jsonb, 'V1-T1666644937952268')`,
		address); err != nil {
		t.Fatal(err)
	}
	return address
}

func adminrecTestExplorationRequested(t *testing.T, s *Server, address string) bool {
	t.Helper()
	var requested bool
	if err := s.db.QueryRowContext(context.Background(),
		`SELECT exploration_requested FROM explored_endpoints WHERE address = $1::inet`, address).Scan(&requested); err != nil {
		t.Fatal(err)
	}
	return requested
}

// (a) A reconciled two-DPU host: nothing to repair, no row is written.
func TestAdminRecNothingToRepair(t *testing.T) {
	s := newTestServer(t)
	seg := newDhcpTestSegment(t, s, "adminrec-noop", "admin", "10.86.1.0/24", "10.86.1.1", "dynamic")
	host, dpus := adminrecTestHost(t, s, "noop", 2)
	primary := adminrecTestLink(t, s, seg, host, adminrecTestLinkSpec{MAC: "02:5F:00:00:01:01", DpuID: dpus[0], Primary: true,
		Hostname: "10-86-1-2", Domain: true, Address: "10.86.1.2"})
	dormant := adminrecTestLink(t, s, seg, host, adminrecTestLinkSpec{MAC: "02:5F:00:00:01:02", DpuID: dpus[1],
		Hostname: "noip-02-5F-00-00-01-02"})

	beforePrimary, beforeDormant := adminrecTestLoad(t, s, primary), adminrecTestLoad(t, s, dormant)
	beforeVersion, beforeConfig, beforeXmin := adminrecTestVersion(t, s, host)

	if adminrecTestReconcile(t, s, host) {
		t.Fatal("a reconciled host reported an active config change")
	}

	adminrecTestWantRow(t, "primary", adminrecTestLoad(t, s, primary), beforePrimary)
	adminrecTestWantRow(t, "dormant", adminrecTestLoad(t, s, dormant), beforeDormant)
	version, config, xmin := adminrecTestVersion(t, s, host)
	if version != beforeVersion || config != beforeConfig || xmin != beforeXmin {
		t.Fatalf("machine row changed: version %s -> %s, config %s -> %s, xmin %s -> %s", beforeVersion, version, beforeConfig, config, beforeXmin, xmin)
	}
}

// (b) The primary flag moved to the link that holds no address while the old
// primary still holds the host's DHCP address in the same segment. The row
// moves, even on a Reserved segment, and the config version is bumped for the
// host and its DPUs. A second call is a no-op.
func TestAdminRecMovesDhcpAddressToNewPrimary(t *testing.T) {
	s := newTestServer(t)
	seg := newDhcpTestSegment(t, s, "adminrec-move", "admin", "10.86.2.0/24", "10.86.2.1", "reserved")
	host, dpus := adminrecTestHost(t, s, "move", 2)
	newPrimary := adminrecTestLink(t, s, seg, host, adminrecTestLinkSpec{MAC: "02:5F:00:00:02:01", DpuID: dpus[0], Primary: true,
		Hostname: "noip-02-5F-00-00-02-01"})
	oldPrimary := adminrecTestLink(t, s, seg, host, adminrecTestLinkSpec{MAC: "02:5F:00:00:02:02", DpuID: dpus[1],
		Hostname: "10-86-2-9", Domain: true, Address: "10.86.2.9"})

	donorBefore := adminrecTestLoad(t, s, oldPrimary)
	versionBefore, configBefore, _ := adminrecTestVersion(t, s, host)

	if !adminrecTestReconcile(t, s, host) {
		t.Fatal("moving the address to the primary must report an active config change")
	}

	got := adminrecTestLoad(t, s, newPrimary)
	// The same address row, now owned by the primary.
	adminrecTestWantStrings(t, "primary addresses", got.Addresses, donorBefore.Addresses...)
	adminrecTestWantStrings(t, "primary addresses", got.AddressesWithoutRowID, "10.86.2.9 dhcp")
	if !got.Primary || got.Hostname != "10-86-2-9" || got.DomainID.String != seg.DomainID || got.V4Removed || got.V6Removed {
		t.Fatalf("primary after the move: %+v", got)
	}
	old := adminrecTestLoad(t, s, oldPrimary)
	if old.Primary || len(old.Addresses) != 0 || old.DomainID.Valid || old.Hostname != "noip-02-5F-00-00-02-02" || !old.V4Removed || old.V6Removed {
		t.Fatalf("donor after the move: %+v", old)
	}

	version, config, _ := adminrecTestVersion(t, s, host)
	if version.VersionNr() != versionBefore.VersionNr()+1 {
		t.Fatalf("host network config version %s -> %s, want one increment", versionBefore, version)
	}
	if config != configBefore {
		t.Fatalf("host network config changed: %s -> %s", configBefore, config)
	}
	for _, dpu := range dpus {
		if dpuVersion, _, _ := adminrecTestVersion(t, s, dpu); dpuVersion != version {
			t.Fatalf("DPU %s network config version %s, want the host's %s", dpu, dpuVersion, version)
		}
	}

	// A second reconcile is a no-op.
	primaryAfter, donorAfter := adminrecTestLoad(t, s, newPrimary), adminrecTestLoad(t, s, oldPrimary)
	_, _, xminAfter := adminrecTestVersion(t, s, host)
	if adminrecTestReconcile(t, s, host) {
		t.Fatal("the second reconcile reported an active config change")
	}
	adminrecTestWantRow(t, "primary after the second reconcile", adminrecTestLoad(t, s, newPrimary), primaryAfter)
	adminrecTestWantRow(t, "donor after the second reconcile", adminrecTestLoad(t, s, oldPrimary), donorAfter)
	if again, _, xmin := adminrecTestVersion(t, s, host); again != version || xmin != xminAfter {
		t.Fatalf("the second reconcile wrote the machine row: version %s -> %s", version, again)
	}
}

// (c) A dormant link holds a stale DHCP address and a domain while the
// primary is addressed: the dormant address is deleted and the link made
// DNS-silent, which is persisted but is not an active config change.
func TestAdminRecDormantStaleAddressDeleted(t *testing.T) {
	s := newTestServer(t)
	seg := newDhcpTestSegment(t, s, "adminrec-dormant", "admin", "10.86.3.0/24", "10.86.3.1", "dynamic")
	host, dpus := adminrecTestHost(t, s, "dormant", 2)
	primary := adminrecTestLink(t, s, seg, host, adminrecTestLinkSpec{MAC: "02:5F:00:00:03:01", DpuID: dpus[0], Primary: true,
		Hostname: "10-86-3-2", Domain: true, Address: "10.86.3.2"})
	dormant := adminrecTestLink(t, s, seg, host, adminrecTestLinkSpec{MAC: "02:5F:00:00:03:02", DpuID: dpus[1],
		Hostname: "10-86-3-77", Domain: true, Address: "10.86.3.77"})

	beforePrimary := adminrecTestLoad(t, s, primary)
	versionBefore, _, xminBefore := adminrecTestVersion(t, s, host)

	if adminrecTestReconcile(t, s, host) {
		t.Fatal("dormant cleanup alone must not report an active config change")
	}

	adminrecTestWantRow(t, "primary", adminrecTestLoad(t, s, primary), beforePrimary)
	got := adminrecTestLoad(t, s, dormant)
	if got.Primary || len(got.Addresses) != 0 || got.DomainID.Valid || got.Hostname != "noip-02-5F-00-00-03-02" || !got.V4Removed || got.V6Removed {
		t.Fatalf("dormant link after cleanup: %+v", got)
	}
	if n := dhcpTestCount(t, s, `SELECT count(*) FROM machine_interface_addresses WHERE address = '10.86.3.77'::inet`); n != 0 {
		t.Fatalf("the stale address still has %d rows", n)
	}
	if version, _, xmin := adminrecTestVersion(t, s, host); version != versionBefore || xmin != xminBefore {
		t.Fatalf("dormant cleanup wrote the machine row: version %s -> %s", versionBefore, version)
	}
}

// A dormant, addressless link that only carries a domain or a stale name is
// renamed and made DNS-silent; a dormant link's Static address is kept.
func TestAdminRecDormantNamingAndStaticAddress(t *testing.T) {
	s := newTestServer(t)
	seg := newDhcpTestSegment(t, s, "adminrec-dormant-naming", "admin", "10.86.4.0/24", "10.86.4.1", "dynamic")
	host, dpus := adminrecTestHost(t, s, "dormant-naming", 3)
	primary := adminrecTestLink(t, s, seg, host, adminrecTestLinkSpec{MAC: "02:5F:00:00:04:01", DpuID: dpus[0], Primary: true,
		Hostname: "10-86-4-2", Domain: true, Address: "10.86.4.2"})
	stale := adminrecTestLink(t, s, seg, host, adminrecTestLinkSpec{MAC: "02:5F:00:00:04:02", DpuID: dpus[1],
		Hostname: "old-name", Domain: true})
	static := adminrecTestLink(t, s, seg, host, adminrecTestLinkSpec{MAC: "02:5F:00:00:04:03", DpuID: dpus[2],
		Hostname: "10-86-4-50", Domain: true, Address: "10.86.4.50", AllocType: "static"})

	beforePrimary, beforeStatic := adminrecTestLoad(t, s, primary), adminrecTestLoad(t, s, static)
	versionBefore, _, _ := adminrecTestVersion(t, s, host)

	if adminrecTestReconcile(t, s, host) {
		t.Fatal("dormant renaming alone must not report an active config change")
	}
	got := adminrecTestLoad(t, s, stale)
	if got.DomainID.Valid || got.Hostname != "noip-02-5F-00-00-04-02" || got.V4Removed {
		t.Fatalf("addressless dormant link: %+v", got)
	}
	adminrecTestWantRow(t, "primary", adminrecTestLoad(t, s, primary), beforePrimary)
	adminrecTestWantRow(t, "dormant link with a static address", adminrecTestLoad(t, s, static), beforeStatic)
	if version, _, _ := adminrecTestVersion(t, s, host); version != versionBefore {
		t.Fatalf("network config version %s -> %s", versionBefore, version)
	}
}

// (d) The host's primary is a host NIC no DPU backs: it stays the active
// config source untouched, and every DPU-backed link is cleaned up.
func TestAdminRecNonDpuPrimary(t *testing.T) {
	s := newTestServer(t)
	seg := newDhcpTestSegment(t, s, "adminrec-hostnic", "admin", "10.86.5.0/24", "10.86.5.1", "dynamic")
	host, dpus := adminrecTestHost(t, s, "hostnic", 2)
	hostNIC := adminrecTestLink(t, s, seg, host, adminrecTestLinkSpec{MAC: "02:5F:00:00:05:01", Primary: true,
		Hostname: "10-86-5-2", Domain: true, Address: "10.86.5.2"})
	withAddress := adminrecTestLink(t, s, seg, host, adminrecTestLinkSpec{MAC: "02:5F:00:00:05:02", DpuID: dpus[0],
		Hostname: "10-86-5-3", Domain: true, Address: "10.86.5.3"})
	withDomain := adminrecTestLink(t, s, seg, host, adminrecTestLinkSpec{MAC: "02:5F:00:00:05:03", DpuID: dpus[1],
		Hostname: "noip-02-5F-00-00-05-03", Domain: true})

	beforeNIC := adminrecTestLoad(t, s, hostNIC)
	versionBefore, _, xminBefore := adminrecTestVersion(t, s, host)

	if adminrecTestReconcile(t, s, host) {
		t.Fatal("a host with a non-DPU primary must not report an active config change")
	}

	adminrecTestWantRow(t, "host NIC", adminrecTestLoad(t, s, hostNIC), beforeNIC)
	got := adminrecTestLoad(t, s, withAddress)
	if got.Primary || len(got.Addresses) != 0 || got.DomainID.Valid || got.Hostname != "noip-02-5F-00-00-05-02" || !got.V4Removed {
		t.Fatalf("DPU link that held an address: %+v", got)
	}
	got = adminrecTestLoad(t, s, withDomain)
	if got.Primary || len(got.Addresses) != 0 || got.DomainID.Valid || got.Hostname != "noip-02-5F-00-00-05-03" || got.V4Removed {
		t.Fatalf("DPU link that held a domain: %+v", got)
	}
	if version, _, xmin := adminrecTestVersion(t, s, host); version != versionBefore || xmin != xminBefore {
		t.Fatalf("the machine row was written: version %s -> %s", versionBefore, version)
	}
}

// The host boots from a primary outside the admin segments (a HostInband
// NIC): its DPU admin links are dormant and are cleaned, not an error.
func TestAdminRecHostInbandPrimary(t *testing.T) {
	s := newTestServer(t)
	admin := newDhcpTestSegment(t, s, "adminrec-inband-admin", "admin", "10.86.6.0/24", "10.86.6.1", "dynamic")
	inband := newDhcpTestSegment(t, s, "adminrec-inband-host", "host_inband", "10.86.7.0/24", "10.86.7.1", "dynamic")
	host, dpus := adminrecTestHost(t, s, "inband", 1)
	hostNIC := adminrecTestLink(t, s, inband, host, adminrecTestLinkSpec{MAC: "02:5F:00:00:06:01", Primary: true,
		Hostname: "10-86-7-2", Domain: true, Address: "10.86.7.2"})
	dpuLink := adminrecTestLink(t, s, admin, host, adminrecTestLinkSpec{MAC: "02:5F:00:00:06:02", DpuID: dpus[0],
		Hostname: "10-86-6-2", Domain: true, Address: "10.86.6.2"})

	beforeNIC := adminrecTestLoad(t, s, hostNIC)
	if adminrecTestReconcile(t, s, host) {
		t.Fatal("a host with a HostInband primary must not report an active config change")
	}
	adminrecTestWantRow(t, "host NIC", adminrecTestLoad(t, s, hostNIC), beforeNIC)
	got := adminrecTestLoad(t, s, dpuLink)
	if len(got.Addresses) != 0 || got.DomainID.Valid || got.Hostname != "noip-02-5F-00-00-06-02" || !got.V4Removed {
		t.Fatalf("dormant DPU link: %+v", got)
	}
}

// (e) Hosts the reconcile has nothing to do for: an unknown host id, a host
// without interfaces, and a host whose only admin interface no DPU backs,
// even one that would otherwise need a repair.
func TestAdminRecNoAdminInterfaces(t *testing.T) {
	s := newTestServer(t)
	unknown := machinemodel.NewMachineID(machinemodel.MachineIDSourceTpm, sha256.Sum256([]byte("adminrec-unknown")), machinemodel.MachineTypeHost)
	if adminrecTestReconcile(t, s, unknown.String()) {
		t.Fatal("an unknown host reported an active config change")
	}

	bare, _ := adminrecTestHost(t, s, "bare", 0)
	versionBefore, _, xminBefore := adminrecTestVersion(t, s, bare)
	if adminrecTestReconcile(t, s, bare) {
		t.Fatal("a host without interfaces reported an active config change")
	}
	if version, _, xmin := adminrecTestVersion(t, s, bare); version != versionBefore || xmin != xminBefore {
		t.Fatal("the machine row of a host without interfaces was written")
	}

	seg := newDhcpTestSegment(t, s, "adminrec-nodpu", "admin", "10.86.8.0/24", "10.86.8.1", "dynamic")
	host, _ := adminrecTestHost(t, s, "nodpu", 0)
	nic := adminrecTestLink(t, s, seg, host, adminrecTestLinkSpec{MAC: "02:5F:00:00:08:01", Primary: true, Hostname: "stale-name"})
	before := adminrecTestLoad(t, s, nic)
	if adminrecTestReconcile(t, s, host) {
		t.Fatal("a host without DPU-backed links reported an active config change")
	}
	adminrecTestWantRow(t, "host NIC", adminrecTestLoad(t, s, nic), before)
}

// The primary DPU-backed link lost its address, name and domain and no
// dormant link holds one: a new address is allocated from the segment, the
// link is named after it and rejoins the segment's domain.
func TestAdminRecAllocatesMissingAddress(t *testing.T) {
	s := newTestServer(t)
	seg := newDhcpTestSegment(t, s, "adminrec-alloc", "admin", "10.86.9.0/24", "10.86.9.1", "dynamic")
	host, dpus := adminrecTestHost(t, s, "alloc", 2)
	primary := adminrecTestLink(t, s, seg, host, adminrecTestLinkSpec{MAC: "02:5F:00:00:09:01", DpuID: dpus[0], Primary: true,
		Hostname: "needs-reconciliation"})
	dormant := adminrecTestLink(t, s, seg, host, adminrecTestLinkSpec{MAC: "02:5F:00:00:09:02", DpuID: dpus[1],
		Hostname: "noip-02-5F-00-00-09-02"})
	beforeDormant := adminrecTestLoad(t, s, dormant)
	versionBefore, _, _ := adminrecTestVersion(t, s, host)

	if !adminrecTestReconcile(t, s, host) {
		t.Fatal("allocating the primary's address must report an active config change")
	}

	got := adminrecTestLoad(t, s, primary)
	// The first free address: the gateway .1 is reserved.
	adminrecTestWantStrings(t, "primary addresses", got.AddressesWithoutRowID, "10.86.9.2 dhcp")
	if got.Hostname != "10-86-9-2" || got.DomainID.String != seg.DomainID || got.V4Removed {
		t.Fatalf("primary after allocation: %+v", got)
	}
	adminrecTestWantRow(t, "dormant", adminrecTestLoad(t, s, dormant), beforeDormant)
	if version, _, _ := adminrecTestVersion(t, s, host); version.VersionNr() != versionBefore.VersionNr()+1 {
		t.Fatalf("network config version %s -> %s, want one increment", versionBefore, version)
	}
	if adminrecTestReconcile(t, s, host) {
		t.Fatal("the second reconcile reported an active config change")
	}
}

// The primary only lost its domain: the name pass alone is an active config
// change.
func TestAdminRecPrimaryDomainRestored(t *testing.T) {
	s := newTestServer(t)
	seg := newDhcpTestSegment(t, s, "adminrec-domain", "admin", "10.86.10.0/24", "10.86.10.1", "dynamic")
	host, dpus := adminrecTestHost(t, s, "domain", 1)
	primary := adminrecTestLink(t, s, seg, host, adminrecTestLinkSpec{MAC: "02:5F:00:00:0A:01", DpuID: dpus[0], Primary: true,
		Hostname: "10-86-10-2", Address: "10.86.10.2"})
	before := adminrecTestLoad(t, s, primary)
	versionBefore, _, _ := adminrecTestVersion(t, s, host)

	if !adminrecTestReconcile(t, s, host) {
		t.Fatal("restoring the primary's domain must report an active config change")
	}
	got := adminrecTestLoad(t, s, primary)
	if got.DomainID.String != seg.DomainID || got.Hostname != "10-86-10-2" {
		t.Fatalf("primary: %+v", got)
	}
	adminrecTestWantStrings(t, "primary addresses", got.Addresses, before.Addresses...)
	if version, _, _ := adminrecTestVersion(t, s, host); version.VersionNr() != versionBefore.VersionNr()+1 {
		t.Fatalf("network config version %s -> %s, want one increment", versionBefore, version)
	}
}

// Permanent failures: an addressless primary on a Reserved segment with no
// donor, and DPU-backed links with no primary interface at all. The error is
// returned, nothing is written and the BMC endpoint is not flagged.
func TestAdminRecPermanentFailures(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()

	reserved := newDhcpTestSegment(t, s, "adminrec-reserved", "admin", "10.86.11.0/24", "10.86.11.1", "reserved")
	host, dpus := adminrecTestHost(t, s, "reserved", 1)
	primary := adminrecTestLink(t, s, reserved, host, adminrecTestLinkSpec{MAC: "02:5F:00:00:0B:01", DpuID: dpus[0], Primary: true,
		Hostname: "noip-02-5F-00-00-0B-01"})
	bmc := adminrecTestBmc(t, s, host, "adminrec-reserved-bmc", "10.86.12.0/24", "02:5F:00:00:0B:02", "10.86.12.5")
	before := adminrecTestLoad(t, s, primary)
	versionBefore, _, xminBefore := adminrecTestVersion(t, s, host)

	changed, err := s.reconcileAdminAddressesAfterCommit(ctx, host)
	if changed {
		t.Fatal("a failed reconcile reported an active config change")
	}
	wantStatus(t, coreStatus(err), codes.Internal,
		"internal error: segment adminrec-reserved configured for static DHCP leases only; no static reservation for MAC 02:5F:00:00:0B:01")
	adminrecTestWantRow(t, "primary", adminrecTestLoad(t, s, primary), before)
	if version, _, xmin := adminrecTestVersion(t, s, host); version != versionBefore || xmin != xminBefore {
		t.Fatal("the machine row was written by a failed reconcile")
	}
	if adminrecTestExplorationRequested(t, s, bmc) {
		t.Fatal("a permanent failure flagged the BMC endpoint for exploration")
	}

	// An operator-provided Static address restores service; the next
	// reconcile keeps its type and only restores the name and domain.
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO machine_interface_addresses (interface_id, address, allocation_type) VALUES ($1, '10.86.11.20'::inet, 'static')`, primary); err != nil {
		t.Fatal(err)
	}
	if !adminrecTestReconcile(t, s, host) {
		t.Fatal("naming the statically addressed primary must report an active config change")
	}
	got := adminrecTestLoad(t, s, primary)
	adminrecTestWantStrings(t, "primary addresses", got.AddressesWithoutRowID, "10.86.11.20 static")
	if got.Hostname != "10-86-11-20" || got.DomainID.String != reserved.DomainID {
		t.Fatalf("primary: %+v", got)
	}

	seg := newDhcpTestSegment(t, s, "adminrec-noprimary", "admin", "10.86.13.0/24", "10.86.13.1", "dynamic")
	broken, brokenDpus := adminrecTestHost(t, s, "noprimary", 1)
	link := adminrecTestLink(t, s, seg, broken, adminrecTestLinkSpec{MAC: "02:5F:00:00:0D:01", DpuID: brokenDpus[0],
		Hostname: "10-86-13-2", Domain: true, Address: "10.86.13.2"})
	beforeLink := adminrecTestLoad(t, s, link)
	changed, err = s.reconcileAdminAddressesAfterCommit(ctx, broken)
	if changed {
		t.Fatal("a failed reconcile reported an active config change")
	}
	wantStatus(t, coreStatus(err), codes.Internal,
		"internal error: Host "+broken+" has DPU-backed admin interfaces but no primary admin interface")
	adminrecTestWantRow(t, "link of the host without a primary", adminrecTestLoad(t, s, link), beforeLink)
}

// A transient failure: the allocation finds every address of the segment
// locked by another session on each of the three attempts. The error is
// TryAgain, nothing is written, and the host's BMC endpoint is flagged for
// exploration. Once the locks are gone the next call makes the repair.
func TestAdminRecTransientFailureFlagsExploration(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	seg := newDhcpTestSegment(t, s, "adminrec-transient", "admin", "10.86.14.0/29", "10.86.14.1", "dynamic")
	host, dpus := adminrecTestHost(t, s, "transient", 1)
	primary := adminrecTestLink(t, s, seg, host, adminrecTestLinkSpec{MAC: "02:5F:00:00:0E:01", DpuID: dpus[0], Primary: true,
		Hostname: "needs-reconciliation"})
	bmc := adminrecTestBmc(t, s, host, "adminrec-transient-bmc", "10.86.15.0/24", "02:5F:00:00:0E:02", "10.86.15.5")
	before := adminrecTestLoad(t, s, primary)
	versionBefore, _, xminBefore := adminrecTestVersion(t, s, host)

	// Hold the allocator's per-address lock of every address of the prefix.
	gate, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Rollback()
	prefix := netip.MustParsePrefix("10.86.14.0/29")
	for address := prefix.Addr(); prefix.Contains(address); address = address.Next() {
		var locked bool
		if err := gate.QueryRowContext(ctx, "SELECT pg_try_advisory_xact_lock(hashtextextended($1::text, 0))",
			fmt.Sprintf("%s:%s", seg.ID, address)).Scan(&locked); err != nil {
			t.Fatal(err)
		}
		if !locked {
			t.Fatalf("another session holds the address lock of %s", address)
		}
	}

	changed, err := s.reconcileAdminAddressesAfterCommit(ctx, host)
	if changed || !errors.Is(err, errTryAgain) {
		t.Fatalf("got (%v, %v), want TryAgain", changed, err)
	}
	if !adminrecTestExplorationRequested(t, s, bmc) {
		t.Fatal("a transient failure must flag the host BMC for exploration")
	}
	adminrecTestWantRow(t, "primary", adminrecTestLoad(t, s, primary), before)
	if version, _, xmin := adminrecTestVersion(t, s, host); version != versionBefore || xmin != xminBefore {
		t.Fatal("the machine row was written by a failed reconcile")
	}

	if err := gate.Rollback(); err != nil {
		t.Fatal(err)
	}
	if !adminrecTestReconcile(t, s, host) {
		t.Fatal("the repair after the locks are gone must report an active config change")
	}
	got := adminrecTestLoad(t, s, primary)
	adminrecTestWantStrings(t, "primary addresses", got.AddressesWithoutRowID, "10.86.14.2 dhcp")
	if got.Hostname != "10-86-14-2" || got.DomainID.String != seg.DomainID {
		t.Fatalf("primary: %+v", got)
	}
	if version, _, _ := adminrecTestVersion(t, s, host); version.VersionNr() != versionBefore.VersionNr()+1 {
		t.Fatalf("network config version %s -> %s, want one increment", versionBefore, version)
	}
	// The request stays for Site Explorer to consume.
	if !adminrecTestExplorationRequested(t, s, bmc) {
		t.Fatal("the exploration request was cleared")
	}
}

// When every swap of the network config bump finds the version already
// moved, the reconcile gives up with NetworkConfigVersionChanged after three
// attempts of three swaps each: the repair is rolled back with the bump and
// the BMC endpoint is flagged. The trigger that moves the version is limited
// to this test's host row.
func TestAdminRecConfigBumpLosesEverySwap(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	seg := newDhcpTestSegment(t, s, "adminrec-swap", "admin", "10.86.16.0/24", "10.86.16.1", "dynamic")
	host, dpus := adminrecTestHost(t, s, "swap", 1)
	primary := adminrecTestLink(t, s, seg, host, adminrecTestLinkSpec{MAC: "02:5F:00:00:10:01", DpuID: dpus[0], Primary: true,
		Hostname: "10-86-16-2", Address: "10.86.16.2"})
	bmc := adminrecTestBmc(t, s, host, "adminrec-swap-bmc", "10.86.17.0/24", "02:5F:00:00:10:02", "10.86.17.5")
	before := adminrecTestLoad(t, s, primary)
	versionBefore, _, _ := adminrecTestVersion(t, s, host)

	for _, statement := range []string{
		`CREATE SEQUENCE adminrec_network_config_swaps`,
		`CREATE FUNCTION adminrec_move_version_under_the_swap() RETURNS trigger LANGUAGE plpgsql AS $$
         BEGIN
             IF pg_trigger_depth() > 1 THEN
                 RETURN NEW;
             END IF;
             PERFORM nextval('adminrec_network_config_swaps');
             UPDATE machines SET network_config_version = NEW.network_config_version
             WHERE id = OLD.id;
             RETURN NULL;
         END $$`,
		`CREATE TRIGGER adminrec_move_version_under_the_swap
             BEFORE UPDATE OF network_config_version ON machines
             FOR EACH ROW WHEN (OLD.id = '` + host + `') EXECUTE FUNCTION adminrec_move_version_under_the_swap()`,
	} {
		if _, err := s.db.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	// Stop moving the version once the test is over, without dropping anything.
	defer func() {
		if _, err := s.db.ExecContext(ctx, `ALTER TABLE machines DISABLE TRIGGER adminrec_move_version_under_the_swap`); err != nil {
			t.Error(err)
		}
	}()

	changed, err := s.reconcileAdminAddressesAfterCommit(ctx, host)
	var versionChanged *adminrecNetworkConfigVersionChangedError
	if changed || !errors.As(err, &versionChanged) {
		t.Fatalf("got (%v, %v), want NetworkConfigVersionChanged", changed, err)
	}
	if versionChanged.machineID != host || versionChanged.attempts != 3 {
		t.Fatalf("error %+v", versionChanged)
	}
	if want := "network configuration version of machine " + host + " changed under the repair after 3 attempts"; err.Error() != want {
		t.Fatalf("error text %q, want %q", err.Error(), want)
	}
	if swaps := dhcpTestCount(t, s, `SELECT COALESCE(pg_sequence_last_value('adminrec_network_config_swaps'), 0)`); swaps != 9 {
		t.Fatalf("%d swaps, want three reconcile attempts of three swaps each", swaps)
	}
	adminrecTestWantRow(t, "primary: the repair is rolled back with the bump", adminrecTestLoad(t, s, primary), before)
	if version, _, _ := adminrecTestVersion(t, s, host); version != versionBefore {
		t.Fatalf("network config version %s -> %s", versionBefore, version)
	}
	if !adminrecTestExplorationRequested(t, s, bmc) {
		t.Fatal("losing every swap must flag the host BMC for exploration")
	}
}

// is_transient_reconcile_failure: TryAgain, NetworkConfigVersionChanged and a
// Postgres deadlock or serialization failure, however they are wrapped.
func TestAdminRecTransientClassification(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		want bool
	}{
		{"TryAgain", errTryAgain, true},
		{"wrapped TryAgain", fmt.Errorf("allocation: %w", errTryAgain), true},
		{"NetworkConfigVersionChanged", &adminrecNetworkConfigVersionChangedError{machineID: "m", attempts: 3}, true},
		{"deadlock", &pgconn.PgError{Code: "40P01"}, true},
		{"serialization failure", fmt.Errorf("commit: %w", &pgconn.PgError{Code: "40001"}), true},
		{"unique violation", &pgconn.PgError{Code: "23505"}, false},
		{"lock not available", &pgconn.PgError{Code: "55P03"}, false},
		{"internal", internalf("no primary"), false},
		{"resource exhausted", &resourceExhaustedError{"No IP addresses left"}, false},
		{"connection", sql.ErrConnDone, false},
	} {
		if got := adminrecIsTransientFailure(c.err); got != c.want {
			t.Errorf("%s: transient = %v, want %v", c.name, got, c.want)
		}
	}
}
