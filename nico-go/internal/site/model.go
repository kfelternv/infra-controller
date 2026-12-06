// Package site is the NICo Core engine of nico-go: expected inventory, DHCP,
// PXE, machine discovery, the host lifecycle, racks, switches, power shelves,
// instances and firmware configuration, all held in memory.
//
// It keeps the wire-visible behaviour machine-a-tron and the scale-test
// tooling depend on. It is not a port of every Core controller: hosts take
// the short path Created -> HostInitializing -> MachineValidation -> Ready,
// and the only Redfish call it makes is the power-on a new host needs.
package site

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"time"
)

// Errors the gRPC and REST layers map to status codes.
var (
	ErrNotFound      = errors.New("not found")
	ErrAlreadyExists = errors.New("already exists")
	ErrInvalid       = errors.New("invalid argument")
	ErrPrecondition  = errors.New("failed precondition")
	ErrExhausted     = errors.New("resource exhausted")
)

// Host states, spelled as Core's ManagedHostState displays them.
const (
	StateDPUInitializing   = "DPUInitializing"
	StateHostInitializing  = "HostInitializing"
	StateValidation        = "MachineValidation"
	StateReady             = "Ready"
	StateAssigned          = "Assigned/Ready"
	StateWaitingForCleanup = "WaitingForCleanup/HostCleanup"
	StateFailed            = "Failed"
)

// Lifecycle tags of racks, switches and power shelves.
const (
	TagInitializing = "initializing"
	TagReady        = "ready"
)

// Kind tells a host from a DPU.
type Kind uint8

// Machine kinds.
const (
	Host Kind = iota + 1
	DPU
)

// ExpectedMachine is an operator-declared host, keyed by BMC MAC.
type ExpectedMachine struct {
	ID              string
	BMCMac          string
	BMCUser         string
	BMCPassword     string
	Serial          string
	RackID          string
	NICMacs         []string
	DPFEnabled      bool
	ExploredAddress string
	MachineID       string
	PoweredOn       bool
}

// ExpectedDevice is an operator-declared switch or power shelf.
type ExpectedDevice struct {
	ID              string
	BMCMac          string
	BMCUser         string
	BMCPassword     string
	Serial          string
	RackID          string
	NVOSMacs        []string
	ExploredAddress string
	DeviceID        string
}

// RackMember is one slot of an expected rack group.
type RackMember struct {
	Type         string
	Manufacturer string
	ID           string
	Position     *uint32
}

// RackGroupRack is a rack inside an expected rack group.
type RackGroupRack struct {
	RackID  string
	Members []RackMember
}

// ExpectedRackGroup declares racks that share a topology.
type ExpectedRackGroup struct {
	ID       string
	Topology string
	Protocol string
	Racks    []RackGroupRack
}

// ExpectedRack declares one rack.
type ExpectedRack struct {
	RackID    string
	ProfileID string
	GroupID   string
	Created   time.Time
}

// Interface is a machine interface: a MAC with the address DHCP gave it.
type Interface struct {
	ID        string
	MAC       string
	IP        string
	Vendor    string
	MachineID string
	Created   time.Time
}

// Machine is a host or a DPU.
type Machine struct {
	ID           string
	Kind         Kind
	Serial       string
	State        string // hosts only; a DPU shows its host's state
	StateVersion uint64
	Reason       string
	InterfaceID  string
	HostID       string   // DPU: the host it serves
	DPUIDs       []string // host: its DPUs
	FactoryMac   string   // DPU: the MAC it presents to the host
	NICMacs      []string
	BMCMac       string
	BMCIP        string
	RackID       string
	Vendor       string
	Model        string
	BIOSVersion  string

	DiscoveryDone   bool
	ValidationID    string
	NetworkObserved bool
	AgentVersion    string
	HostInterfaceID string // DPU: the admin interface handed to its host
	AdminIP         string

	InstanceID       string
	InstanceTypeID   string
	Labels           map[string]string
	FirmwareStart    time.Time
	FirmwareEnd      time.Time
	Created          time.Time
	Updated          time.Time
	LastReboot       time.Time
	LastObservation  time.Time
	TPMEKCertificate string
}

// Device is a switch or a power shelf.
type Device struct {
	ID      string
	Serial  string
	BMCMac  string
	BMCIP   string
	RackID  string
	State   string
	Created time.Time
}

// Instance is a tenant allocation of one host.
type Instance struct {
	ID             string
	Name           string
	MachineID      string
	TenantOrg      string
	InstanceTypeID string
	Labels         map[string]string
	Terminating    bool
	Created        time.Time
}

// AgentAction is what ForgeAgentControl tells an agent to do next.
type AgentAction uint8

// Agent actions.
const (
	ActionNoop AgentAction = iota
	ActionDiscovery
	ActionValidation
	ActionReset
)

// Lease is the answer to a DHCP discovery.
type Lease struct {
	InterfaceID string
	MachineID   string
	MAC         string
	IP          string
	Prefix      string
	Gateway     string
}

// NetworkConfig is what a DPU agent reads each cycle.
type NetworkConfig struct {
	Version         string
	AdminIP         string
	Prefix          string
	Gateway         string
	HostInterfaceID string
	InstanceID      string
	Primary         bool
}

var idEncoding = base32.NewEncoding("0123456789abcdefghijklmnopqrstuv").WithPadding(base32.NoPadding)

// hardwareID returns prefix followed by the 52-character base32 hash Core
// uses for machine, switch and power shelf ids.
func hardwareID(prefix, seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return prefix + idEncoding.EncodeToString(sum[:])
}

// HostID returns the machine id of the host with the given chassis serial.
func HostID(serial string) string { return hardwareID("fm100hs", "host:"+serial) }

// DPUID returns the machine id of the DPU with the given product serial.
func DPUID(serial string) string { return hardwareID("fm100ds", "dpu:"+serial) }

// SwitchID returns the id of the switch with the given serial.
func SwitchID(serial string) string { return hardwareID("sw100ns", "switch:"+serial) }

// PowerShelfID returns the id of the power shelf with the given serial.
func PowerShelfID(serial string) string { return hardwareID("ps100rs", "shelf:"+serial) }

// NewUUID returns a random version 4 UUID.
func NewUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	var out [36]byte
	hex.Encode(out[0:8], b[0:4])
	out[8] = '-'
	hex.Encode(out[9:13], b[4:6])
	out[13] = '-'
	hex.Encode(out[14:18], b[6:8])
	out[18] = '-'
	hex.Encode(out[19:23], b[8:10])
	out[23] = '-'
	hex.Encode(out[24:36], b[10:16])
	return string(out[:])
}
