// Package siteexplorer is the Go port of NICo Core's site explorer loop
// (crates/site-explorer/src/lib.rs and the files it uses): the periodic
// iteration that acknowledges BMC suppressions, probes the BMC endpoints on
// the underlay, persists what it found in `explored_endpoints`, remediates
// Redfish errors and decides which explored DPUs and hosts may be ingested.
//
// The port covers `explore_site` up to and including
// `identify_machines_to_ingest`. What follows in Rust (host/DPU matching,
// managed-host identification and creation, host reconciliation, switch and
// power shelf creation: steps 5-10) is one call on the MachineCreator hook.
// The audit of exploration results, the retained boot interface sweep and
// the machine location reconcile hook run after it, as in Rust.
//
// Every query is Core's SQL text with Core's parameters in Core's order, on
// Core's transaction boundaries. Queries on `explored_endpoints` and
// `bmc_suppressions` are the ones in package exploredb.
package siteexplorer

import (
	"errors"
	"sync/atomic"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
)

// Config is Rust's `SiteExplorerConfig` (crates/site-explorer/src/config.rs).
//
// Not carried: `host_bluefield_rules`, `dpu_policy`, `deprecated_force_dpu_nic_mode`
// and `deprecated_explore_mode`. The loop up to `identify_machines_to_ingest`
// does not read them; they belong to the MachineCreator steps.
type Config struct {
	// Enabled can be flipped at run time (Rust `Arc<AtomicBool>`).
	Enabled atomic.Bool
	// RetainedBootInterfaceWindow is how long a retained boot interface
	// record stays usable; nil keeps records until their machine returns.
	RetainedBootInterfaceWindow *time.Duration
	AdminFnnEnabled             bool
	// RunInterval is the time between two iterations.
	RunInterval time.Duration
	// ConcurrentExplorations is how many endpoints are probed at once.
	ConcurrentExplorations uint64
	// ExplorationsPerRun is the per-iteration budget of probes.
	ExplorationsPerRun uint64
	// ExplorationTimeoutsBeforePreventAllocations is how many consecutive
	// connection timeouts an endpoint may have before its failure blocks
	// allocations.
	ExplorationTimeoutsBeforePreventAllocations uint32
	// CreateMachines can be flipped at run time (Rust `Arc<AtomicBool>`).
	CreateMachines                  atomic.Bool
	MachinesCreatedPerRun           uint64
	MachineCreationConcurrency      uint64
	SwitchAndPowerShelfPassInterval time.Duration
	MachineCreationTimeout          time.Duration
	RotateSwitchNvosCredentials     bool
	OverrideTargetIP                *string
	// OverrideTargetPort replaces the Redfish port 443.
	OverrideTargetPort    *uint16
	BmcProxy              *bmcexplorer.HostPortPair
	AllowChangingBmcProxy *bool
	// ResetRateLimit is the minimum time between two BMC resets or two
	// forced restarts of one endpoint.
	ResetRateLimit            time.Duration
	AdminSegmentTypeNonDpu    bool
	CreatePowerShelves        bool
	PowerShelvesCreatedPerRun uint64
	CreateSwitches            bool
	SwitchesCreatedPerRun     uint64
	// HostSerialRules are the site overrides for matching a host's serial.
	HostSerialRules      explorermodel.HostSerialRules
	ExploreDriveFirmware bool
}

// DefaultConfig returns Rust's `SiteExplorerConfig::default()`.
func DefaultConfig() *Config {
	c := &Config{
		RunInterval:            120 * time.Second,
		ConcurrentExplorations: 100,
		ExplorationsPerRun:     360,
		ExplorationTimeoutsBeforePreventAllocations: 3,
		MachinesCreatedPerRun:                       100,
		MachineCreationConcurrency:                  4,
		SwitchAndPowerShelfPassInterval:             15 * time.Minute,
		MachineCreationTimeout:                      30 * time.Minute,
		ResetRateLimit:                              time.Hour,
		CreatePowerShelves:                          true,
		PowerShelvesCreatedPerRun:                   1,
		CreateSwitches:                              true,
		SwitchesCreatedPerRun:                       9,
	}
	c.Enabled.Store(true)
	c.CreateMachines.Store(true)
	return c
}

// Validate is the bound Rust enforces while loading `machine_creation_timeout`.
func (c *Config) Validate() error {
	if c.MachineCreationTimeout < time.Second || c.MachineCreationTimeout > 24*time.Hour {
		return errors.New("site_explorer.machine_creation_timeout must be at least 1s and at most 24h")
	}
	return nil
}

// targetPort is `override_target_port.unwrap_or(443)`.
func (c *Config) targetPort() uint16 {
	if c.OverrideTargetPort != nil {
		return *c.OverrideTargetPort
	}
	return 443
}
