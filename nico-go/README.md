# nico-go

NICo Core and NICo REST in one Go binary on an in-memory database. No
Postgres, Temporal or site agent. It exists to run the machine-a-tron scale
test and the scale-test runner against a control plane whose cost per call is
close to zero, so the simulator and the test tooling can be measured on their
own.

Everything lives in this directory, in its own Go module. It imports the
generated Forge stubs from `rest-api/proto/core/gen/v1` and changes no file
outside `nico-go/`.

    go build -o nico-go ./cmd/nico-go
    ./nico-go -bmc proxy -bmc-proxy <mat-host>:<bmc_mock_port> \
        -tls-cert server.crt -tls-key server.key -tls-client-ca ca.crt

`-bmc direct` (the default) dials each BMC address on 443, for a fleet whose
BMC addresses are routable. `-bmc off` powers nothing on.

## What it serves

Core, on the Forge gRPC API (`/forge.Forge/*`, same wire format as nico-api):

- what machine-a-tron calls: `Version`, `GetDesiredFirmwareVersions`,
  the `AddExpected*` and `GetExpected*` calls, `DiscoverDhcp`,
  `GetPxeInstructions`, `DiscoverMachine`, `RebootCompleted`,
  `ForgeAgentControl`, `DiscoveryCompleted`, `MachineValidationCompleted`,
  `CleanupMachineCompleted`, `ScoutStream`, `GetManagedHostNetworkConfig`,
  `RecordDpuNetworkStatus`
- what the site health probe reads: the `Find*Ids` and `Find*ByIds` calls for
  machines, host states, instances, switches, power shelves and racks, the
  `GetAllExpected*` and `*Linked` lists, `FindExploredEndpointsByIds`,
  `ListHostsWaitingForReprovisioning`
- what the runner writes: the five `AddExpected*` calls,
  `UpsertHostFirmwareConfig`, `SetFirmwareUpdateTimeWindow`
- `AllocateInstance`, `ReleaseInstance`

REST, under `/v2/org/{org}/nico/`: machines (list, get, label patch),
instances (batch create, create, list, get, delete), instance types with
allocation stats and machine assignment, allocations and constraints, tenant
accounts, `tenant/current`, site, IP blocks, VPCs, subnets and operating
systems, with the `X-Pagination` header. `/oauth/token` hands out
client-credentials tokens and `/metrics` has per-call counts and time.

Every other RPC answers Unimplemented.

## What it does not do

It is not a port of Core. A host goes `HostInitializing` ->
`MachineValidation` -> `Ready`, then `Assigned/Ready` and
`WaitingForCleanup` around an instance. There is no site-explorer crawl, DPU
provisioning, firmware update, BOM validation, measured boot, DPF, NVLink,
InfiniBand, DNS, or state-controller pacing. The only Redfish calls are the
password change and power-on a simulated host needs before it boots.
Switches and power shelves are ready as soon as their BMC has an address and
an expected record. The firmware catalog and update windows are stored, and
no update runs, so the runner's firmware command cannot pass. Any bearer
token is accepted and client certificates are checked against the CA only,
with no SPIFFE authorization. Nothing survives a restart.

## Checked against the real machine-a-tron

The machine-a-tron binary from the DevSpace image (36 hosts, 72 DPUs,
`wiwynn_gb200_nvl`, mTLS, BMC proxy mode, `acceleration_factor = 0.01`, 5 s
agent intervals) ran against nico-go on Linux x86_64. All 36 hosts were
`Ready` 19 s after machine-a-tron started, machine-a-tron logged no errors,
and nico-go returned no failed call. The scale-test runner and the site
health probe have not been run against it; their calls are covered by the
tests in `e2e/`, which replay them over real gRPC and HTTP.

    go test -race ./...

## Benchmarks

`bench/` holds a simulated fleet of 20,016 hosts and 40,032 DPUs (the
1,112-rack fleet) and measures the calls a scale test makes, over gRPC and
HTTP on loopback, client and server in one process.

    go test ./bench -bench . -benchtime 3s          # 16 callers
    go test ./bench -bench . -benchtime 2s -cpu 1   # one caller, one core

Results below are from one run on a 16-core Intel Core Ultra 7 265H, Linux
x86_64, 2026-12-06. Raw output is in `bench/results/`.

Bring-up of the whole fleet to `Ready` (25 RPCs per host, 500,400 in all):
4.4 s, about 4,500 hosts/s, 166 MiB of heap for 60,048 machines.

| Call | One caller, one core | 16 callers |
| --- | --- | --- |
| `Version` | 0.022 ms | 72,000/s |
| `GetDesiredFirmwareVersions` | 0.022 ms | 74,000/s |
| `AddExpectedMachine` | 0.029 ms | 70,000/s |
| `DiscoverDhcp`, renewal | 0.026 ms | 72,000/s |
| `DiscoverDhcp`, new lease | 0.033 ms | 70,000/s |
| `GetPxeInstructions` | 0.024 ms | 74,000/s |
| `ForgeAgentControl` | 0.025 ms | 73,000/s |
| DPU agent cycle (3 RPCs) | 0.077 ms | 24,000 cycles/s |
| One host to `Ready` (25 RPCs) | 0.73 ms | 2,800 hosts/s |
| `FindMachineIds`, 60,048 ids | 29 ms | 310/s |
| `FindHostStatesByIds`, 100 hosts | 0.52 ms | 12,000/s |
| `FindMachinesByIds`, 100 machines | 0.63 ms | 6,700/s |
| `GetAllExpectedMachinesLinked`, 20,016 records | 26 ms | 230/s |
| `FindRacksByIds`, 100 racks | 0.45 ms | 4,400/s |
| Probe device sweep, whole fleet | 0.42 s | |
| `SetFirmwareUpdateTimeWindow`, 100 hosts | 0.09 ms | 6,500/s |
| REST machine total | 12 ms | 700/s |
| REST machine page of 100 | 13 ms | 640/s |
| REST instance type with allocation stats | 12 ms | 790/s |
| REST machine label patch | 0.034 ms | 46,000/s |
| REST instance create, delete and cleanup | 0.11 ms each | |

### Against Rust Core on Postgres

Baseline: nico-api's own `nico_api_grpc_server_duration_milliseconds` and
`nico_api_db_queries_total`, read on 2026-12-06 from the DevSpace stack on
the same machine. That stack is configured with 2 hosts and 4 DPUs, so its
list reads return a handful of rows, and its times are server-side only. nico-go's
times include the client and the loopback round trip and are taken at 60,048
machines. Both differences favour the baseline.

| Call | Rust Core mean | Calls sampled | DB queries per call | nico-go | Ratio |
| --- | --- | --- | --- | --- | --- |
| `DiscoverDhcp` | 56.9 ms | 7,153 | 23.4 | 0.026 ms | 2,200x |
| `GetDesiredFirmwareVersions` | 38.4 ms | 514,360 | 2.0 | 0.022 ms | 1,700x |
| `Version` | 8.2 ms | 113,190 | 0.8 | 0.022 ms | 370x |
| `FindMachinesByIds` | 29.1 ms, at most 6 machines | 20,582 | 6.3 | 0.63 ms, 100 machines | 46x |
| `GetPxeInstructions` | 46.1 ms | 4 | 8.8 | 0.024 ms | 1,900x |
| `AddExpectedMachine` | 54.0 ms | 2 | 3.0 | 0.029 ms | 1,900x |

The last two rows rest on 4 and 2 calls; both `AddExpectedMachine` calls
were `AlreadyExists`. `DiscoverMachine` is left out: all 75,336 calls on
that stack failed on a Vault error (mean 86.3 ms, 60.2 queries). No
`ForgeAgentControl`, `GetManagedHostNetworkConfig` or
`RecordDpuNetworkStatus` call was recorded there, so the steady-state calls
have no measured baseline. `FindMachineIds` and
`GetAllExpectedMachinesLinked` are not comparable: the baseline returned a
handful of rows (9.8 ms and 4.5 ms), nico-go 60,048 and 20,016.

### Estimate for a 20,016-host run

These are estimates from the numbers above, not measurements of a full run.

Published for Rust Core on Postgres
(`docs/development/machine-a-tron-scale-testing.md`, second 20,016-host
run): all machines created at 4 h 00 min, all machines `ready` at
10 h 30 min, nico-api at 25 to 26 cores and 46 GiB, Postgres at 23 to 24
cores and 56 to 68 GiB.

With nico-go the control plane stops being the limit. Its share of bringing
20,016 hosts to `Ready` is 4.4 s of calls. What remains is machine-a-tron's
own simulated time: a host boot (390 s for the Dell profile, with the 180 s
DPU boot alongside it), then two 60 s Scout polls, about 8.5 minutes per
host at the default timings with all hosts in parallel, plus the Redfish
power-ons (64 at a time). So a run should finish in the order of 10 to 15
minutes instead of 10.5 hours, about 40 to 60 times sooner.

That is not the same work done faster. Most of the gap is the work nico-go
leaves out (see above), and the rest is the per-call cost in the table.

Steady load from that fleet is about 6,400 calls/s: 40,032 DPU agents every
20 s (6,000/s), 20,016 Scout polls every 60 s (330/s) and BMC DHCP renewals
(70/s). At 72,000 calls/s on 16 cores that is under 2 cores, with well under
1 GiB of memory, against 35 cores and 51 GiB for nico-api and 27 cores and
70 GiB for Postgres at rest after convergence.
