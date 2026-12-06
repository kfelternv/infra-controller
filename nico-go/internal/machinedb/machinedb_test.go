package machinedb

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/db"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

var (
	poolOnce sync.Once
	testPool *sql.DB
	poolErr  error
)

// newPool returns a pool on a fresh database migrated with Core's
// migrations, shared by the package's tests.
func newPool(t *testing.T) *sql.DB {
	t.Helper()
	base := os.Getenv("NICO_GO_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("NICO_GO_TEST_DATABASE_URL is not set; start dev/ram-postgres.sh and point it there")
	}
	poolOnce.Do(func() {
		ctx := context.Background()
		admin, err := db.Open(ctx, base, 1)
		if err != nil {
			poolErr = err
			return
		}
		defer admin.Close()
		var suffix [6]byte
		_, _ = rand.Read(suffix[:])
		name := "nico_go_machinedb_" + hex.EncodeToString(suffix[:])
		if _, poolErr = admin.ExecContext(ctx, "CREATE DATABASE "+name); poolErr != nil {
			return
		}
		u, err := url.Parse(base)
		if err != nil {
			poolErr = err
			return
		}
		u.Path = "/" + name
		pool, err := db.Open(ctx, u.String(), 8)
		if err != nil {
			poolErr = err
			return
		}
		dir := os.Getenv("NICO_GO_MIGRATIONS_DIR")
		if dir == "" {
			dir = "../../../crates/api-db/migrations"
		}
		if _, poolErr = db.Migrate(ctx, pool, dir); poolErr != nil {
			return
		}
		testPool = pool
	})
	if poolErr != nil {
		t.Fatal(poolErr)
	}
	return testPool
}

var ctx = context.Background()

func ptr[T any](v T) *T { return &v }

func newID(t *testing.T, ty machinemodel.MachineType) machinemodel.MachineID {
	t.Helper()
	var hash [32]byte
	_, _ = rand.Read(hash[:])
	id := machinemodel.NewMachineID(machinemodel.MachineIDSourceTpm, hash, ty)
	if _, err := machinemodel.ParseMachineID(id.String()); err != nil {
		t.Fatal(err)
	}
	return id
}

func randomMAC() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	b[0] &^= 1 // unicast
	return fmt.Sprintf("%02X:%02X:%02X:%02X:%02X:%02X", b[0], b[1], b[2], b[3], b[4], b[5])
}

func mustExec(t *testing.T, q Querier, query string, args ...any) {
	t.Helper()
	if _, err := q.ExecContext(ctx, query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func scalar[T any](t *testing.T, q Querier, query string, args ...any) T {
	t.Helper()
	var v T
	if err := q.QueryRowContext(ctx, query, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return v
}

// machineRow reads a machines row back as its JSON object.
func machineRow(t *testing.T, q Querier, id fmt.Stringer) map[string]any {
	t.Helper()
	raw := scalar[[]byte](t, q, "SELECT to_jsonb(m) FROM machines m WHERE id = $1", id.String())
	var row map[string]any
	if err := json.Unmarshal(raw, &row); err != nil {
		t.Fatal(err)
	}
	return row
}

// changedColumns names the columns that differ between two reads of a row,
// leaving out `updated`, which a trigger sets on every update.
func changedColumns(before, after map[string]any) []string {
	var out []string
	for k, v := range after {
		if k != "updated" && !reflect.DeepEqual(before[k], v) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func wantJSON(t *testing.T, what string, got any, want string) {
	t.Helper()
	var w any
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("%s: bad want %s: %v", what, want, err)
	}
	if !reflect.DeepEqual(got, w) {
		g, _ := json.Marshal(got)
		t.Errorf("%s = %s, want %s", what, g, want)
	}
}

type historyRow struct{ State, Version string }

func history(t *testing.T, q Querier, id fmt.Stringer) []historyRow {
	t.Helper()
	rows, err := q.QueryContext(ctx, "SELECT state::text, state_version FROM machine_state_history WHERE object_id = $1 ORDER BY id", id.String())
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []historyRow
	for rows.Next() {
		var r historyRow
		if err := rows.Scan(&r.State, &r.Version); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func stateJSON(t *testing.T, state machinemodel.ManagedHostState) string {
	t.Helper()
	b, err := machinemodel.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func sameJSON(a, b string) bool {
	var x, y any
	return json.Unmarshal([]byte(a), &x) == nil && json.Unmarshal([]byte(b), &y) == nil && reflect.DeepEqual(x, y)
}

var (
	hostInit = machinemodel.ManagedHostStateHostInit{MachineState: machinemodel.MachineStateInit{}}
	ready    = machinemodel.ManagedHostStateReady{}
)

type managedHost struct {
	host machinemodel.HostMachineID
	dpus []machinemodel.DpuMachineID
}

func (m managedHost) all() []machinemodel.MachineID {
	out := []machinemodel.MachineID{m.host.MachineID}
	for _, d := range m.dpus {
		out = append(out, d.MachineID)
	}
	return out
}

func newSegment(t *testing.T, q Querier) string {
	t.Helper()
	return scalar[string](t, q,
		"INSERT INTO network_segments (name, version, network_segment_type) VALUES ($1, $2, 'admin') RETURNING id::text",
		"seg-"+randomMAC(), configversion.Initial())
}

func addInterface(t *testing.T, q Querier, segment string, machine fmt.Stringer, attachedDpu any, mac string, primary bool, kind string) {
	t.Helper()
	mustExec(t, q, `INSERT INTO machine_interfaces
		(machine_id, attached_dpu_machine_id, segment_id, mac_address, primary_interface, hostname, association_type, interface_type)
		VALUES ($1, $2, $3::uuid, $4::macaddr, $5, $6, 'Machine', $7::interface_type)`,
		machine.String(), attachedDpu, segment, mac, primary, "h-"+strings.ToLower(strings.ReplaceAll(mac, ":", "")), kind)
}

func addTopology(t *testing.T, q Querier, machine fmt.Stringer, info string) {
	t.Helper()
	mustExec(t, q, "INSERT INTO machine_topologies (machine_id, topology) VALUES ($1, $2)", machine.String(),
		`{"discovery_data":{"Info":`+info+`},"bmc_info":{"ip":"192.0.2.10","mac":"`+randomMAC()+`","version":"1","firmware_version":"2.0"}}`)
}

// newManagedHost creates a host in `state` with nDpus DPUs through Create,
// and wires them the way site explorer does: one host interface per DPU
// (the one of primaryDpu is the primary interface), each DPU's own
// interface, and a topology per machine. The DPUs' factory MACs appear in
// the host's hardware info with PCI slots descending by DPU index.
func newManagedHost(t *testing.T, q Querier, nDpus, primaryDpu int, state machinemodel.ManagedHostState) managedHost {
	t.Helper()
	var mh managedHost
	hostID := newID(t, machinemodel.MachineTypeHost)
	mh.host = machinemodel.HostMachineID{MachineID: hostID}
	if _, err := Create(ctx, q, nil, hostID, state, nil, machinemodel.CurrentStateModelVersion); err != nil {
		t.Fatal(err)
	}
	segment := newSegment(t, q)
	var hostNics []string
	for i := 0; i < nDpus; i++ {
		dpuID := newID(t, machinemodel.MachineTypeDpu)
		mh.dpus = append(mh.dpus, machinemodel.DpuMachineID{MachineID: dpuID})
		if _, err := Create(ctx, q, nil, dpuID, state, nil, machinemodel.CurrentStateModelVersion); err != nil {
			t.Fatal(err)
		}
		factoryMAC := randomMAC()
		addInterface(t, q, segment, hostID, dpuID.String(), factoryMAC, i == primaryDpu, "Data")
		addInterface(t, q, segment, dpuID, dpuID.String(), randomMAC(), true, "Data")
		addTopology(t, q, dpuID, `{"machine_type":"aarch64","tpm_ek_certificate":null,"dpu_info":{"part_number":"MBF2H516A-CENOT","factory_mac_address":"`+factoryMAC+`"}}`)
		hostNics = append(hostNics, fmt.Sprintf(`{"mac_address":%q,"pci_properties":{"slot":"0000:%02d:00.0"}}`, factoryMAC, nDpus-i))
	}
	addTopology(t, q, hostID, `{"machine_type":"x86_64","tpm_ek_certificate":null,"gpus":[],"network_interfaces":[`+strings.Join(hostNics, ",")+`]}`)
	return mh
}

func inTx(t *testing.T, pool *sql.DB, f func(tx *sql.Tx)) {
	t.Helper()
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	f(tx)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// recorder logs the first words of each statement before running it.
type recorder struct {
	q   Querier
	log []string
}

func (r *recorder) note(query string) {
	fields := strings.Fields(query)
	if len(fields) > 3 {
		fields = fields[:3]
	}
	r.log = append(r.log, strings.Join(fields, " "))
}

func (r *recorder) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	r.note(query)
	return r.q.ExecContext(ctx, query, args...)
}

func (r *recorder) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	r.note(query)
	return r.q.QueryContext(ctx, query, args...)
}

func (r *recorder) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	r.note(query)
	return r.q.QueryRowContext(ctx, query, args...)
}

func version(t *testing.T, q Querier, id fmt.Stringer) configversion.ConfigVersion {
	t.Helper()
	v, err := configversion.Parse(scalar[string](t, q, "SELECT controller_state_version FROM machines WHERE id = $1", id.String()))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestCreateHost(t *testing.T) {
	pool := newPool(t)
	id := newID(t, machinemodel.MachineTypeHost)
	expected := &ExpectedMachineData{
		Metadata:        machinemodel.Metadata{Name: "host-a", Description: "first host", Labels: map[string]string{"rack": "r1"}},
		RackID:          ptr("rack-7"),
		SkuID:           ptr("sku-1"),
		DpfEnabled:      ptr(false),
		DisableLockdown: ptr(true),
		Interfaces: []ExpectedInterface{
			{NicType: ptr("CX9"), LogicalIfname: ptr("eth_r0_p1")},
			{NicType: ptr("CX9"), LogicalIfname: ptr("eth_r9_p1")},  // rail out of range
			{NicType: ptr("CX9"), LogicalIfname: ptr("eth_r01_p1")}, // not canonical
			{NicType: ptr("CX7"), LogicalIfname: ptr("eth_r1_p1")},
			{NicType: ptr("CX9")},
		},
	}
	before := time.Now()
	machine, err := Create(ctx, pool, nil, id, hostInit, expected, machinemodel.CurrentStateModelVersion)
	if err != nil {
		t.Fatal(err)
	}
	// Core returns the machine as read before `advance`.
	if machine.ID != id || machine.State.Version.VersionNr() != 1 || !machinemodel.Equal(machine.State.Value, machinemodel.ManagedHostState(hostInit)) {
		t.Errorf("returned machine = %s %s %v", machine.ID, machine.State.Version, machine.State.Value)
	}
	if machine.Metadata.Name != "host-a" || machine.Row.Dpf.Enabled || !machine.Row.HostProfile.DisableLockdown {
		t.Errorf("returned machine metadata/dpf/profile = %+v %+v %+v", machine.Metadata, machine.Row.Dpf, machine.Row.HostProfile)
	}

	row := machineRow(t, pool, id)
	wantJSON(t, "controller_state", row["controller_state"], `{"state":"hostinit","machine_state":{"state":"init"}}`)
	wantJSON(t, "network_config", row["network_config"], `{"loopback_ip":null,"loopback_ip_v6":null,"use_admin_network":true,"quarantine_state":null,"use_admin_network_changed":null}`)
	wantJSON(t, "labels", row["labels"], `{"rack":"r1"}`)
	wantJSON(t, "dpf", row["dpf"], `{"enabled":false,"used_for_ingestion":false}`)
	wantJSON(t, "host_profile", row["host_profile"], `{"disable_lockdown":true,"retain_hbn_config_on_boot":false}`)
	for column, want := range map[string]any{
		"id": id.String(), "name": "host-a", "description": "first host", "rack_id": "rack-7", "hw_sku": "sku-1",
		"machine_state_model_version": float64(3), "asn": nil,
	} {
		if !reflect.DeepEqual(row[column], want) {
			t.Errorf("%s = %#v, want %#v", column, row[column], want)
		}
	}
	stateVersion, err := configversion.Parse(row["controller_state_version"].(string))
	if err != nil || stateVersion.VersionNr() != 2 || stateVersion.Timestamp().Before(before.Add(-time.Second)) {
		t.Errorf("controller_state_version = %v (%v), want V2 stamped now", row["controller_state_version"], err)
	}
	for _, column := range []string{"version", "network_config_version"} {
		v, err := configversion.Parse(row[column].(string))
		if err != nil || v.VersionNr() != 1 || v.Timestamp().Before(before.Add(-time.Second)) {
			t.Errorf("%s = %v (%v), want V1 stamped now", column, row[column], err)
		}
	}
	spx := row["spx_multiplane"].(map[string]any)["interfaces"].(map[string]any)
	if len(spx) != 1 {
		t.Fatalf("spx_multiplane interfaces = %v, want only eth_r0_p1", spx)
	}
	rail := spx["eth_r0_p1"].(map[string]any)
	if rev, err := configversion.Parse(rail["revision"].(string)); err != nil || rev.VersionNr() != 1 || rail["cfg_maintenance_mode"] != nil || rail["reference"] != nil || len(rail) != 3 {
		t.Errorf("spx_multiplane interface = %v", rail)
	}

	h := history(t, pool, id)
	if len(h) != 1 || !sameJSON(h[0].State, stateJSON(t, hostInit)) || h[0].Version != row["controller_state_version"] {
		t.Errorf("history = %+v, want one %s record at %v", h, stateJSON(t, hostInit), row["controller_state_version"])
	}

	var (
		powerState, desired string
		offCounter, tried   int
		triedAt             sql.NullTime
	)
	if err := pool.QueryRowContext(ctx, `SELECT last_fetched_power_state::text, desired_power_state::text, last_fetched_off_counter,
		tried_triggering_on_counter, tried_triggering_on_at FROM power_options WHERE host_id = $1`, id.String()).
		Scan(&powerState, &desired, &offCounter, &tried, &triedAt); err != nil {
		t.Fatalf("power_options row: %v", err)
	}
	if powerState != "on" || desired != "on" || offCounter != 0 || tried != 0 || triedAt.Valid {
		t.Errorf("power_options = %s %s %d %d %v", powerState, desired, offCounter, tried, triedAt)
	}

	// The row decodes. The machine snapshot query does not join
	// power_options (the managed host query does, see TestLoadSnapshot).
	found, err := FindOne(ctx, pool, id, MachineSearchConfig{IncludeHistory: true})
	if err != nil {
		t.Fatal(err)
	}
	if found.State.Version != stateVersion || found.Row.PowerOptions != nil ||
		len(found.History) != 1 || found.Row.RackID == nil || *found.Row.RackID != "rack-7" {
		t.Errorf("FindOne after create = version %s, power options %+v, history %+v", found.State.Version, found.Row.PowerOptions, found.History)
	}

	// A second create of the same id fails on the primary key and writes nothing.
	if _, err := Create(ctx, pool, nil, id, ready, nil, machinemodel.CurrentStateModelVersion); err == nil {
		t.Error("second Create of the same id succeeded")
	}
	if got := history(t, pool, id); len(got) != 1 {
		t.Errorf("history after failed create = %+v", got)
	}
}

func TestCreateDefaultsAndRejections(t *testing.T) {
	pool := newPool(t)

	// No expected machine: name is the id, DPF enabled, default profile.
	id := newID(t, machinemodel.MachineTypeHost)
	if _, err := Create(ctx, pool, nil, id, ready, nil, machinemodel.CurrentStateModelVersion); err != nil {
		t.Fatal(err)
	}
	row := machineRow(t, pool, id)
	wantJSON(t, "dpf", row["dpf"], `{"enabled":true,"used_for_ingestion":false}`)
	wantJSON(t, "host_profile", row["host_profile"], `{"disable_lockdown":false,"retain_hbn_config_on_boot":false}`)
	wantJSON(t, "labels", row["labels"], `{}`)
	if row["name"] != id.String() || row["description"] != "" || row["rack_id"] != nil || row["hw_sku"] != nil || row["spx_multiplane"] != nil {
		t.Errorf("defaults: name %v description %v rack %v sku %v spx %v", row["name"], row["description"], row["rack_id"], row["hw_sku"], row["spx_multiplane"])
	}

	// An expected machine without a dpf_enabled value still enables DPF.
	id = newID(t, machinemodel.MachineTypeHost)
	if _, err := Create(ctx, pool, nil, id, ready, &ExpectedMachineData{RetainHbnConfigOnBoot: ptr(true)}, machinemodel.CurrentStateModelVersion); err != nil {
		t.Fatal(err)
	}
	row = machineRow(t, pool, id)
	wantJSON(t, "dpf", row["dpf"], `{"enabled":true,"used_for_ingestion":false}`)
	wantJSON(t, "host_profile", row["host_profile"], `{"disable_lockdown":false,"retain_hbn_config_on_boot":true}`)

	// Multiplane declarations are read for stable hosts only.
	cx9 := &ExpectedMachineData{Interfaces: []ExpectedInterface{{NicType: ptr("CX9"), LogicalIfname: ptr("eth_r3_p7")}}}
	predicted := newID(t, machinemodel.MachineTypePredictedHost)
	if _, err := Create(ctx, pool, nil, predicted, ready, cx9, machinemodel.CurrentStateModelVersion); err != nil {
		t.Fatal(err)
	}
	if row := machineRow(t, pool, predicted); row["spx_multiplane"] != nil {
		t.Errorf("predicted host spx_multiplane = %v, want NULL", row["spx_multiplane"])
	}
	if n := scalar[int](t, pool, "SELECT count(*) FROM power_options WHERE host_id = $1", predicted.String()); n != 1 {
		t.Errorf("predicted host has %d power_options rows, want 1", n)
	}

	// A duplicate declaration is an internal error and nothing is inserted.
	id = newID(t, machinemodel.MachineTypeHost)
	cx9.Interfaces = append(cx9.Interfaces, cx9.Interfaces[0])
	var internal *InternalError
	if _, err := Create(ctx, pool, nil, id, ready, cx9, machinemodel.CurrentStateModelVersion); !errors.As(err, &internal) || internal.Message != "duplicate declared logical interface eth_r3_p7" {
		t.Errorf("duplicate declaration: %v", err)
	}
	if n := scalar[int](t, pool, "SELECT count(*) FROM machines WHERE id = $1", id.String()); n != 0 {
		t.Errorf("machine row written despite the error")
	}
}

// stubPools stands in for Core's resource pools, which this package does
// not implement.
type stubPools struct {
	loopback *machinemodel.IPv6Addr
	asn      int64
	asnErr   error
	owners   []string
}

func (p *stubPools) AllocateLoopbackIPv6(_ context.Context, _ Querier, owner string) (*machinemodel.IPv6Addr, error) {
	p.owners = append(p.owners, "lo:"+owner)
	return p.loopback, nil
}

func (p *stubPools) AllocateFnnAsn(_ context.Context, _ Querier, owner string) (int64, error) {
	p.owners = append(p.owners, "asn:"+owner)
	return p.asn, p.asnErr
}

func TestCreateDpu(t *testing.T) {
	pool := newPool(t)

	// Without pools: no ASN, no IPv6 loopback, no power options.
	id := newID(t, machinemodel.MachineTypeDpu)
	if _, err := Create(ctx, pool, nil, id, ready, nil, machinemodel.CurrentStateModelVersion); err != nil {
		t.Fatal(err)
	}
	row := machineRow(t, pool, id)
	if row["asn"] != nil || row["network_config"].(map[string]any)["loopback_ip_v6"] != nil {
		t.Errorf("asn %v, network_config %v", row["asn"], row["network_config"])
	}
	if n := scalar[int](t, pool, "SELECT count(*) FROM power_options WHERE host_id = $1", id.String()); n != 0 {
		t.Errorf("DPU has %d power_options rows", n)
	}
	if h := history(t, pool, id); len(h) != 1 || h[0].Version != row["controller_state_version"] {
		t.Errorf("DPU history = %+v", h)
	}

	// With pools: the loopback, then the ASN, both for this machine id.
	var addr machinemodel.IPv6Addr
	if err := machinemodel.Unmarshal([]byte(`"fd00::17"`), &addr); err != nil {
		t.Fatal(err)
	}
	id = newID(t, machinemodel.MachineTypeDpu)
	pools := &stubPools{loopback: &addr, asn: 4200000017}
	if _, err := Create(ctx, pool, pools, id, ready, nil, machinemodel.CurrentStateModelVersion); err != nil {
		t.Fatal(err)
	}
	row = machineRow(t, pool, id)
	if row["asn"] != float64(4200000017) || row["network_config"].(map[string]any)["loopback_ip_v6"] != "fd00::17" {
		t.Errorf("asn %v, network_config %v", row["asn"], row["network_config"])
	}
	if want := []string{"lo:" + id.String(), "asn:" + id.String()}; !reflect.DeepEqual(pools.owners, want) {
		t.Errorf("pool calls = %v, want %v", pools.owners, want)
	}

	// A failed ASN allocation is best effort: the DPU is created without one.
	id = newID(t, machinemodel.MachineTypeDpu)
	if _, err := Create(ctx, pool, &stubPools{asnErr: errors.New("pool empty")}, id, ready, nil, machinemodel.CurrentStateModelVersion); err != nil {
		t.Fatal(err)
	}
	if row := machineRow(t, pool, id); row["asn"] != nil {
		t.Errorf("asn = %v after a failed allocation", row["asn"])
	}

	// Pools are not consulted for hosts.
	pools = &stubPools{asn: 1}
	if _, err := Create(ctx, pool, pools, newID(t, machinemodel.MachineTypeHost), ready, nil, machinemodel.CurrentStateModelVersion); err != nil || len(pools.owners) != 0 {
		t.Errorf("host create: %v, pool calls %v", err, pools.owners)
	}
}

func TestLoadSnapshot(t *testing.T) {
	pool := newPool(t)
	mh := newManagedHost(t, pool, 3, 1, hostInit)
	options := LoadSnapshotOptions{}

	snapshot, err := LoadSnapshot(ctx, pool, mh.host.MachineID, options)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot == nil || snapshot.HostSnapshot.ID != mh.host.MachineID {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	if !machinemodel.Equal(snapshot.ManagedState, machinemodel.ManagedHostState(hostInit)) || snapshot.Instance != nil || snapshot.RackHealthOverrides != nil {
		t.Errorf("managed state %v, instance %s, overrides %v", snapshot.ManagedState, snapshot.Instance, snapshot.RackHealthOverrides)
	}
	// Slots descend by DPU index, so slot order is 2,1,0; the primary
	// interface's DPU (1) then moves to the front.
	var got []machinemodel.MachineID
	for _, dpu := range snapshot.DpuSnapshots {
		got = append(got, dpu.ID)
	}
	if want := []machinemodel.MachineID{mh.dpus[1].MachineID, mh.dpus[2].MachineID, mh.dpus[0].MachineID}; !reflect.DeepEqual(got, want) {
		t.Errorf("DPU order = %v, want %v", got, want)
	}

	host := snapshot.HostSnapshot
	if len(host.Row.Interfaces) != 3 || len(host.Row.Topology) != 1 || len(host.HardwareInfo) == 0 || host.Row.PowerOptions == nil {
		t.Fatalf("host interfaces %d, topology %d, hardware info %s, power options %v", len(host.Row.Interfaces), len(host.Row.Topology), host.HardwareInfo, host.Row.PowerOptions)
	}
	attached := map[machinemodel.MachineID]bool{}
	primaries := 0
	for _, iface := range host.Row.Interfaces {
		if iface.AttachedDpuMachineID == nil || iface.MachineID == nil || *iface.MachineID != mh.host.MachineID || iface.InterfaceType != "Data" {
			t.Errorf("host interface = %+v", iface)
			continue
		}
		attached[iface.AttachedDpuMachineID.MachineID] = true
		if iface.PrimaryInterface {
			primaries++
			if iface.AttachedDpuMachineID.MachineID != mh.dpus[1].MachineID {
				t.Errorf("primary interface is attached to %s", iface.AttachedDpuMachineID)
			}
		}
	}
	if len(attached) != 3 || primaries != 1 {
		t.Errorf("host interfaces attach to %d DPUs with %d primaries", len(attached), primaries)
	}
	// Without a BMC interface the topology's bmc_info is used, less ip and mac.
	if b := host.Row.BmcInfo; b.IP != nil || b.Mac != nil || b.FirmwareVersion == nil || *b.FirmwareVersion != "2.0" {
		t.Errorf("host bmc_info = %+v", b)
	}
	for _, dpu := range snapshot.DpuSnapshots {
		if len(dpu.Row.Interfaces) != 1 || len(dpu.Row.Topology) != 1 || !strings.Contains(string(dpu.HardwareInfo), "MBF2H516A-CENOT") || dpu.Row.PowerOptions != nil {
			t.Errorf("DPU %s: interfaces %d, topology %d, hardware info %s, power options %v", dpu.ID, len(dpu.Row.Interfaces), len(dpu.Row.Topology), dpu.HardwareInfo, dpu.Row.PowerOptions)
		}
		if !machinemodel.Equal(dpu.State.Value, machinemodel.ManagedHostState(hostInit)) || len(dpu.History) != 0 {
			t.Errorf("DPU %s: state %v, history %v", dpu.ID, dpu.State.Value, dpu.History)
		}
	}
	if len(host.History) != 0 {
		t.Errorf("history loaded without include_history: %+v", host.History)
	}

	// A DPU id resolves to its host's snapshot; an unknown id to nothing.
	byDpu, err := LoadSnapshot(ctx, pool, mh.dpus[2].MachineID, options)
	if err != nil || byDpu == nil || byDpu.HostSnapshot.ID != mh.host.MachineID || len(byDpu.DpuSnapshots) != 3 {
		t.Errorf("snapshot by DPU id = %+v, %v", byDpu, err)
	}
	for _, ty := range []machinemodel.MachineType{machinemodel.MachineTypeHost, machinemodel.MachineTypeDpu} {
		if s, err := LoadSnapshot(ctx, pool, newID(t, ty), options); err != nil || s != nil {
			t.Errorf("snapshot of unknown %s = %v, %v", ty, s, err)
		}
	}

	// History and instance data.
	if err := UpdateState(ctx, pool, mh.host, ready); err != nil {
		t.Fatal(err)
	}
	full, err := LoadSnapshot(ctx, pool, mh.host.MachineID, LoadSnapshotOptions{IncludeHistory: true, IncludeInstanceData: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(full.HostSnapshot.History) != 2 || full.HostSnapshot.History[1].StateVersion != full.HostSnapshot.State.Version ||
		!sameJSON(full.HostSnapshot.History[1].State, `{"state":"ready"}`) || full.Instance != nil {
		t.Errorf("history %+v, instance %s", full.HostSnapshot.History, full.Instance)
	}
	for _, dpu := range full.DpuSnapshots {
		if len(dpu.History) != 2 || dpu.State.Version != full.HostSnapshot.State.Version {
			t.Errorf("DPU %s history %+v version %s", dpu.ID, dpu.History, dpu.State.Version)
		}
	}

	// The reduced hardware info scope loads the same host.
	reduced, err := LoadSnapshotWithHardwareInfoScope(ctx, pool, mh.host.MachineID, options, HardwareInfoWithoutComponents)
	if err != nil || reduced == nil || reduced.HardwareInfoScope != HardwareInfoWithoutComponents || len(reduced.DpuSnapshots) != 3 ||
		strings.Contains(string(reduced.HostSnapshot.HardwareInfo), "gpus") || !strings.Contains(string(reduced.HostSnapshot.HardwareInfo), "network_interfaces") ||
		!strings.Contains(string(snapshot.HostSnapshot.HardwareInfo), "gpus") {
		t.Errorf("reduced scope snapshot: %v, %+v", err, reduced)
	}

	// A host without DPUs.
	lone := newManagedHost(t, pool, 0, 0, ready)
	s, err := LoadSnapshot(ctx, pool, lone.host.MachineID, options)
	if err != nil || s == nil || len(s.DpuSnapshots) != 0 {
		t.Errorf("host without DPUs: %+v, %v", s, err)
	}

	// Requesting a host, one of its DPUs twice, another host and an unknown id.
	unknown := newID(t, machinemodel.MachineTypeDpu)
	byID, err := LoadByMachineIDs(ctx, pool, []machinemodel.MachineID{mh.host.MachineID, mh.dpus[0].MachineID, mh.dpus[0].MachineID, lone.host.MachineID, unknown}, options)
	if err != nil {
		t.Fatal(err)
	}
	if len(byID) != 3 || byID[mh.host.MachineID] == nil || byID[mh.host.MachineID] != byID[mh.dpus[0].MachineID] ||
		byID[mh.host.MachineID].HostSnapshot.ID != mh.host.MachineID || byID[lone.host.MachineID].HostSnapshot.ID != lone.host.MachineID {
		t.Errorf("LoadByMachineIDs = %v", byID)
	}
	// DPUs of two hosts resolve to both hosts.
	other := newManagedHost(t, pool, 1, 0, ready)
	byID, err = LoadByMachineIDs(ctx, pool, []machinemodel.MachineID{mh.dpus[2].MachineID, other.dpus[0].MachineID}, options)
	if err != nil || len(byID) != 2 || byID[mh.dpus[2].MachineID].HostSnapshot.ID != mh.host.MachineID || byID[other.dpus[0].MachineID].HostSnapshot.ID != other.host.MachineID {
		t.Errorf("LoadByMachineIDs of two DPUs = %v, %v", byID, err)
	}

	associations, err := LoadDpuHostAssociations(ctx, pool, []machinemodel.DpuMachineID{mh.dpus[0], mh.dpus[1]})
	if err != nil {
		t.Fatal(err)
	}
	if h, found, err := associations.CommonHostMachineID(); err != nil || !found || h != mh.host {
		t.Errorf("common host = %s %v %v", h, found, err)
	}
	associations, _ = LoadDpuHostAssociations(ctx, pool, []machinemodel.DpuMachineID{mh.dpus[0], other.dpus[0]})
	if _, _, err := associations.CommonHostMachineID(); err == nil || err.Error() != "requested DPUs are attached to different hosts" {
		t.Errorf("two hosts: %v", err)
	}
	associations, _ = LoadDpuHostAssociations(ctx, pool, []machinemodel.DpuMachineID{mh.dpus[0], {MachineID: unknown}})
	if _, _, err := associations.CommonHostMachineID(); err == nil || err.Error() != "DPU "+unknown.String()+" is not attached to a host while other requested DPUs are" {
		t.Errorf("incomplete: %v", err)
	}
}

func TestHostWithDpusNeedsPrimaryInterface(t *testing.T) {
	pool := newPool(t)
	mh := newManagedHost(t, pool, 1, 0, ready)
	mustExec(t, pool, "UPDATE machine_interfaces SET primary_interface = false WHERE machine_id = $1", mh.host.String())
	var missing *machinemodel.PrimaryInterfaceMissingError
	if _, err := LoadSnapshot(ctx, pool, mh.host.MachineID, LoadSnapshotOptions{}); !errors.As(err, &missing) {
		t.Errorf("snapshot without a primary interface: %v", err)
	}
	// Core rejects a host row without power options; so does this.
	mustExec(t, pool, "UPDATE machine_interfaces SET primary_interface = true WHERE machine_id = $1", mh.host.String())
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	mustExec(t, tx, "DELETE FROM power_options WHERE host_id = $1", mh.host.String())
	var decode *machinemodel.ColumnDecodeError
	if _, err := LoadSnapshot(ctx, tx, mh.host.MachineID, LoadSnapshotOptions{}); !errors.As(err, &decode) || decode.Index != "host_snapshot" {
		t.Errorf("snapshot of a host without a power_options row: %v", err)
	}
}

func TestLoadHostIDsAndLoadAll(t *testing.T) {
	pool := newPool(t)
	mh := newManagedHost(t, pool, 2, 0, ready)
	predicted := newID(t, machinemodel.MachineTypePredictedHost)
	if _, err := Create(ctx, pool, nil, predicted, ready, nil, machinemodel.CurrentStateModelVersion); err != nil {
		t.Fatal(err)
	}

	ids, err := LoadHostIDs(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[machinemodel.MachineID]bool{}
	for _, id := range ids {
		if id.IsDpu() {
			t.Errorf("LoadHostIDs returned DPU %s", id)
		}
		seen[id.MachineID] = true
	}
	if !seen[mh.host.MachineID] || !seen[predicted] || seen[mh.dpus[0].MachineID] || seen[mh.dpus[1].MachineID] {
		t.Errorf("LoadHostIDs: host %v predicted %v dpus %v %v", seen[mh.host.MachineID], seen[predicted], seen[mh.dpus[0].MachineID], seen[mh.dpus[1].MachineID])
	}
	if n := scalar[int](t, pool, "SELECT count(*) FROM machines WHERE id NOT LIKE 'fm100d%'"); n != len(ids) {
		t.Errorf("LoadHostIDs returned %d ids, the table has %d non-DPU machines", len(ids), n)
	}

	// LoadAll decodes every managed host in the table.
	all, err := LoadAll(ctx, pool, LoadSnapshotOptions{IncludeInstanceData: true})
	if err != nil {
		t.Fatal(err)
	}
	var mine *machinemodel.ManagedHostStateSnapshot
	for _, s := range all {
		if s.HostSnapshot.ID.IsDpu() {
			t.Errorf("LoadAll returned DPU %s as a host", s.HostSnapshot.ID)
		}
		if s.HostSnapshot.ID == mh.host.MachineID {
			mine = s
		}
	}
	if len(all) != len(ids) || mine == nil || len(mine.DpuSnapshots) != 2 {
		t.Errorf("LoadAll returned %d snapshots for %d host ids; mine = %+v", len(all), len(ids), mine)
	}
}

func TestFind(t *testing.T) {
	pool := newPool(t)
	mh := newManagedHost(t, pool, 2, 0, ready)

	if m, err := FindOne(ctx, pool, newID(t, machinemodel.MachineTypeHost), MachineSearchConfig{}); err != nil || m != nil {
		t.Errorf("FindOne of an unknown id = %v, %v", m, err)
	}
	machines, err := Find(ctx, pool, FilterList(mh.all()), MachineSearchConfig{})
	if err != nil || len(machines) != 3 {
		t.Fatalf("Find list = %d machines, %v", len(machines), err)
	}
	if machines, err := Find(ctx, pool, FilterList(nil), MachineSearchConfig{}); err != nil || len(machines) != 0 {
		t.Errorf("Find of an empty list = %d machines, %v", len(machines), err)
	}
	all, err := Find(ctx, pool, FilterAll(), MachineSearchConfig{RackID: ptr("no-such-rack")})
	if err != nil || len(all) != 0 {
		t.Errorf("Find by unknown rack = %d machines, %v", len(all), err)
	}
	mustExec(t, pool, "UPDATE machines SET rack_id = $2 WHERE id = $1", mh.host.String(), "rack-"+mh.host.String()[:20])
	all, err = Find(ctx, pool, FilterAll(), MachineSearchConfig{RackID: ptr("rack-" + mh.host.String()[:20])})
	if err != nil || len(all) != 1 || all[0].ID != mh.host.MachineID {
		t.Errorf("Find by rack = %v, %v", all, err)
	}

	// Quarantine and maintenance filters read the JSON columns.
	mustExec(t, pool, `UPDATE machines SET network_config = network_config || '{"quarantine_state":{"reason":"x","mode":"BlockAllTraffic"}}' WHERE id = $1`, mh.host.String())
	mustExec(t, pool, `UPDATE machines SET health_reports = '{"replace":null,"merges":{"maintenance":{"source":"maintenance","observed_at":null,"successes":[],"alerts":[{"id":"Maintenance","message":"m","classifications":[]}]}}}' WHERE id = $1`, mh.dpus[0].String())
	q, err := Find(ctx, pool, FilterList(mh.all()), MachineSearchConfig{OnlyQuarantine: true})
	if err != nil || len(q) != 1 || q[0].ID != mh.host.MachineID || q[0].NetworkConfig.Value.QuarantineState == nil {
		t.Errorf("Find only_quarantine = %v, %v", q, err)
	}
	m, err := Find(ctx, pool, FilterList(mh.all()), MachineSearchConfig{OnlyMaintenance: true})
	if err != nil || len(m) != 1 || m[0].ID != mh.dpus[0].MachineID {
		t.Errorf("Find only_maintenance = %v, %v", m, err)
	}

	// for_update orders by id and locks the rows: a second transaction
	// cannot take them without waiting.
	inTx(t, pool, func(tx *sql.Tx) {
		locked, err := Find(ctx, tx, FilterList(mh.all()), MachineSearchConfig{ForUpdate: true})
		if err != nil || len(locked) != 3 {
			t.Fatalf("Find for_update = %d, %v", len(locked), err)
		}
		if !sort.SliceIsSorted(locked, func(i, j int) bool { return locked[i].ID.Compare(locked[j].ID) < 0 }) {
			t.Errorf("for_update rows are not in machine id order")
		}
		for _, id := range mh.all() {
			if got, err := TryLockByIDForUpdate(ctx, pool, id); err != nil || got {
				t.Errorf("row %s is not locked by for_update (%v, %v)", id, got, err)
			}
		}
	})
	if got, err := TryLockByIDForUpdate(ctx, pool, mh.host.MachineID); err != nil || !got {
		t.Errorf("row lock after commit: %v, %v", got, err)
	}
}

func TestFindMachineIDs(t *testing.T) {
	pool := newPool(t)
	state := machinemodel.ManagedHostStateForceDeletion{}
	mh := newManagedHost(t, pool, 1, 0, state)
	predicted := newID(t, machinemodel.MachineTypePredictedHost)
	if _, err := Create(ctx, pool, nil, predicted, state, nil, machinemodel.CurrentStateModelVersion); err != nil {
		t.Fatal(err)
	}
	// Everything in this test is in the forcedeletion state, which no
	// other test uses, so the controller_state filter isolates its rows.
	base := MachineSearchConfig{ControllerState: ptr("forcedeletion")}
	find := func(change func(*MachineSearchConfig)) []string {
		t.Helper()
		cfg := base
		change(&cfg)
		ids, err := FindMachineIDs(ctx, pool, cfg)
		if err != nil {
			t.Fatal(err)
		}
		out := idStrings(ids)
		sort.Strings(out)
		return out
	}
	set := func(ids ...fmt.Stringer) []string {
		out := []string{}
		for _, id := range ids {
			out = append(out, id.String())
		}
		sort.Strings(out)
		return out
	}
	check := func(name string, got, want []string) {
		t.Helper()
		if len(got) == 0 {
			got = []string{}
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}

	check("default", find(func(*MachineSearchConfig) {}), set(mh.host))
	check("include_dpus", find(func(c *MachineSearchConfig) { c.IncludeDpus = true }), set(mh.host, mh.dpus[0]))
	check("include_predicted_host", find(func(c *MachineSearchConfig) { c.IncludePredictedHost = true }), set(mh.host, predicted))
	check("exclude_hosts", find(func(c *MachineSearchConfig) { c.ExcludeHosts, c.IncludeDpus, c.IncludePredictedHost = true, true, true }), set(mh.dpus[0], predicted))
	check("other state", find(func(c *MachineSearchConfig) { c.ControllerState = ptr("nosuchstate") }), set())

	mustExec(t, pool, `UPDATE machines SET network_config = network_config || '{"quarantine_state":{"reason":null,"mode":"BlockAllTraffic"}}' WHERE id = $1`, predicted.String())
	check("only_quarantine", find(func(c *MachineSearchConfig) { c.OnlyQuarantine, c.IncludePredictedHost = true, true }), set(predicted))
	check("only_quarantine with DPUs", find(func(c *MachineSearchConfig) {
		c.OnlyQuarantine, c.IncludePredictedHost, c.IncludeDpus = true, true, true
	}), set(predicted, mh.dpus[0]))

	report := `{"replace":null,"merges":{"maintenance":{"source":"maintenance","observed_at":null,"successes":[],"alerts":[{"id":"Maintenance","message":"m","classifications":[]}]},"quiet":{"source":"quiet","observed_at":null,"successes":[],"alerts":[]}}}`
	mustExec(t, pool, "UPDATE machines SET health_reports = $2 WHERE id = $1", mh.host.String(), report)
	check("only_maintenance", find(func(c *MachineSearchConfig) { c.OnlyMaintenance, c.IncludeDpus = true, true }), set(mh.host))
	check("only_with_health_alert", find(func(c *MachineSearchConfig) { c.OnlyWithHealthAlert = ptr("maintenance") }), set(mh.host))
	check("only_with_health_alert without alerts", find(func(c *MachineSearchConfig) { c.OnlyWithHealthAlert = ptr("quiet") }), set())

	check("only_with_power_state on", find(func(c *MachineSearchConfig) { c.OnlyWithPowerState = ptr("On"); c.IncludeDpus = true }), set(mh.host))
	check("only_with_power_state off", find(func(c *MachineSearchConfig) { c.OnlyWithPowerState = ptr("off") }), set())
	check("rack_id", find(func(c *MachineSearchConfig) { c.RackID = ptr("no-rack") }), set())

	// mnnvl_only reads GPU names from the topology.
	check("mnnvl_only without GPUs", find(func(c *MachineSearchConfig) { c.MnnvlOnly = true }), set())
	mustExec(t, pool, `UPDATE machine_topologies SET topology = jsonb_set(topology, '{discovery_data,Info,gpus}', '[{"name":"NVIDIA GB200 x","platform_info":{"chassis_serial":"c"}}]') WHERE machine_id = $1`, mh.host.String())
	check("mnnvl_only", find(func(c *MachineSearchConfig) { c.MnnvlOnly = true }), set(mh.host))

	inTx(t, pool, func(tx *sql.Tx) {
		cfg := base
		cfg.ForUpdate, cfg.IncludeDpus = true, true
		ids, err := FindMachineIDs(ctx, tx, cfg)
		if err != nil || len(ids) != 2 {
			t.Fatalf("for_update = %v, %v", ids, err)
		}
		if got, err := TryLockByIDForUpdate(ctx, pool, mh.host.MachineID); err != nil || got {
			t.Errorf("for_update did not lock the host row (%v, %v)", got, err)
		}
	})
}

func TestAdvanceAndUpdateState(t *testing.T) {
	pool := newPool(t)
	mh := newManagedHost(t, pool, 2, 0, hostInit)
	host, err := FindOne(ctx, pool, mh.host.MachineID, MachineSearchConfig{})
	if err != nil {
		t.Fatal(err)
	}

	// advance with no version increments the machine's own version.
	before := machineRow(t, pool, mh.host)
	if err := Advance(ctx, pool, host, ready, nil); err != nil {
		t.Fatal(err)
	}
	after := machineRow(t, pool, mh.host)
	if got := changedColumns(before, after); !reflect.DeepEqual(got, []string{"controller_state", "controller_state_version"}) {
		t.Errorf("advance changed %v", got)
	}
	wantJSON(t, "controller_state", after["controller_state"], `{"state":"ready"}`)
	if v := version(t, pool, mh.host); v.VersionNr() != host.State.Version.VersionNr()+1 {
		t.Errorf("version after advance = %s, was %s", v, host.State.Version)
	}
	if h := history(t, pool, mh.host); len(h) != 2 || h[1].Version != after["controller_state_version"] || !sameJSON(h[1].State, `{"state":"ready"}`) {
		t.Errorf("history after advance = %+v", h)
	}
	// An explicit version is stored as given; the DPUs are untouched.
	explicit := configversion.FromParts(41, time.Now().UnixMicro())
	if err := Advance(ctx, pool, host, hostInit, &explicit); err != nil {
		t.Fatal(err)
	}
	if v := version(t, pool, mh.host); v != explicit {
		t.Errorf("version = %s, want %s", v, explicit)
	}
	if v := version(t, pool, mh.dpus[0]); v.VersionNr() != 2 {
		t.Errorf("advance of the host moved DPU to %s", v)
	}
	// advance of a machine that does not exist fails on the UPDATE.
	ghost := *host
	ghost.ID = newID(t, machinemodel.MachineTypeHost)
	inTx(t, pool, func(tx *sql.Tx) {
		mustExec(t, tx, "SAVEPOINT s")
		if err := Advance(ctx, tx, &ghost, ready, nil); !IsNotFound(err) {
			t.Errorf("advance of a missing machine: %v", err)
		}
		mustExec(t, tx, "ROLLBACK TO SAVEPOINT s")
	})

	// update_state moves the host and both DPUs to one new version.
	failed := machinemodel.ManagedHostStateWaitingForCleanup{CleanupState: machinemodel.CleanupStateHostCleanup{}, CleanupContext: machinemodel.CleanupContextReset}
	want := stateJSON(t, failed)
	if err := UpdateState(ctx, pool, mh.host, failed); err != nil {
		t.Fatal(err)
	}
	hostVersion := version(t, pool, mh.host)
	if hostVersion.VersionNr() != 42 {
		t.Errorf("host version = %s, want V42", hostVersion)
	}
	for _, id := range mh.all() {
		row := machineRow(t, pool, id)
		state, _ := json.Marshal(row["controller_state"])
		h := history(t, pool, id)
		if row["controller_state_version"] != hostVersion.String() || !sameJSON(string(state), want) ||
			h[len(h)-1].Version != hostVersion.String() || !sameJSON(h[len(h)-1].State, want) {
			t.Errorf("%s: version %v state %s history %+v; want %s %s", id, row["controller_state_version"], state, h[len(h)-1], hostVersion, want)
		}
	}
	if err := UpdateState(ctx, pool, machinemodel.HostMachineID{MachineID: newID(t, machinemodel.MachineTypeHost)}, ready); !IsNotFound(err) {
		t.Errorf("update_state of a missing host: %v", err)
	}

	// The lookups read the same state back.
	if s, err := LookupManagedHostState(ctx, pool, mh.host.MachineID); err != nil || !sameJSON(stateJSON(t, s), want) {
		t.Errorf("LookupManagedHostState = %v, %v", s, err)
	}
	if s, err := LookupManagedHostState(ctx, pool, newID(t, machinemodel.MachineTypeHost)); err != nil || s != nil {
		t.Errorf("LookupManagedHostState of a missing machine = %v, %v", s, err)
	}
	if s, err := LookupHostStateByDpuMachineID(ctx, pool, mh.dpus[1]); err != nil || !sameJSON(stateJSON(t, s), want) {
		t.Errorf("LookupHostStateByDpuMachineID = %v, %v", s, err)
	}
	states, err := FindStatesByIDs(ctx, pool, mh.all())
	if err != nil || len(states) != 3 || !sort.SliceIsSorted(states, func(i, j int) bool { return states[i].ID.Compare(states[j].ID) < 0 }) {
		t.Errorf("FindStatesByIDs = %v, %v", states, err)
	}
}

func TestFindDpusAndHost(t *testing.T) {
	pool := newPool(t)
	mh := newManagedHost(t, pool, 2, 0, ready)
	// A BMC interface pointing at a third DPU does not make it one of the host's.
	stray := newID(t, machinemodel.MachineTypeDpu)
	if _, err := Create(ctx, pool, nil, stray, ready, nil, machinemodel.CurrentStateModelVersion); err != nil {
		t.Fatal(err)
	}
	addInterface(t, pool, newSegment(t, pool), mh.host, stray.String(), randomMAC(), false, "Bmc")

	dpus, err := FindDpusByHostMachineID(ctx, pool, mh.host)
	if err != nil {
		t.Fatal(err)
	}
	got := map[machinemodel.MachineID]bool{}
	for _, d := range dpus {
		got[d.ID] = true
	}
	if len(dpus) != 2 || !got[mh.dpus[0].MachineID] || !got[mh.dpus[1].MachineID] {
		t.Errorf("FindDpusByHostMachineID = %v", got)
	}
	if dpus, err := FindDpusByHostMachineID(ctx, pool, machinemodel.HostMachineID{MachineID: newID(t, machinemodel.MachineTypeHost)}); err != nil || len(dpus) != 0 {
		t.Errorf("DPUs of an unknown host = %v, %v", dpus, err)
	}

	host, err := FindHostByDpuMachineID(ctx, pool, mh.dpus[1])
	if err != nil || host == nil || host.ID != mh.host.MachineID {
		t.Errorf("FindHostByDpuMachineID = %v, %v", host, err)
	}
	if host, err := FindHostByDpuMachineID(ctx, pool, machinemodel.DpuMachineID{MachineID: stray}); err != nil || host != nil {
		t.Errorf("host of a DPU attached only through a BMC interface = %v, %v", host, err)
	}
	if found, err := FindDpuID(ctx, pool, mh.dpus[0]); err != nil || !found {
		t.Errorf("FindDpuID = %v, %v", found, err)
	}
	if found, err := FindDpuID(ctx, pool, machinemodel.DpuMachineID{MachineID: newID(t, machinemodel.MachineTypeDpu)}); err != nil || found {
		t.Errorf("FindDpuID of an unknown DPU = %v, %v", found, err)
	}
}

func TestTryUpdateControllerState(t *testing.T) {
	pool := newPool(t)
	mh := newManagedHost(t, pool, 2, 0, hostInit)
	current := version(t, pool, mh.host)
	next := current.Increment()

	// Applied: statements run in Core's order, and the host and DPUs end
	// at the new state and version with a history record each.
	rec := &recorder{}
	inTx(t, pool, func(tx *sql.Tx) {
		rec.q = tx
		applied, err := TryUpdateControllerState(ctx, rec, mh.host, current, next, ready)
		if err != nil || !applied {
			t.Fatalf("applied = %v, %v", applied, err)
		}
	})
	wantLog := []string{
		"SAVEPOINT _sqlx_savepoint_1",
		"INSERT INTO machine_state_history", // host history first
		"UPDATE machines SET",               // host row, conditional
		"SELECT row_to_json(m.*) FROM",      // its DPUs
		"INSERT INTO machine_state_history", "UPDATE machines SET",
		"INSERT INTO machine_state_history", "UPDATE machines SET",
		"RELEASE SAVEPOINT _sqlx_savepoint_1",
	}
	if !reflect.DeepEqual(rec.log, wantLog) {
		t.Errorf("statements = %q, want %q", rec.log, wantLog)
	}
	for _, id := range mh.all() {
		row := machineRow(t, pool, id)
		h := history(t, pool, id)
		wantJSON(t, id.String()+" controller_state", row["controller_state"], `{"state":"ready"}`)
		if row["controller_state_version"] != next.String() || len(h) != 2 || h[1].Version != next.String() || !sameJSON(h[1].State, `{"state":"ready"}`) {
			t.Errorf("%s: version %v, history %+v; want %s", id, row["controller_state_version"], h, next)
		}
	}
	hostHistoryID := scalar[int64](t, pool, "SELECT max(id) FROM machine_state_history WHERE object_id = $1", mh.host.String())
	for _, d := range mh.dpus {
		if id := scalar[int64](t, pool, "SELECT max(id) FROM machine_state_history WHERE object_id = $1", d.String()); id < hostHistoryID {
			t.Errorf("DPU history record %d was written before the host's %d", id, hostHistoryID)
		}
	}

	// Stale version: nothing is written, not even the history record, but
	// the transaction stays usable and its other writes commit.
	outcome := statecontroller.PersistentStateHandlerOutcome{Outcome: statecontroller.OutcomeWait, Reason: "kept"}
	inTx(t, pool, func(tx *sql.Tx) {
		if err := UpdateControllerStateOutcome(ctx, tx, mh.host.MachineID, outcome); err != nil {
			t.Fatal(err)
		}
		applied, err := TryUpdateControllerState(ctx, tx, mh.host, current, next.Increment(), hostInit)
		if err != nil || applied {
			t.Fatalf("stale version: applied = %v, %v", applied, err)
		}
	})
	row := machineRow(t, pool, mh.host)
	wantJSON(t, "controller_state after stale write", row["controller_state"], `{"state":"ready"}`)
	wantJSON(t, "controller_state_outcome", row["controller_state_outcome"], `{"outcome":"wait","reason":"kept"}`)
	if row["controller_state_version"] != next.String() || len(history(t, pool, mh.host)) != 2 || len(history(t, pool, mh.dpus[0])) != 2 {
		t.Errorf("stale write left version %v, host history %+v", row["controller_state_version"], history(t, pool, mh.host))
	}
	// A missing host is the same rejection.
	inTx(t, pool, func(tx *sql.Tx) {
		ghost := machinemodel.HostMachineID{MachineID: newID(t, machinemodel.MachineTypeHost)}
		if applied, err := TryUpdateControllerState(ctx, tx, ghost, current, next, ready); err != nil || applied {
			t.Errorf("missing host: applied = %v, %v", applied, err)
		}
		if n := scalar[int](t, tx, "SELECT count(*) FROM machine_state_history WHERE object_id = $1", ghost.String()); n != 0 {
			t.Errorf("history written for a missing host")
		}
	})
}

func tryUpdate(t *testing.T, pool *sql.DB, host machinemodel.HostMachineID, state machinemodel.ManagedHostState) bool {
	t.Helper()
	var applied bool
	inTx(t, pool, func(tx *sql.Tx) {
		current := version(t, tx, host)
		var err error
		if applied, err = TryUpdateControllerState(ctx, tx, host, current, current.Increment(), state); err != nil {
			t.Fatal(err)
		}
	})
	return applied
}

func TestTryUpdateControllerStateMaintenanceFence(t *testing.T) {
	pool := newPool(t)
	mh := newManagedHost(t, pool, 1, 0, ready)
	actionID, err := machinemodel.ParseUUID("0b0e1f6e-52a1-4a54-9d3e-6c0a5d2f7c11")
	if err != nil {
		t.Fatal(err)
	}
	request := machinemodel.MachineMaintenanceRequest{
		ActionID:    &actionID,
		RequestedAt: time.Date(2026, 3, 4, 5, 6, 7, 123456789, time.UTC),
		Initiator:   "admin",
		Operation:   machinemodel.MachineMaintenanceOperationPowerOn{},
	}
	maintenance := machinemodel.ManagedHostStateMaintenance{Operation: machinemodel.MachineMaintenanceOperationPowerOn{}, Request: &request}
	stored := request
	stored.ActionID = nil // the column holds the request without its action id
	storedJSON, err := jsonArg(stored)
	if err != nil {
		t.Fatal(err)
	}
	historyLen := func() int { return len(history(t, pool, mh.host)) }
	base := historyLen()

	// No pending request on the machine: admission to maintenance is refused.
	if tryUpdate(t, pool, mh.host, maintenance) {
		t.Fatal("maintenance admitted without a pending request")
	}
	// A different pending request: refused.
	other := stored
	other.Initiator = "someone-else"
	otherJSON, _ := jsonArg(other)
	mustExec(t, pool, "UPDATE machines SET machine_maintenance_requested = $2 WHERE id = $1", mh.host.String(), otherJSON)
	if tryUpdate(t, pool, mh.host, maintenance) {
		t.Fatal("maintenance admitted for a replaced request")
	}
	if historyLen() != base {
		t.Errorf("refused transitions left %d history records", historyLen()-base)
	}
	// The matching pending request: admitted.
	mustExec(t, pool, "UPDATE machines SET machine_maintenance_requested = $2 WHERE id = $1", mh.host.String(), storedJSON)
	if !tryUpdate(t, pool, mh.host, maintenance) {
		t.Fatal("maintenance refused for the pending request")
	}
	wantJSON(t, "controller_state", machineRow(t, pool, mh.host)["controller_state"],
		`{"state":"maintenance","operation":{"operation":"poweron"},"request":{"action_id":"0b0e1f6e-52a1-4a54-9d3e-6c0a5d2f7c11","requested_at":"2026-03-04T05:06:07.123456789Z","initiator":"admin","operation":{"operation":"poweron"}}}`)
	// Already in maintenance for this request: progress continues after
	// the pending request is cleared.
	mustExec(t, pool, "UPDATE machines SET machine_maintenance_requested = NULL WHERE id = $1", mh.host.String())
	progress := maintenance
	progress.Operation = machinemodel.MachineMaintenanceOperationReboot{}
	if !tryUpdate(t, pool, mh.host, progress) {
		t.Fatal("maintenance progress refused")
	}
	// ...but not for another request.
	replaced := other
	if tryUpdate(t, pool, mh.host, machinemodel.ManagedHostStateMaintenance{Operation: machinemodel.MachineMaintenanceOperationReboot{}, Request: &replaced}) {
		t.Fatal("maintenance progress admitted for another request")
	}
	// Maintenance without a request and other states are not fenced.
	if !tryUpdate(t, pool, mh.host, machinemodel.ManagedHostStateMaintenance{Operation: machinemodel.MachineMaintenanceOperationPowerOn{}}) {
		t.Fatal("request-less maintenance refused")
	}
	if !tryUpdate(t, pool, mh.host, ready) {
		t.Fatal("ready refused")
	}
	if got := historyLen(); got != base+4 {
		t.Errorf("history grew by %d, want 4 applied transitions", got-base)
	}
}

func TestTryUpdateControllerStateForceDeleteFence(t *testing.T) {
	pool := newPool(t)
	assignedReady := machinemodel.ManagedHostStateAssigned{InstanceState: machinemodel.InstanceStateReady{}}
	configuring := machinemodel.ManagedHostStateAssigned{InstanceState: machinemodel.InstanceStateHostPlatformConfiguration{
		PlatformConfigState: machinemodel.HostPlatformConfigurationStatePowerCycle{PowerOn: true},
	}}
	mh := newManagedHost(t, pool, 1, 0, assignedReady)

	// A force delete awaiting admin ack fences Ready -> HostPlatformConfiguration.
	mustExec(t, pool, "UPDATE machines SET force_delete_requires_admin_ack = true WHERE id = $1", mh.host.String())
	if tryUpdate(t, pool, mh.host, configuring) {
		t.Fatal("platform configuration admitted from Ready during a force delete")
	}
	// Other transitions are not fenced.
	waiting := machinemodel.ManagedHostStateAssigned{InstanceState: machinemodel.InstanceStateWaitingForDpusToUp{}}
	if !tryUpdate(t, pool, mh.host, waiting) {
		t.Fatal("unrelated transition refused during a force delete")
	}
	// Nor is platform configuration from a state other than Assigned/Ready.
	if !tryUpdate(t, pool, mh.host, configuring) {
		t.Fatal("platform configuration refused from a state other than Ready")
	}
	// Without the ack requirement Ready -> HostPlatformConfiguration is admitted.
	if !tryUpdate(t, pool, mh.host, assignedReady) {
		t.Fatal("return to Ready refused")
	}
	mustExec(t, pool, "UPDATE machines SET force_delete_requires_admin_ack = NULL WHERE id = $1", mh.host.String())
	if !tryUpdate(t, pool, mh.host, configuring) {
		t.Fatal("platform configuration refused without a force delete")
	}
	row := machineRow(t, pool, mh.dpus[0])
	wantJSON(t, "DPU controller_state", row["controller_state"], stateJSON(t, configuring))
}

func TestLockControllerState(t *testing.T) {
	pool := newPool(t)
	mh := newManagedHost(t, pool, 0, 0, ready)
	current := version(t, pool, mh.host)
	inTx(t, pool, func(tx *sql.Tx) {
		if applied, err := LockControllerState(ctx, tx, mh.host, current.Increment()); err != nil || applied {
			t.Errorf("stale version locked: %v, %v", applied, err)
		}
		if got, err := TryLockByIDForUpdate(ctx, pool, mh.host.MachineID); err != nil || !got {
			t.Errorf("row locked after a refused lock: %v, %v", got, err)
		}
	})
	inTx(t, pool, func(tx *sql.Tx) {
		if applied, err := LockControllerState(ctx, tx, mh.host, current); err != nil || !applied {
			t.Fatalf("current version not locked: %v, %v", applied, err)
		}
		// Another connection can take neither the row nor the history advisory lock.
		other, err := pool.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer other.Rollback()
		if got, err := TryLockByIDForNoKeyUpdate(ctx, other, mh.host.MachineID); err != nil || got {
			t.Errorf("row not locked: %v, %v", got, err)
		}
		if got, err := TryLockMachineStateHistory(ctx, other, mh.host.MachineID); err != nil || got {
			t.Errorf("history advisory lock not held: %v, %v", got, err)
		}
	})
	inTx(t, pool, func(tx *sql.Tx) {
		if got, err := TryLockMachineStateHistory(ctx, tx, mh.host.MachineID); err != nil || !got {
			t.Errorf("history advisory lock after commit: %v, %v", got, err)
		}
		if err := LockMachineStateHistory(ctx, tx, mh.host.MachineID); err != nil {
			t.Error(err)
		}
		if err := LockByIDForUpdate(ctx, tx, mh.host.MachineID); err != nil {
			t.Error(err)
		}
		if err := LockByIDForUpdate(ctx, tx, newID(t, machinemodel.MachineTypeHost)); err != nil {
			t.Errorf("lock of a missing machine: %v", err)
		}
	})
	now, err := DatabaseNow(ctx, pool)
	if err != nil || time.Since(now).Abs() > time.Hour {
		t.Errorf("DatabaseNow = %v, %v", now, err)
	}
}

func TestUpdateControllerStateOutcome(t *testing.T) {
	pool := newPool(t)
	mh := newManagedHost(t, pool, 0, 0, ready)
	before := machineRow(t, pool, mh.host)
	outcome := statecontroller.PersistentStateHandlerOutcome{
		Outcome:   statecontroller.OutcomeError,
		Err:       "boom",
		SourceRef: &statecontroller.PersistentSourceReference{File: "handler.go", Line: 12},
	}
	if err := UpdateControllerStateOutcome(ctx, pool, mh.host.MachineID, outcome); err != nil {
		t.Fatal(err)
	}
	after := machineRow(t, pool, mh.host)
	if got := changedColumns(before, after); !reflect.DeepEqual(got, []string{"controller_state_outcome"}) {
		t.Errorf("changed %v", got)
	}
	want, _ := outcome.JSON()
	wantJSON(t, "controller_state_outcome", after["controller_state_outcome"], want)
	m, err := FindOne(ctx, pool, mh.host.MachineID, MachineSearchConfig{})
	if err != nil || m.ControllerStateOutcome == nil || !reflect.DeepEqual(*m.ControllerStateOutcome, outcome) {
		t.Errorf("outcome read back = %+v, %v", m.ControllerStateOutcome, err)
	}
	// A missing machine is not an error (Core runs execute, not fetch_one).
	if err := UpdateControllerStateOutcome(ctx, pool, newID(t, machinemodel.MachineTypeHost), outcome); err != nil {
		t.Errorf("outcome of a missing machine: %v", err)
	}
}

func itoa(i int) string { return fmt.Sprint(i) }

func mustAddr(t *testing.T, s string) netip.Addr {
	t.Helper()
	a, err := netip.ParseAddr(s)
	if err != nil {
		t.Fatal(err)
	}
	return a
}
