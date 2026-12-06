package core

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// The tests share the migrated database of the package. Every test owns one
// admin segment 10.94.<n>.0/24 and MAC addresses 02:5E:00:00:<n>:xx.

func dpunetTestID(t *testing.T, ty machinemodel.MachineType) machinemodel.MachineID {
	t.Helper()
	var hash [32]byte
	if _, err := rand.Read(hash[:]); err != nil {
		t.Fatal(err)
	}
	return machinemodel.NewMachineID(machinemodel.MachineIDSourceTpm, hash, ty)
}

func dpunetTestExec(t *testing.T, s *Server, query string, args ...any) {
	t.Helper()
	if _, err := s.db.ExecContext(context.Background(), query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func dpunetTestScalar[T any](t *testing.T, s *Server, query string, args ...any) T {
	t.Helper()
	var v T
	if err := s.db.QueryRowContext(context.Background(), query, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return v
}

// dpunetTestHost is a managed host with one DPU, created the way the machine
// creator creates them.
type dpunetTestHost struct {
	n            int
	host         machinemodel.MachineID
	dpu          machinemodel.DpuMachineID
	segmentID    string
	vlan         int
	hostIfaceID  string
	hostname     string
	hostIP       string
	loopback     string
	hostMAC      string
	dpuIfaceID   string
	underlaySeg  dhcpTestSegment
	adminSegment dhcpTestSegment
}

func (h dpunetTestHost) dpuProto() *pb.MachineId { return &pb.MachineId{Id: h.dpu.String()} }

// dpunetTestVlan gives the segment a VLAN id no other segment of the shared
// database uses.
func dpunetTestVlan(t *testing.T, s *Server, segmentID string, n int) int {
	t.Helper()
	for vlan := 3900 + n; vlan < 4096; vlan++ {
		_, err := s.db.ExecContext(context.Background(), `UPDATE network_segments SET vlan_id = $1 WHERE id = $2`, vlan, segmentID)
		if err == nil {
			return vlan
		}
		if _, dup := uniqueViolation(err); !dup {
			t.Fatal(err)
		}
	}
	t.Fatal("no free vlan id")
	return 0
}

// newDpunetTestHost creates the host and its DPU with machinedb.Create, the
// host's primary interface on a new admin segment attached to the DPU, the
// DPU's own interface on an underlay segment, and the DPU's loopback IP in
// its network_config.
func newDpunetTestHost(t *testing.T, s *Server, n int) dpunetTestHost {
	t.Helper()
	ctx := context.Background()
	h := dpunetTestHost{
		n:        n,
		host:     dpunetTestID(t, machinemodel.MachineTypeHost),
		dpu:      machinemodel.DpuMachineID{MachineID: dpunetTestID(t, machinemodel.MachineTypeDpu)},
		hostname: fmt.Sprintf("dpunet-host-%d", n),
		hostIP:   fmt.Sprintf("10.94.%d.10", n),
		loopback: fmt.Sprintf("10.95.%d.1", n),
		hostMAC:  fmt.Sprintf("02:5E:00:00:%02X:01", n),
	}
	state := machinemodel.ManagedHostStateReady{}
	if _, err := machinedb.Create(ctx, s.db, nil, h.host, state, nil, machinemodel.CurrentStateModelVersion); err != nil {
		t.Fatal(err)
	}
	if _, err := machinedb.Create(ctx, s.db, nil, h.dpu.MachineID, state, nil, machinemodel.CurrentStateModelVersion); err != nil {
		t.Fatal(err)
	}

	h.adminSegment = newDhcpTestSegment(t, s, fmt.Sprintf("dpunettest-admin-%d", n), "admin",
		fmt.Sprintf("10.94.%d.0/24", n), fmt.Sprintf("10.94.%d.1", n), "dynamic")
	h.segmentID = h.adminSegment.ID
	h.vlan = dpunetTestVlan(t, s, h.segmentID, n)
	h.underlaySeg = newDhcpTestSegment(t, s, fmt.Sprintf("dpunettest-underlay-%d", n), "underlay",
		fmt.Sprintf("10.96.%d.0/24", n), fmt.Sprintf("10.96.%d.1", n), "dynamic")

	h.hostIfaceID = dpunetTestScalar[string](t, s,
		`INSERT INTO machine_interfaces (segment_id, mac_address, hostname, domain_id, primary_interface, machine_id, attached_dpu_machine_id, association_type)
		 VALUES ($1, $2::macaddr, $3, $4, true, $5, $6, 'Machine') RETURNING id`,
		h.segmentID, h.hostMAC, h.hostname, h.adminSegment.DomainID, h.host.String(), h.dpu.String())
	dpunetTestExec(t, s, `INSERT INTO machine_interface_addresses (interface_id, address) VALUES ($1, $2::inet)`, h.hostIfaceID, h.hostIP)

	h.dpuIfaceID = dpunetTestScalar[string](t, s,
		`INSERT INTO machine_interfaces (segment_id, mac_address, hostname, domain_id, primary_interface, machine_id, attached_dpu_machine_id, association_type)
		 VALUES ($1, $2::macaddr, $3, $4, true, $5, $5, 'Machine') RETURNING id`,
		h.underlaySeg.ID, fmt.Sprintf("02:5E:00:00:%02X:02", n), fmt.Sprintf("dpunet-dpu-%d", n), h.underlaySeg.DomainID, h.dpu.String())
	dpunetTestExec(t, s, `INSERT INTO machine_interface_addresses (interface_id, address) VALUES ($1, $2::inet)`,
		h.dpuIfaceID, fmt.Sprintf("10.96.%d.10", n))

	// The loopback IP the machine creator allocates from the lo-ip pool.
	dpunetTestExec(t, s, `UPDATE machines SET network_config = jsonb_set(network_config, '{loopback_ip}', to_jsonb($2::text)) WHERE id = $1`,
		h.dpu.String(), h.loopback)
	return h
}

// dpunetTestStatus is the DpuNetworkStatus machine-a-tron sends for a host
// on the admin network (crates/machine-a-tron/src/api_client.rs:330,
// machine_state_machine.rs:1432): the echoed managed host config version,
// the admin interface as the one "interface", no instance versions, an empty
// forge-dpu-agent health report and the agent version.
func dpunetTestStatus(h dpunetTestHost, cfg *pb.ManagedHostNetworkConfigResponse, agentVersion string) *pb.DpuNetworkStatus {
	admin := cfg.GetAdminInterface()
	return &pb.DpuNetworkStatus{
		DpuHealth:            &pb.HealthReport{Source: "forge-dpu-agent"},
		DpuMachineId:         h.dpuProto(),
		NetworkConfigVersion: ptr(cfg.GetManagedHostConfigVersion()),
		Interfaces: []*pb.InstanceInterfaceStatusObservation{{
			FunctionType: admin.GetFunctionType(),
			MacAddress:   ptr(h.hostMAC),
			Addresses:    []string{admin.GetIp()},
			Prefixes:     []string{admin.GetInterfacePrefix()},
			Gateways:     []string{admin.GetGateway()},
		}},
		DpuAgentVersion: ptr(agentVersion),
	}
}

func dpunetTestConfig(t *testing.T, s *Server, h dpunetTestHost) *pb.ManagedHostNetworkConfigResponse {
	t.Helper()
	cfg, err := s.GetManagedHostNetworkConfig(context.Background(), &pb.ManagedHostNetworkConfigRequest{DpuMachineId: h.dpuProto()})
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// dpunetTestObservation reads machines.network_status_observation; nil when
// the column is NULL.
func dpunetTestObservation(t *testing.T, s *Server, id machinemodel.DpuMachineID) map[string]json.RawMessage {
	t.Helper()
	var raw sql.NullString
	if err := s.db.QueryRowContext(context.Background(), `SELECT network_status_observation::text FROM machines WHERE id = $1`, id.String()).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if !raw.Valid {
		return nil
	}
	var out map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw.String), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func dpunetTestJSONField(t *testing.T, obj map[string]json.RawMessage, field, want string) {
	t.Helper()
	got, ok := obj[field]
	if !ok {
		t.Fatalf("field %s is missing in %v", field, obj)
	}
	var a, b any
	if err := json.Unmarshal(got, &a); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &b); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("%s = %s, want %s", field, got, want)
	}
}

func dpunetTestTime(t *testing.T, raw json.RawMessage) time.Time {
	t.Helper()
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	parsed, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

// dpunetTestHealth reads the DPU agent's merge report of the machine.
func dpunetTestHealth(t *testing.T, s *Server, id machinemodel.DpuMachineID) map[string]json.RawMessage {
	t.Helper()
	var raw sql.NullString
	if err := s.db.QueryRowContext(context.Background(),
		`SELECT (health_reports->'merges'->'forge-dpu-agent')::text FROM machines WHERE id = $1`, id.String()).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if !raw.Valid {
		return nil
	}
	var out map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw.String), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func dpunetTestQueued(t *testing.T, s *Server, id machinemodel.MachineID) int {
	t.Helper()
	return dpunetTestScalar[int](t, s, `SELECT count(*) FROM machine_state_controller_queued_objects WHERE object_id = $1`, id.String())
}

// dpunetTestDequeue takes the machine off the queue, as the state controller
// does when it picks the object up.
func dpunetTestDequeue(t *testing.T, s *Server, id machinemodel.MachineID) {
	t.Helper()
	dpunetTestExec(t, s, `DELETE FROM machine_state_controller_queued_objects WHERE object_id = $1`, id.String())
}

func TestDpuNetRecordStatusStoresObservationAndWakesHost(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	h := newDpunetTestHost(t, s, 1)
	cfg := dpunetTestConfig(t, s, h)

	if obs := dpunetTestObservation(t, s, h.dpu); obs != nil {
		t.Fatalf("a new DPU has an observation: %v", obs)
	}
	before := time.Now().Add(-time.Second)
	if _, err := s.RecordDpuNetworkStatus(ctx, dpunetTestStatus(h, cfg, "v2026.11-test-agent")); err != nil {
		t.Fatal(err)
	}

	// The observation, as Core's serde writes it.
	obs := dpunetTestObservation(t, s, h.dpu)
	dpunetTestJSONField(t, obs, "machine_id", `"`+h.dpu.String()+`"`)
	dpunetTestJSONField(t, obs, "agent_version", `"v2026.11-test-agent"`)
	dpunetTestJSONField(t, obs, "network_config_version", `"`+cfg.GetManagedHostConfigVersion()+`"`)
	dpunetTestJSONField(t, obs, "client_certificate_expiry", `null`)
	dpunetTestJSONField(t, obs, "agent_version_superseded_at", `null`)
	// machine-a-tron sends no instance_network_config_version on the admin
	// network, so its interfaces are not stored.
	dpunetTestJSONField(t, obs, "instance_network_observation", `null`)
	dpunetTestJSONField(t, obs, "fabric_interfaces", `[]`)
	if observedAt := dpunetTestTime(t, obs["observed_at"]); observedAt.Before(before) || observedAt.After(time.Now().Add(time.Second)) {
		t.Fatalf("observed_at = %s", observedAt)
	}
	for _, absent := range []string{"service_vpc_network_observation", "accepted_lldp_snapshot_fingerprint"} {
		if _, ok := obs[absent]; ok {
			t.Fatalf("%s is stored: %s", absent, obs[absent])
		}
	}
	if len(obs) != 8 {
		t.Fatalf("observation has %d fields: %v", len(obs), obs)
	}

	// The DPU agent health report: Core's source and time.
	health := dpunetTestHealth(t, s, h.dpu)
	dpunetTestJSONField(t, health, "source", `"forge-dpu-agent"`)
	dpunetTestJSONField(t, health, "successes", `[]`)
	dpunetTestJSONField(t, health, "alerts", `[]`)
	if observedAt := dpunetTestTime(t, health["observed_at"]); observedAt.Before(before) {
		t.Fatalf("health observed_at = %s", observedAt)
	}
	if _, ok := health["triggered_by"]; ok {
		t.Fatalf("triggered_by is stored: %s", health["triggered_by"])
	}

	// The first observation wakes the host up, not the DPU.
	if n := dpunetTestQueued(t, s, h.host); n != 1 {
		t.Fatalf("host queued %d times, want 1", n)
	}
	if n := dpunetTestQueued(t, s, h.dpu.MachineID); n != 0 {
		t.Fatalf("DPU queued %d times, want 0", n)
	}

	// The same versions again: the observation is refreshed, the host is
	// not woken up.
	dpunetTestDequeue(t, s, h.host)
	firstObservedAt := dpunetTestTime(t, obs["observed_at"])
	if _, err := s.RecordDpuNetworkStatus(ctx, dpunetTestStatus(h, cfg, "v2026.11-test-agent")); err != nil {
		t.Fatal(err)
	}
	if again := dpunetTestTime(t, dpunetTestObservation(t, s, h.dpu)["observed_at"]); !again.After(firstObservedAt) {
		t.Fatalf("observed_at %s was not refreshed (first %s)", again, firstObservedAt)
	}
	if n := dpunetTestQueued(t, s, h.host); n != 0 {
		t.Fatalf("host queued %d times on a repeat with the same versions, want 0", n)
	}
	// A different agent version alone is not an observed version change.
	if _, err := s.RecordDpuNetworkStatus(ctx, dpunetTestStatus(h, cfg, "v2026.12-other-agent")); err != nil {
		t.Fatal(err)
	}
	if n := dpunetTestQueued(t, s, h.host); n != 0 {
		t.Fatalf("host queued %d times on an agent version change, want 0", n)
	}

	// A new network config version wakes the host up again.
	changed := dpunetTestStatus(h, cfg, "v2026.11-test-agent")
	changed.NetworkConfigVersion = ptr("V2-T1666644937952268")
	if _, err := s.RecordDpuNetworkStatus(ctx, changed); err != nil {
		t.Fatal(err)
	}
	dpunetTestJSONField(t, dpunetTestObservation(t, s, h.dpu), "network_config_version", `"V2-T1666644937952268"`)
	if n := dpunetTestQueued(t, s, h.host); n != 1 {
		t.Fatalf("host queued %d times after a version change, want 1", n)
	}
	dpunetTestDequeue(t, s, h.host)

	// An unparsable network config version is stored as none, which is a
	// change too.
	changed.NetworkConfigVersion = ptr("not-a-version")
	if _, err := s.RecordDpuNetworkStatus(ctx, changed); err != nil {
		t.Fatal(err)
	}
	dpunetTestJSONField(t, dpunetTestObservation(t, s, h.dpu), "network_config_version", `null`)
	if n := dpunetTestQueued(t, s, h.host); n != 1 {
		t.Fatalf("host queued %d times after the version was dropped, want 1", n)
	}
	dpunetTestDequeue(t, s, h.host)
}

func TestDpuNetRecordStatusFieldsAndHealth(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	h := newDpunetTestHost(t, s, 2)
	cfg := dpunetTestConfig(t, s, h)

	// forge_versions tells when the agent's version was superseded.
	superseded := time.Date(2026, 11, 2, 3, 4, 5, 0, time.UTC)
	dpunetTestExec(t, s, `INSERT INTO forge_versions (version, superseded) VALUES ($1, $2)`, "v2026.10-dpunet-superseded", superseded)

	observedAt := time.Now().UTC().Truncate(time.Microsecond)
	req := dpunetTestStatus(h, cfg, "v2026.10-dpunet-superseded")
	req.ObservedAt = timestamppb.New(observedAt)
	req.ClientCertificateExpiryUnixEpochSecs = ptr(int64(1893456000))
	req.FabricInterfaces = []*pb.FabricInterfaceData{
		{InterfaceName: "p0_sf", LinkData: &pb.LinkData{LinkType: ptr("ether"), State: ptr("up"), CarrierUp: ptr(true), Mtu: ptr(uint32(9216)), CarrierUpCount: ptr(uint32(3))}},
		{InterfaceName: "p1_sf"},
	}
	lastDhcp := "2026-12-01T10:11:12.123456+00:00"
	req.LastDhcpRequests = []*pb.LastDhcpRequest{{HostInterfaceId: &pb.MachineInterfaceId{Value: h.hostIfaceID}, Timestamp: lastDhcp}}
	// What the agent says about source and time is replaced.
	req.DpuHealth = &pb.HealthReport{
		Source:     "something-else",
		ObservedAt: timestamppb.New(time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)),
		Successes:  []*pb.HealthProbeSuccess{{Id: "BgpDaemonEnabled"}, {Id: "Ifreload", Target: ptr("p0")}},
		Alerts: []*pb.HealthProbeAlert{
			{Id: "BgpStats", Target: ptr("p0_sf"), Message: "session down", Classifications: []string{"PreventHostStateChanges"},
				InAlertSince: timestamppb.New(time.Date(2002, 2, 2, 0, 0, 0, 0, time.UTC))},
			{Id: "DhcpRelay", Target: ptr(""), Message: "relay down", TenantMessage: ptr("network"), Classifications: []string{}},
		},
	}
	before := time.Now().Add(-time.Second)
	if _, err := s.RecordDpuNetworkStatus(ctx, req); err != nil {
		t.Fatal(err)
	}

	obs := dpunetTestObservation(t, s, h.dpu)
	if got := dpunetTestTime(t, obs["observed_at"]); !got.Equal(observedAt) {
		t.Fatalf("observed_at = %s, want %s", got, observedAt)
	}
	dpunetTestJSONField(t, obs, "client_certificate_expiry", `1893456000`)
	dpunetTestJSONField(t, obs, "agent_version_superseded_at", `"2026-11-02T03:04:05Z"`)
	dpunetTestJSONField(t, obs, "fabric_interfaces", `[
		{"interface_name":"p0_sf","link_data":{"link_type":"ether","state":"up","carrier_up":true,"mtu":9216,"carrier_up_count":3,"carrier_down_count":null}},
		{"interface_name":"p1_sf","link_data":null}]`)

	if got := dpunetTestScalar[time.Time](t, s, `SELECT last_dhcp FROM machine_interfaces WHERE id = $1`, h.hostIfaceID); !got.Equal(time.Date(2026, 12, 1, 10, 11, 12, 123456000, time.UTC)) {
		t.Fatalf("last_dhcp = %s", got)
	}

	health := dpunetTestHealth(t, s, h.dpu)
	dpunetTestJSONField(t, health, "source", `"forge-dpu-agent"`)
	if got := dpunetTestTime(t, health["observed_at"]); got.Before(before) {
		t.Fatalf("health observed_at = %s: the agent's time was kept", got)
	}
	dpunetTestJSONField(t, health, "successes", `[{"id":"BgpDaemonEnabled"},{"id":"Ifreload","target":"p0"}]`)
	var alerts []map[string]json.RawMessage
	if err := json.Unmarshal(health["alerts"], &alerts); err != nil || len(alerts) != 2 {
		t.Fatalf("alerts = %s (%v)", health["alerts"], err)
	}
	dpunetTestJSONField(t, alerts[0], "id", `"BgpStats"`)
	dpunetTestJSONField(t, alerts[0], "target", `"p0_sf"`)
	dpunetTestJSONField(t, alerts[0], "message", `"session down"`)
	dpunetTestJSONField(t, alerts[0], "classifications", `["PreventHostStateChanges"]`)
	dpunetTestJSONField(t, alerts[1], "id", `"DhcpRelay"`)
	dpunetTestJSONField(t, alerts[1], "tenant_message", `"network"`)
	dpunetTestJSONField(t, alerts[1], "classifications", `[]`)
	// An empty target is no target.
	if _, ok := alerts[1]["target"]; ok {
		t.Fatalf("empty alert target is stored: %s", alerts[1]["target"])
	}
	// in_alert_since is Core's: now for an alert the previous report did
	// not have, whatever the agent sent.
	firstSince := dpunetTestTime(t, alerts[0]["in_alert_since"])
	if firstSince.Before(before) {
		t.Fatalf("in_alert_since = %s: the agent's time was kept", firstSince)
	}

	// The next report keeps in_alert_since of the alert that is still
	// there and stamps the new one.
	req.ObservedAt = nil
	req.LastDhcpRequests = nil
	req.DpuHealth.Alerts = append(req.DpuHealth.Alerts[:1], &pb.HealthProbeAlert{Id: "BgpStats", Target: ptr("p1_sf"), Message: "other", Classifications: []string{}})
	time.Sleep(5 * time.Millisecond)
	if _, err := s.RecordDpuNetworkStatus(ctx, req); err != nil {
		t.Fatal(err)
	}
	health = dpunetTestHealth(t, s, h.dpu)
	if err := json.Unmarshal(health["alerts"], &alerts); err != nil || len(alerts) != 2 {
		t.Fatalf("alerts = %s (%v)", health["alerts"], err)
	}
	if got := dpunetTestTime(t, alerts[0]["in_alert_since"]); !got.Equal(firstSince) {
		t.Fatalf("in_alert_since of a continuing alert = %s, want %s", got, firstSince)
	}
	if got := dpunetTestTime(t, alerts[1]["in_alert_since"]); !got.After(firstSince) {
		t.Fatalf("in_alert_since of a new alert = %s, first %s", got, firstSince)
	}
	// Other health report sources of the machine are untouched: only the
	// merges entry of the DPU agent exists.
	if got := dpunetTestScalar[string](t, s, `SELECT (SELECT string_agg(k, ',') FROM jsonb_object_keys(health_reports->'merges') k) FROM machines WHERE id = $1`, h.dpu.String()); got != "forge-dpu-agent" {
		t.Fatalf("merges keys = %s", got)
	}
}

func TestDpuNetRecordStatusRejections(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	h := newDpunetTestHost(t, s, 3)
	cfg := dpunetTestConfig(t, s, h)

	// No machine id, a host id, an unknown DPU.
	_, err := s.RecordDpuNetworkStatus(ctx, &pb.DpuNetworkStatus{DpuHealth: &pb.HealthReport{Source: "forge-dpu-agent"}})
	wantStatus(t, err, codes.InvalidArgument, "machine ID")
	req := dpunetTestStatus(h, cfg, "v1")
	req.DpuMachineId = &pb.MachineId{Id: h.host.String()}
	if _, err = s.RecordDpuNetworkStatus(ctx, req); dpunetTestCode(err) != codes.InvalidArgument {
		t.Fatalf("host id: %v", err)
	}
	unknown := dpunetTestID(t, machinemodel.MachineTypeDpu)
	req = dpunetTestStatus(h, cfg, "v1")
	req.DpuMachineId = &pb.MachineId{Id: unknown.String()}
	_, err = s.RecordDpuNetworkStatus(ctx, req)
	wantStatus(t, err, codes.NotFound, "machine not found: "+unknown.String())

	// dpu_health is required; the observation written before the check is
	// rolled back with the transaction.
	req = dpunetTestStatus(h, cfg, "v1")
	req.DpuHealth = nil
	_, err = s.RecordDpuNetworkStatus(ctx, req)
	wantStatus(t, err, codes.InvalidArgument, "dpu_health")
	if obs := dpunetTestObservation(t, s, h.dpu); obs != nil {
		t.Fatalf("observation stored without dpu_health: %v", obs)
	}
	if n := dpunetTestQueued(t, s, h.host); n != 0 {
		t.Fatalf("host queued %d times by a rejected report", n)
	}

	// Health report conversion errors are internal errors.
	for _, c := range []struct {
		report *pb.HealthReport
		msg    string
	}{
		{&pb.HealthReport{}, "internal error: missing source field"},
		{&pb.HealthReport{Source: "x", Successes: []*pb.HealthProbeSuccess{{}}}, "internal error: missing alert or success id field"},
		{&pb.HealthReport{Source: "x", Alerts: []*pb.HealthProbeAlert{{Id: "a", Classifications: []string{""}}}}, "internal error: empty classification"},
	} {
		req = dpunetTestStatus(h, cfg, "v1")
		req.DpuHealth = c.report
		_, err = s.RecordDpuNetworkStatus(ctx, req)
		wantStatus(t, err, codes.Internal, c.msg)
	}

	// Version strings of the instance configs are validated.
	req = dpunetTestStatus(h, cfg, "v1")
	req.InstanceConfigVersion = ptr("bogus")
	_, err = s.RecordDpuNetworkStatus(ctx, req)
	wantStatus(t, err, codes.InvalidArgument, "version string applied_config.instance_config_version: bogus is not valid")
	req = dpunetTestStatus(h, cfg, "v1")
	req.InstanceNetworkConfigVersion = ptr("bogus")
	_, err = s.RecordDpuNetworkStatus(ctx, req)
	wantStatus(t, err, codes.InvalidArgument, "version string applied_config.instance_network_config_version: bogus is not valid")

	// last_dhcp_requests.
	req = dpunetTestStatus(h, cfg, "v1")
	req.LastDhcpRequests = []*pb.LastDhcpRequest{{Timestamp: "2026-12-01T10:11:12Z"}}
	_, err = s.RecordDpuNetworkStatus(ctx, req)
	wantStatus(t, err, codes.InvalidArgument, "applied_config.last_dhcp_request.host_interface_id")
	req.LastDhcpRequests = []*pb.LastDhcpRequest{{HostInterfaceId: &pb.MachineInterfaceId{Value: h.hostIfaceID}, Timestamp: "yesterday"}}
	_, err = s.RecordDpuNetworkStatus(ctx, req)
	if dpunetTestCode(err) != codes.InvalidArgument || !strings.HasPrefix(dpunetTestMessage(err), "failed parsing dhcp timestamp: ") {
		t.Fatalf("bad dhcp timestamp: %v", err)
	}

	// Paths that are not ported name themselves, and store nothing.
	for name, mutate := range map[string]func(*pb.DpuNetworkStatus){
		"RecordDpuNetworkStatus: instance network observation (instance_network_config_version) is not ported": func(r *pb.DpuNetworkStatus) {
			r.InstanceNetworkConfigVersion = ptr("V1-T1666644937952268")
		},
		"RecordDpuNetworkStatus: service VPC network observation is not ported": func(r *pb.DpuNetworkStatus) {
			r.ServiceVpcNetworkObservation = &pb.ServiceVpcNetworkStatusObservation{}
		},
		"RecordDpuNetworkStatus: extension service status observation is not ported": func(r *pb.DpuNetworkStatus) {
			r.DpuExtensionServiceVersion = ptr("V1-T1666644937952268")
		},
		"RecordDpuNetworkStatus: LLDP report is not ported": func(r *pb.DpuNetworkStatus) { r.Lldp = &pb.LldpReport{} },
	} {
		req = dpunetTestStatus(h, cfg, "v1")
		mutate(req)
		_, err = s.RecordDpuNetworkStatus(ctx, req)
		wantStatus(t, err, codes.Unimplemented, name)
	}
	if obs := dpunetTestObservation(t, s, h.dpu); obs != nil {
		t.Fatalf("observation stored by a rejected report: %v", obs)
	}
	if health := dpunetTestHealth(t, s, h.dpu); health != nil {
		t.Fatalf("health stored by a rejected report: %v", health)
	}
	// The Astra status is ignored unless ewethers and Astra are enabled.
	req = dpunetTestStatus(h, cfg, "v1")
	req.AstraConfigStatus = &pb.AstraConfigStatus{}
	req.ObservedAt = timestamppb.New(time.Now().Add(-2 * time.Hour))
	if _, err = s.RecordDpuNetworkStatus(ctx, req); err != nil {
		t.Fatal(err)
	}
	astraCfg := s.cfg
	astraCfg.EwethersEnabled, astraCfg.DpuNetwork.AstraEnabled = true, true
	_, err = New(s.db, astraCfg).RecordDpuNetworkStatus(ctx, req)
	wantStatus(t, err, codes.Unimplemented, "RecordDpuNetworkStatus: Astra config status is not ported")

	// An observation older than the stored one is not applied.
	now := time.Now().UTC()
	req = dpunetTestStatus(h, cfg, "v-newer")
	req.ObservedAt = timestamppb.New(now)
	if _, err = s.RecordDpuNetworkStatus(ctx, req); err != nil {
		t.Fatal(err)
	}
	dpunetTestDequeue(t, s, h.host)
	req = dpunetTestStatus(h, cfg, "v-older")
	req.NetworkConfigVersion = ptr("V7-T1666644937952268")
	req.ObservedAt = timestamppb.New(now.Add(-time.Hour))
	_, err = s.RecordDpuNetworkStatus(ctx, req)
	wantStatus(t, err, codes.Internal, "internal database error")
	obs := dpunetTestObservation(t, s, h.dpu)
	dpunetTestJSONField(t, obs, "agent_version", `"v-newer"`)
	dpunetTestJSONField(t, obs, "network_config_version", `"`+cfg.GetManagedHostConfigVersion()+`"`)
	if n := dpunetTestQueued(t, s, h.host); n != 0 {
		t.Fatalf("host queued %d times by an older observation", n)
	}
	// The same timestamp is accepted.
	req = dpunetTestStatus(h, cfg, "v-same-time")
	req.ObservedAt = timestamppb.New(now)
	if _, err = s.RecordDpuNetworkStatus(ctx, req); err != nil {
		t.Fatal(err)
	}
	dpunetTestJSONField(t, dpunetTestObservation(t, s, h.dpu), "agent_version", `"v-same-time"`)
}

func TestDpuNetRecordStatusUseAdminNetworkChanged(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	h := newDpunetTestHost(t, s, 4)
	cfg := dpunetTestConfig(t, s, h)

	// The flag and the version are the DPU's own network config.
	dpunetTestExec(t, s, `UPDATE machines SET network_config = jsonb_set(network_config, '{use_admin_network_changed}', 'true'::jsonb) WHERE id = $1`, h.dpu.String())
	dpuVersion := dpunetTestScalar[string](t, s, `SELECT network_config_version FROM machines WHERE id = $1`, h.dpu.String())
	flag := func() string {
		return dpunetTestScalar[string](t, s, `SELECT (network_config->'use_admin_network_changed')::text FROM machines WHERE id = $1`, h.dpu.String())
	}
	if got := dpunetTestConfig(t, s, h).UseAdminNetworkChanged; got == nil || !*got {
		t.Fatalf("use_admin_network_changed = %v, want true", got)
	}

	// An ACK of another version leaves the flag pending.
	req := dpunetTestStatus(h, cfg, "v1")
	req.NetworkConfigVersion = ptr("V9-T1666644937952268")
	if _, err := s.RecordDpuNetworkStatus(ctx, req); err != nil {
		t.Fatal(err)
	}
	if got := flag(); got != "true" {
		t.Fatalf("flag = %s after an ACK of another version", got)
	}
	// An ACK of the DPU's network config version clears it without
	// advancing the version.
	req.NetworkConfigVersion = ptr(dpuVersion)
	if _, err := s.RecordDpuNetworkStatus(ctx, req); err != nil {
		t.Fatal(err)
	}
	if got := flag(); got != "false" {
		t.Fatalf("flag = %s after the matching ACK", got)
	}
	if got := dpunetTestScalar[string](t, s, `SELECT network_config_version FROM machines WHERE id = $1`, h.dpu.String()); got != dpuVersion {
		t.Fatalf("network_config_version = %s, want %s", got, dpuVersion)
	}
	if got := dpunetTestConfig(t, s, h).UseAdminNetworkChanged; got == nil || *got {
		t.Fatalf("use_admin_network_changed = %v, want false", got)
	}
	dpunetTestDequeue(t, s, h.host)
}

func TestDpuNetRecordStatusAgentUpgradePolicy(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	h := newDpunetTestHost(t, s, 5)
	cfg := dpunetTestConfig(t, s, h)
	conf := s.cfg
	conf.DpuNetwork.BuildVersion = "v2026.12-dpunet"
	server := New(s.db, conf)

	decision := func() map[string]json.RawMessage {
		var raw sql.NullString
		if err := s.db.QueryRowContext(ctx, `SELECT dpu_agent_upgrade_requested::text FROM machines WHERE id = $1`, h.dpu.String()).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if !raw.Valid {
			return nil
		}
		var out map[string]json.RawMessage
		if err := json.Unmarshal([]byte(raw.String), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	policy := func(name string) {
		// The latest row is the policy; the pause keeps `created` ordered.
		time.Sleep(2 * time.Millisecond)
		dpunetTestExec(t, s, `INSERT INTO dpu_agent_upgrade_policy VALUES ($1)`, name)
	}
	// The table is shared: leave upgrades off for the other tests.
	t.Cleanup(func() { policy("Off") })

	// Without a policy, and with Off, no decision is written.
	if _, err := server.RecordDpuNetworkStatus(ctx, dpunetTestStatus(h, cfg, "v2026.11-old")); err != nil {
		t.Fatal(err)
	}
	policy("Off")
	if _, err := server.RecordDpuNetworkStatus(ctx, dpunetTestStatus(h, cfg, "v2026.11-old")); err != nil {
		t.Fatal(err)
	}
	if d := decision(); d != nil {
		t.Fatalf("decision with policy Off: %v", d)
	}

	// UpDown: any version difference requests an upgrade to Core's version.
	policy("UpDown")
	if _, err := server.RecordDpuNetworkStatus(ctx, dpunetTestStatus(h, cfg, "v2026.11-old")); err != nil {
		t.Fatal(err)
	}
	d := decision()
	dpunetTestJSONField(t, d, "should_upgrade", `true`)
	dpunetTestJSONField(t, d, "to_version", `"v2026.12-dpunet"`)
	firstUpdated := dpunetTestTime(t, d["last_updated"])
	// Unchanged decision: not rewritten.
	if _, err := server.RecordDpuNetworkStatus(ctx, dpunetTestStatus(h, cfg, "v2026.11-old")); err != nil {
		t.Fatal(err)
	}
	if got := dpunetTestTime(t, decision()["last_updated"]); !got.Equal(firstUpdated) {
		t.Fatalf("decision rewritten: %s, first %s", got, firstUpdated)
	}
	// The agent reports Core's version: the request is withdrawn.
	if _, err := server.RecordDpuNetworkStatus(ctx, dpunetTestStatus(h, cfg, "v2026.12-dpunet")); err != nil {
		t.Fatal(err)
	}
	dpunetTestJSONField(t, decision(), "should_upgrade", `false`)

	// UpOnly: a newer agent is left alone, an older one is upgraded.
	policy("up_only")
	if _, err := server.RecordDpuNetworkStatus(ctx, dpunetTestStatus(h, cfg, "v2027.01")); err != nil {
		t.Fatal(err)
	}
	dpunetTestJSONField(t, decision(), "should_upgrade", `false`)
	if _, err := server.RecordDpuNetworkStatus(ctx, dpunetTestStatus(h, cfg, "v2026.11")); err != nil {
		t.Fatal(err)
	}
	dpunetTestJSONField(t, decision(), "should_upgrade", `true`)

	// A host ingested through DPF does not use this path: the stale
	// request is cleared.
	dpunetTestExec(t, s, `UPDATE machines SET dpf = jsonb_set(dpf, '{used_for_ingestion}', 'true'::jsonb) WHERE id = $1`, h.host.String())
	if _, err := server.RecordDpuNetworkStatus(ctx, dpunetTestStatus(h, cfg, "v2026.11")); err != nil {
		t.Fatal(err)
	}
	dpunetTestJSONField(t, decision(), "should_upgrade", `false`)

	// With a policy stored, a DPU that is not attached to a host is
	// "machine not found" after its report was committed.
	orphan := machinemodel.DpuMachineID{MachineID: dpunetTestID(t, machinemodel.MachineTypeDpu)}
	if _, err := machinedb.Create(ctx, s.db, nil, orphan.MachineID, machinemodel.ManagedHostStateReady{}, nil, machinemodel.CurrentStateModelVersion); err != nil {
		t.Fatal(err)
	}
	req := dpunetTestStatus(h, cfg, "v1")
	req.DpuMachineId = &pb.MachineId{Id: orphan.String()}
	_, err := server.RecordDpuNetworkStatus(ctx, req)
	wantStatus(t, err, codes.NotFound, "machine not found: "+orphan.String())
	dpunetTestJSONField(t, dpunetTestObservation(t, s, orphan), "agent_version", `"v1"`)

	// Without a policy in force the same DPU reports fine and nothing is
	// enqueued: there is no host to wake up.
	policy("Off")
	req.NetworkConfigVersion = ptr("V3-T1666644937952268")
	if _, err := server.RecordDpuNetworkStatus(ctx, req); err == nil {
		t.Fatal("policy Off still needs the upgrade status of the DPU")
	} else {
		wantStatus(t, err, codes.NotFound, "machine not found: "+orphan.String())
	}
	if n := dpunetTestQueued(t, s, orphan.MachineID); n != 0 {
		t.Fatalf("orphan DPU queued %d times", n)
	}
	dpunetTestDequeue(t, s, h.host)
}

func TestDpuNetBuildVersionOrdering(t *testing.T) {
	// crates/api-model/src/machine/upgrade_policy.rs build_version_ordering.
	for _, c := range []struct {
		left, right string
		want        int
	}{
		{"v2023.08", "v2023.09", -1},
		{"v2023.08", "v2023.08", 0},
		{"v2023.09", "v2023.08", 1},
		{"v2023.08-92-g1b48e8b6", "v2023.08-14-gbc549a66", 1},
		{"v2024.05.10-rc1-3", "v0.0.1", -1},
		{"v0.0.1", "v2024.05.10-rc1-3", 1},
		{"v0.0.1", "v0.0.4-rc4-0-g2a3c98cac", -1},
		{"v0.0.4-rc4-0-g2a3c98cac", "v1.0.0", -1},
		{"v1.2.3", "v1.2.3", 0},
		{"v0.0.4", "v0.0.5", -1},
		{"v2024.05.02-rc.9-0", "v2024.05.02-rc.10-0", -1},
		{"v2024.05.02", "v2024.05.02-rc.10", 1},
		{"v2.0.0-rc.15", "v2.0.1-rc.8", -1},
		{"v2.0.0-rc.8-9-99-g123", "v2.0.0-rc.15-0", -1},
		{"v2.0.0-rc.8-2-1-g123", "v2.0.0-rc.8-1-99-g123", 1},
		{"v2.0.0-rc.8-2-1-g123", "v2.0.0-rc.8-2-2-g123", -1},
		{"v2.0.0-rc.8-dirty", "v2.0.0-rc.8", 0},
	} {
		left, panicked, err := machinemodel.ParseBuildVersion(c.left)
		if err != nil || panicked {
			t.Fatalf("%s: %v", c.left, err)
		}
		right, panicked, err := machinemodel.ParseBuildVersion(c.right)
		if err != nil || panicked {
			t.Fatalf("%s: %v", c.right, err)
		}
		if got := left.Compare(right); got != c.want {
			t.Errorf("%s vs %s = %d, want %d", c.left, c.right, got, c.want)
		}
	}
	for _, c := range []struct {
		policy         machinemodel.AgentUpgradePolicy
		agent, carbide string
		want           bool
	}{
		{machinemodel.AgentUpgradePolicyOff, "v2023.08", "v2023.09", false},
		{machinemodel.AgentUpgradePolicyUpOnly, "v2023.08", "v2023.09", true},
		{machinemodel.AgentUpgradePolicyUpOnly, "v2023.09", "v2023.08", false},
		{machinemodel.AgentUpgradePolicyUpOnly, "v2.0.0-rc.15", "v2.0.0", true},
		{machinemodel.AgentUpgradePolicyUpOnly, "garbage", "v2.0.0", true},
		{machinemodel.AgentUpgradePolicyUpOnly, "v2.0.0", "garbage", false},
		{machinemodel.AgentUpgradePolicyUpDown, "v2023.09", "v2023.08", true},
		{machinemodel.AgentUpgradePolicyUpDown, "v2023.09", "v2023.09", false},
	} {
		got, err := c.policy.ShouldUpgrade(c.agent, c.carbide)
		if err != nil || got != c.want {
			t.Errorf("%s %s -> %s = %v (%v), want %v", c.policy, c.agent, c.carbide, got, err, c.want)
		}
	}
	for name, want := range map[string]machinemodel.AgentUpgradePolicy{
		"off": machinemodel.AgentUpgradePolicyOff, "uponly": machinemodel.AgentUpgradePolicyUpOnly,
		"up_down": machinemodel.AgentUpgradePolicyUpDown, "nonsense": machinemodel.AgentUpgradePolicyOff,
	} {
		if got := machinemodel.AgentUpgradePolicyFromDB(name); got != want {
			t.Errorf("policy %q = %s, want %s", name, got, want)
		}
	}
}

func TestDpuNetManagedHostNetworkConfigAdmin(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	h := newDpunetTestHost(t, s, 6)

	hostVersion := dpunetTestScalar[string](t, s, `SELECT network_config_version FROM machines WHERE id = $1`, h.host.String())
	dpunetTestExec(t, s, `UPDATE machines SET asn = 4200000123 WHERE id = $1`, h.dpu.String())

	cfg := dpunetTestConfig(t, s, h)
	gateway := fmt.Sprintf("10.94.%d.1/24", h.n)
	prefix := fmt.Sprintf("10.94.%d.0/24", h.n)
	want := &pb.ManagedHostNetworkConfigResponse{
		Asn:                      0, // DefaultConfig has no `asn`; the DPU's FNN ASN is not used outside FNN.
		DhcpServers:              []string{},
		VniDevice:                "",
		ManagedHostConfig:        &pb.ManagedHostNetworkConfig{LoopbackIp: h.loopback},
		ManagedHostConfigVersion: hostVersion,
		UseAdminNetwork:          true,
		AdminInterface: &pb.FlatInterfaceConfig{
			FunctionType:    pb.InterfaceFunctionType_PHYSICAL_FUNCTION,
			VlanId:          uint32(h.vlan),
			Vni:             0,
			Gateway:         ptr(gateway),
			Ip:              ptr(h.hostIP),
			InterfacePrefix: ptr(h.hostIP + "/32"),
			VpcPrefixes:     []string{},
			Prefix:          ptr(prefix),
			Fqdn:            h.hostname + "." + dhcpTestDomain,
			VpcVni:          0,
			IsL2Segment:     true,
			Mtu:             ptr(uint32(1500)),
			Addresses: []*pb.InterfaceAddressConfig{{
				AddressFamily:   pb.AddressFamily_ADDRESS_FAMILY_V4,
				Gateway:         ptr(gateway),
				Ip:              h.hostIP,
				InterfacePrefix: h.hostIP + "/32",
				Prefix:          prefix,
			}},
		},
		TenantInterfaces:               []*pb.FlatInterfaceConfig{},
		InstanceNetworkConfigVersion:   "",
		NetworkVirtualizationType:      ptr(pb.VpcVirtualizationType_ETHERNET_VIRTUALIZER),
		RouteServers:                   []string{},
		RemoteId:                       dpunetRemoteID(h.dpu),
		DeprecatedDenyPrefixes:         []string{},
		DenyPrefixes:                   []string{},
		SiteFabricPrefixes:             []string{},
		VpcIsolationBehavior:           pb.VpcIsolationBehaviorType_VPC_ISOLATION_MUTUAL,
		StatefulAclsEnabled:            true,
		NtpServers:                     []string{},
		VpcPeerVnisAuthoritative:       true,
		EnableDhcp:                     true,
		HostInterfaceId:                ptr(h.hostIfaceID),
		IsPrimaryDpu:                   true,
		InternetL3Vni:                  ptr(uint32(100001)),
		DatacenterAsn:                  11414,
		AdditionalRouteTargetImports:   []*pb.RouteTarget{},
		NetworkSecurityPolicyOverrides: []*pb.ResolvedNetworkSecurityGroupRule{},
		DpuExtensionServices:           []*pb.ManagedHostDpuExtensionServiceConfig{},
		AnycastSitePrefixes:            []string{},
		ServiceInterfaces:              []*pb.ManagedHostServiceInterfaceConfig{},
		ServiceVpcSlotInventory:        &pb.ServiceVpcSlotInventory{Slots: []*pb.ServiceVpcSlot{}},
	}
	dpunetTestSameProto(t, cfg, want)
	if cfg.VpcVni != nil || cfg.InstanceId != nil || cfg.Instance != nil || cfg.UseAdminNetworkChanged != nil || cfg.AstraConfig != nil {
		t.Fatalf("optional fields set: %v", cfg)
	}

	// The remote id of Core's own test vector
	// (crates/rpc/src/model/machine/machine_id.rs validate_remote_id).
	vector, err := machinemodel.ParseDpuMachineID("fm100dsg4ekcb4sdi6hkqn0iojhj18okrr8vct64luh8957lfe8e69vme20")
	if err != nil {
		t.Fatal(err)
	}
	if got := dpunetRemoteID(vector); got != "d33nk2ne8p59qr988hssbc84gb2b0s34vcq5j7pm5jnrbnhc6880" {
		t.Fatalf("remote id = %s", got)
	}

	// The config values Core takes from its runtime config.
	dpunetTestExec(t, s, `INSERT INTO route_servers (address, source_type) VALUES ('10.97.0.1', 'config_file'), ('10.97.0.2', 'admin_api')`)
	conf := s.cfg
	conf.NtpServers = []netip.Addr{netip.MustParseAddr("10.98.0.1")}
	conf.DpuNetwork = DpuNetworkConfig{
		Asn:                         65535,
		DhcpServers:                 []netip.Addr{netip.MustParseAddr("172.20.0.12")},
		DenyPrefixes:                []netip.Prefix{netip.MustParsePrefix("192.168.7.9/24"), netip.MustParsePrefix("2001:db8:7::/48")},
		SiteFabricPrefixes:          []netip.Prefix{netip.MustParsePrefix("10.200.1.0/24"), netip.MustParsePrefix("10.200.0.7/24"), netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("10.200.1.128/25")},
		EnableRouteServers:          true,
		Dhcpv6ServerPreference:      ptr(uint8(200)),
		NicoPxeServiceURL:           ptr("http://pxe.example"),
		AnycastSitePrefixes:         []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")},
		CommonTenantHostAsn:         ptr(uint32(65100)),
		DatacenterAsn:               ptr(uint32(65200)),
		SiteGlobalVpcVni:            ptr(uint32(777)),
		StatefulAclsEnabled:         ptr(false),
		MinDpuFunctioningLinks:      ptr(uint32(2)),
		DpuNetworkMonitorPingerType: ptr("OobNetBind"),
		InternetL3Vni:               ptr(uint32(4242)),
		ServiceVpcSlotCount:         4,
		ArmPxeBootURLOverride:       ptr("http://arm.example/boot"),
		X86PxeBootURLOverride:       ptr("http://x86.example/boot"),
	}
	configured := New(s.db, conf)
	// Quarantine is the host's, the IPv6 loopback is not sent outside FNN.
	dpunetTestExec(t, s, `UPDATE machines SET network_config = jsonb_set(network_config, '{quarantine_state}', '{"reason":"bad","mode":"BlockAllTraffic"}'::jsonb) WHERE id = $1`, h.host.String())
	dpunetTestExec(t, s, `UPDATE machines SET network_config = jsonb_set(network_config, '{loopback_ip_v6}', '"2001:db8:95::6"'::jsonb) WHERE id = $1`, h.dpu.String())
	cfg = dpunetTestConfig(t, configured, h)
	want.Asn = 65535
	want.DhcpServers = []string{"172.20.0.12"}
	want.NtpServers = []string{"10.98.0.1"}
	want.RouteServers = cfg.RouteServers // order is the table's; the set is checked below
	want.DenyPrefixes = []string{"192.168.7.9/24"}
	want.SiteFabricPrefixes = []string{"10.200.0.0/23", "2001:db8::/32"}
	want.DeprecatedDenyPrefixes = []string{"10.200.0.0/23", "192.168.7.9/24"}
	want.Dhcpv6ServerPreference = ptr(uint32(200))
	want.NicoPxeServiceUrl = ptr("http://pxe.example")
	want.AnycastSitePrefixes = []string{"0.0.0.0/0"}
	want.TenantHostAsn = ptr(uint32(65100))
	want.DatacenterAsn = 65200
	want.SiteGlobalVpcVni = ptr(uint32(777))
	want.StatefulAclsEnabled = false
	want.MinDpuFunctioningLinks = ptr(uint32(2))
	want.DpuNetworkPingerType = ptr("OobNetBind")
	want.InternetL3Vni = ptr(uint32(4242))
	// No hardware info: the architecture is not x86_64.
	want.AdminInterface.Booturl = ptr("http://arm.example/boot")
	want.ManagedHostConfig.QuarantineState = &pb.ManagedHostQuarantineState{Mode: pb.ManagedHostQuarantineMode_BLOCK_ALL_TRAFFIC, Reason: ptr("bad")}
	dpunetTestSameProto(t, cfg, want)
	routeServers := map[string]bool{}
	for _, r := range cfg.RouteServers {
		routeServers[r] = true
	}
	if !routeServers["10.97.0.1"] || !routeServers["10.97.0.2"] {
		t.Fatalf("route servers = %v", cfg.RouteServers)
	}

	// Open isolation: the deprecated deny list is the deny list.
	conf.DpuNetwork.VpcIsolationOpen = true
	cfg = dpunetTestConfig(t, New(s.db, conf), h)
	if cfg.VpcIsolationBehavior != pb.VpcIsolationBehaviorType_VPC_ISOLATION_OPEN || !reflect.DeepEqual(cfg.DeprecatedDenyPrefixes, []string{"192.168.7.9/24"}) {
		t.Fatalf("open isolation: %v %v", cfg.VpcIsolationBehavior, cfg.DeprecatedDenyPrefixes)
	}

	// An x86_64 host gets the x86 boot URL.
	dpunetTestExec(t, s, `INSERT INTO machine_topologies (machine_id, topology) VALUES ($1, $2)`, h.host.String(),
		`{"discovery_data":{"Info":{"machine_type":"x86_64"}},"bmc_info":{}}`)
	cfg = dpunetTestConfig(t, configured, h)
	if got := cfg.GetAdminInterface().GetBooturl(); got != "http://x86.example/boot" {
		t.Fatalf("booturl = %s", got)
	}

	// Paths that are not ported.
	dpunetTestExec(t, s, `UPDATE machines SET dpf = jsonb_set(dpf, '{used_for_ingestion}', 'true'::jsonb) WHERE id = $1`, h.host.String())
	_, err = configured.GetManagedHostNetworkConfig(ctx, &pb.ManagedHostNetworkConfigRequest{DpuMachineId: h.dpuProto()})
	wantStatus(t, err, codes.Unimplemented, "GetManagedHostNetworkConfig: service-VPC slot inventory of a DPF-ingested host is not ported")
	conf = s.cfg
	conf.EwethersEnabled, conf.DpuNetwork.AstraEnabled = true, true
	_, err = New(s.db, conf).GetManagedHostNetworkConfig(ctx, &pb.ManagedHostNetworkConfigRequest{DpuMachineId: h.dpuProto()})
	wantStatus(t, err, codes.Unimplemented, "GetManagedHostNetworkConfig: Astra config is not ported")
}

// dpunetTestSameProto compares the two responses field by field through
// their JSON form, so a difference names the field.
func dpunetTestSameProto(t *testing.T, got, want *pb.ManagedHostNetworkConfigResponse) {
	t.Helper()
	a, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	var ma, mb map[string]any
	if err := json.Unmarshal(a, &ma); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &mb); err != nil {
		t.Fatal(err)
	}
	for k := range mb {
		if !reflect.DeepEqual(ma[k], mb[k]) {
			t.Errorf("%s = %v, want %v", k, ma[k], mb[k])
		}
	}
	for k := range ma {
		if _, ok := mb[k]; !ok {
			t.Errorf("unexpected %s = %v", k, ma[k])
		}
	}
	if t.Failed() {
		t.FailNow()
	}
}

func TestDpuNetManagedHostNetworkConfigRejections(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	h := newDpunetTestHost(t, s, 7)
	get := func(server *Server, callCtx context.Context, id string) error {
		_, err := server.GetManagedHostNetworkConfig(callCtx, &pb.ManagedHostNetworkConfigRequest{DpuMachineId: &pb.MachineId{Id: id}})
		return err
	}

	// Request validation.
	_, err := s.GetManagedHostNetworkConfig(ctx, &pb.ManagedHostNetworkConfigRequest{})
	wantStatus(t, err, codes.InvalidArgument, "machine ID")
	if err := get(s, ctx, h.host.String()); dpunetTestCode(err) != codes.InvalidArgument {
		t.Fatalf("host id: %v", err)
	}
	unknown := dpunetTestID(t, machinemodel.MachineTypeDpu)
	wantStatus(t, get(s, ctx, unknown.String()), codes.NotFound, "machine not found: "+unknown.String())

	// A machine certificate may only read its own DPU's config.
	other := dpunetTestID(t, machinemodel.MachineTypeDpu)
	wantStatus(t, get(s, WithCaller(ctx, Caller{HasAuthContext: true, SpiffeMachineID: other.String()}), h.dpu.String()),
		codes.PermissionDenied, "machine identity does not match the requested DPU")
	wantStatus(t, get(s, WithCaller(ctx, Caller{HasAuthContext: true, SpiffeMachineID: h.host.String()}), h.dpu.String()),
		codes.PermissionDenied, "machine identity does not match the requested DPU")
	if err := get(s, WithCaller(ctx, Caller{HasAuthContext: true, SpiffeMachineID: "not-a-machine-id"}), h.dpu.String()); dpunetTestCode(err) != codes.PermissionDenied ||
		!strings.HasPrefix(dpunetTestMessage(err), "invalid authenticated machine identity: ") {
		t.Fatalf("invalid identity: %v", err)
	}
	// The identity check comes before the lookup.
	wantStatus(t, get(s, WithCaller(ctx, Caller{HasAuthContext: true, SpiffeMachineID: other.String()}), unknown.String()),
		codes.PermissionDenied, "machine identity does not match the requested DPU")
	if err := get(s, WithCaller(ctx, Caller{HasAuthContext: true, SpiffeMachineID: h.dpu.String()}), h.dpu.String()); err != nil {
		t.Fatalf("the DPU's own identity: %v", err)
	}
	// Administrative and service callers carry no machine identity.
	if err := get(s, WithCaller(ctx, Caller{HasAuthContext: true, ExternalUser: true}), h.dpu.String()); err != nil {
		t.Fatalf("external user: %v", err)
	}

	// A DPU without a loopback IP.
	dpunetTestExec(t, s, `UPDATE machines SET network_config = jsonb_set(network_config, '{loopback_ip}', 'null'::jsonb) WHERE id = $1`, h.dpu.String())
	wantStatus(t, get(s, ctx, h.dpu.String()), codes.FailedPrecondition,
		"DPU "+h.dpu.String()+" needs discovery. does not have a loopback IP yet")
	dpunetTestExec(t, s, `UPDATE machines SET network_config = jsonb_set(network_config, '{loopback_ip}', to_jsonb($2::text)) WHERE id = $1`, h.dpu.String(), h.loopback)
	if err := get(s, ctx, h.dpu.String()); err != nil {
		t.Fatal(err)
	}

	// The primary host interface is on a segment that is not an admin
	// segment: the DPU has no admin interface.
	dpunetTestExec(t, s, `UPDATE machine_interfaces SET segment_id = $2 WHERE id = $1`, h.hostIfaceID, h.underlaySeg.ID)
	wantStatus(t, get(s, ctx, h.dpu.String()), codes.InvalidArgument,
		"no admin interface found attached on host: "+h.host.String()+" with dpu: "+h.dpu.String())
	dpunetTestExec(t, s, `UPDATE machine_interfaces SET segment_id = $2 WHERE id = $1`, h.hostIfaceID, h.segmentID)

	// The primary host interface has no IPv4 address.
	dpunetTestExec(t, s, `UPDATE machine_interface_addresses SET address = '2001:db8:94::7' WHERE interface_id = $1`, h.hostIfaceID)
	wantStatus(t, get(s, ctx, h.dpu.String()), codes.InvalidArgument,
		"no IPv4 address found on primary host admin interface "+h.hostIfaceID)
	dpunetTestExec(t, s, `UPDATE machine_interface_addresses SET address = $2::inet WHERE interface_id = $1`, h.hostIfaceID, h.hostIP)

	// A second host interface on the admin segment that is not attached to
	// a DPU becomes the primary one: the DPU is not the primary DPU and
	// the addresses are those of the primary interface.
	dpunetTestExec(t, s, `UPDATE machine_interfaces SET primary_interface = false WHERE id = $1`, h.hostIfaceID)
	// No primary interface at all: the snapshot load fails first
	// (ManagedHostStateSnapshotError::PrimaryInterfaceMissing becomes a
	// sqlx decode error in Core, so the handler's own "primary interface
	// is missing" is never reached for a host with DPUs).
	wantStatus(t, get(s, ctx, h.dpu.String()), codes.Internal, "internal database error")
	secondID := dpunetTestScalar[string](t, s,
		`INSERT INTO machine_interfaces (segment_id, mac_address, hostname, domain_id, primary_interface, machine_id, association_type)
		 VALUES ($1, $2::macaddr, $3, $4, true, $5, 'Machine') RETURNING id`,
		h.segmentID, "02:5E:00:00:07:03", "dpunet-host-7-b", h.adminSegment.DomainID, h.host.String())
	dpunetTestExec(t, s, `INSERT INTO machine_interface_addresses (interface_id, address) VALUES ($1, '10.94.7.20'::inet)`, secondID)
	cfg := dpunetTestConfig(t, s, h)
	if cfg.IsPrimaryDpu {
		t.Fatal("is_primary_dpu with a primary interface that is not attached to the DPU")
	}
	if got := cfg.GetHostInterfaceId(); got != h.hostIfaceID {
		t.Fatalf("host_interface_id = %s, want the DPU-attached interface %s", got, h.hostIfaceID)
	}
	if admin := cfg.GetAdminInterface(); admin.GetIp() != "10.94.7.20" || admin.GetFqdn() != "dpunet-host-7-b."+dhcpTestDomain {
		t.Fatalf("admin interface = %v", admin)
	}

	// The admin segment loses its IPv4 prefix.
	dpunetTestExec(t, s, `UPDATE network_prefixes SET prefix = '2001:db8:94:7::/64', gateway = NULL WHERE segment_id = $1`, h.segmentID)
	wantStatus(t, get(s, ctx, h.dpu.String()), codes.Internal,
		"internal error: admin network segment '"+h.segmentID+"' has no IPv4 network prefix")

	// A DPU that is not attached to any host has no managed host snapshot.
	orphan := dpunetTestID(t, machinemodel.MachineTypeDpu)
	if _, err := machinedb.Create(ctx, s.db, nil, orphan, machinemodel.ManagedHostStateReady{}, nil, machinemodel.CurrentStateModelVersion); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, get(s, ctx, orphan.String()), codes.NotFound, "machine not found: "+orphan.String())
}

func TestDpuNetCompactPrefixes(t *testing.T) {
	parse := func(list ...string) []netip.Prefix {
		out := make([]netip.Prefix, len(list))
		for i, s := range list {
			out[i] = netip.MustParsePrefix(s)
		}
		return out
	}
	for _, c := range []struct{ in, want []string }{
		{nil, nil},
		{[]string{"10.0.0.7/8"}, []string{"10.0.0.0/8"}},
		{[]string{"10.0.1.0/24", "10.0.0.0/24"}, []string{"10.0.0.0/23"}},
		{[]string{"10.0.1.0/24", "10.0.2.0/24"}, []string{"10.0.1.0/24", "10.0.2.0/24"}},
		{[]string{"10.0.0.0/25", "10.0.0.128/25", "10.0.1.0/24", "10.0.0.0/16", "10.0.0.0/16"}, []string{"10.0.0.0/16"}},
		{[]string{"2001:db8::/33", "192.0.2.0/24", "2001:db8:8000::/33", "10.0.0.0/8"}, []string{"10.0.0.0/8", "192.0.2.0/24", "2001:db8::/32"}},
		{[]string{"0.0.0.0/1", "128.0.0.0/1"}, []string{"0.0.0.0/0"}},
	} {
		got := dpunetStrings(dpunetCompactPrefixes(parse(c.in...)))
		want := c.want
		if want == nil {
			want = []string{}
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("compact(%v) = %v, want %v", c.in, got, want)
		}
	}
}

func dpunetTestCode(err error) codes.Code { return status.Code(err) }

func dpunetTestMessage(err error) string {
	s, _ := status.FromError(err)
	return s.Message()
}
