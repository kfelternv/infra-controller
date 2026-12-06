// Package core is the Go port of NICo Core's Forge gRPC service. Every handler
// runs Core's own SQL against Core's own schema (crates/api-db/migrations) and
// follows the same validation order and gRPC status texts as the Rust handler
// it ports. The Rust source location is named above each handler.
package core

import (
	"context"
	"database/sql"

	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// Config is the part of Core's runtime config the ported handlers read.
type Config struct {
	// RackProfiles holds the configured rack profile ids, the keys of
	// `[rack_profiles.<ID>]` in Core's TOML config.
	RackProfiles map[string]struct{}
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
