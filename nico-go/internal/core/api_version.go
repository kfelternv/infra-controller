package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/netip"
	"strings"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// Version and SetDynamicConfig: crates/api-core/src/handlers/api.rs.

// BuildInfo is what `carbide_version::v!` yields in Core: the build facts the
// Version RPC returns. RustVersion fills the `rust_version` field of the
// reply; a Go build puts its toolchain version there.
type BuildInfo struct {
	BuildVersion  string
	BuildDate     string
	GitSha        string
	RustVersion   string
	BuildUser     string
	BuildHostname string
}

// advertisedBuildCapabilities is advertised_build_capabilities (api.rs:27).
func advertisedBuildCapabilities() []pb.BuildCapability {
	return []pb.BuildCapability{
		pb.BuildCapability_BUILD_CAPABILITY_VPC_SLAAC,
		pb.BuildCapability_BUILD_CAPABILITY_REPLACE_SKU_COMPONENTS,
	}
}

// Version is handlers::api::version (api.rs:34).
//
// Not ported: `display_config = true`. Core answers it with its whole
// redacted runtime config converted to rpc::RuntimeConfig
// (`impl From<CarbideConfig> for rpc::RuntimeConfig`) and the resolved site
// fabric null routes; nico-go holds no CarbideConfig to convert.
func (s *Server) Version(ctx context.Context, req *pb.VersionRequest) (*pb.BuildInfo, error) {
	if req.GetDisplayConfig() {
		return nil, unimplemented("Version: display_config=true (the runtime config as rpc::RuntimeConfig) is not ported")
	}
	b := s.cfg.Build
	return &pb.BuildInfo{
		BuildVersion:  b.BuildVersion,
		BuildDate:     b.BuildDate,
		GitSha:        b.GitSha,
		RustVersion:   b.RustVersion,
		BuildUser:     b.BuildUser,
		BuildHostname: b.BuildHostname,
		Capabilities:  advertisedBuildCapabilities(),
	}, nil
}

// LogFilterSetting is Core's `dynamic_settings.log_filter`
// (logging::level_filter::ActiveLevel): Update replaces the RUST_LOG style
// filter until the expiry, and fails on a filter it cannot parse.
type LogFilterSetting interface {
	Update(filter string, until time.Time) error
}

// DynamicSettings is Core's `api.dynamic_settings`
// (crates/api-core/src/dynamic_settings.rs) with the two runtime-config
// switches set_dynamic_config reads. A nil field is a setting this process
// does not have: SetDynamicConfig answers Unimplemented for it.
type DynamicSettings struct {
	// CreateMachines is `create_machines`: whether site explorer creates
	// machines.
	CreateMachines *atomic.Bool
	// SiteExplorerEnabled is `site_explorer_enabled`.
	SiteExplorerEnabled *atomic.Bool
	// SetBmcProxy stores `bmc_proxy`; nil clears the override.
	SetBmcProxy func(*bmcexplorer.HostPortPair)
	// AllowChangingBmcProxy is `site_explorer.allow_changing_bmc_proxy`.
	AllowChangingBmcProxy *bool
	// TracingEnabled is `tracing_enabled`.
	TracingEnabled *atomic.Bool
	// AllowRuntimeTracingChanges is `tracing.allow_runtime_changes`.
	AllowRuntimeTracingChanges bool
	// LogFilter is `log_filter`.
	LogFilter LogFilterSetting
}

// SetDynamicSettings wires the settings SetDynamicConfig changes.
func (s *Server) SetDynamicSettings(d DynamicSettings) { s.dynamic.Store(&d) }

// maxSetInternalExpiry is MAX_SET_INTERNAL_EXPIRY: 60 hours.
const maxSetInternalExpiry = uint64(60 * time.Hour)

// parseRustBool is `str::parse::<bool>`; the error text is ParseBoolError's.
func parseRustBool(s string) (bool, error) {
	switch s {
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	return false, errors.New("provided string was not `true` or `false`")
}

// SetDynamicConfig is handlers::api::set_dynamic_config (api.rs:96).
func (s *Server) SetDynamicConfig(ctx context.Context, req *pb.SetDynamicConfigRequest) (*emptypb.Empty, error) {
	expStr := "1h"
	if req.Expiry != nil {
		expStr = *req.Expiry
	}
	expiry, err := durstrParse(expStr)
	if err != nil {
		return nil, invalidArg("invalid expiry string '%s'. %s", expStr, err)
	}
	if maxSetInternalExpiry < expiry {
		return nil, invalidArg("expiry exceeds max allowed of 60 hours")
	}
	expireAt := time.Now().UTC().Add(time.Duration(expiry))

	setting := req.GetSetting()
	if _, known := pb.ConfigSetting_name[int32(setting)]; !known {
		return nil, invalidArg("not a supported dynamic config setting: %d", int32(setting))
	}
	value := req.GetValue()
	if value == "" && setting != pb.ConfigSetting_BMC_PROXY {
		return nil, invalidArg("'value' cannot be empty")
	}

	settings := s.dynamic.Load()
	if settings == nil {
		settings = &DynamicSettings{}
	}
	switch setting {
	case pb.ConfigSetting_LOG_FILTER:
		if settings.LogFilter == nil {
			return nil, unimplemented("SetDynamicConfig: LOG_FILTER (the RUST_LOG style filter of logging::level_filter::ActiveLevel) is not ported")
		}
		if err := settings.LogFilter.Update(value, expireAt); err != nil {
			return nil, invalidArg("invalid log filter string '%s'. %s", value, err)
		}
		slog.Info("Log filter updated", "log_filter", value)
	case pb.ConfigSetting_CREATE_MACHINES:
		enabled, err := parseRustBool(value)
		if err != nil {
			return nil, invalidArg("invalid create_machines string '%s'. %s", value, err)
		}
		if settings.CreateMachines == nil {
			return nil, unimplemented("SetDynamicConfig: CREATE_MACHINES: this process has no site-explorer create_machines setting")
		}
		settings.CreateMachines.Store(enabled)
		slog.Info("site-explorer create_machines setting updated", "create_machines", enabled)
	case pb.ConfigSetting_SITE_EXPLORER_ENABLED:
		enabled, err := parseRustBool(value)
		if err != nil {
			return nil, invalidArg("invalid site_explorer_enabled string '%s'. %s", value, err)
		}
		if settings.SiteExplorerEnabled == nil {
			return nil, unimplemented("SetDynamicConfig: SITE_EXPLORER_ENABLED: this process has no site-explorer enabled setting")
		}
		settings.SiteExplorerEnabled.Store(enabled)
		slog.Info("site-explorer enabled setting updated", "site_explorer_enabled", enabled)
	case pb.ConfigSetting_BMC_PROXY:
		if settings.AllowChangingBmcProxy == nil || !*settings.AllowChangingBmcProxy {
			return nil, permissionDenied("site-explorer.bmc_proxy is not allowed to be changed on this server")
		}
		var pair *bmcexplorer.HostPortPair
		if value != "" {
			if pair, err = parseHostPortPair(value); err != nil {
				return nil, invalidArg("invalid bmc_proxy string '%s': %s", value, err)
			}
		}
		if settings.SetBmcProxy == nil {
			return nil, unimplemented("SetDynamicConfig: BMC_PROXY: this process has no bmc_proxy setting")
		}
		settings.SetBmcProxy(pair)
		slog.Info("BMC proxy setting updated", "bmc_proxy", value)
	case pb.ConfigSetting_TRACING_ENABLED:
		if !settings.AllowRuntimeTracingChanges {
			return nil, permissionDenied("this server does not allow runtime changes to tracing configuration")
		}
		enable, err := parseRustBool(value)
		if err != nil {
			return nil, invalidArg("expected bool for TracingEnabled, got %s", value)
		}
		if settings.TracingEnabled == nil {
			return nil, unimplemented("SetDynamicConfig: TRACING_ENABLED: this process has no tracing setting")
		}
		settings.TracingEnabled.Store(enable)
	}
	return &emptypb.Empty{}, nil
}

// --- carbide_utils::HostPortPair --------------------------------------------

// parseRustU16 is `str::parse::<u16>`: decimal digits with an optional '+'.
func parseRustU16(s string) (uint16, bool) {
	s = strings.TrimPrefix(s, "+")
	if s == "" {
		return 0, false
	}
	var v uint32
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
		if v = v*10 + uint32(s[i]-'0'); v > 0xffff {
			return 0, false
		}
	}
	return uint16(v), true
}

// parseHostPortPair is `HostPortPair::from_str`
// (crates/utils/src/host_port_pair.rs:83) with HostPortParseError's texts.
// bmcexplorer.ParseHostPortPair accepts the same grammar but words its
// errors differently, and this error goes into the gRPC status.
func parseHostPortPair(s string) (*bmcexplorer.HostPortPair, error) {
	var (
		errInvalidString = errors.New("invalid string")
		invalidPort      = func(p string) error { return fmt.Errorf("invalid port: %s", p) }
	)
	if strings.Contains(s, "://") {
		return nil, errors.New("is a URI, only host:port strings are supported")
	}
	if rest, ok := strings.CutPrefix(s, "["); ok {
		host, after, ok := strings.Cut(rest, "]")
		if !ok || host == "" {
			return nil, errInvalidString
		}
		if after == "" {
			return bmcexplorer.HostOnly(host), nil
		}
		p, ok := strings.CutPrefix(after, ":")
		if !ok {
			return nil, errInvalidString
		}
		port, ok := parseRustU16(p)
		if !ok {
			return nil, invalidPort(p)
		}
		return bmcexplorer.HostAndPort(host, port), nil
	}
	// `s.parse::<Ipv6Addr>()`: no zone, no brackets.
	if a, err := netip.ParseAddr(s); err == nil && a.Is6() && a.Zone() == "" {
		return bmcexplorer.HostOnly(s), nil
	}
	switch parts := strings.Split(s, ":"); len(parts) {
	case 2:
		port, ok := parseRustU16(parts[1])
		if !ok {
			return nil, invalidPort(parts[1])
		}
		if parts[0] == "" {
			return bmcexplorer.PortOnly(port), nil
		}
		return bmcexplorer.HostAndPort(parts[0], port), nil
	case 1:
		if parts[0] == "" {
			return nil, errors.New("empty string")
		}
		return bmcexplorer.HostOnly(parts[0]), nil
	}
	return nil, errInvalidString
}

// --- duration_str 0.21.0 `parse` ---------------------------------------------

// durstrParse is duration_str::parse (parser.rs:68, default features): a
// number with an optional unit, followed by more terms joined by '+' or '*'
// (a bare following term adds). It returns nanoseconds.
//
// The accepted inputs and their values follow the crate. Its arithmetic
// errors ("overflow error", "not support '+' with '*' calculate", an
// out-of-range number in a later term) have the crate's text. A grammar
// error does not: the crate prints winnow's rendering of the input with a
// caret, and this port prints one line.
func durstrParse(input string) (uint64, error) {
	if input == "" {
		return 0, errors.New("Empty input")
	}
	p := &durstrParser{s: input}

	// parse_expr_time
	p.space()
	digits, ok := p.digits()
	if !ok {
		return 0, p.syntax("a number")
	}
	p.space()
	unit, err := p.optUnit()
	if err != nil {
		return 0, err
	}
	p.space()
	unitTime, err := durstrDuration(unit, digits)
	if err != nil {
		return 0, fmt.Errorf("%s at offset 0 of %q", err, input)
	}

	// cond_time
	type term struct {
		val  string
		star bool
		unit uint64
	}
	var terms []term
	for {
		start := p.pos
		p.space()
		star, ok, err := p.optCond()
		if err != nil {
			return 0, err
		}
		if !ok {
			p.pos = start
			break
		}
		p.space()
		val, ok := p.digits()
		if !ok {
			p.pos = start
			break
		}
		p.space()
		u, err := p.optUnit()
		if err != nil {
			return 0, err
		}
		p.space()
		terms = append(terms, term{val, star, u})
	}
	if p.pos != len(p.s) {
		return 0, p.syntax("the end of the input")
	}

	oneSecond := new(big.Rat).SetUint64(durstrSecond)
	toU64 := func(r *big.Rat) (uint64, error) {
		// Decimal::to_u64 truncates.
		q := new(big.Int).Quo(r.Num(), r.Denom())
		if q.Sign() < 0 || !q.IsUint64() {
			return 0, errors.New("overflow error")
		}
		return q.Uint64(), nil
	}
	// Calc for Vec<(&str, CondUnit, TimeUnit)> (lib.rs:372).
	initStar, initDuration := true, durstrSecond
	for i, t := range terms {
		if i == 0 {
			initStar = t.star
			if initStar {
				initDuration = durstrSecond
			} else {
				initDuration = 0
			}
		} else if initStar != t.star {
			sym := func(star bool) string {
				if star {
					return "*"
				}
				return "+"
			}
			return 0, fmt.Errorf("not support '%s' with '%s' calculate", sym(initStar), sym(t.star))
		}
		d, err := durstrDuration(t.unit, t.val)
		if err != nil {
			return 0, err
		}
		if initStar {
			r := new(big.Rat).SetUint64(d)
			r.Quo(r, oneSecond)
			r.Mul(r, new(big.Rat).SetUint64(initDuration))
			if initDuration, err = toU64(r); err != nil {
				return 0, err
			}
		} else {
			sum := initDuration + d
			if sum < initDuration {
				return 0, errors.New("overflow error")
			}
			initDuration = sum
		}
	}
	// CondUnit::calc (lib.rs:350).
	if !initStar {
		sum := unitTime + initDuration
		if sum < unitTime {
			return 0, errors.New("overflow error")
		}
		return sum, nil
	}
	x := new(big.Rat).SetUint64(unitTime)
	x.Quo(x, oneSecond)
	y := new(big.Rat).SetUint64(initDuration)
	y.Quo(y, oneSecond)
	x.Mul(x, y)
	x.Mul(x, oneSecond)
	return toU64(x)
}

const durstrSecond = uint64(time.Second)

// durstrUnits is `FromStr for TimeUnit` (unit.rs:86), in nanoseconds.
var durstrUnits = func() map[string]uint64 {
	const day = 24 * uint64(time.Hour)
	m := map[string]uint64{}
	add := func(ns uint64, names ...string) {
		for _, n := range names {
			m[n] = ns
		}
	}
	add(365*day, "y", "year", "years")
	add(30*day, "mon", "month", "months")
	add(7*day, "w", "week", "weeks")
	add(day, "d", "day", "days")
	add(uint64(time.Hour), "h", "hr", "hour", "hours")
	add(uint64(time.Minute), "m", "min", "minute", "minutes")
	add(durstrSecond, "s", "sec", "second", "seconds")
	add(uint64(time.Millisecond), "ms", "msec", "millisecond", "milliseconds")
	add(uint64(time.Microsecond), "µs", "µsec", "µsecond", "us", "usec", "usecond", "microsecond", "microseconds")
	add(1, "ns", "nsec", "nanosecond", "nanoseconds")
	return m
}()

// durstrDuration is TimeUnit::duration (unit.rs:60).
func durstrDuration(unit uint64, digits string) (uint64, error) {
	var v uint64
	for i := 0; i < len(digits); i++ {
		d := uint64(digits[i] - '0')
		if v > (^uint64(0)-d)/10 {
			// ParseIntError for u64.
			return 0, errors.New("number too large to fit in target type")
		}
		v = v*10 + d
	}
	if unit != 0 && v > ^uint64(0)/unit {
		return 0, errors.New("overflow error")
	}
	return v * unit, nil
}

type durstrParser struct {
	s   string
	pos int
}

func (p *durstrParser) syntax(expected string) error {
	return fmt.Errorf("expected %s at offset %d of %q", expected, p.pos, p.s)
}

// space is winnow's multispace0.
func (p *durstrParser) space() {
	for p.pos < len(p.s) && strings.IndexByte(" \t\r\n", p.s[p.pos]) >= 0 {
		p.pos++
	}
}

// digits is winnow's digit1.
func (p *durstrParser) digits() (string, bool) {
	start := p.pos
	for p.pos < len(p.s) && p.s[p.pos] >= '0' && p.s[p.pos] <= '9' {
		p.pos++
	}
	return p.s[start:p.pos], p.pos > start
}

// unit is unit_abbr1 (unit.rs:136): one or more ASCII letters or 'µ',
// matched without regard to ASCII case. It consumes nothing on a mismatch.
func (p *durstrParser) unit() (uint64, bool) {
	end := p.pos
	for end < len(p.s) {
		c := p.s[end]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' {
			end++
		} else if strings.HasPrefix(p.s[end:], "µ") {
			end += len("µ")
		} else {
			break
		}
	}
	if end == p.pos {
		return 0, false
	}
	// to_ascii_lowercase leaves 'µ' alone, as strings.ToLower does.
	ns, ok := durstrUnits[strings.ToLower(p.s[p.pos:end])]
	if !ok {
		return 0, false
	}
	p.pos = end
	return ns, true
}

// optUnit is opt_unit_abbr (unit.rs:155): a unit, or seconds when the input
// ends or a '+' or '*' follows. Anything else is a hard error.
func (p *durstrParser) optUnit() (uint64, error) {
	if ns, ok := p.unit(); ok {
		return ns, nil
	}
	p.space()
	if p.pos == len(p.s) || p.s[p.pos] == '+' || p.s[p.pos] == '*' {
		return durstrSecond, nil
	}
	return 0, p.syntax("one of [y, mon, w, d, h, m, s, ms, µs, us, ns]")
}

// optCond is opt_cond_unit (parser.rs:19). ok false is the soft failure
// that ends cond_time's repeat.
func (p *durstrParser) optCond() (star, ok bool, err error) {
	if p.pos < len(p.s) && (p.s[p.pos] == '+' || p.s[p.pos] == '*') {
		star = p.s[p.pos] == '*'
		p.pos++
		return star, true, nil
	}
	p.space()
	if p.pos == len(p.s) {
		// Plus; the missing number then ends the repeat.
		return false, true, nil
	}
	// cut_err(peek((digit1, multispace0, opt_unit_abbr)))
	peek := *p
	if _, ok := peek.digits(); !ok {
		return false, false, p.syntax("one of [+, *]")
	}
	peek.space()
	if _, err := peek.optUnit(); err != nil {
		return false, false, err
	}
	return false, true, nil
}
