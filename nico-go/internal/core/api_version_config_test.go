package core

import (
	"context"
	"net/netip"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"

	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

func rtcTestPrefixes(in ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(in))
	for i, s := range in {
		out[i] = netip.MustParsePrefix(s)
	}
	return out
}

func TestVersionDisplayConfig(t *testing.T) {
	shared := newTestServer(t)
	ctx := context.Background()
	display := &pb.VersionRequest{DisplayConfig: true}

	// A process that did not hand its config over reports none.
	_, err := New(shared.db, shared.cfg).Version(ctx, display)
	wantStatus(t, err, codes.Unimplemented, "Version: display_config=true: this process did not provide its runtime config (core.Config.Runtime)")

	// Core's defaults for everything.
	cfg := shared.cfg
	cfg.Build = BuildInfo{BuildVersion: "v9"}
	rt := DefaultRuntimeConfigSource()
	rt.DatabaseURL = "postgres://nico:secret@db.example:5432/nico"
	cfg.Runtime = &rt
	got, err := New(shared.db, cfg).Version(ctx, display)
	if err != nil {
		t.Fatal(err)
	}
	rc := got.RuntimeConfig
	if got.BuildVersion != "v9" || rc == nil {
		t.Fatalf("reply = %v", got)
	}
	if rc.Listen != "[::]:1079" || rc.MetricsEndpoint != "NA" || rc.DatabaseUrl != "postgres://redacted@db.example:5432/nico" ||
		rc.MaxDatabaseConnections != 1000 || rc.MaxSitePrefixesPerTenant != 8 || rc.VpcIsolationBehavior != "MutualIsolation" ||
		rc.DpuIpmiToolImpl != "Not Set" || rc.DpuIpmiRebootAttempt != 0 || rc.InitialDpuAgentUpgradePolicy != "Off" ||
		rc.DpuNicFirmwareInitialUpdateEnabled || !rc.DpuNicFirmwareReprovisionUpdateEnabled || !rc.NvueEnabled ||
		rc.MaxFindByIds != 100 || rc.MqttEndpoint != "mqtt.forge" || rc.MqttBrokerPort != 1884 || rc.MqttHbInterval != "PT120S" ||
		rc.BomValidationAutoGenerateMissingSkuInterval != 300 || rc.DpaSubnetIp != "0.0.0.0" || rc.DpaSubnetMask != 11 || !rc.DpfEnabled ||
		rc.DatabasePoolAcquireTimeoutMs != 30_000 || rc.DatabasePoolIdleTimeoutMs != 600_000 || rc.DatabasePoolMaxLifetimeMs != 1_800_000 ||
		rc.NvlinkPartitioningEnabled == nil || *rc.NvlinkPartitioningEnabled || rc.AutoHostFirmwareUpdate ||
		rc.MaxConcurrentMachineUpdates != 0 || rc.MachineUpdateRuntimeInterval != 0 || rc.InitialDomainName != nil || rc.Sitename != nil {
		t.Fatalf("default runtime config = %v", rc)
	}
	policy := rc.MachineUpdatePolicy
	if policy == nil || policy.EffectiveRunIntervalSeconds != 300 || policy.RequiresManualUpgrade ||
		policy.MaxConcurrentUpdatesAbsolute != nil || policy.MaxConcurrentUpdatesPercent != nil {
		t.Fatalf("default machine update policy = %v", policy)
	}
	if rc.SiteFabricNullRoutes == nil {
		t.Fatal("site_fabric_null_routes is unset")
	}

	// Configured values, with inherited null routes: the site fabric
	// prefixes and the operator root a VPC prefix still hangs on, aggregated.
	tag := swpsTestTag()
	var vpcID string
	if err := shared.db.QueryRowContext(ctx, `INSERT INTO vpcs (name, version) VALUES ($1, 'V1-T1666644937952268') RETURNING id::text`, "rtc-"+tag).Scan(&vpcID); err != nil {
		t.Fatal(err)
	}
	rootID, unusedID := newUUID(), newUUID()
	for _, root := range []struct{ id, prefix string }{{rootID, "10.215.1.0/24"}, {unusedID, "10.215.9.0/24"}} {
		swpsTestExec(t, shared, `INSERT INTO site_prefixes (id, prefix, authority, routing_scope, lifecycle_state, name, version)
			VALUES ($1::uuid, $2::cidr, 'operator_managed', 'datacenter_only', 'deleting', $3, 'V1-T1666644937952268')`, root.id, root.prefix, "rtc-"+root.prefix+tag)
	}
	swpsTestExec(t, shared, `INSERT INTO network_vpc_prefixes (prefix, name, vpc_id, site_prefix_id) VALUES ('10.215.1.0/26'::cidr, $1, $2::uuid, $3::uuid)`,
		"rtc-"+tag, vpcID, rootID)

	cfg.DpuNetwork.Asn = 65001
	cfg.DpuNetwork.DhcpServers = []netip.Addr{netip.MustParseAddr("10.0.0.2")}
	cfg.DpuNetwork.EnableRouteServers = true
	cfg.DpuNetwork.DenyPrefixes = rtcTestPrefixes("192.168.0.0/16")
	cfg.DpuNetwork.SiteFabricPrefixes = rtcTestPrefixes("10.215.0.0/24", "10.216.0.0/16")
	cfg.DpuNetwork.VpcIsolationOpen = true
	cfg.DpuNetwork.DpuNetworkMonitorPingerType = ptr("OobNetBind")
	cfg.Discovery.AttestationEnabled = true
	cfg.Discovery.BomValidationEnabled = true
	cfg.Discovery.NvlinkEnabled = true
	cfg.MachineValidation.MaxFindByIDs = 75
	rt.Listen = "0.0.0.0:1079"
	rt.MetricsEndpoint = ptr("0.0.0.0:1080")
	rt.RouteServers = []netip.Addr{netip.MustParseAddr("10.0.0.3")}
	rt.Networks = []string{"oob", "admin"}
	rt.DpuIpmiToolImpl = ptr("prod")
	rt.DpuIpmiRebootAttempts = ptr(uint32(3))
	rt.InitialDomainName = ptr("example.com")
	rt.Sitename = ptr("site-1")
	rt.InitialDpuAgentUpgradePolicy = "UpOnly"
	rt.MaxConcurrentMachineUpdatesAbsolute = ptr(int32(4))
	rt.MaxConcurrentMachineUpdatesPercent = ptr(int32(10))
	rt.MachineUpdateRunInterval = ptr(uint64(120))
	rt.FirmwareAutoupdate = true
	rt.HostEnableAutoupdate = []string{"fm100a"}
	rt.RequiresManualUpgrade = true
	rt.MqttHbInterval = 1500 * time.Millisecond
	rt.DpfEnabled = false
	cfg.Runtime = &rt
	got, err = New(shared.db, cfg).Version(ctx, display)
	if err != nil {
		t.Fatal(err)
	}
	rc = got.RuntimeConfig
	if rc.Listen != "0.0.0.0:1079" || rc.MetricsEndpoint != "0.0.0.0:1080" || rc.Asn != 65001 ||
		!reflect.DeepEqual(rc.DhcpServers, []string{"10.0.0.2"}) || !reflect.DeepEqual(rc.RouteServers, []string{"10.0.0.3"}) ||
		!rc.EnableRouteServers || !reflect.DeepEqual(rc.DenyPrefixes, []string{"192.168.0.0/16"}) ||
		!reflect.DeepEqual(rc.SiteFabricPrefixes, []string{"10.215.0.0/24", "10.216.0.0/16"}) ||
		rc.VpcIsolationBehavior != "Open" || !reflect.DeepEqual(rc.Networks, []string{"admin", "oob"}) ||
		rc.DpuIpmiToolImpl != "prod" || rc.DpuIpmiRebootAttempt != 3 || rc.GetInitialDomainName() != "example.com" || rc.GetSitename() != "site-1" ||
		rc.InitialDpuAgentUpgradePolicy != "UpOnly" || rc.MaxConcurrentMachineUpdates != 4 || rc.MachineUpdateRuntimeInterval != 120 ||
		!rc.AttestationEnabled || !rc.AutoHostFirmwareUpdate || !reflect.DeepEqual(rc.HostEnableAutoupdate, []string{"fm100a"}) ||
		rc.MaxFindByIds != 75 || rc.GetDpuNetworkPingerType() != "OobNetBind" || !rc.BomValidationEnabled ||
		rc.MqttHbInterval != "PT1.5S" || rc.DpfEnabled || !rc.GetNvlinkPartitioningEnabled() {
		t.Fatalf("configured runtime config = %v", rc)
	}
	policy = rc.MachineUpdatePolicy
	if policy.EffectiveRunIntervalSeconds != 120 || !policy.RequiresManualUpgrade ||
		policy.GetMaxConcurrentUpdatesAbsolute() != 4 || policy.GetMaxConcurrentUpdatesPercent() != 10 {
		t.Fatalf("machine update policy = %v", policy)
	}
	// 10.215.0.0/24 and the retained 10.215.1.0/24 merge; the root without
	// children is not retained.
	if want := []string{"10.215.0.0/23", "10.216.0.0/16"}; !reflect.DeepEqual(rc.SiteFabricNullRoutes.GetItems(), want) {
		t.Fatalf("site_fabric_null_routes = %v, want %v", rc.SiteFabricNullRoutes.GetItems(), want)
	}

	// An explicit override is used as written, on network addresses, and
	// the database is not read.
	configured := rtcTestPrefixes("10.9.0.1/16", "10.8.0.0/16", "10.9.0.0/16")
	rt.SiteFabricNullRoutes = &configured
	got, err = New(shared.db, cfg).Version(ctx, display)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"10.8.0.0/16", "10.9.0.0/16"}; !reflect.DeepEqual(got.RuntimeConfig.SiteFabricNullRoutes.GetItems(), want) {
		t.Fatalf("configured site_fabric_null_routes = %v, want %v", got.RuntimeConfig.SiteFabricNullRoutes.GetItems(), want)
	}
	empty := []netip.Prefix{}
	rt.SiteFabricNullRoutes = &empty
	got, err = New(shared.db, cfg).Version(ctx, display)
	if err != nil {
		t.Fatal(err)
	}
	if items := got.RuntimeConfig.SiteFabricNullRoutes; items == nil || len(items.Items) != 0 {
		t.Fatalf("empty site_fabric_null_routes = %v", items)
	}
}

func TestRtcAggregate(t *testing.T) {
	for _, c := range []struct {
		in, want []string
	}{
		{nil, nil},
		{[]string{"10.0.1.0/24", "10.0.0.0/24"}, []string{"10.0.0.0/23"}},
		{[]string{"10.0.1.0/24", "10.0.2.0/24"}, []string{"10.0.1.0/24", "10.0.2.0/24"}},
		{[]string{"10.0.0.0/8", "10.1.0.0/16", "10.1.2.3/32"}, []string{"10.0.0.0/8"}},
		{[]string{"10.0.0.0/24", "10.0.1.0/24", "10.0.2.0/23", "fd00::/65", "fd00:0:0:0:8000::/65"}, []string{"10.0.0.0/22", "fd00::/64"}},
		{[]string{"0.0.0.0/1", "128.0.0.0/1"}, []string{"0.0.0.0/0"}},
		{[]string{"10.0.0.5/24"}, []string{"10.0.0.0/24"}},
	} {
		got := rtcStrings(rtcAggregate(rtcTestPrefixes(c.in...)))
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("aggregate(%v) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestRtcTimeDeltaDisplay(t *testing.T) {
	for d, want := range map[time.Duration]string{
		0:                       "P0D",
		2 * time.Minute:         "PT120S",
		1500 * time.Millisecond: "PT1.5S",
		-3 * time.Second:        "-PT3S",
		time.Nanosecond:         "PT0.000000001S",
	} {
		if got := rtcTimeDeltaDisplay(d); got != want {
			t.Errorf("display(%v) = %q, want %q", d, got, want)
		}
	}
}

// probeSQLBind matches a bind placeholder with an optional cast this port
// adds.
var probeSQLBind = regexp.MustCompile(`\$\d+(::uuid\[\])?`)

// probeSQLWantInCore checks that every piece of query between its binds is
// text of the Rust source file.
func probeSQLWantInCore(t *testing.T, rustFile, name, query string) {
	t.Helper()
	b, err := os.ReadFile("../../../crates/" + rustFile)
	if err != nil {
		t.Skip("crates tree not present: ", err)
	}
	src := string(b)
	for _, piece := range probeSQLBind.Split(query, -1) {
		if piece != "" && !strings.Contains(src, piece) {
			t.Errorf("%s: this SQL is not in crates/%s:\n%s", name, rustFile, piece)
		}
	}
}

func TestRtcSQLMatchesCore(t *testing.T) {
	// Core pushes ", " between the two lifecycle binds and ")" after them.
	query := strings.Replace(rtcRetainedOperatorPrefixesSQL, "IN ($2, $3)\n", "IN ($2$3\n", 1)
	if query == rtcRetainedOperatorPrefixesSQL {
		t.Fatal("the lifecycle IN list moved")
	}
	probeSQLWantInCore(t, "api-db/src/site_prefix.rs", "find_retained_operator_prefixes", query)
}
