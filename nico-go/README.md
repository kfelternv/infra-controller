# nico-go

A Go port of NICo Core (the Rust `carbide-api`). It runs Core's own SQL on
Core's schema and is meant to be a drop-in substitute for the parts that are
ported. Anything not ported answers `Unimplemented` or returns an explicit
"unported" error; nothing is stubbed to succeed.

It is its own Go module in this directory. It imports the generated Forge
stubs from `rest-api/proto/core/gen/v1`; the Rust it is ported from is in
`../crates/`.

## What runs

`cmd/nico-go` starts one process (`internal/server`):

- the Forge gRPC API (`internal/core`), with mTLS when certificates are given
- Core's migrations, applied from `-migrations-dir` at startup
- the startup seeding from config: initial domain, resource pools, networks
- the site explorer (`internal/siteexplorer`, `internal/bmcexplorer`) with
  machine, switch and power shelf creation (`internal/machinecreator`)
- the preingestion manager (`internal/preingestion`)
- the credential manager (`internal/secrets`), in-memory store by default
- the machine certificate provider, when `machine_certificates` is set
- `/metrics` in Prometheus text format

- the machine state controller (`internal/machinecontroller`), through
  `Ready`, with the DPF path (`internal/dpf`) when `[dpf]` is enabled
- the switch, power shelf and rack state controllers
- the RMS-backed component manager (`internal/rms`,
  `internal/componentmanager`) when `[rms]` and `[component_manager]` are set

States after `Ready` (assignment, reprovisioning, maintenance, rotation) are
not ported and return an explicit error. Request authorization is not
enforced. The DPF path has only been tested against a fake Kubernetes API.

## Forge RPCs

The ported RPCs are the methods on `core.Server`. Every other Forge RPC answers `Unimplemented`. To list them from the code:

    awk '/type ForgeServer interface/,/^}/' ../rest-api/proto/core/gen/v1/nico_nico_grpc.pb.go \
      | grep -oE '^[[:space:]]+[A-Z][A-Za-z0-9]+\(' | tr -d ' \t(' | sort -u > /tmp/all.txt
    grep -hoE '^func \(s \*Server\) [A-Z][A-Za-z0-9]+\(' internal/core/*.go \
      | sed -E 's/.*\) ([A-Za-z0-9]+)\(/\1/' | sort -u > /tmp/impl.txt
    comm -23 /tmp/all.txt /tmp/impl.txt

Some branches inside ported RPCs are not ported and say so in their error,
for example IPv6 resource pools and YAML credential files.

## Config

A JSON file (`-config`), whose keys are those of Core's TOML config with
Core's defaults; unknown keys are an error. The keys are defined in
`internal/server/config.go`. `dev/site-config.sim.json` holds the values for
a machine-a-tron run and `dev/credentials.sim.json` the matching credential
file. `dev/site-config.scale.json` is the scale-test Core config, and
`dev/scale-test/` holds an untested plan for running the scale-test runner
against nico-go in a kind cluster. Paths in the config are relative to the working directory.

Flags replace config values: `-database-url` (env `NICO_GO_DATABASE_URL`),
`-migrations-dir` (env `NICO_GO_MIGRATIONS_DIR`), `-grpc-listen`,
`-metrics-listen`, `-tls-cert`, `-tls-key`, `-tls-client-ca`, `-version`.

## Run it with machine-a-tron

    dev/ram-postgres.sh                      # prints the database URL
    go build -o nico-go ./cmd/nico-go

    # from a directory holding pki/{ca.crt,ca.key,server.crt,server.key}
    # and credentials.sim.json (a copy of dev/credentials.sim.json)
    NICO_GO_DATABASE_URL='postgres://postgres:nico@127.0.0.1:15432/nico?sslmode=disable' \
    NICO_GO_MIGRATIONS_DIR=../crates/api-db/migrations \
      ./nico-go -config dev/site-config.sim.json

The sim config listens on `[::]:11279` and expects machine-a-tron's BMC mock
on `127.0.0.1:12860`. In machine-a-tron's TOML set
`carbide_api_url = "https://localhost:11279"`, `bmc_mock_port = 12860`, and
the relay addresses `bmc_dhcp_relay_address = "192.168.192.1"` and
`underlay_dhcp_relay_address = "192.168.176.1"`, then start it with the client
certificate:

    machine-a-tron --forge-root-ca-path pki/ca.crt \
      --client-cert-path pki/client.crt --client-key-path pki/client.key mat.toml

## Tests

Tests that need a database run against a Postgres with Core's schema and
skip without one:

    NICO_GO_TEST_DATABASE_URL='postgres://postgres:nico@127.0.0.1:15432/nico?sslmode=disable' \
    NICO_GO_MIGRATIONS_DIR=$PWD/../crates/api-db/migrations \
      go test ./internal/core/ ./internal/server/ ./internal/siteexplorer/ \
        ./internal/machinecreator/ ./internal/preingestion/ ./internal/bmcexplorer/

## Earlier prototype

`internal/grpcapi`, `site`, `store`, `fleet`, `harness`, `restapi`,
`metrics`, `redfish`, and `e2e/` and `bench/` belong to an earlier
prototype. `cmd/nico-go` no longer imports them.
