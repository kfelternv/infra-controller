package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strings"

	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// Port of crates/api-model/src/expected_machine.rs and the conversions in
// crates/rpc/src/model/expected_machine.rs.

type ifaceRole int

const (
	roleHost ifaceRole = iota
	roleDpuOs
	roleDpuBmc
	roleHostBmc
	roleDpuLoopback
)

var roleNames = [...]string{"host", "dpu_os", "dpu_bmc", "host_bmc", "dpu_loopback"}

func (r ifaceRole) String() string { return roleNames[r] }

// ipAlloc is ExpectedInterface.ip_allocation; allocNone is Rust's None.
type ipAlloc int

const (
	allocNone ipAlloc = iota
	allocDynamic
	allocFixed
	allocRetained
)

var ipAllocNames = [...]string{"", "dynamic", "fixed", "retained"}

// bmcAlloc is BmcIpAllocationType, stored as enum bmc_ip_allocation_t.
type bmcAlloc int

const (
	bmcAuto bmcAlloc = iota
	bmcDynamic
	bmcFixed
	bmcRetained
)

var bmcAllocNames = [...]string{"auto", "dynamic", "fixed", "retained"}

func bmcAllocFromIP(a ipAlloc) bmcAlloc { return bmcAlloc(a) } // none→auto, others match

func (a bmcAlloc) validate(hasIP bool) error {
	switch {
	case a == bmcFixed && !hasIP:
		return errors.New("bmc_ip_allocation=fixed requires bmc_ip_address")
	case a == bmcDynamic && hasIP:
		return errors.New("bmc_ip_allocation=dynamic cannot be combined with bmc_ip_address")
	case a == bmcRetained && hasIP:
		return errors.New("bmc_ip_allocation=retained cannot be combined with bmc_ip_address; use fixed")
	}
	return nil
}

var segTypeJSON = [...]string{"tenant", "admin", "underlay", "host_inband"}
var segTypeDisplay = [...]string{"tenant", "admin", "tor", "host_inband"}

type expIface struct {
	MAC            *mac
	PhysicalIfname *string
	LogicalIfname  *string
	Role           ifaceRole
	Alloc          ipAlloc
	SegType        *int32
	NicType        *string
	FixedIP        *netip.Addr
	FixedMask      *string
	FixedGateway   *netip.Addr
	Primary        *bool
}

func (i expIface) identity() string {
	if i.MAC != nil {
		return i.MAC.String()
	}
	if i.PhysicalIfname != nil {
		return *i.PhysicalIfname
	}
	return ""
}

func (i expIface) resolved() ipAlloc {
	switch {
	case i.Alloc != allocNone:
		return i.Alloc
	case i.FixedIP != nil:
		return allocFixed
	case i.Role == roleHostBmc:
		return allocRetained
	}
	return allocDynamic
}

func (i expIface) validateIdentity() error {
	if i.PhysicalIfname != nil && strings.TrimSpace(*i.PhysicalIfname) == "" {
		return errors.New("physical_ifname must not be empty")
	}
	if i.MAC == nil && i.PhysicalIfname == nil {
		return errors.New("mac_address or physical_ifname is required")
	}
	return nil
}

func (i expIface) validateIPAllocation() error {
	r := i.resolved()
	if i.Role == roleDpuLoopback {
		if i.MAC == nil {
			return errors.New("dpu_loopback requires the DPU OS/admin mac_address")
		}
		if r != allocFixed {
			return errors.New("dpu_loopback supports only fixed allocation with fixed_ip")
		}
		if i.PhysicalIfname != nil || i.LogicalIfname != nil || i.SegType != nil || i.NicType != nil ||
			i.FixedMask != nil || i.FixedGateway != nil || i.Primary != nil {
			return errors.New("dpu_loopback accepts only mac_address, role, ip_allocation and fixed_ip")
		}
	}
	has := i.FixedIP != nil
	switch {
	case r == allocFixed && !has:
		return errors.New("ip_allocation=fixed requires fixed_ip")
	case r == allocDynamic && has:
		return errors.New("ip_allocation=dynamic cannot be combined with fixed_ip")
	case r == allocRetained && has:
		return errors.New("ip_allocation=retained cannot be combined with fixed_ip; use fixed")
	}
	return nil
}

func isIfnameChar(c byte, extra string) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || strings.IndexByte(extra, c) >= 0
}

func (i expIface) validateIfnames() error {
	if i.PhysicalIfname != nil {
		for k := 0; k < len(*i.PhysicalIfname); k++ {
			if !isIfnameChar((*i.PhysicalIfname)[k], "_.:-") {
				return errors.New("cerebro_ifname may contain only ASCII letters, digits, '_', '.', ':' and '-'")
			}
		}
	}
	if i.LogicalIfname != nil {
		if len(*i.LogicalIfname) > 127 {
			return errors.New("logical_ifname must be at most 127 characters")
		}
		for k := 0; k < len(*i.LogicalIfname); k++ {
			if !isIfnameChar((*i.LogicalIfname)[k], "_.-") {
				return errors.New("logical_ifname may contain only ASCII letters, digits, '_', '.' and '-'")
			}
		}
	}
	return nil
}

// ifaceJSON is the serde layout of ExpectedInterface in expected_machines.host_nics.
type ifaceJSON struct {
	MAC            *string `json:"mac_address,omitempty"`
	PhysicalIfname *string `json:"physical_ifname,omitempty"`
	LogicalIfname  *string `json:"logical_ifname,omitempty"`
	Role           string  `json:"role,omitempty"`
	Alloc          string  `json:"ip_allocation,omitempty"`
	SegType        *string `json:"network_segment_type"`
	NicType        *string `json:"nic_type"`
	FixedIP        *string `json:"fixed_ip"`
	FixedMask      *string `json:"fixed_mask"`
	FixedGateway   *string `json:"fixed_gateway"`
	Primary        *bool   `json:"primary"`
}

func addrStr(a *netip.Addr) *string {
	if a == nil {
		return nil
	}
	s := a.String()
	return &s
}

func (i expIface) toJSON() ifaceJSON {
	j := ifaceJSON{
		PhysicalIfname: i.PhysicalIfname, LogicalIfname: i.LogicalIfname,
		Alloc: ipAllocNames[i.Alloc], NicType: i.NicType,
		FixedIP: addrStr(i.FixedIP), FixedMask: i.FixedMask, FixedGateway: addrStr(i.FixedGateway),
		Primary: i.Primary,
	}
	if i.MAC != nil {
		s := i.MAC.String()
		j.MAC = &s
	}
	if i.Role != roleHost {
		j.Role = i.Role.String()
	}
	if i.SegType != nil {
		s := segTypeJSON[*i.SegType]
		j.SegType = &s
	}
	return j
}

func indexOf(names []string, s string) int {
	for k, n := range names {
		if n == s {
			return k
		}
	}
	return -1
}

func (j ifaceJSON) toModel() (expIface, error) {
	i := expIface{PhysicalIfname: j.PhysicalIfname, LogicalIfname: j.LogicalIfname, NicType: j.NicType,
		FixedMask: j.FixedMask, Primary: j.Primary}
	if j.MAC != nil {
		m, err := parseMAC(*j.MAC)
		if err != nil {
			return i, err
		}
		i.MAC = &m
	}
	if j.Role != "" {
		k := indexOf(roleNames[:], j.Role)
		if k < 0 {
			return i, fmt.Errorf("unknown role %q", j.Role)
		}
		i.Role = ifaceRole(k)
	}
	if j.Alloc != "" {
		k := indexOf(ipAllocNames[:], j.Alloc)
		if k < 1 {
			return i, fmt.Errorf("unknown ip_allocation %q", j.Alloc)
		}
		i.Alloc = ipAlloc(k)
	}
	if j.SegType != nil {
		k := indexOf(segTypeJSON[:], *j.SegType)
		if k < 0 {
			return i, fmt.Errorf("unknown network_segment_type %q", *j.SegType)
		}
		v := int32(k)
		i.SegType = &v
	}
	for _, f := range []struct {
		src *string
		dst **netip.Addr
	}{{j.FixedIP, &i.FixedIP}, {j.FixedGateway, &i.FixedGateway}} {
		if f.src != nil {
			a, ok := parseIP(*f.src)
			if !ok {
				return i, fmt.Errorf("invalid IP %q", *f.src)
			}
			*f.dst = &a
		}
	}
	return i, i.validateIdentity()
}

// ifaceFromProto is `TryFrom<rpc::ExpectedHostNic>` (rpc model :271). Errors
// are RpcDataConversionError Display texts.
func ifaceFromProto(n *pb.ExpectedHostNic) (expIface, error) {
	var i expIface
	if n.Role != nil && *n.Role == pb.ExpectedInterfaceRole_EXPECTED_INTERFACE_ROLE_DPU_LOOPBACK && n.GetFixedGateway() != "" {
		return i, errors.New("argument is invalid: dpu_loopback does not accept fixed_gateway")
	}
	if s := n.GetMacAddress(); s != "" {
		m, err := parseMAC(s)
		if err != nil {
			return i, fmt.Errorf("MAC address %s is not valid", s)
		}
		i.MAC = &m
	}
	if s := n.GetFixedIp(); s != "" {
		a, ok := parseIP(s)
		if !ok {
			return i, fmt.Errorf("argument is invalid: Invalid fixed IP: %s", s)
		}
		i.FixedIP = &a
	}
	if s := n.GetFixedGateway(); s != "" {
		a, ok := parseIP(s)
		if !ok {
			return i, fmt.Errorf("argument is invalid: Invalid fixed gateway: %s", s)
		}
		i.FixedGateway = &a
	}
	if n.NetworkSegmentType != nil {
		v := int32(*n.NetworkSegmentType)
		if v < 0 || v > 3 {
			return i, fmt.Errorf("invalid NetworkSegmentType %d is received", v)
		}
		i.SegType = &v
	}
	if n.Role != nil {
		switch v := int32(*n.Role); v {
		case 0, 1:
			i.Role = roleHost
		case 2, 3, 4, 5:
			i.Role = ifaceRole(v - 1)
		default:
			return i, fmt.Errorf("argument is invalid: invalid expected interface role: %d", v)
		}
	}
	if n.IpAllocation != nil {
		v := int32(*n.IpAllocation)
		if v < 0 || v > 3 {
			return i, fmt.Errorf("argument is invalid: invalid expected interface IP allocation: %d", v)
		}
		i.Alloc = ipAlloc(v)
	}
	i.PhysicalIfname, i.LogicalIfname = n.PhysicalIfname, n.LogicalIfname
	i.NicType, i.FixedMask, i.Primary = n.NicType, n.FixedMask, n.Primary
	if err := i.validateIdentity(); err != nil {
		return i, fmt.Errorf("argument is invalid: %s", err)
	}
	return i, nil
}

func (i expIface) toProto() *pb.ExpectedHostNic {
	n := &pb.ExpectedHostNic{
		PhysicalIfname: i.PhysicalIfname, LogicalIfname: i.LogicalIfname, NicType: i.NicType,
		FixedMask: i.FixedMask, Primary: i.Primary,
		FixedIp: addrStr(i.FixedIP), FixedGateway: addrStr(i.FixedGateway),
	}
	if i.MAC != nil {
		s := i.MAC.String()
		n.MacAddress = &s
	}
	if i.SegType != nil {
		v := pb.NetworkSegmentType(*i.SegType)
		n.NetworkSegmentType = &v
	}
	if i.Role != roleHost {
		v := pb.ExpectedInterfaceRole(int32(i.Role) + 1)
		n.Role = &v
	}
	if i.Alloc != allocNone {
		v := pb.ExpectedInterfaceIpAllocation(i.Alloc)
		n.IpAllocation = &v
	}
	return n
}

type dpuPolicy int

const (
	dpuManage dpuPolicy = iota
	dpuNic
	dpuIgnore
)

var dpuModeNames = [...]string{"dpu_mode", "nic_mode", "no_dpu"}

type lifecycleProfile struct {
	DisableLockdown       *bool `json:"disable_lockdown"`
	RetainHbnConfigOnBoot *bool `json:"retain_hbn_config_on_boot"`
}

// emData is ExpectedMachineData plus the BMC MAC and serial of ExpectedMachine.
type emData struct {
	ID               *string
	BmcMAC           mac
	BmcUsername      string
	BmcPassword      string
	Serial           string
	FallbackSerials  []string
	Metadata         metadata
	SkuID            *string
	Ifaces           []expIface
	RackID           *string
	PauseIngestion   *bool
	DpfEnabled       *bool
	BmcIP            *netip.Addr
	RetainCreds      *bool
	DpuPolicy        dpuPolicy
	BmcAlloc         bmcAlloc
	Lifecycle        lifecycleProfile
	ServerName       *string
	ReplaceLoopbacks bool
}

// hostBmcOverrides is LegacyHostBmcOverrides (rpc model :433).
type hostBmcOverrides struct {
	ipSet   bool        // Some(_)
	ip      *netip.Addr // Some(Some(ip))
	alloc   *bmcAlloc
	replace bool
}

func (o hostBmcOverrides) any() bool { return o.ipSet || o.alloc != nil }

func addrEq(a, b *netip.Addr) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// compatibilityHostBmc is model :667.
func (d *emData) compatibilityHostBmc() expIface {
	resolved := d.BmcAlloc
	if resolved == bmcAuto {
		if d.BmcIP != nil {
			resolved = bmcFixed
		} else {
			resolved = bmcRetained
		}
	}
	m := d.BmcMAC
	hb := expIface{MAC: &m, Role: roleHostBmc}
	if resolved == bmcFixed {
		hb.FixedIP = d.BmcIP
	}
	switch d.BmcAlloc {
	case bmcDynamic:
		hb.Alloc = allocDynamic
	case bmcRetained:
		hb.Alloc = allocRetained
	case bmcFixed:
		if hb.FixedIP == nil {
			hb.Alloc = allocFixed
		}
	}
	return hb
}

func (d *emData) hostBmcIndex() int {
	for k, n := range d.Ifaces {
		if n.Role == roleHostBmc {
			return k
		}
	}
	return -1
}

// effectiveHostBmc is model :700.
func (d *emData) effectiveHostBmc() expIface {
	c := d.compatibilityHostBmc()
	hb := c
	if k := d.hostBmcIndex(); k >= 0 {
		hb = d.Ifaces[k]
	}
	agree := hb.MAC != nil && *hb.MAC == d.BmcMAC
	if hb.Alloc != allocNone {
		agree = agree && d.BmcAlloc == bmcAllocFromIP(hb.Alloc)
	} else {
		agree = agree && c.Alloc == allocNone
	}
	agree = agree && hb.resolved() == c.resolved() && addrEq(hb.FixedIP, c.FixedIP)
	if !agree {
		hb.Alloc, hb.FixedIP = c.Alloc, c.FixedIP
	}
	m := d.BmcMAC
	hb.MAC, hb.Role, hb.Primary = &m, roleHostBmc, nil
	return hb
}

// normalizeHostBmc is normalize_host_bmc_inner (model :813) for a create:
// previous = None, is_legacy_update = true. Errors are bare messages.
func (d *emData) normalizeHostBmc(ov hostBmcOverrides) error {
	hbIndex := -1
	for k, n := range d.Ifaces {
		if n.Role == roleHostBmc {
			if hbIndex >= 0 {
				return errors.New("at most one role=host_bmc interface may be configured")
			}
			hbIndex = k
		}
	}
	var hb expIface
	var compat bmcAlloc
	if hbIndex >= 0 {
		hb = d.Ifaces[hbIndex]
		compat = bmcAllocFromIP(hb.Alloc)
	} else {
		hb = d.compatibilityHostBmc()
		compat = d.BmcAlloc
	}
	if ov.ipSet {
		hb.FixedIP = ov.ip
		if ov.alloc == nil {
			hb.Alloc, compat = allocNone, bmcAuto
		}
	}
	if ov.alloc != nil {
		compat = *ov.alloc
		switch *ov.alloc {
		case bmcAuto:
			hb.Alloc = allocNone
		case bmcDynamic, bmcRetained:
			if !(ov.ipSet && ov.ip != nil) {
				hb.FixedIP = nil
			}
			hb.Alloc = ipAlloc(*ov.alloc)
		case bmcFixed:
			if hb.FixedIP != nil {
				hb.Alloc = allocNone
			} else {
				hb.Alloc = allocFixed
			}
		}
	}
	m := d.BmcMAC
	hb.MAC, hb.Role, hb.Primary = &m, roleHostBmc, nil
	if err := hb.validateIPAllocation(); err != nil {
		if ov.any() {
			// Core returns here without storing hb or compat when the
			// legacy check passes.
			return bmcAllocFromIP(hb.resolved()).validate(hb.FixedIP != nil)
		}
		return err
	}
	d.BmcAlloc, d.BmcIP = compat, hb.FixedIP
	if hbIndex >= 0 {
		d.Ifaces[hbIndex] = hb
	}
	return nil
}

type loopbackReservation struct {
	DpuMAC mac
	V4, V6 *netip.Addr
}

// dpuLoopbackReservations is model :1067. Errors are bare messages.
func (d *emData) dpuLoopbackReservations() ([]loopbackReservation, error) {
	var out []loopbackReservation
	for _, n := range d.Ifaces {
		if n.Role != roleDpuLoopback {
			continue
		}
		if err := n.validateIPAllocation(); err != nil {
			return nil, err
		}
		if n.MAC == nil {
			return nil, errors.New("expected interface has no MAC address; Cerebro name resolution is not implemented")
		}
		k := -1
		for j := range out {
			if out[j].DpuMAC == *n.MAC {
				k = j
			}
		}
		if k < 0 {
			out = append(out, loopbackReservation{DpuMAC: *n.MAC})
			k = len(out) - 1
		}
		slot := &out[k].V6
		if n.FixedIP.Is4() {
			slot = &out[k].V4
		}
		if *slot != nil {
			return nil, errors.New("duplicate DPU loopback address family for the same MAC")
		}
		*slot = n.FixedIP
	}
	seen := map[netip.Addr]bool{}
	for _, r := range out {
		for _, a := range []*netip.Addr{r.V4, r.V6} {
			if a == nil {
				continue
			}
			if seen[*a] {
				return nil, errors.New("duplicate DPU loopback address in request")
			}
			seen[*a] = true
		}
	}
	return out, nil
}

// hostNicsJSON is the host_nics column value: every interface but DpuLoopback.
func (d *emData) hostNicsJSON() string {
	list := []ifaceJSON{}
	for _, n := range d.Ifaces {
		if n.Role != roleDpuLoopback {
			list = append(list, n.toJSON())
		}
	}
	b, _ := json.Marshal(list)
	return string(b)
}

// toProto is `From<ExpectedMachine> for rpc::ExpectedMachine` (rpc model :328).
func (d *emData) toProto() (*pb.ExpectedMachine, error) {
	md, err := metadataToProto(d.Metadata.Name, d.Metadata.Description, d.Metadata.labelsJSON())
	if err != nil {
		return nil, err
	}
	out := &pb.ExpectedMachine{
		BmcMacAddress: d.BmcMAC.String(), BmcUsername: d.BmcUsername, BmcPassword: d.BmcPassword,
		ChassisSerialNumber: d.Serial, FallbackDpuSerialNumbers: d.FallbackSerials,
		Metadata: md, SkuId: d.SkuID, ServerName: d.ServerName,
		DefaultPauseIngestionAndPoweron: d.PauseIngestion,
		DpfEnabled:                      d.DpfEnabled == nil || *d.DpfEnabled,
		IsDpfEnabled:                    d.DpfEnabled,
		BmcIpAddress:                    addrStr(d.BmcIP),
	}
	if d.ID != nil {
		out.Id = &pb.UUID{Value: *d.ID}
	}
	if d.RackID != nil {
		out.RackId = &pb.RackId{Id: *d.RackID}
	}
	if d.RetainCreds != nil && *d.RetainCreds {
		out.BmcRetainCredentials = d.RetainCreds
	}
	if d.DpuPolicy != dpuManage {
		v := pb.DpuMode(int32(d.DpuPolicy) + 1)
		out.DpuMode = &v
	}
	eff := d.effectiveHostBmc()
	if eff.Alloc != allocNone {
		v := pb.BmcIpAllocationType(int32(eff.Alloc) + 1)
		out.BmcIpAllocation = &v
	} else if d.BmcAlloc != bmcAuto {
		v := pb.BmcIpAllocationType(int32(d.BmcAlloc) + 1)
		out.BmcIpAllocation = &v
	}
	if d.Lifecycle.DisableLockdown != nil || d.Lifecycle.RetainHbnConfigOnBoot != nil {
		out.HostLifecycleProfile = &pb.HostLifecycleProfile{
			DisableLockdown: d.Lifecycle.DisableLockdown, RetainHbnConfigOnBoot: d.Lifecycle.RetainHbnConfigOnBoot,
		}
	}
	for _, n := range d.Ifaces {
		if n.Role != roleHostBmc {
			out.HostNics = append(out.HostNics, n.toProto())
		}
	}
	if d.hostBmcIndex() >= 0 {
		out.HostNics = append(out.HostNics, eff.toProto())
	}
	return out, nil
}
