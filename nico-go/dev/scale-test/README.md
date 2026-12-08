# Running the scale test against nico-go on kind

A plan for running the team's unmodified scale test against nico-go in a
single-node kind cluster on one Linux box: the runner (`dev/k8s/scale-test`,
chart `helm/scale-test`), the site health probe, machine-a-tron (MAT) with
`mat-k8s-controller`, `dpf-sim-controller`, and a Prometheus metrics store.
nico-go takes the place of `nico-api`.

This plan was run once, on 2026-12-08, on a 16-core x86 Linux box at
`20f91fb28`: see [Run on 2026-12-08](#run-on-2026-12-08). Paths are relative
to the repository root. File and line references are to the revision this
file was written at (`1c55394fb` plus the working tree).

## Files

| File | What it is |
| --- | --- |
| `Dockerfile` | nico-go image: static binary plus Core's migrations |
| `config/site-config.kind.json` | nico-go config: `nico-go/dev/site-config.scale.json` plus site identity, `machine_certificates` and `credentials.file` |
| `manifests/00-namespaces.yaml` | `nico-system`, `nico-mat`, `monitoring` |
| `manifests/10-pki.yaml` | cert-manager issuers and the certificates the charts do not create |
| `manifests/20-postgres.yaml` | Postgres on a memory-backed `emptyDir`, fsync off |
| `manifests/30-nico-go.yaml` | ServiceAccount, DPF Role and RoleBinding, Deployment, Service `nico-api` |
| `manifests/40-prometheus.yaml` | the metrics store |
| `kustomization.yaml` | renders the manifests and the `nico-go-config` ConfigMap |
| `values/machine-a-tron.yaml` | overlay on `helm-prereqs/values/machine-a-tron-scale.yaml` |
| `values/scale-test-common.yaml`, `-fleet-up.yaml`, `-ingestion.yaml` | values for `helm/scale-test` |

## What the runner and the probe require

| Requirement | Evidence | How this plan meets it |
| --- | --- | --- |
| A Kubernetes API: Lease, ConfigMap, Pod and Service reads in the release namespace | `helm/scale-test/README.md:164-166`, `helm/scale-test/templates/runner-rbac.yaml:24-40` | kind; the chart creates the Role |
| The runner runs in the MAT namespace | `helm/scale-test/README.md:142-146` | release installed in `nico-mat` |
| Each MAT pod serves `https://<podIP>:1266/expected-inventory/records` | `dev/k8s/scale-test/internal/inventory/inventory.go:24`; read with `InsecureSkipVerify` (`internal/inventory/http.go:68`) | MAT chart, port 1266 (`helm/charts/nico-machine-a-tron/values.yaml:91-93`) |
| MAT must not register its own records | `internal/inventory/inventory.go:347-349` | `machineATron.registerExpectedMachines: false` |
| One Service per BMC, each with exactly one external IP | `internal/readiness/readiness.go:366-400`; the runner reads `spec.externalIPs` (`internal/cluster/kube.go:428`) | `mat-k8s-controller.config.serviceGranularity: device` |
| nico-api URL is https, server certificate verified against `ca.crt` | `internal/forge/client.go:84-86,112-124` | nico-go serves a cert-manager certificate for `nico-api.nico-system.svc.cluster.local` |
| Runner client certificate: SPIFFE ID in the trust domain, under a service base path, service name `machine-a-tron` | `internal/forge/identity.go:24,40-67`; rechecked per handshake (`client.go:125-132`) | `inventory.clientSecret` is the MAT pod's own certificate Secret |
| `Version().BuildVersion == expectedRelease`, non-empty | `internal/readiness/readiness.go:288-305` | nico-go `-version nico-go-scale`; `inventory.expected.release: nico-go-scale` |
| At least one Ready control-plane pod that is not a MAT pod | `internal/readiness/readiness.go:312-354` | `runner.controlPlane` selects the nico-go pod |
| Probe: metrics contract, fresh sweeps, an empty site | `internal/readiness/readiness.go:184-241` | probe subchart with `state.enabled` |
| Store: Prometheus query API holding the probe's expected, host and DPU families, scrape and sweep fresh | `internal/readiness/readiness.go:243-275`, `internal/store/config.go:44-48` | `manifests/40-prometheus.yaml` |
| Probe state readers need an admin client certificate | `helm/charts/nico-machine-a-tron/charts/nico-site-health-probe/templates/_helpers.tpl:241-243` | `nico-site-health-probe-admin` in `manifests/10-pki.yaml` |
| Hosts are read with `FindHostStatesByIds`; the full read reports allocatable as unknown | `crates/site-health-probe/src/nico/host_read.rs:292,378-380`; `host.endToEnd` counts ready and allocatable hosts (`dev/k8s/scale-test/internal/ingestion/stages.go:52`) | nico-go ports `FindHostStatesByIds` (`nico-go/internal/core/find_host_states.go`) |

For the 100-host Dell profile the inventory is 100 hosts, 200 DPUs and no
racks, switches or power shelves
(`helm-prereqs/values/machine-a-tron-scale.yaml:81-83,120-129`), so the six
rack, switch and power shelf stages have N = 0 and are not applicable
(`dev/k8s/scale-test/internal/ingestion/stages.go:45`). The host and DPU
stages gate the verdict.

## TLS and identities

The real site issues every SPIFFE certificate from the cert-manager
ClusterIssuer `vault-nico-issuer`, backed by Vault
(`helm-prereqs/values/nico-core-simulation.yaml:63-72`,
`helm/charts/nico-machine-a-tron/values.yaml:30-38`), with trust domain
`nico.local` (`nico-core-simulation.yaml:74-75`). Admin client certificates
come from a CA whose common name is `site-root`, which Core trusts through
`additional_issuer_cns` (`nico-core-simulation.yaml:90-96`).

This plan has no Vault. `manifests/10-pki.yaml` creates one self-signed CA
with common name `site-root` and a CA ClusterIssuer named `vault-nico-issuer`
on top of it. The charts then issue from it unmodified, and every Secret
carries the same `ca.crt`.

| Certificate | Secret | Created by | Identity |
| --- | --- | --- | --- |
| nico-go server | `nico-system/nico-api-certificate` | `10-pki.yaml` | DNS `nico-api.nico-system.svc.cluster.local`; the Secret name is the nico-api chart's (`helm/charts/nico-api/templates/deployment.yaml:330`) |
| MAT pod | `nico-mat/nico-machine-a-tron-mat-0-tls` | MAT chart (`templates/certificate.yaml`) | `spiffe://nico.local/nico-system/sa/machine-a-tron` (`machine-a-tron-scale.yaml:31-33`) |
| Runner | same Secret as the MAT pod | `inventory.clientSecret` (`helm/scale-test/templates/runner-job.yaml:154-156`) | same |
| Probe latency check | `nico-mat/nico-site-health-probe-tls` | probe chart (`templates/certificate.yaml:20-45`) | `spiffe://nico.local/nico-system/sa/nico-site-health-probe` |
| Probe state readers | `nico-mat/nico-site-health-probe-admin` | `10-pki.yaml` | no SPIFFE URI, issuer CN `site-root` |
| Machine certificate CA | `nico-system/nico-go-machine-ca` | `10-pki.yaml` | nico-go only: signs the certificates `DiscoverMachine` returns |

nico-go requires and verifies a client certificate against `ca.crt`
(`nico-go/internal/server/server.go` `serverTLS`). It does not map the
certificate to a principal: see [Blockers and gaps](#blockers-and-gaps).

`expectedRelease` is any string, as long as nico-go's `-version` and
`inventory.expected.release` are equal. Both are `nico-go-scale` here
(`manifests/30-nico-go.yaml`, `values/scale-test-common.yaml`). The default
without the flag is `nico-go-dev` (`nico-go/cmd/nico-go/main.go:32`).

## Images

| Image | Source | Build | Rust build |
| --- | --- | --- | --- |
| `nico-go:scale` | this repo | `docker build -f nico-go/dev/scale-test/Dockerfile -t nico-go:scale .` | no |
| `scale-test:scale` | this repo | `docker build -f dev/k8s/scale-test/Dockerfile -t scale-test:scale .` | no |
| `dpf-sim-controller:scale` | this repo | `make -C dev/k8s/dpf-sim-controller docker-build IMG=dpf-sim-controller:scale PLATFORMS=linux/<arch>` | no |
| `mat-k8s-controller:scale` | this repo | `docker build -f dev/k8s/machine-a-tron-controller/Dockerfile -t mat-k8s-controller:scale .` | yes: the image also builds `mat-protocol-gateway` (`Dockerfile:39-92`), even though the gateway stays off here |
| `machine-a-tron:scale` | this repo | `docker buildx build -f crates/machine-a-tron/Dockerfile --build-arg VERSION=scale -t machine-a-tron:scale .` | yes |
| `site-health-probe:scale` | this repo | `docker buildx build -f crates/site-health-probe/Dockerfile --build-arg VERSION=scale -t site-health-probe:scale .` | yes |
| `postgres:14.5-alpine` | pulled | tag from `nico-go/dev/ram-postgres.sh` | no |
| `quay.io/prometheus/prometheus` | pulled | tag in `40-prometheus.yaml` is a placeholder to confirm | no |
| cert-manager | pulled | upstream chart `jetstack/cert-manager` (`helm-prereqs/helmfile.yaml:107-108`) | no |
| kind node image | pulled | by `kind create cluster` | no |

Build cost was not measured. The four Go images compile in minutes. The three
Rust images each compile a large part of the Core workspace from cold, which
takes tens of minutes per image and several GB of build cache; they are the
long pole. Released images of machine-a-tron, the probe and
`mat-k8s-controller` from the team registry avoid the Rust builds if they are
from the same revision as the runner.

`dev/deployment/tilt/Dockerfile.mat-k8s-controller` builds the controller
without the Rust gateway, but its runtime stage is `FROM
nico-tilt-runtime-base`, an image the tilt setup builds.

Three digests are placeholders: the Postgres and Prometheus images in the
manifests are tags only, and the two base-image digests in `Dockerfile` were
copied from `dev/k8s/scale-test/Dockerfile`, not re-resolved.

The scale-test chart pins its Jobs to amd64
(`helm/scale-test/values.yaml:13-16`). On an arm64 box build every image for
arm64 and set `nodeSelector: {}` (commented in `scale-test-common.yaml`).

## Steps

Run from the repository root on the Linux box. Each step waits for the one
before it.

1. Build the images above, create a single-node kind cluster, and load the six
   local images.

   ```bash
   kind create cluster --name nico-go-scale
   for i in nico-go scale-test dpf-sim-controller mat-k8s-controller machine-a-tron site-health-probe; do
     kind load docker-image "$i:scale" --name nico-go-scale
   done
   ```

   kind's defaults keep the BMC network clear of the cluster ranges: pods
   `10.244.0.0/16`, Services `10.96.0.0/16`, BMCs in `10.200.0.0/18`
   (`config/site-config.kind.json` `networks.simulated-oob`). The MAT docs
   require this (`helm-prereqs/values/machine-a-tron-scale.yaml:14-17`).

2. Install cert-manager, then the namespaces and the PKI.

   ```bash
   helm repo add jetstack https://charts.jetstack.io
   helm install cert-manager jetstack/cert-manager -n cert-manager --create-namespace --set crds.enabled=true --wait
   kubectl apply -f nico-go/dev/scale-test/manifests/00-namespaces.yaml
   kubectl apply -f nico-go/dev/scale-test/manifests/10-pki.yaml
   kubectl -n nico-system wait certificate --all --for=condition=Ready --timeout=120s
   ```

3. Postgres, the site credentials Secret and the nico-go ConfigMap.

   ```bash
   kubectl apply -f nico-go/dev/scale-test/manifests/20-postgres.yaml
   kubectl -n nico-system create secret generic nico-site-credentials \
     --from-file=credentials.yaml=nico-go/dev/credentials.sim.json
   kubectl -n nico-system create configmap nico-go-config \
     --from-file=nico-go/dev/scale-test/config/site-config.kind.json \
     --from-file=helm/charts/nico-api/files/casbin-policy.csv
   ```

   The credential file is JSON because nico-go does not read YAML credential
   files (`nico-go/internal/secrets/local.go:933-940`). JSON is YAML, so the
   MAT chart's lookup of `bmc_site_wide_root.password` in this Secret
   (`helm/charts/nico-machine-a-tron/templates/_helpers.tpl:220-225`) reads
   the same file.

4. The DPF CRDs and the simulator, before nico-go. nico-go reads the
   `DPFOperatorConfig` version at startup and exits without it, as Core does
   (`docs/development/machine-a-tron-scale-testing.md:57-65`,
   `nico-go/internal/dpf/version.go:160-185`). The CRDs come from
   `crates/dpf/crds` (`dev/k8s/dpf-sim-controller/Makefile:41`).

   ```bash
   make -C dev/k8s/dpf-sim-controller install-crds
   kubectl create namespace dpf-operator-system
   make -s -C dev/k8s/dpf-sim-controller render IMG=dpf-sim-controller:scale \
     | sed 's/imagePullPolicy: Always/imagePullPolicy: IfNotPresent/' | kubectl apply -f -
   kubectl -n dpf-operator-system rollout status deployment/dpf-sim-controller --timeout=120s
   ```

   `make deploy` is the documented command. It is not used here because the
   manifest pulls with `imagePullPolicy: Always`
   (`dev/k8s/dpf-sim-controller/config/manager/manager.yaml`), which fails
   for an image that exists only in kind. With a registry the cluster can
   pull from, use `make deploy IMG=<registry>/dpf-sim-controller:<tag>`
   unchanged.

5. nico-go.

   ```bash
   kubectl apply -f nico-go/dev/scale-test/manifests/30-nico-go.yaml
   kubectl -n nico-system rollout status deployment/nico-api --timeout=600s
   ```

6. The metrics store.

   ```bash
   kubectl apply -f nico-go/dev/scale-test/manifests/40-prometheus.yaml
   ```

7. MAT, the controller and the probe.

   ```bash
   helm upgrade --install nico-machine-a-tron helm/charts/nico-machine-a-tron \
     -n nico-mat --qps 15 --burst-limit 30 \
     -f helm-prereqs/values/machine-a-tron-scale.yaml \
     -f nico-go/dev/scale-test/values/machine-a-tron.yaml
   ```

   Wait until the MAT pod is Ready, 300 BMC Services exist, and the probe pod
   is Ready (it turns Ready after the first complete sweep of every reader).

8. `fleet-up`: readiness only. It must report go.

   ```bash
   helm install scale-test helm/scale-test -n nico-mat \
     -f nico-go/dev/scale-test/values/scale-test-common.yaml \
     -f nico-go/dev/scale-test/values/scale-test-fleet-up.yaml \
     --wait --wait-for-jobs --timeout 15m
   kubectl -n nico-mat get configmap fleet-up-1-result -o jsonpath='{.data.result\.json}'
   ```

9. `ingestion`: registers the served inventory and times the stages.

   ```bash
   helm upgrade scale-test helm/scale-test -n nico-mat \
     -f nico-go/dev/scale-test/values/scale-test-common.yaml \
     -f nico-go/dev/scale-test/values/scale-test-ingestion.yaml \
     --wait --wait-for-jobs --timeout 2h
   kubectl -n nico-mat get configmap ingestion-1-result -o jsonpath='{.data.result\.json}'
   ```

   The default budget is a 4800 s stage window plus 1800 s to finalize
   (`helm/scale-test/values.yaml:190-191`).

To reset between runs, uninstall MAT and the runner release and restart the
Postgres and nico-go Deployments: the database is in memory, so a restart is
an empty site.

## Helm values

MAT (`values/machine-a-tron.yaml` over `machine-a-tron-scale.yaml`):

- `machineATron.registerExpectedMachines: false`
- `mat-k8s-controller.enabled: true`, `config.serviceGranularity: device`
- `nico-site-health-probe.enabled: true`, `state.enabled: true`,
  `state.siteId`, `nicoApiClientCert.existingSecret`,
  `certificate.identityNamespace: nico-system`
- `nico-site-health-probe.state.metrics.scrapeInterval: "5s"` and
  `selector: {job: nico-site-health-probe-metrics, namespace: nico-mat}`,
  which must match `manifests/40-prometheus.yaml`. The chart refuses one
  without the other (probe `README.md:92-97`).
- the profile itself: `pods.mat-0.machines.compute` with
  `hwType: dell_poweredge_r750`, `hostCount: 100`, `dpuPerHostCount: 2`
  (`machine-a-tron-scale.yaml:120-138`)

Runner (`values/scale-test-common.yaml`):

- `runner.enabled: true`, `runner.command`, `runner.runId`,
  `runner.dryRun: false` for ingestion, `runner.controlPlane`,
  `runner.checkStore: true`
- `inventory.clientSecret`, `inventory.spiffe.trustDomain: nico.local`,
  `serviceBasePaths: "/nico-system/sa/"`
- `inventory.expected`: racks 0, hosts 100, switches 0, powerShelves 0,
  dpus 200, release `nico-go-scale`
- `probeUrl: http://nico-site-health-probe-api.nico-mat.svc.cluster.local:9010`
- `store.url: http://prometheus.monitoring.svc.cluster.local:9090`
- `persistence.storageClass: standard`

## DPF RBAC

The Role in `manifests/30-nico-go.yaml` is what `nico-go/internal/dpf` calls
in `dpf-operator-system` (`internal/dpf/types.go:11`):

| Resource | Verbs | Call sites in `nico-go/internal/dpf` |
| --- | --- | --- |
| `dpfoperatorconfigs` | get | `version.go:168` |
| `bfbs` | create | `init_resources.go:291` |
| `dpuflavors` | get, create | `init_resources.go:325,336` |
| `dpuserviceinterfaces` | get, list, create, patch, delete | `init_resources.go:160,378,466,487` |
| `dpuservicetemplates`, `dpuserviceconfigurations`, `dpuservicenads` | create, patch | `init_resources.go:392,395,399` (server-side apply) |
| `dpudeployments` | get, list, create, patch | `sdk_outdated.go:28`, `sdk_phase.go:233`, `init_resources.go:407` |
| `dpudevices` | get, create | `sdk.go:154,267` |
| `dpunodes` | get, create, patch | `sdk.go:163,317,381` |
| `dpunodemaintenances` | patch | `sdk.go:392` |
| `dpus` | get, list, watch, delete | `sdk.go:172,403`, `watcher.go:154,168` |
| `secrets` | get, create | `sdk_bmc_credentials.go:70,92`, `sdk.go:123` |

The nico-api chart's Role (`helm/charts/nico-api/templates/dpf-rbac.yaml`) is
a superset.

## Blockers and gaps

Ordered by how likely each was expected to stop a pass. This table was written
before the run. Items 1, 2, 3 and 14 did not stop it: see
[Run on 2026-12-08](#run-on-2026-12-08).

| # | What | Class | Evidence | Effect |
| --- | --- | --- | --- | --- |
| 1 | DPF startup against a real API server. nico-go's DPF code has only run against an in-process fake (`nico-go/internal/dpf/kubefake`, `internal/server/dpf_test.go:85`). The real CRDs validate what it applies, and `dpf-sim-controller` has not seen nico-go's objects. | not verified | `internal/server/dpf.go:82-121` | A rejected object ends startup with `failed to initialize DPF SDK`; a mismatch with the simulator leaves hosts in `dpuinit`. |
| 2 | Hosts must be ready and allocatable. Allocatability is `IsUsableAsInstance` over the aggregate health nico-go derives. Whether MAT-driven hosts pass under the scale config (machine validation `EnableAll`, BOM validation, DPF, admin FNN VPC) is not known from this work. | not verified | `nico-go/internal/core/find_host_states.go:496,537-540`; `dev/site-config.sim.json` turns machine validation off and has no `dpf` | `host.endToEnd` stays below N and the run ends Failed or Unresolved. |
| 3 | Probe sweeps. The `devices` reader calls 21 RPCs; each has a Go handler, but none has run against the real probe. A persistent failure on one family leaves it without a snapshot. | not verified | RPC list `crates/site-health-probe/src/nico/grpc.rs:107-335`; unset fields `nico-go/internal/core/find_machines.go:271-275`, `find_instances.go:242` | The probe pod never turns Ready, `emptySite` reports "no fresh sweep", fleet-up is notReady. |
| 4 | `/health` and `/ready` on the metrics port are not ported; nico-go serves `/metrics` only. | missing port | `nico-go/internal/server/server.go:485`; Core chart probes `helm/charts/nico-api/values.yaml:559,570` | None with the TCP probes in `30-nico-go.yaml`; the nico-api chart cannot run nico-go as is. |
| 5 | Per-RPC authorization is not enforced: every caller with a certificate from the CA is allowed. | missing port: `crates/api-core/src/auth/internal_rbac_rules.rs` (2,200 lines), `crates/authn/src/middleware.rs` (1,389), `crates/api-core/src/auth/middleware.rs` (785) | `nico-go/internal/server/config_scale.go:479` | No check fails. The run does not show that the probe and runner identities are sufficient on Core. |
| 6 | Admission control not ported. | missing port: `crates/api-core/src/admission/mod.rs` (1,403 lines) | `config_scale.go:435-436` refuses `enabled = true` | None: the scale values turn it off (`nico-core-simulation.yaml:151-154`). |
| 7 | `MachineValidationManager` not started (validation metrics, stale run expiry). | missing port: `crates/api-core/src/machine_validation/mod.rs` (942 lines), started at `crates/api-core/src/setup.rs:2873` | `config_scale.go:485-486` | A validation run that stalls is never expired. Not on the path of a clean run. |
| 8 | `MachineUpdateManager` not started. | missing port: `crates/api-core/src/machine_update_manager/` (1,607 lines), started at `setup.rs:2806` | `config_scale.go:482-483` | None for ingestion. The runner's `firmware` command cannot pass. |
| 9 | NvLink manager not started. | missing port: `crates/nvlink-manager/src` (16,889 lines), started at `setup.rs:2705` | `config_scale.go:489-490` | None for the Dell profile, which has no switches. |
| 10 | Version string. | config | `nico-go/cmd/nico-go/main.go:32` | `nicoIdentity` fails unless `-version` equals `inventory.expected.release`. |
| 11 | Machine certificate CA and credential file are nico-go keys with no Core equivalent in the scale values. | config | `config/site-config.kind.json`; `nico-go/internal/core/certificates.go:43-45` | Without `machine_certificates`, `DiscoverMachine` fails with "no certificate provider is configured". |
| 12 | `[dpf]` absent. Core enables DPF when the table is absent (`crates/api-core/src/cfg/file.rs:913-915,2233-2236`); nico-go disables it (`nico-go/internal/server/config.go:353`). | config, fidelity gap | the scale config writes `dpf.enabled: true` | None here. |
| 13 | Kubernetes client. In a pod nico-go uses the service account. The `NICO_GO_KUBERNETES_*` variables are only for running outside a cluster. | environment | `nico-go/internal/server/dpf.go:22-47` | None in this plan. |
| 14 | BMC external IPs must be reachable from the nico-go and runner pods. kube-proxy programs `spec.externalIPs` on the node; this is expected to work on kind. | environment, not verified | `machine-a-tron-scale.yaml:14-17` | Site exploration finds nothing and the `bmc` check fails. |
| 15 | nico-go reads its TLS certificate once at startup. | environment | `nico-go/internal/server/server.go` `serverTLS` | None within the 720 h certificate lifetime. |
| 16 | Postgres data counts against the pod's memory limit. | environment | `20-postgres.yaml` | The pod is killed if the database outgrows 4 GiB of data or the 8 GiB limit. |
| 17 | RMS endpoint. The config names an RMS URL that nothing serves here. The client connects lazily. | environment | `nico-go/internal/rms/client.go:269`, `config/site-config.kind.json` `rms.api_url` | None without racks. |

Rack fleets need more than this plan: an RMS mock (the MAT chart's gateway)
and the NVOS site password target, which nothing in the scale-test flow
publishes. Without it every switch stays in preingestion
(`crates/preingestion-manager/src/nvos_password_rotation.rs:297-306`,
`nico-go/internal/preingestion/nvos_password_rotation.go:327-333`).
`nico-go/dev/rotate-credential` is the tool that publishes it.

## Dry validation

Run on a Mac with helm v3.19.0 and Go 1.27.3, no cluster.

```bash
helm template nico-machine-a-tron helm/charts/nico-machine-a-tron -n nico-mat \
  -f helm-prereqs/values/machine-a-tron-scale.yaml \
  -f nico-go/dev/scale-test/values/machine-a-tron.yaml
helm template scale-test helm/scale-test -n nico-mat \
  -f nico-go/dev/scale-test/values/scale-test-common.yaml \
  -f nico-go/dev/scale-test/values/scale-test-fleet-up.yaml
helm template scale-test helm/scale-test -n nico-mat \
  -f nico-go/dev/scale-test/values/scale-test-common.yaml \
  -f nico-go/dev/scale-test/values/scale-test-ingestion.yaml
kubectl kustomize --load-restrictor LoadRestrictionsNone nico-go/dev/scale-test
(cd dev/k8s/scale-test && go build ./... && go vet ./...)
(cd nico-go && go test ./internal/server/ -run 'TestScaleKindConfigLoads')
```

All six passed. The MAT render has `register_expected_machines = false`,
`hw_type = "dell_poweredge_r750"`, `host_count = 100`, `dpu_per_host_count =
2`, `--service-granularity=device`, the probe reading its state certificate
from `/var/run/secrets/nico-admin`, and the Secret
`nico-machine-a-tron-mat-0-tls` that `inventory.clientSecret` names.

`helm template` has no cluster, so the MAT chart's `lookup` of the site
credentials Secret renders nothing; that needs `--dry-run=server`. The
manifests were rendered, not applied or schema-checked against an API server.

## Run on 2026-12-08

The steps above were run as written on a single-node kind cluster with the
100-host Dell profile, at `20f91fb28`, with all six images built locally from
that tree. `fleet-up` returned `go`. `ingestion` returned `passed`: 100 of 100
hosts and 200 of 200 DPUs, every invariant held. The runner's result file is
`results/ingestion-2.result.json`.

| Stage | Time to 100% |
| --- | --- |
| `host.discovery` | 2,317 s |
| `dpu.endToEnd` | 2,313 s |
| `host.endToEnd` | 4,713 s |

The stage window is 4,800 s, so the pass had 87 s to spare. Most of the time
is the simulator: the MAT Dell profile takes 390 s for each host power-on and
180 s for each DPU, and the flow power-cycles a host several times.

Over the 97 minutes the nico-go pod was up it used 342 CPU-seconds and peaked
at 179 MB; the Postgres pod used 357 CPU-seconds and peaked at 2.1 GB, which
includes its memory-backed data directory. The database was 42 MB at the end.
The nico-go log has no ERROR line and no `Unimplemented` answer after startup.

What the run showed that the plan did not say:

- nico-go restarted once at startup: the DPF client got `storage is
  (re)initializing` from the API server right after the CRDs were installed.
  The runner reports it under `controlPlanePods` and accepts it.
- The first `ingestion` attempt (`ingestion-1`) ended `notReady` on the `bmc`
  check. About two minutes after MAT starts, nico-go finds the DPU BMCs
  through their factory credentials and resets each once, as Core does
  (`crates/preingestion-manager/src/lib.rs` `InitialBmcResetPhase`), and a
  reset BMC answers 503 for 90 s. Start `ingestion` once every BMC answers
  again. The passing run used `--set runner.runId=ingestion-2`.
- `kind create cluster` was given `--kubeconfig <file>` so that it did not
  change the current context of the box's default kubeconfig.

## 1,000 hosts

`values/machine-a-tron-1000.yaml` and `values/scale-test-1000.yaml` raise the
fleet to 1,000 hosts and 2,000 DPUs and the stage window to 4 h. With the
images built, from the repository root:

```bash
nico-go/dev/scale-test/setup-kind.sh nico-go-scale-1000 /path/to/kubeconfig
KUBECONFIG=/path/to/kubeconfig nico-go/dev/scale-test/run-1000.sh 1000a
```

`setup-kind.sh` is steps 1 to 6 above on a new cluster. `run-1000.sh` installs
MAT, waits for the 3,000 BMC Services and for the initial DPU BMC resets to
finish, then runs `fleet-up` and `ingestion`.

### Run on 2026-12-08

Run on a new kind cluster on the same 62 GiB Linux host as the 100-host run,
at `4d5ed874b`. `fleet-up-1000a` ended `go`. `ingestion-1000a` ended `passed`:
1,000 of 1,000 hosts and 2,000 of 2,000 DPUs, no failed or unknown units, all
six invariants held. The runner's result is in
`results/ingestion-1000a.result.json`.

| Measure | 100 hosts | 1,000 hosts |
| --- | --- | --- |
| Run length (start to end) | 79 min | 90 min |
| `host.discovery`, all units | 2,317 s | 2,856 s |
| `dpu.endToEnd`, all units | 2,313 s | 2,851 s |
| `host.endToEnd`, all units | 4,713 s | 5,371 s |
| Expected-machine reply latency p50 / p95 / max | 0.9 / 2.1 ms / - | 0.8 / 1.7 / 18.6 ms |
| nico-go CPU, pod lifetime | 342 s over 97 min | 3,296 s over 112 min (0.49 cores average) |
| nico-go peak memory | 179 MB | 671 MB |
| Postgres CPU, pod lifetime | 357 s | 2,909 s (0.43 cores average) |
| Postgres peak memory (includes the data directory) | 2.1 GB | 3.3 GB |
| Database size at the end | 42 MB | 148 MB |

Ten times the fleet added 11 minutes. Most of the wall clock is the
simulator's own timers (Dell host power-on 390 s, DPU 180 s, acceleration
factor 1), not nico-go. nico-go logged no ERROR lines and answered no RPC
with Unimplemented. It restarted once at startup, for the same reason as in
the 100-host run. Postgres ran 2.06 million transactions.

### Against the published Rust numbers

`docs/development/machine-a-tron-scale-testing.md` reports, for Core in Rust
with 1,000 hosts and 2 DPUs each, "about 25 min total, creation about 240
machines/min", and at 20,016 hosts 25 to 26 cores and 46 GiB for nico-api and
23 to 24 cores for Postgres, with the database near 31 GB per 1,000 hosts.

These are not a like-for-like comparison, and no speed-up should be claimed
from them:

- Wall clock: this run took 90 minutes where the document says 25. The
  100-host run took 79, so the time here is set by the simulator timers in
  this revision. Why the document's run was faster was not investigated.
- CPU and memory: the document gives resource figures at 10,008 and 20,016
  hosts, not at 1,000, and on a different machine. The nico-go figures above
  are at 1,000 hosts only.
- Database size: nico-go's 148 MB after 90 minutes is far below 31 GB per
  1,000 hosts, but the Rust figure comes from runs of 8 to 11 hours, and
  nico-go does not yet run every writer Core does (see the table of gaps
  above).

A real delta needs Core in Rust run through the same `setup-kind.sh` and
`run-1000.sh` on the same host, or nico-go run at 10,008 hosts.

### Capacity estimate

Measured on nico-go, per machine (a host or a DPU):

| | 300 machines | 3,000 machines |
| --- | --- | --- |
| nico-go CPU during bring-up | 0.20 millicores | 0.16 millicores |
| nico-go CPU at rest, all Ready (4.2 h after the run) | not measured | 0.19 millicores |
| nico-go memory above a 125 MB base | 0.18 MB | 0.18 MB |
| Postgres CPU during bring-up | 0.20 millicores | 0.14 millicores |

All 3,000 machines were in bring-up at the same time (every one in `dpuinit`
at 08:48 UTC). At that load the machine state controller iteration averaged
11 ms (worst 5-minute p99 133 ms), the connection pool peaked at 82 in use of
900 with no waits, and a site explorer run averaged 9 s of its 30 s interval.
The limit on concurrent bring-up was not reached, so it is not known.

The published Rust figures at 20,016 hosts (60,048 machines, plus 10,008
switch trays) are 25 to 26 cores mean and 46 GiB for nico-api during
bring-up, 35 cores and 51 GiB at rest, and 23 to 24 cores for Postgres. That
is 0.42 millicores and 0.77 MB per machine during bring-up and 0.58
millicores at rest.

If nico-go stays linear to 60,048 machines it needs about 10 cores and 11 GB
during bring-up and about 11 cores at rest: roughly 2.5 to 3 times less CPU
and 4 times less memory than the Rust figures. This is an extrapolation of
20 times from two points, across different hardware and a different fleet
(Dell hosts here, GB200 racks with switches there), and nico-go does not run
authorization or the managers listed in the table of gaps.
