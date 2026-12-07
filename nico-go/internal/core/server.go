// Package core is the Go port of NICo Core's Forge gRPC service. Every handler
// runs Core's own SQL against Core's own schema (crates/api-db/migrations) and
// follows the same validation order and gRPC status texts as the Rust handler
// it ports. The Rust source location is named above each handler.
package core

import (
	"context"
	"database/sql"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/preingestion"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// Config is the part of Core's runtime config the ported handlers read.
type Config struct {
	// RackProfiles holds the configured rack profile ids, the keys of
	// `[rack_profiles.<ID>]` in Core's TOML config.
	RackProfiles map[string]struct{}

	// NtpServers is `ntp_servers`, returned in every DhcpRecord.
	NtpServers []netip.Addr
	// RetainedBootInterfaceWindow is `retained_boot_interface_window`: how
	// long a retained boot interface id stays usable. nil keeps it forever.
	RetainedBootInterfaceWindow *time.Duration
	// AdminLockAdmissionPermits is `admin_lock_admission_permits`. nil falls
	// back to the ADMIN_LOCK_ADMISSION environment variable, then to 16.
	AdminLockAdmissionPermits *int
	// EwethersEnabled is `is_ewethers_enabled()`. The DPA DHCP path it turns
	// on is not ported and answers Unimplemented.
	EwethersEnabled bool
	// HostNamingStrategy is `host_naming_strategy`. Only "" and "ip_address"
	// (Core's default) are ported.
	HostNamingStrategy string

	// ExternalAPIURL, ExternalPxeURL and ExternalStaticPxeURL are
	// `external_api_url`, `external_pxe_url` and `external_static_pxe_url`:
	// the URL overrides GetPxeInstructions returns to clients on the
	// static-assignments segment.
	ExternalAPIURL       *string
	ExternalPxeURL       *string
	ExternalStaticPxeURL *string

	// Discovery, Scout, MachineValidation and DpuNetwork are the settings of
	// the handlers the on-machine agents call (machine_discovery.go,
	// machine_scout.go, machine_validation.go, dpu_network.go).
	Discovery         DiscoveryConfig
	Scout             ScoutConfig
	MachineValidation MachineValidationConfig
	DpuNetwork        DpuNetworkConfig

	// MachineRead is the config of the machine read handlers
	// (find_machines.go, find_host_states.go): `host_health`,
	// `machine_state_controller.failure_retry_time` and `firmware_global`.
	// The zero value is Core's defaults.
	MachineRead MachineReadConfig

	// Build is what the Version RPC reports (api_version.go).
	Build BuildInfo
	// Runtime is the rest of the runtime config that Version reports for
	// `display_config = true` (api_version_config.go). nil: Version answers
	// Unimplemented for display_config.
	Runtime *RuntimeConfigSource
	// Firmware is `runtime_config.get_firmware_config()`: the configured
	// host and DPU firmware GetDesiredFirmwareVersions reports
	// (firmware_desired.go). nil is a config without firmware models.
	Firmware *preingestion.FirmwareConfig
}

// DefaultRackProfileIDs are the profile ids in the shipped helm config
// (helm/charts/nico-api/files/carbide-api-config.toml).
var DefaultRackProfileIDs = []string{
	"NVL72", "NVL72_GB300",
	"VR_NVL72R1_C2G4_NVIDIA", "VR_NVL72R1_C2G4_NVIDIA_NO_POWERSHELF",
	"GB300_NVL72R1_C2G4_NVIDIA", "GB300_NVL72R1_C2G4_NVIDIA_NO_POWERSHELF",
	"GB300_NVL72R1_C2G4_LENOVO", "GB300_NVL72R1_C2G4_LENOVO_NO_POWERSHELF",
	"GB300_NVL72R1_C2G4_SMC", "GB300_NVL72R1_C2G4_SMC_NO_POWERSHELF",
	"GB200_NVL72R1_C2G4_NVIDIA", "GB200_NVL72R1_C2G4_NVIDIA_NO_POWERSHELF",
	"GB200_NVL72R1_C2G4_WIWYNN", "GB200_NVL72R1_C2G4_WIWYNN_NO_POWERSHELF",
}

// DefaultConfig returns the config matching the shipped helm values.
func DefaultConfig() Config {
	c := Config{RackProfiles: map[string]struct{}{}}
	for _, id := range DefaultRackProfileIDs {
		c.RackProfiles[id] = struct{}{}
	}
	return c
}

// Server implements forge.Forge on a Postgres database holding Core's schema.
// RPCs that are not ported yet answer Unimplemented.
type Server struct {
	pb.UnimplementedForgeServer
	db  *sql.DB
	cfg Config

	// admin-lock admission gate (dhcp.go), built on first use.
	admissionOnce sync.Once
	admission     chan struct{}

	// certificates is Core's `certificate_provider` (certificates.go).
	certificates CertificateProvider

	// scoutStreams is Core's `scout_stream_registry` (scout_stream.go).
	scoutStreams scoutstreamRegistry

	// dynamic is Core's `api.dynamic_settings` (api_version.go).
	dynamic atomic.Pointer[DynamicSettings]

	// credentialRotation is what RotateCredential uses (credential_rotation.go).
	credentialRotation atomic.Pointer[CredentialRotationDeps]
}

// New returns a Server on an open pool whose schema is already migrated.
func New(db *sql.DB, cfg Config) *Server {
	return &Server{db: db, cfg: cfg}
}

// inTx runs fn in one READ COMMITTED transaction, as sqlx `pool.begin()` does.
// fn's error is returned as is, so it must already be a gRPC status.
func (s *Server) inTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return internalf("Database error: %v", err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return internalf("Failed to commit transaction: %v", err)
	}
	return nil
}
