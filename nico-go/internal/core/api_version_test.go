package core

import (
	"context"
	"errors"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/preingestion"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// Version, SetDynamicConfig and GetDesiredFirmwareVersions. Only the last
// reads the database.

func TestVersion(t *testing.T) {
	s := New(nil, Config{Build: BuildInfo{
		BuildVersion: "v1.2.3", BuildDate: "2026-12-06", GitSha: "abc123",
		RustVersion: "go1.24", BuildUser: "builder", BuildHostname: "buildhost",
	}})
	got, err := s.Version(context.Background(), &pb.VersionRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if got.BuildVersion != "v1.2.3" || got.BuildDate != "2026-12-06" || got.GitSha != "abc123" ||
		got.RustVersion != "go1.24" || got.BuildUser != "builder" || got.BuildHostname != "buildhost" {
		t.Fatalf("build info = %v", got)
	}
	want := []pb.BuildCapability{pb.BuildCapability_BUILD_CAPABILITY_VPC_SLAAC, pb.BuildCapability_BUILD_CAPABILITY_REPLACE_SKU_COMPONENTS}
	if !reflect.DeepEqual(got.Capabilities, want) {
		t.Fatalf("capabilities = %v, want %v", got.Capabilities, want)
	}
	if got.RuntimeConfig != nil {
		t.Fatalf("runtime_config = %v, want none", got.RuntimeConfig)
	}

	_, err = s.Version(context.Background(), &pb.VersionRequest{DisplayConfig: true})
	wantStatus(t, err, codes.Unimplemented, "Version: display_config=true: this process did not provide its runtime config (core.Config.Runtime)")
}

func TestDurstrParse(t *testing.T) {
	const (
		sec  = uint64(time.Second)
		hour = uint64(time.Hour)
	)
	for _, c := range []struct {
		in   string
		want uint64
	}{
		{"1h", hour},
		{"60h", 60 * hour},
		{"90m", 90 * 60 * sec},
		{"30", 30 * sec}, // a bare number is seconds
		{"1h30m", hour + 30*60*sec},
		{"1h + 30m", hour + 30*60*sec},
		{"2 * 3h", 6 * hour},
		{"500ms", uint64(500 * time.Millisecond)},
		{"2d", 48 * hour},
	} {
		got, err := durstrParse(c.in)
		if err != nil || got != c.want {
			t.Errorf("durstrParse(%q) = %d, %v; want %d", c.in, got, err, c.want)
		}
	}
	for _, in := range []string{"", "h", "1x", "abc", "1h +"} {
		if got, err := durstrParse(in); err == nil {
			t.Errorf("durstrParse(%q) = %d, want an error", in, got)
		}
	}
	if _, err := durstrParse(""); err == nil || err.Error() != "Empty input" {
		t.Errorf(`durstrParse("") error = %v`, err)
	}
}

func TestParseHostPortPair(t *testing.T) {
	for _, c := range []struct {
		in   string
		want *bmcexplorer.HostPortPair
	}{
		{"proxy.example:1080", bmcexplorer.HostAndPort("proxy.example", 1080)},
		{"proxy.example", bmcexplorer.HostOnly("proxy.example")},
		{":1080", bmcexplorer.PortOnly(1080)},
		{"[fd00::1]:443", bmcexplorer.HostAndPort("fd00::1", 443)},
		{"[fd00::1]", bmcexplorer.HostOnly("fd00::1")},
		{"fd00::1", bmcexplorer.HostOnly("fd00::1")},
	} {
		got, err := parseHostPortPair(c.in)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("parseHostPortPair(%q) = %+v, %v; want %+v", c.in, got, err, c.want)
		}
	}
	for _, c := range []struct{ in, want string }{
		{"http://proxy:80", "is a URI, only host:port strings are supported"},
		{"", "empty string"},
		{"proxy:http", "invalid port: http"},
		{"proxy:65536", "invalid port: 65536"},
		{"a:b:c", "invalid string"},
		{"[fd00::1", "invalid string"},
		{"[fd00::1]443", "invalid string"},
	} {
		if _, err := parseHostPortPair(c.in); err == nil || err.Error() != c.want {
			t.Errorf("parseHostPortPair(%q) error = %v, want %q", c.in, err, c.want)
		}
	}
}

type apiTestLogFilter struct {
	filter string
	until  time.Time
	err    error
}

func (f *apiTestLogFilter) Update(filter string, until time.Time) error {
	if f.err != nil {
		return f.err
	}
	f.filter, f.until = filter, until
	return nil
}

func TestSetDynamicConfig(t *testing.T) {
	ctx := context.Background()
	var (
		createMachines, siteExplorer, tracing atomic.Bool
		proxy                                 *bmcexplorer.HostPortPair
		proxyCalls                            int
		logFilter                             apiTestLogFilter
	)
	s := New(nil, Config{})
	s.SetDynamicSettings(DynamicSettings{
		CreateMachines:      &createMachines,
		SiteExplorerEnabled: &siteExplorer,
		SetBmcProxy: func(p *bmcexplorer.HostPortPair) {
			proxy = p
			proxyCalls++
		},
		AllowChangingBmcProxy:      ptr(true),
		TracingEnabled:             &tracing,
		AllowRuntimeTracingChanges: true,
		LogFilter:                  &logFilter,
	})
	set := func(setting pb.ConfigSetting, value string, expiry *string) error {
		_, err := s.SetDynamicConfig(ctx, &pb.SetDynamicConfigRequest{Setting: setting, Value: value, Expiry: expiry})
		return err
	}

	// Validation order: expiry, then the setting, then the empty value.
	wantStatus(t, set(pb.ConfigSetting(99), "", ptr("61h")), codes.InvalidArgument, "expiry exceeds max allowed of 60 hours")
	wantStatus(t, set(pb.ConfigSetting(99), "", nil), codes.InvalidArgument, "not a supported dynamic config setting: 99")
	wantStatus(t, set(pb.ConfigSetting_CREATE_MACHINES, "", nil), codes.InvalidArgument, "'value' cannot be empty")
	wantStatus(t, set(pb.ConfigSetting_CREATE_MACHINES, "true", ptr("")), codes.InvalidArgument, "invalid expiry string ''. Empty input")

	wantStatus(t, set(pb.ConfigSetting_CREATE_MACHINES, "yes", nil), codes.InvalidArgument,
		"invalid create_machines string 'yes'. provided string was not `true` or `false`")
	if err := set(pb.ConfigSetting_CREATE_MACHINES, "true", ptr("60h")); err != nil || !createMachines.Load() {
		t.Fatalf("CREATE_MACHINES true: %v, stored %v", err, createMachines.Load())
	}
	if err := set(pb.ConfigSetting_CREATE_MACHINES, "false", nil); err != nil || createMachines.Load() {
		t.Fatalf("CREATE_MACHINES false: %v, stored %v", err, createMachines.Load())
	}

	wantStatus(t, set(pb.ConfigSetting_SITE_EXPLORER_ENABLED, "True", nil), codes.InvalidArgument,
		"invalid site_explorer_enabled string 'True'. provided string was not `true` or `false`")
	if err := set(pb.ConfigSetting_SITE_EXPLORER_ENABLED, "true", nil); err != nil || !siteExplorer.Load() {
		t.Fatalf("SITE_EXPLORER_ENABLED: %v, stored %v", err, siteExplorer.Load())
	}

	wantStatus(t, set(pb.ConfigSetting_BMC_PROXY, "http://p:1", nil), codes.InvalidArgument,
		"invalid bmc_proxy string 'http://p:1': is a URI, only host:port strings are supported")
	if err := set(pb.ConfigSetting_BMC_PROXY, "proxy:1080", nil); err != nil || !reflect.DeepEqual(proxy, bmcexplorer.HostAndPort("proxy", 1080)) {
		t.Fatalf("BMC_PROXY: %v, stored %+v", err, proxy)
	}
	// The empty value clears the override.
	if err := set(pb.ConfigSetting_BMC_PROXY, "", nil); err != nil || proxy != nil || proxyCalls != 2 {
		t.Fatalf("BMC_PROXY clear: %v, stored %+v after %d calls", err, proxy, proxyCalls)
	}

	wantStatus(t, set(pb.ConfigSetting_TRACING_ENABLED, "on", nil), codes.InvalidArgument, "expected bool for TracingEnabled, got on")
	if err := set(pb.ConfigSetting_TRACING_ENABLED, "true", nil); err != nil || !tracing.Load() {
		t.Fatalf("TRACING_ENABLED: %v, stored %v", err, tracing.Load())
	}

	before := time.Now()
	if err := set(pb.ConfigSetting_LOG_FILTER, "debug", ptr("2h")); err != nil || logFilter.filter != "debug" {
		t.Fatalf("LOG_FILTER: %v, stored %q", err, logFilter.filter)
	}
	if d := logFilter.until.Sub(before); d < 2*time.Hour-time.Second || d > 2*time.Hour+time.Minute {
		t.Fatalf("LOG_FILTER expires in %s, want 2h", d)
	}
	logFilter.err = errors.New("bad directive")
	wantStatus(t, set(pb.ConfigSetting_LOG_FILTER, "nope=x", nil), codes.InvalidArgument, "invalid log filter string 'nope=x'. bad directive")

	// The two runtime-config switches refuse before the value is parsed.
	s.SetDynamicSettings(DynamicSettings{TracingEnabled: &tracing, SetBmcProxy: func(*bmcexplorer.HostPortPair) { t.Error("bmc_proxy changed") }})
	wantStatus(t, set(pb.ConfigSetting_BMC_PROXY, "http://p:1", nil), codes.PermissionDenied,
		"site-explorer.bmc_proxy is not allowed to be changed on this server")
	wantStatus(t, set(pb.ConfigSetting_TRACING_ENABLED, "false", nil), codes.PermissionDenied,
		"this server does not allow runtime changes to tracing configuration")
	if !tracing.Load() {
		t.Fatal("tracing_enabled changed without allow_runtime_changes")
	}

	// A process that wired no settings has none of them.
	bare := New(nil, Config{})
	for setting, want := range map[pb.ConfigSetting]string{
		pb.ConfigSetting_LOG_FILTER:            "SetDynamicConfig: LOG_FILTER (the RUST_LOG style filter of logging::level_filter::ActiveLevel) is not ported",
		pb.ConfigSetting_CREATE_MACHINES:       "SetDynamicConfig: CREATE_MACHINES: this process has no site-explorer create_machines setting",
		pb.ConfigSetting_SITE_EXPLORER_ENABLED: "SetDynamicConfig: SITE_EXPLORER_ENABLED: this process has no site-explorer enabled setting",
	} {
		_, err := bare.SetDynamicConfig(ctx, &pb.SetDynamicConfigRequest{Setting: setting, Value: "true"})
		wantStatus(t, err, codes.Unimplemented, want)
	}
}

func TestGetDesiredFirmwareVersions(t *testing.T) {
	shared := newTestServer(t)
	version := func(v string, isDefault bool) preingestion.FirmwareEntry {
		return preingestion.FirmwareEntry{Version: v, Default: isDefault}
	}
	cfg := shared.cfg
	cfg.Firmware = preingestion.NewFirmwareConfig("", []*preingestion.Firmware{{
		Vendor: explorermodel.BMCVendorDell,
		Model:  "FwDesired Test R750",
		Components: map[explorermodel.FirmwareComponentType]*preingestion.FirmwareComponent{
			// The first entry marked default wins; a component with no
			// default is left out.
			explorermodel.FirmwareBmc:  {KnownFirmware: []preingestion.FirmwareEntry{version("6.0", false), version("7.10", true), version("7.20", true)}},
			explorermodel.FirmwareUefi: {KnownFirmware: []preingestion.FirmwareEntry{version("1.13.2", true)}},
			explorermodel.FirmwareNic:  {KnownFirmware: []preingestion.FirmwareEntry{version("22.0", false)}},
		},
	}}, nil)
	s := New(shared.db, cfg)

	resp, err := s.GetDesiredFirmwareVersions(context.Background(), &pb.GetDesiredFirmwareVersionsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var found *pb.DesiredFirmwareVersionEntry
	for _, e := range resp.Entries {
		if e.Model == "FwDesired Test R750" {
			found = e
		}
	}
	if found == nil {
		t.Fatalf("no entry for the configured model in %v", resp.Entries)
	}
	if found.Vendor != explorermodel.BMCVendorDell.String() {
		t.Fatalf("vendor = %q", found.Vendor)
	}
	if want := map[string]string{"bmc": "7.10", "uefi": "1.13.2"}; !reflect.DeepEqual(found.ComponentVersions, want) {
		t.Fatalf("component versions = %v, want %v", found.ComponentVersions, want)
	}

	// No firmware config: the catalog is the database overrides alone.
	resp, err = shared.GetDesiredFirmwareVersions(context.Background(), &pb.GetDesiredFirmwareVersionsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range resp.Entries {
		if e.Model == "FwDesired Test R750" {
			t.Fatalf("the configured model is reported without a firmware config: %v", e)
		}
	}
}
