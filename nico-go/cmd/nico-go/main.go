// Command nico-go runs the Go port of NICo Core (carbide-api) in one
// process: the Forge gRPC API, the site explorer with machine creation, and
// the preingestion manager, on a Postgres database holding Core's schema.
//
// The database is whatever `-database-url` points at; dev/ram-postgres.sh
// starts a Postgres on a RAM disk. Settings come from a JSON config file
// whose keys are those of Core's TOML config (see internal/server/config.go
// and dev/site-config.sim.json).
package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/NVIDIA/infra-controller/nico-go/internal/server"
)

func main() {
	var opts server.Options
	flag.StringVar(&opts.ConfigPath, "config", os.Getenv("NICO_GO_CONFIG"), "JSON config file (env NICO_GO_CONFIG); empty runs with Core's defaults")
	flag.StringVar(&opts.DatabaseURL, "database-url", os.Getenv("NICO_GO_DATABASE_URL"), "Postgres URL (env NICO_GO_DATABASE_URL); replaces `database_url` in the config file")
	flag.StringVar(&opts.MigrationsDir, "migrations-dir", os.Getenv("NICO_GO_MIGRATIONS_DIR"), "directory of Core's migrations (crates/api-db/migrations) to apply at startup (env NICO_GO_MIGRATIONS_DIR); empty applies none")
	flag.StringVar(&opts.Listen, "grpc-listen", "", "address of the Forge gRPC API; replaces `listen` in the config file (default [::]:1079)")
	flag.StringVar(&opts.MetricsEndpoint, "metrics-listen", "", "address of the /metrics endpoint; replaces `metrics_endpoint` in the config file (default: none)")
	flag.StringVar(&opts.TLSCert, "tls-cert", "", "server certificate for gRPC; replaces `tls.identity_pemfile_path` (plaintext when neither is set)")
	flag.StringVar(&opts.TLSKey, "tls-key", "", "server key; replaces `tls.identity_keyfile_path`")
	flag.StringVar(&opts.TLSClientCA, "tls-client-ca", "", "CA that gRPC client certificates must chain to; replaces `tls.root_cafile_path` (no client certificate required when neither is set)")
	flag.StringVar(&opts.Version, "version", "nico-go-dev", "build version the Version RPC reports")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := server.Run(ctx, opts); err != nil {
		slog.Error("nico-go stopped", "error", err)
		os.Exit(1)
	}
}
