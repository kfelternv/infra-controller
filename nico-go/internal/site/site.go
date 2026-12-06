package site

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/store"
)

// PowerController turns a host on through its BMC.
type PowerController interface {
	PowerOn(ctx context.Context, bmcIP, user, password string) error
}

// Config sets up a Site.
type Config struct {
	// Version is reported by the Version RPC.
	Version string
	// DHCPPrefix is the pool every interface address comes from.
	DHCPPrefix netip.Prefix
	// Power turns new hosts on. Nil leaves that to something else.
	Power PowerController
	// PowerWorkers is how many hosts are powered on at once.
	PowerWorkers int
	// PXEBaseURL prefixes the kernel URLs in PXE scripts.
	PXEBaseURL string
}

// Site is one NICo site held in memory.
type Site struct {
	cfg Config

	rackGroups  *store.Table[ExpectedRackGroup]
	racks       *store.Table[ExpectedRack]
	expMachines *store.Table[ExpectedMachine]
	expSwitches *store.Table[ExpectedDevice]
	expShelves  *store.Table[ExpectedDevice]
	serialToBMC *store.Table[string]

	ifaces     *store.Table[Interface]
	macToIface *store.Table[string]
	ipToIface  *store.Table[string]

	machines        *store.Table[Machine]
	factoryMacToDPU *store.Table[string]
	switches        *store.Table[Device]
	shelves         *store.Table[Device]
	instances       *store.Table[Instance]

	// link serialises the operations that touch several tables at once:
	// linking hosts to DPUs and expected records, and instance allocation.
	link sync.Mutex

	rackMu      sync.RWMutex
	rackMembers map[string][]rackMember
	rackSlots   map[string]int // members the rack group declares for a rack

	nextIP atomic.Uint32
	power  chan string
}

type rackMember struct {
	kind string // "machine", "switch" or "shelf"
	mac  string
}

// New returns an empty site.
func New(cfg Config) *Site {
	if cfg.Version == "" {
		cfg.Version = "nico-go-dev"
	}
	if !cfg.DHCPPrefix.IsValid() {
		cfg.DHCPPrefix = netip.MustParsePrefix("10.0.0.0/8")
	}
	if cfg.PowerWorkers <= 0 {
		cfg.PowerWorkers = 64
	}
	if cfg.PXEBaseURL == "" {
		cfg.PXEBaseURL = "http://nico-pxe/public/blobs/internal"
	}
	s := &Site{
		cfg:             cfg,
		rackGroups:      store.NewTable[ExpectedRackGroup](),
		racks:           store.NewTable[ExpectedRack](),
		expMachines:     store.NewTable[ExpectedMachine](),
		expSwitches:     store.NewTable[ExpectedDevice](),
		expShelves:      store.NewTable[ExpectedDevice](),
		serialToBMC:     store.NewTable[string](),
		ifaces:          store.NewTable[Interface](),
		macToIface:      store.NewTable[string](),
		ipToIface:       store.NewTable[string](),
		machines:        store.NewTable[Machine](),
		factoryMacToDPU: store.NewTable[string](),
		switches:        store.NewTable[Device](),
		shelves:         store.NewTable[Device](),
		instances:       store.NewTable[Instance](),
		rackMembers:     make(map[string][]rackMember),
		rackSlots:       make(map[string]int),
		power:           make(chan string, 1<<17),
	}
	s.nextIP.Store(9) // .1 is the gateway; leave the first few addresses free
	return s
}

// Version returns the build version.
func (s *Site) Version() string { return s.cfg.Version }

// Run powers on newly explored hosts until ctx is cancelled.
func (s *Site) Run(ctx context.Context) {
	if s.cfg.Power == nil {
		<-ctx.Done()
		return
	}
	var wg sync.WaitGroup
	for range s.cfg.PowerWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case mac := <-s.power:
					s.powerOn(ctx, mac)
				}
			}
		}()
	}
	wg.Wait()
}

func (s *Site) powerOn(ctx context.Context, mac string) {
	backoff := time.Second
	for {
		em, ok := s.expMachines.Get(mac)
		if !ok || em.PoweredOn || em.ExploredAddress == "" {
			return
		}
		callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := s.cfg.Power.PowerOn(callCtx, em.ExploredAddress, em.BMCUser, em.BMCPassword)
		cancel()
		if err == nil {
			s.expMachines.Update(mac, func(e ExpectedMachine) ExpectedMachine {
				e.PoweredOn = true
				return e
			})
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

func normMAC(mac string) string { return strings.ToLower(strings.TrimSpace(mac)) }

// ---- expected inventory ----

// AddExpectedRackGroup stores a rack group.
func (s *Site) AddExpectedRackGroup(g ExpectedRackGroup) error {
	if g.ID == "" {
		return fmt.Errorf("%w: rack group id is required", ErrInvalid)
	}
	if !s.rackGroups.Insert(g.ID, g) {
		return fmt.Errorf("%w: rack group %s", ErrAlreadyExists, g.ID)
	}
	s.rackMu.Lock()
	for _, r := range g.Racks {
		s.rackSlots[r.RackID] = len(r.Members)
	}
	s.rackMu.Unlock()
	return nil
}

// ExpectedRackGroup returns one rack group.
func (s *Site) ExpectedRackGroup(id string) (ExpectedRackGroup, bool) { return s.rackGroups.Get(id) }

// ExpectedRackGroups returns every rack group.
func (s *Site) ExpectedRackGroups() []ExpectedRackGroup { return s.rackGroups.All() }

// AddExpectedRack stores a rack.
func (s *Site) AddExpectedRack(r ExpectedRack) error {
	if r.RackID == "" {
		return fmt.Errorf("%w: rack id is required", ErrInvalid)
	}
	r.Created = time.Now()
	if !s.racks.Insert(r.RackID, r) {
		return fmt.Errorf("%w: rack %s", ErrAlreadyExists, r.RackID)
	}
	return nil
}

// ExpectedRack returns one rack.
func (s *Site) ExpectedRack(id string) (ExpectedRack, bool) { return s.racks.Get(id) }

// ExpectedRacks returns every rack.
func (s *Site) ExpectedRacks() []ExpectedRack { return s.racks.All() }

func (s *Site) addRackMember(rackID, kind, mac string) {
	if rackID == "" {
		return
	}
	s.rackMu.Lock()
	s.rackMembers[rackID] = append(s.rackMembers[rackID], rackMember{kind: kind, mac: mac})
	s.rackMu.Unlock()
}

// AddExpectedMachine stores an expected host and, when its BMC already has an
// address, starts bringing it up.
func (s *Site) AddExpectedMachine(m ExpectedMachine) error {
	m.BMCMac = normMAC(m.BMCMac)
	if m.BMCMac == "" || m.Serial == "" {
		return fmt.Errorf("%w: bmc mac and chassis serial are required", ErrInvalid)
	}
	if m.ID == "" {
		m.ID = NewUUID()
	}
	if !s.serialToBMC.Insert(m.Serial, m.BMCMac) {
		return fmt.Errorf("%w: expected machine with serial %s", ErrAlreadyExists, m.Serial)
	}
	if !s.expMachines.Insert(m.BMCMac, m) {
		s.serialToBMC.Delete(m.Serial)
		return fmt.Errorf("%w: expected machine %s", ErrAlreadyExists, m.BMCMac)
	}
	s.addRackMember(m.RackID, "machine", m.BMCMac)
	s.linkBMC(m.BMCMac)
	return nil
}

// ExpectedMachines returns every expected host.
func (s *Site) ExpectedMachines() []ExpectedMachine { return s.expMachines.All() }

// AddExpectedSwitch stores an expected switch.
func (s *Site) AddExpectedSwitch(d ExpectedDevice) error {
	return s.addExpectedDevice(s.expSwitches, "switch", d)
}

// AddExpectedPowerShelf stores an expected power shelf.
func (s *Site) AddExpectedPowerShelf(d ExpectedDevice) error {
	return s.addExpectedDevice(s.expShelves, "shelf", d)
}

func (s *Site) addExpectedDevice(t *store.Table[ExpectedDevice], kind string, d ExpectedDevice) error {
	d.BMCMac = normMAC(d.BMCMac)
	if d.BMCMac == "" {
		return fmt.Errorf("%w: bmc mac is required", ErrInvalid)
	}
	if d.ID == "" {
		d.ID = NewUUID()
	}
	if !t.Insert(d.BMCMac, d) {
		return fmt.Errorf("%w: expected %s %s", ErrAlreadyExists, kind, d.BMCMac)
	}
	s.addRackMember(d.RackID, kind, d.BMCMac)
	s.linkBMC(d.BMCMac)
	return nil
}

// ExpectedSwitches returns every expected switch.
func (s *Site) ExpectedSwitches() []ExpectedDevice { return s.expSwitches.All() }

// ExpectedPowerShelves returns every expected power shelf.
func (s *Site) ExpectedPowerShelves() []ExpectedDevice { return s.expShelves.All() }

// linkBMC joins an expected record to the address its BMC took from DHCP. It
// runs when either side arrives, since the scale test adds expected records
// after the simulated BMCs are already up.
func (s *Site) linkBMC(mac string) {
	ifaceID, ok := s.macToIface.Get(mac)
	if !ok {
		return
	}
	iface, ok := s.ifaces.Get(ifaceID)
	if !ok {
		return
	}
	if em, ok := s.expMachines.Get(mac); ok {
		if em.ExploredAddress == "" {
			s.expMachines.Update(mac, func(e ExpectedMachine) ExpectedMachine {
				e.ExploredAddress = iface.IP
				return e
			})
			select {
			case s.power <- mac:
			default:
			}
		}
		return
	}
	now := time.Now()
	if ed, ok := s.expSwitches.Get(mac); ok && ed.DeviceID == "" {
		id := SwitchID(ed.Serial)
		s.switches.Insert(id, Device{ID: id, Serial: ed.Serial, BMCMac: mac, BMCIP: iface.IP, RackID: ed.RackID, State: TagReady, Created: now})
		s.expSwitches.Update(mac, func(e ExpectedDevice) ExpectedDevice {
			e.ExploredAddress, e.DeviceID = iface.IP, id
			return e
		})
		return
	}
	if ed, ok := s.expShelves.Get(mac); ok && ed.DeviceID == "" {
		id := PowerShelfID(ed.Serial)
		s.shelves.Insert(id, Device{ID: id, Serial: ed.Serial, BMCMac: mac, BMCIP: iface.IP, RackID: ed.RackID, State: TagReady, Created: now})
		s.expShelves.Update(mac, func(e ExpectedDevice) ExpectedDevice {
			e.ExploredAddress, e.DeviceID = iface.IP, id
			return e
		})
	}
}

// ---- DHCP and PXE ----

func (s *Site) allocateIP() (string, error) {
	base := s.cfg.DHCPPrefix.Masked().Addr().As4()
	baseN := uint32(base[0])<<24 | uint32(base[1])<<16 | uint32(base[2])<<8 | uint32(base[3])
	size := uint32(1) << (32 - s.cfg.DHCPPrefix.Bits())
	for {
		n := s.nextIP.Add(1)
		if n >= size-1 {
			return "", fmt.Errorf("%w: DHCP pool %s is full", ErrExhausted, s.cfg.DHCPPrefix)
		}
		if last := n & 0xff; last == 0 || last == 255 {
			continue
		}
		v := baseN + n
		return netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}).String(), nil
	}
}

func (s *Site) gateway() string {
	return s.cfg.DHCPPrefix.Masked().Addr().Next().String()
}

func (s *Site) newInterface(mac, vendor string) (Interface, error) {
	ip, err := s.allocateIP()
	if err != nil {
		return Interface{}, err
	}
	iface := Interface{ID: NewUUID(), MAC: mac, IP: ip, Vendor: vendor, Created: time.Now()}
	s.ifaces.Insert(iface.ID, iface)
	if !s.macToIface.Insert(mac, iface.ID) {
		// Another request for the same MAC won the race; use its interface.
		s.ifaces.Delete(iface.ID)
		id, _ := s.macToIface.Get(mac)
		existing, _ := s.ifaces.Get(id)
		return existing, nil
	}
	s.ipToIface.Insert(ip, iface.ID)
	return iface, nil
}

// DiscoverDHCP returns the lease for a MAC, creating its interface on first
// sight. The address is stable for the life of the process.
func (s *Site) DiscoverDHCP(mac, vendor string) (Lease, error) {
	mac = normMAC(mac)
	if mac == "" {
		return Lease{}, fmt.Errorf("%w: mac address is required", ErrInvalid)
	}
	var iface Interface
	if id, ok := s.macToIface.Get(mac); ok {
		iface, _ = s.ifaces.Get(id)
	} else {
		var err error
		if iface, err = s.newInterface(mac, vendor); err != nil {
			return Lease{}, err
		}
		s.linkBMC(mac)
	}
	return Lease{
		InterfaceID: iface.ID,
		MachineID:   iface.MachineID,
		MAC:         mac,
		IP:          iface.IP,
		Prefix:      s.cfg.DHCPPrefix.Masked().String(),
		Gateway:     s.gateway(),
	}, nil
}

// PXEScript returns the iPXE script for the interface that holds clientIP.
// The script never contains the word that machine-a-tron reads as "boot the
// installed OS", so hosts always boot Scout and DPUs always boot the agent.
func (s *Site) PXEScript(clientIP string, arm bool) (string, error) {
	id, ok := s.ipToIface.Get(clientIP)
	if !ok {
		return "", fmt.Errorf("%w: no interface has address %s", ErrNotFound, clientIP)
	}
	image := "x86_64/scout.efi"
	if arm {
		image = "aarch64/carbide.efi"
	}
	return "#!ipxe\nkernel " + s.cfg.PXEBaseURL + "/" + image + " machine_id=" + id + "\nboot\n", nil
}

// ---- discovery and the host lifecycle ----

// Discovery is what an agent reports about the machine it runs on.
type Discovery struct {
	InterfaceID string
	DPU         bool
	Serial      string
	Vendor      string
	Model       string
	BIOSVersion string
	FactoryMac  string
	NICMacs     []string
	TPMEKCert   string
}

// DiscoverMachine registers a DPU or a host and returns its machine id.
func (s *Site) DiscoverMachine(d Discovery) (string, error) {
	iface, ok := s.ifaces.Get(d.InterfaceID)
	if !ok {
		return "", fmt.Errorf("%w: machine interface %s", ErrNotFound, d.InterfaceID)
	}
	if d.Serial == "" {
		return "", fmt.Errorf("%w: discovery data has no serial number", ErrInvalid)
	}
	s.link.Lock()
	defer s.link.Unlock()
	now := time.Now()
	if d.DPU {
		id := DPUID(d.Serial)
		mac := normMAC(d.FactoryMac)
		if !s.machines.Update(id, func(m Machine) Machine {
			m.InterfaceID, m.Updated = iface.ID, now
			return m
		}) {
			s.machines.Insert(id, Machine{
				ID: id, Kind: DPU, Serial: d.Serial, InterfaceID: iface.ID, FactoryMac: mac,
				Vendor: d.Vendor, Model: d.Model, Created: now, Updated: now,
			})
			if mac != "" {
				s.factoryMacToDPU.Put(mac, id)
			}
		}
		s.setInterfaceMachine(iface.ID, id)
		return id, nil
	}

	bmcMac, ok := s.serialToBMC.Get(d.Serial)
	if !ok {
		return "", fmt.Errorf("%w: host %s is not ingested yet", ErrInvalid, d.Serial)
	}
	em, _ := s.expMachines.Get(bmcMac)
	id := HostID(d.Serial)
	var dpus []string
	for _, mac := range d.NICMacs {
		if dpu, ok := s.factoryMacToDPU.Get(normMAC(mac)); ok {
			dpus = append(dpus, dpu)
		}
	}
	if !s.machines.Update(id, func(m Machine) Machine {
		m.InterfaceID, m.Updated, m.DPUIDs = iface.ID, now, dpus
		return m
	}) {
		s.machines.Insert(id, Machine{
			ID: id, Kind: Host, Serial: d.Serial, State: StateHostInitializing, StateVersion: 1,
			InterfaceID: iface.ID, DPUIDs: dpus, NICMacs: d.NICMacs,
			BMCMac: bmcMac, BMCIP: em.ExploredAddress, RackID: em.RackID,
			Vendor: d.Vendor, Model: d.Model, BIOSVersion: d.BIOSVersion,
			TPMEKCertificate: d.TPMEKCert, Created: now, Updated: now,
		})
		s.expMachines.Update(bmcMac, func(e ExpectedMachine) ExpectedMachine {
			e.MachineID = id
			return e
		})
	}
	for _, dpu := range dpus {
		s.machines.Update(dpu, func(m Machine) Machine {
			m.HostID, m.RackID = id, em.RackID
			return m
		})
	}
	s.setInterfaceMachine(iface.ID, id)
	return id, nil
}

func (s *Site) setInterfaceMachine(ifaceID, machineID string) {
	s.ifaces.Update(ifaceID, func(i Interface) Interface {
		i.MachineID = machineID
		return i
	})
}

func (s *Site) setState(m *Machine, state string) {
	m.State = state
	m.StateVersion++
	m.Updated = time.Now()
}

// AgentControl returns what the agent on machineID should do next and, for a
// validation, the id of the validation run.
func (s *Site) AgentControl(machineID string) (AgentAction, string, error) {
	m, ok := s.machines.Get(machineID)
	if !ok {
		return ActionNoop, "", fmt.Errorf("%w: machine %s", ErrNotFound, machineID)
	}
	if m.Kind == DPU {
		if !m.DiscoveryDone {
			return ActionDiscovery, "", nil
		}
		return ActionNoop, "", nil
	}
	switch m.State {
	case StateHostInitializing:
		return ActionDiscovery, "", nil
	case StateValidation:
		return ActionValidation, m.ValidationID, nil
	case StateWaitingForCleanup:
		return ActionReset, "", nil
	}
	return ActionNoop, "", nil
}

// DiscoveryCompleted moves a host on to validation, or marks a DPU as set up.
func (s *Site) DiscoveryCompleted(machineID string) error {
	return s.update(machineID, func(m *Machine) {
		m.DiscoveryDone = true
		if m.Kind == Host && m.State == StateHostInitializing {
			m.ValidationID = NewUUID()
			s.setState(m, StateValidation)
		}
	})
}

// ValidationCompleted makes a validated host Ready, or Failed with the error
// the validation reported.
func (s *Site) ValidationCompleted(machineID, validationError string) error {
	return s.update(machineID, func(m *Machine) {
		if m.Kind != Host || m.State != StateValidation {
			return
		}
		if validationError != "" {
			m.Reason = validationError
			s.setState(m, StateFailed)
			return
		}
		s.setState(m, StateReady)
	})
}

// CleanupCompleted returns a released host to Ready.
func (s *Site) CleanupCompleted(machineID string) error {
	return s.update(machineID, func(m *Machine) {
		if m.Kind == Host && m.State == StateWaitingForCleanup {
			s.setState(m, StateReady)
		}
	})
}

// RebootCompleted records that a host booted.
func (s *Site) RebootCompleted(machineID string) error {
	return s.update(machineID, func(m *Machine) { m.LastReboot = time.Now() })
}

func (s *Site) update(machineID string, change func(*Machine)) error {
	if !s.machines.Update(machineID, func(m Machine) Machine {
		change(&m)
		return m
	}) {
		return fmt.Errorf("%w: machine %s", ErrNotFound, machineID)
	}
	return nil
}

// NetworkConfig returns a DPU's network configuration. The first read gives
// the host behind the DPU its admin interface and address, which is what the
// host then PXE boots with.
func (s *Site) NetworkConfig(dpuID string) (NetworkConfig, error) {
	m, ok := s.machines.Get(dpuID)
	if !ok || m.Kind != DPU {
		return NetworkConfig{}, fmt.Errorf("%w: DPU %s", ErrNotFound, dpuID)
	}
	if m.HostInterfaceID == "" {
		mac := m.FactoryMac
		if mac == "" {
			mac = "host-of-" + m.ID
		}
		iface, err := s.hostInterface(mac)
		if err != nil {
			return NetworkConfig{}, err
		}
		s.machines.Update(dpuID, func(cur Machine) Machine {
			if cur.HostInterfaceID == "" {
				cur.HostInterfaceID, cur.AdminIP = iface.ID, iface.IP
			}
			m = cur
			return cur
		})
	}
	cfg := NetworkConfig{
		Version:         "V1-T1",
		AdminIP:         m.AdminIP,
		Prefix:          s.cfg.DHCPPrefix.Masked().String(),
		Gateway:         s.gateway(),
		HostInterfaceID: m.HostInterfaceID,
		Primary:         true,
	}
	if m.HostID != "" {
		if host, ok := s.machines.Get(m.HostID); ok {
			cfg.InstanceID = host.InstanceID
			cfg.Primary = len(host.DPUIDs) == 0 || host.DPUIDs[0] == dpuID
		}
	}
	return cfg, nil
}

func (s *Site) hostInterface(mac string) (Interface, error) {
	if id, ok := s.macToIface.Get(mac); ok {
		iface, _ := s.ifaces.Get(id)
		return iface, nil
	}
	return s.newInterface(mac, "host-admin")
}

// RecordNetworkStatus stores a DPU agent's network observation.
func (s *Site) RecordNetworkStatus(dpuID, agentVersion string) error {
	return s.update(dpuID, func(m *Machine) {
		m.NetworkObserved = true
		m.AgentVersion = agentVersion
		m.LastObservation = time.Now()
	})
}

// ---- reads ----

// MachineState returns the state a machine shows: its own for a host, its
// host's for a DPU.
func (s *Site) MachineState(m Machine) string {
	if m.Kind == Host {
		return m.State
	}
	if m.HostID != "" {
		if host, ok := s.machines.Get(m.HostID); ok {
			return host.State
		}
	}
	return StateDPUInitializing
}

// MachineIDs returns machine ids in creation order, optionally with DPUs or
// without hosts.
func (s *Site) MachineIDs(includeDPUs, excludeHosts bool) []string {
	ids := make([]string, 0, s.machines.Len())
	s.machines.Scan(func(m Machine) bool {
		if (m.Kind == DPU && includeDPUs) || (m.Kind == Host && !excludeHosts) {
			ids = append(ids, m.ID)
		}
		return true
	})
	return ids
}

// ScanMachines calls visit for every machine until it returns false. visit
// must not call back into the site.
func (s *Site) ScanMachines(visit func(Machine) bool) { s.machines.Scan(visit) }

// Machines returns the machines with the given ids, skipping unknown ids.
func (s *Site) Machines(ids []string) []Machine { return s.machines.Select(ids) }

// Machine returns one machine.
func (s *Site) Machine(id string) (Machine, bool) { return s.machines.Get(id) }

// MachineCount returns the number of hosts and DPUs.
func (s *Site) MachineCount() int { return s.machines.Len() }

// Interface returns one machine interface.
func (s *Site) Interface(id string) (Interface, bool) { return s.ifaces.Get(id) }

// Allocatable reports whether a host can take an instance, and why not.
func (s *Site) Allocatable(m Machine) (bool, string) {
	switch {
	case m.Kind != Host:
		return false, "not_a_host"
	case m.InstanceID != "":
		return false, "has_instance"
	case m.State != StateReady:
		return false, "not_ready"
	}
	return true, ""
}

// Switches returns the switches with the given ids, or all when ids is nil.
func (s *Site) Switches(ids []string) []Device { return selectOrAll(s.switches, ids) }

// PowerShelves returns the power shelves with the given ids, or all.
func (s *Site) PowerShelves(ids []string) []Device { return selectOrAll(s.shelves, ids) }

func selectOrAll(t *store.Table[Device], ids []string) []Device {
	if ids == nil {
		return t.All()
	}
	return t.Select(ids)
}

// RackState returns the lifecycle tag of a rack: ready once every member its
// rack group declares has an expected record and is ready.
func (s *Site) RackState(rackID string) string {
	s.rackMu.RLock()
	members, slots := s.rackMembers[rackID], s.rackSlots[rackID]
	s.rackMu.RUnlock()
	if len(members) == 0 || len(members) < slots {
		return TagInitializing
	}
	for _, member := range members {
		switch member.kind {
		case "machine":
			em, _ := s.expMachines.Get(member.mac)
			host, ok := s.machines.Get(em.MachineID)
			if !ok || (host.State != StateReady && host.State != StateAssigned) {
				return TagInitializing
			}
		case "switch":
			if ed, _ := s.expSwitches.Get(member.mac); ed.DeviceID == "" {
				return TagInitializing
			}
		case "shelf":
			if ed, _ := s.expShelves.Get(member.mac); ed.DeviceID == "" {
				return TagInitializing
			}
		}
	}
	return TagReady
}

// ---- instances ----

// AllocateRequest asks for instances on Ready hosts.
type AllocateRequest struct {
	NamePrefix     string
	Count          int
	TenantOrg      string
	InstanceTypeID string
	MachineID      string            // a specific host, when set
	Selector       map[string]string // host labels that must match
	Labels         map[string]string
}

// Allocate creates Count instances, each on its own Ready host, or none.
func (s *Site) Allocate(req AllocateRequest) ([]Instance, error) {
	if req.Count <= 0 {
		req.Count = 1
	}
	s.link.Lock()
	defer s.link.Unlock()
	var hosts []Machine
	if req.MachineID != "" {
		m, ok := s.machines.Get(req.MachineID)
		if !ok {
			return nil, fmt.Errorf("%w: machine %s", ErrNotFound, req.MachineID)
		}
		if ok, reason := s.Allocatable(m); !ok {
			return nil, fmt.Errorf("%w: machine %s is not allocatable: %s", ErrPrecondition, m.ID, reason)
		}
		hosts = []Machine{m}
	} else {
		s.machines.Scan(func(m Machine) bool {
			if ok, _ := s.Allocatable(m); !ok {
				return true
			}
			if req.InstanceTypeID != "" && m.InstanceTypeID != req.InstanceTypeID {
				return true
			}
			for k, v := range req.Selector {
				if m.Labels[k] != v {
					return true
				}
			}
			hosts = append(hosts, m)
			return len(hosts) < req.Count
		})
	}
	if len(hosts) < req.Count {
		return nil, fmt.Errorf("%w: %d hosts requested, %d allocatable", ErrExhausted, req.Count, len(hosts))
	}
	now := time.Now()
	out := make([]Instance, 0, req.Count)
	for i, host := range hosts[:req.Count] {
		inst := Instance{
			ID: NewUUID(), MachineID: host.ID, TenantOrg: req.TenantOrg,
			InstanceTypeID: host.InstanceTypeID, Labels: req.Labels, Created: now,
		}
		inst.Name = req.NamePrefix
		if req.Count > 1 {
			inst.Name = fmt.Sprintf("%s-%d", req.NamePrefix, i+1)
		}
		s.instances.Insert(inst.ID, inst)
		s.machines.Update(host.ID, func(m Machine) Machine {
			m.InstanceID = inst.ID
			s.setState(&m, StateAssigned)
			return m
		})
		out = append(out, inst)
	}
	return out, nil
}

// Release deletes an instance. Its host waits for the Scout cleanup before it
// is Ready again.
func (s *Site) Release(instanceID string) error {
	s.link.Lock()
	defer s.link.Unlock()
	inst, ok := s.instances.Get(instanceID)
	if !ok {
		return fmt.Errorf("%w: instance %s", ErrNotFound, instanceID)
	}
	s.instances.Delete(instanceID)
	s.machines.Update(inst.MachineID, func(m Machine) Machine {
		m.InstanceID = ""
		s.setState(&m, StateWaitingForCleanup)
		return m
	})
	return nil
}

// Instances returns the instances with the given ids, or all when ids is nil.
func (s *Site) Instances(ids []string) []Instance {
	if ids == nil {
		return s.instances.All()
	}
	return s.instances.Select(ids)
}

// Instance returns one instance.
func (s *Site) Instance(id string) (Instance, bool) { return s.instances.Get(id) }

// SetMachineLabels replaces a host's labels.
func (s *Site) SetMachineLabels(machineID string, labels map[string]string) error {
	return s.update(machineID, func(m *Machine) { m.Labels = labels })
}

// SetInstanceType assigns hosts to an instance type; an empty id clears it.
func (s *Site) SetInstanceType(machineID, instanceTypeID string) error {
	return s.update(machineID, func(m *Machine) { m.InstanceTypeID = instanceTypeID })
}

// ---- firmware ----

// SetFirmwareWindow sets the firmware update window of hosts. Zero times
// close it.
func (s *Site) SetFirmwareWindow(machineIDs []string, start, end time.Time) error {
	for _, id := range machineIDs {
		if _, ok := s.machines.Get(id); !ok {
			return fmt.Errorf("%w: machine %s", ErrNotFound, id)
		}
	}
	for _, id := range machineIDs {
		s.machines.Update(id, func(m Machine) Machine {
			m.FirmwareStart, m.FirmwareEnd = start, end
			return m
		})
	}
	return nil
}
