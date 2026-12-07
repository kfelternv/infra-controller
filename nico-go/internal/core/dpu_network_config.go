package core

import "net/netip"

// DpuNetworkConfig is the part of Core's runtime config GetManagedHostNetworkConfig and RecordDpuNetworkStatus read.
//
// Not configurable here, and therefore always Core's "unset":
// `network_security_group.policy_overrides`, `bgp_leaf_session_password`,
// `host_health` and the DPF deployment list.
type DpuNetworkConfig struct {
	// Fnn is `[fnn]`; nil is Core's `None`. See dpu_network_fnn.go for what
	// of it is ported.
	Fnn *FnnConfig
	// SiteFabricNullRoutesSet is true when `site_fabric_null_routes` is set.
	// The FNN null routes of such a site are not ported and answer
	// Unimplemented.
	SiteFabricNullRoutesSet bool

	// BuildVersion is carbide_version::v!(build_version): Core's own build
	// version, compared with the DPU agent's by the agent upgrade policy.
	BuildVersion string

	// AstraEnabled is `ewethers_config.astra_enabled`. Together with
	// Config.EwethersEnabled it turns on the Astra paths, which are not
	// ported and answer Unimplemented.
	AstraEnabled bool

	// Asn is `asn` (EthVirtData.asn): the ASN sent to DPUs outside FNN.
	Asn uint32
	// DhcpServers is `dhcp_servers` (IPv4 only in Core).
	DhcpServers []netip.Addr
	// DenyPrefixes is `deny_prefixes`.
	DenyPrefixes []netip.Prefix
	// SiteFabricPrefixes is `site_fabric_prefixes`.
	SiteFabricPrefixes []netip.Prefix
	// EnableRouteServers is `enable_route_servers`: send the rows of the
	// route_servers table.
	EnableRouteServers bool
	// Dhcpv6ServerPreference is `dhcpv6_server_preference`.
	Dhcpv6ServerPreference *uint8
	// NicoPxeServiceURL is `nico_pxe_service_url`.
	NicoPxeServiceURL *string
	// AnycastSitePrefixes is `anycast_site_prefixes` (IPv4 only in Core).
	AnycastSitePrefixes []netip.Prefix
	// CommonTenantHostAsn is `common_tenant_host_asn`.
	CommonTenantHostAsn *uint32
	// DatacenterAsn is `datacenter_asn`; nil is Core's default, 11414.
	DatacenterAsn *uint32
	// VpcIsolationOpen is `vpc_isolation_behavior = "open"`; false is Core's
	// default, mutual isolation.
	VpcIsolationOpen bool
	// SiteGlobalVpcVni is `site_global_vpc_vni`.
	SiteGlobalVpcVni *uint32
	// StatefulAclsEnabled is `network_security_group.stateful_acls_enabled`;
	// nil is Core's default, true.
	StatefulAclsEnabled *bool
	// MinDpuFunctioningLinks is `min_dpu_functioning_links`.
	MinDpuFunctioningLinks *uint32
	// DpuNetworkMonitorPingerType is `dpu_network_monitor_pinger_type`.
	DpuNetworkMonitorPingerType *string
	// InternetL3Vni is `internet_l3_vni`; nil is Core's default, 100001.
	InternetL3Vni *uint32
	// ServiceVpcSlotCount is `dpu_config.service_vpc_slot_count`. A non-zero
	// count on a DPF-ingested host needs the DPF slot inventory, which is
	// not ported and answers Unimplemented.
	ServiceVpcSlotCount uint32
	// X86PxeBootURLOverride and ArmPxeBootURLOverride are
	// `x86_pxe_boot_url_override` and `arm_pxe_boot_url_override`.
	X86PxeBootURLOverride *string
	ArmPxeBootURLOverride *string
}
