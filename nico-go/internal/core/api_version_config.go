package core

import (
	"context"
	"fmt"
	"math/big"
	"net/netip"
	"sort"
	"strings"
	"time"

	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// Version with `display_config = true`: handlers::api::version
// (crates/api-core/src/handlers/api.rs:34) with
// `impl From<CarbideConfig> for rpc::forge::RuntimeConfig`
// (crates/api-core/src/cfg/file.rs:5197).

// RuntimeConfigSource is the part of Core's CarbideConfig that the
// RuntimeConfig conversion reads and that Config does not already hold. The
// conversion takes the rest from Config: Asn, DhcpServers, EnableRouteServers,
// DenyPrefixes, SiteFabricPrefixes, VpcIsolationOpen, AstraEnabled and
// DpuNetworkMonitorPingerType from DpuNetwork; AttestationEnabled,
// BomValidationEnabled and NvlinkEnabled from Discovery; MaxFindByIDs from
// MachineValidation; SvpcEnabled from Scout; EwethersEnabled.
//
// A nil Config.Runtime means the process did not hand its config over:
// Version then answers Unimplemented for display_config rather than report
// values it does not know.
type RuntimeConfigSource struct {
	// Listen is `listen` as `SocketAddr::to_string` prints it.
	Listen string
	// MetricsEndpoint is `metrics_endpoint`; nil reports "NA".
	MetricsEndpoint *string
	// DatabaseURL is `database_url`. It is redacted before it is returned.
	DatabaseURL string
	// MaxDatabaseConnections is `max_database_connections`.
	MaxDatabaseConnections uint32
	// IBEnabled is `ib_config.enabled`; false without an ib_config.
	IBEnabled bool
	// RouteServers is `route_servers`.
	RouteServers []netip.Addr
	// SiteFabricNullRoutes is `site_fabric_null_routes`; nil is unset.
	SiteFabricNullRoutes *[]netip.Prefix
	// MaxSitePrefixesPerTenant is `max_site_prefixes_per_tenant`.
	MaxSitePrefixesPerTenant uint32
	// Networks is the keys of `networks`.
	Networks []string
	// DpuIpmiToolImpl is `dpu_ipmi_tool_impl`; nil reports "Not Set".
	DpuIpmiToolImpl *string
	// DpuIpmiRebootAttempts is `dpu_ipmi_reboot_attempts`.
	DpuIpmiRebootAttempts *uint32
	// InitialDomainName is `initial_domain_name`.
	InitialDomainName *string
	// Sitename is `sitename`.
	Sitename *string
	// InitialDpuAgentUpgradePolicy is `initial_dpu_agent_upgrade_policy` as
	// AgentUpgradePolicyChoice prints it: "Off", "UpOnly" or "UpDown". Empty
	// is unset, which reports "Off".
	InitialDpuAgentUpgradePolicy string

	// MaxConcurrentMachineUpdatesAbsolute and Percent are
	// `machine_updater.max_concurrent_machine_updates_absolute` and
	// `_percent`.
	MaxConcurrentMachineUpdatesAbsolute *int32
	MaxConcurrentMachineUpdatesPercent  *int32
	// MachineUpdateRunInterval is `machine_update_run_interval`, in seconds.
	// nil is DEFAULT_MACHINE_UPDATE_RUN_INTERVAL_SECS in the update policy.
	MachineUpdateRunInterval *uint64

	// FirmwareAutoupdate, HostEnableAutoupdate, HostDisableAutoupdate and
	// RequiresManualUpgrade are `firmware_global.autoupdate`,
	// `.host_enable_autoupdate`, `.host_disable_autoupdate` and
	// `.requires_manual_upgrade`.
	FirmwareAutoupdate    bool
	HostEnableAutoupdate  []string
	HostDisableAutoupdate []string
	RequiresManualUpgrade bool

	// MachineValidationEnabled is `machine_validation_config.enabled`.
	MachineValidationEnabled bool
	// RackValidationEnabled is `rack_validation_config.enabled`.
	RackValidationEnabled bool
	// The `bom_validation` settings besides `enabled`.
	BomValidationIgnoreUnassignedMachines           bool
	BomValidationAllowAllocationOnValidationFailure bool
	BomValidationAutoGenerateMissingSku             bool
	BomValidationAutoGenerateMissingSkuInterval     time.Duration

	// The `dpu_config` settings.
	DpuNicFirmwareUpdateVersions      []string
	DpuSecureBootEnabled              bool
	RestartOvsOnUseAdminNetworkChange bool

	// The `ewethers_config` settings besides the three enable switches.
	MqttEndpoint   string
	MqttBrokerPort uint16
	MqttHbInterval time.Duration
	DpaSubnetIP    netip.Addr
	DpaSubnetMask  int32

	// DpfEnabled is `dpf.enabled`.
	DpfEnabled bool
	// CompileTimeHelmVersion and CompileTimeDockerVersion are Core's
	// build-time CARBIDE_BUILD_HELM_VERSION and CARBIDE_BUILD_GIT_TAG; empty
	// when the build did not set them.
	CompileTimeHelmVersion   string
	CompileTimeDockerVersion string

	// The `database_pool_*` timeouts.
	DatabasePoolAcquireTimeout time.Duration
	DatabasePoolIdleTimeout    time.Duration
	DatabasePoolMaxLifetime    time.Duration
}

// DefaultRuntimeConfigSource is the values a CarbideConfig takes for these
// settings when its file leaves them out (the serde defaults in
// crates/api-core/src/cfg/file.rs, machine-controller's config and
// dpa-manager's config). `database_url` has no default.
func DefaultRuntimeConfigSource() RuntimeConfigSource {
	return RuntimeConfigSource{
		Listen:                   "[::]:1079", // default_listen
		MaxDatabaseConnections:   1000,        // default_max_database_connections
		MaxSitePrefixesPerTenant: 8,           // default_max_site_prefixes_per_tenant
		// BomValidationConfig::default_bom_validation_interval
		BomValidationAutoGenerateMissingSkuInterval: 300 * time.Second,
		MqttEndpoint:               "mqtt.forge",                         // default_mqtt_endpoint
		MqttBrokerPort:             1884,                                 // default_mqtt_broker_port
		MqttHbInterval:             2 * time.Minute,                      // SvpcConfig::default_hb_interval
		DpaSubnetIP:                netip.AddrFrom4([4]byte{0, 0, 0, 0}), // EwEthersConfig::default_subnet_ip
		DpaSubnetMask:              11,                                   // EwEthersConfig::default_subnet_mask
		DpfEnabled:                 true,                                 // DpfConfig.enabled: default_to_true
		DatabasePoolAcquireTimeout: 30 * time.Second,                     // default_database_pool_acquire_timeout
		DatabasePoolIdleTimeout:    10 * time.Minute,                     // default_database_pool_idle_timeout
		DatabasePoolMaxLifetime:    30 * time.Minute,                     // default_database_pool_max_lifetime
	}
}

// rtcDefaultMachineUpdateRunIntervalSecs is
// DEFAULT_MACHINE_UPDATE_RUN_INTERVAL_SECS (file.rs:5056).
const rtcDefaultMachineUpdateRunIntervalSecs uint64 = 300

// rtcRedactDatabaseURL is the database_url step of CarbideConfig::redacted
// (file.rs:3854): everything before the first '@' becomes
// "postgres://redacted".
func rtcRedactDatabaseURL(url string) string {
	if i := strings.IndexByte(url, '@'); i >= 0 {
		return "postgres://redacted" + url[i:]
	}
	return url
}

// rtcTimeDeltaDisplay is chrono's `Display for TimeDelta`: ISO 8601 seconds.
func rtcTimeDeltaDisplay(d time.Duration) string {
	sign := ""
	if d < 0 {
		sign, d = "-", -d
	}
	if d == 0 {
		return sign + "P0D"
	}
	out := fmt.Sprintf("%sPT%d", sign, int64(d/time.Second))
	if nanos := int64(d % time.Second); nanos > 0 {
		out += "." + strings.TrimRight(fmt.Sprintf("%09d", nanos), "0")
	}
	return out + "S"
}

// rtcMillis is `duration.as_millis().try_into().unwrap_or_default()`.
func rtcMillis(d time.Duration) uint64 {
	if d < 0 {
		return 0
	}
	return uint64(d / time.Millisecond)
}

func rtcStrings[T fmt.Stringer](in []T) []string {
	var out []string
	for _, v := range in {
		out = append(out, v.String())
	}
	return out
}

// rtcRetainedOperatorPrefixesSQL is the query
// db::site_prefix::find_retained_operator_prefixes builds without a site
// prefix id (crates/api-db/src/site_prefix.rs:726), the body of
// find_operator_managed_prefixes_with_retained_vpc_prefixes (:707). The binds
// are SitePrefixAuthority::OperatorManaged, SitePrefixLifecycleState::Ready,
// ::Deleting, ::Ready, ::Ready.
const rtcRetainedOperatorPrefixesSQL = `
        -- Keep routing coverage through soft deletion; either kind of child can
        -- still supply tenant routes until its owning row is physically deleted.
        SELECT site_prefix.prefix
        FROM site_prefixes AS site_prefix
        WHERE site_prefix.authority = $1 AND site_prefix.lifecycle_state IN ($2, $3)
        AND (
              EXISTS (
                  SELECT 1
                  FROM network_vpc_prefixes AS vpc_prefix
                  -- Exact lineage takes precedence over geometric containment.
                  WHERE vpc_prefix.site_prefix_id = site_prefix.id
                     OR (
                         -- Legacy rows lack lineage, so retain every containing
                         -- operator root without guessing between nested roots.
                         vpc_prefix.site_prefix_id IS NULL
                         AND site_prefix.prefix >>= vpc_prefix.prefix
                     )
              )
              OR EXISTS (
                  -- Direct tenant segments have no VpcPrefix parent. Keep their
                  -- coverage while draining, but exclude infrastructure segments.
                  SELECT 1
                  FROM network_prefixes AS network_prefix
                  JOIN network_segments AS network_segment
                    ON network_segment.id = network_prefix.segment_id
                  WHERE network_prefix.vpc_prefix_id IS NULL
                    AND network_segment.vpc_id IS NOT NULL
                    AND site_prefix.prefix >>= network_prefix.prefix
                    -- Ready operator coverage can replace a retired root for a
                    -- direct prefix, which has no exact parent to preserve.
                    AND (site_prefix.lifecycle_state = $4
                        OR NOT EXISTS (
                            SELECT 1 FROM site_prefixes AS ready_root
                            WHERE ready_root.authority = site_prefix.authority
                              AND ready_root.lifecycle_state = $5
                              AND ready_root.prefix >>= network_prefix.prefix
                        )
                    )
              )
          )
        ORDER BY site_prefix.prefix
        `

func (s *Server) rtcRetainedOperatorPrefixes(ctx context.Context) ([]netip.Prefix, error) {
	rows, err := s.db.QueryContext(ctx, rtcRetainedOperatorPrefixesSQL,
		"operator_managed", "ready", "deleting", "ready", "ready")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []netip.Prefix
	for rows.Next() {
		// A cidr column arrives as text through database/sql.
		var text string
		if err := rows.Scan(&text); err != nil {
			return nil, err
		}
		p, err := netip.ParsePrefix(text)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// rtcAggregate is ipnet 2.12 `IpNet::aggregate`: the prefixes of each address
// family become address intervals, overlapping and adjacent intervals merge,
// and every merged interval is written back as the fewest prefixes. IPv4
// comes first.
func rtcAggregate(prefixes []netip.Prefix) []netip.Prefix {
	type interval struct{ start, end *big.Int } // [start, end)
	var out []netip.Prefix
	for _, bits := range []int{32, 128} {
		var intervals []interval
		for _, p := range prefixes {
			if p.Addr().BitLen() != bits {
				continue
			}
			start := new(big.Int).SetBytes(p.Masked().Addr().AsSlice())
			size := new(big.Int).Lsh(big.NewInt(1), uint(bits-p.Bits()))
			intervals = append(intervals, interval{start, new(big.Int).Add(start, size)})
		}
		sort.Slice(intervals, func(a, b int) bool {
			if c := intervals[a].start.Cmp(intervals[b].start); c != 0 {
				return c < 0
			}
			return intervals[a].end.Cmp(intervals[b].end) < 0
		})
		var merged []interval
		for _, iv := range intervals {
			if n := len(merged); n > 0 && iv.start.Cmp(merged[n-1].end) <= 0 {
				if iv.end.Cmp(merged[n-1].end) > 0 {
					merged[n-1].end = iv.end
				}
				continue
			}
			merged = append(merged, iv)
		}
		for _, iv := range merged {
			start := new(big.Int).Set(iv.start)
			for start.Cmp(iv.end) < 0 {
				// The largest block that is aligned at start and fits.
				blockBits := bits
				if start.Sign() != 0 {
					blockBits = int(start.TrailingZeroBits())
				}
				remaining := new(big.Int).Sub(iv.end, start)
				if fit := remaining.BitLen() - 1; fit < blockBits {
					blockBits = fit
				}
				raw := make([]byte, bits/8)
				start.FillBytes(raw)
				addr, _ := netip.AddrFromSlice(raw)
				out = append(out, netip.PrefixFrom(addr, bits-blockBits))
				start.Add(start, new(big.Int).Lsh(big.NewInt(1), uint(blockBits)))
			}
		}
	}
	return out
}

// rtcResolvedSiteFabricNullRoutes is
// CarbideConfig::resolved_site_fabric_null_routes (file.rs:1536) with no
// tenant roots, as Version calls it: a configured `site_fabric_null_routes`
// is used as written, on network addresses; otherwise the site fabric
// prefixes and the retained operator roots are aggregated. The result is
// sorted by its text and deduplicated.
func rtcResolvedSiteFabricNullRoutes(configured *[]netip.Prefix, siteFabricPrefixes, retainedOperatorRoots []netip.Prefix) []string {
	var prefixes []netip.Prefix
	if configured != nil {
		for _, p := range *configured {
			prefixes = append(prefixes, p.Masked())
		}
	} else {
		all := append(append([]netip.Prefix{}, siteFabricPrefixes...), retainedOperatorRoots...)
		prefixes = rtcAggregate(all)
	}
	texts := rtcStrings(prefixes)
	sort.Strings(texts)
	out := []string{}
	for i, t := range texts {
		if i == 0 || t != texts[i-1] {
			out = append(out, t)
		}
	}
	return out
}

// runtimeConfig is the `display_config` branch of handlers::api::version
// (api.rs:41): the redacted config as rpc::RuntimeConfig, with
// site_fabric_null_routes replaced by the resolved routes.
func (s *Server) runtimeConfig(ctx context.Context) (*pb.RuntimeConfig, error) {
	rt := s.cfg.Runtime
	if rt == nil {
		return nil, unimplemented("Version: display_config=true: this process did not provide its runtime config (core.Config.Runtime)")
	}
	var retained []netip.Prefix
	if rt.SiteFabricNullRoutes == nil {
		var err error
		if retained, err = s.rtcRetainedOperatorPrefixes(ctx); err != nil {
			return nil, dbErr(err)
		}
	}
	out := rtcRuntimeConfigToProto(&s.cfg, rt)
	out.SiteFabricNullRoutes = &pb.StringList{
		Items: rtcResolvedSiteFabricNullRoutes(rt.SiteFabricNullRoutes, s.cfg.DpuNetwork.SiteFabricPrefixes, retained),
	}
	return out, nil
}

// rtcRuntimeConfigToProto is `impl From<CarbideConfig> for
// rpc::forge::RuntimeConfig` (file.rs:5197) on the redacted config. The
// caller replaces site_fabric_null_routes, as Version does.
func rtcRuntimeConfigToProto(cfg *Config, rt *RuntimeConfigSource) *pb.RuntimeConfig {
	policy := &pb.MachineUpdatePolicy{
		// machine_update_run_interval_secs()
		EffectiveRunIntervalSeconds:  rtcDefaultMachineUpdateRunIntervalSecs,
		RequiresManualUpgrade:        rt.RequiresManualUpgrade,
		MaxConcurrentUpdatesAbsolute: rt.MaxConcurrentMachineUpdatesAbsolute,
		MaxConcurrentUpdatesPercent:  rt.MaxConcurrentMachineUpdatesPercent,
	}
	if rt.MachineUpdateRunInterval != nil {
		policy.EffectiveRunIntervalSeconds = *rt.MachineUpdateRunInterval
	}

	metricsEndpoint := "NA"
	if rt.MetricsEndpoint != nil {
		metricsEndpoint = *rt.MetricsEndpoint
	}
	vpcIsolationBehavior := "MutualIsolation"
	if cfg.DpuNetwork.VpcIsolationOpen {
		vpcIsolationBehavior = "Open"
	}
	// Core collects the keys of a HashMap; they are sorted here.
	networks := append([]string(nil), rt.Networks...)
	sort.Strings(networks)
	dpuIpmiToolImpl := "Not Set"
	if rt.DpuIpmiToolImpl != nil {
		dpuIpmiToolImpl = *rt.DpuIpmiToolImpl
	}
	var dpuIpmiRebootAttempt uint32
	if rt.DpuIpmiRebootAttempts != nil {
		dpuIpmiRebootAttempt = *rt.DpuIpmiRebootAttempts
	}
	upgradePolicy := rt.InitialDpuAgentUpgradePolicy
	if upgradePolicy == "" {
		upgradePolicy = "Off"
	}
	var maxConcurrentMachineUpdates int32
	if rt.MaxConcurrentMachineUpdatesAbsolute != nil {
		maxConcurrentMachineUpdates = *rt.MaxConcurrentMachineUpdatesAbsolute
	}
	var machineUpdateRuntimeInterval uint64
	if rt.MachineUpdateRunInterval != nil {
		machineUpdateRuntimeInterval = *rt.MachineUpdateRunInterval
	}
	// effective_site_fabric_null_routes(): the configured routes, else the
	// site fabric prefixes.
	nullRoutes := cfg.DpuNetwork.SiteFabricPrefixes
	if rt.SiteFabricNullRoutes != nil {
		nullRoutes = *rt.SiteFabricNullRoutes
	}
	nvlink := cfg.Discovery.NvlinkEnabled

	return &pb.RuntimeConfig{
		Listen:                       rt.Listen,
		MetricsEndpoint:              metricsEndpoint,
		DatabaseUrl:                  rtcRedactDatabaseURL(rt.DatabaseURL),
		MaxDatabaseConnections:       rt.MaxDatabaseConnections,
		EnableIpFabric:               rt.IBEnabled,
		Asn:                          cfg.DpuNetwork.Asn,
		DhcpServers:                  rtcStrings(cfg.DpuNetwork.DhcpServers),
		RouteServers:                 rtcStrings(rt.RouteServers),
		EnableRouteServers:           cfg.DpuNetwork.EnableRouteServers,
		DenyPrefixes:                 rtcStrings(cfg.DpuNetwork.DenyPrefixes),
		SiteFabricPrefixes:           rtcStrings(cfg.DpuNetwork.SiteFabricPrefixes),
		SiteFabricNullRoutes:         &pb.StringList{Items: rtcStrings(nullRoutes)},
		MaxSitePrefixesPerTenant:     rt.MaxSitePrefixesPerTenant,
		VpcIsolationBehavior:         vpcIsolationBehavior,
		Networks:                     networks,
		DpuIpmiToolImpl:              dpuIpmiToolImpl,
		DpuIpmiRebootAttempt:         dpuIpmiRebootAttempt,
		InitialDomainName:            rt.InitialDomainName,
		Sitename:                     rt.Sitename,
		InitialDpuAgentUpgradePolicy: upgradePolicy,
		// dpu_nic_firmware_update_version: HashMap::default()
		// DpuConfig::default(), whatever the configured dpu_config says.
		DpuNicFirmwareInitialUpdateEnabled:              false,
		DpuNicFirmwareReprovisionUpdateEnabled:          true,
		MaxConcurrentMachineUpdates:                     maxConcurrentMachineUpdates,
		MachineUpdateRuntimeInterval:                    machineUpdateRuntimeInterval,
		NvueEnabled:                                     true,
		AttestationEnabled:                              cfg.Discovery.AttestationEnabled,
		AutoHostFirmwareUpdate:                          rt.FirmwareAutoupdate,
		HostEnableAutoupdate:                            append([]string(nil), rt.HostEnableAutoupdate...),
		HostDisableAutoupdate:                           append([]string(nil), rt.HostDisableAutoupdate...),
		MaxFindByIds:                                    uint32(cfg.MachineValidation.mvMaxFindByIDs()),
		DpuNetworkPingerType:                            cfg.DpuNetwork.DpuNetworkMonitorPingerType,
		MachineValidationEnabled:                        rt.MachineValidationEnabled,
		RackValidationEnabled:                           rt.RackValidationEnabled,
		BomValidationEnabled:                            cfg.Discovery.BomValidationEnabled,
		BomValidationIgnoreUnassignedMachines:           rt.BomValidationIgnoreUnassignedMachines,
		BomValidationAllowAllocationOnValidationFailure: rt.BomValidationAllowAllocationOnValidationFailure,
		DpuNicFirmwareUpdateVersions:                    append([]string(nil), rt.DpuNicFirmwareUpdateVersions...),
		EwethersEnabled:                                 cfg.EwethersEnabled,
		SvpcEnabled:                                     cfg.Scout.SvpcEnabled,
		AstraEnabled:                                    cfg.DpuNetwork.AstraEnabled,
		MqttEndpoint:                                    rt.MqttEndpoint,
		MqttBrokerPort:                                  int32(rt.MqttBrokerPort),
		MqttHbInterval:                                  rtcTimeDeltaDisplay(rt.MqttHbInterval),
		BomValidationAutoGenerateMissingSku:             rt.BomValidationAutoGenerateMissingSku,
		BomValidationAutoGenerateMissingSkuInterval:     uint64(rt.BomValidationAutoGenerateMissingSkuInterval / time.Second),
		DpuSecureBootEnabled:                            rt.DpuSecureBootEnabled,
		DpaSubnetIp:                                     rt.DpaSubnetIP.String(),
		DpaSubnetMask:                                   rt.DpaSubnetMask,
		DpfEnabled:                                      rt.DpfEnabled,
		CompileTimeHelmVersion:                          rt.CompileTimeHelmVersion,
		CompileTimeDockerVersion:                        rt.CompileTimeDockerVersion,
		RestartOvsOnUseAdminNetworkChange:               rt.RestartOvsOnUseAdminNetworkChange,
		DatabasePoolAcquireTimeoutMs:                    rtcMillis(rt.DatabasePoolAcquireTimeout),
		DatabasePoolIdleTimeoutMs:                       rtcMillis(rt.DatabasePoolIdleTimeout),
		DatabasePoolMaxLifetimeMs:                       rtcMillis(rt.DatabasePoolMaxLifetime),
		NvlinkPartitioningEnabled:                       &nvlink,
		MachineUpdatePolicy:                             policy,
	}
}
