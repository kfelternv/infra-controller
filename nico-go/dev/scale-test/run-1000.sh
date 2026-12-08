#!/bin/bash
# Runs fleet-up, then ingestion, at 1,000 hosts on an empty site.
# Run from the repository root with KUBECONFIG set to a cluster that
# setup-kind.sh has just built (README.md steps 1 to 6) and that has had no
# fleet yet: leftover DPF objects of an earlier fleet would be reused. Usage: run-1000.sh <run-suffix>, e.g. "1000a".
set -euo pipefail
suffix="${1:?usage: run-1000.sh <run-suffix>}"
d=nico-go/dev/scale-test

helm upgrade --install nico-machine-a-tron helm/charts/nico-machine-a-tron \
  -n nico-mat --qps 15 --burst-limit 30 \
  -f helm-prereqs/values/machine-a-tron-scale.yaml \
  -f "$d/values/machine-a-tron.yaml" -f "$d/values/machine-a-tron-1000.yaml"

echo "waiting for 3000 BMC Services"
until [ "$(kubectl -n nico-mat get svc -o json | grep -c '"externalIPs"')" -ge 3000 ]; do sleep 20; done

# nico-go resets each DPU BMC once after it first explores it; a reset BMC
# answers 503 for 90 s and fails the runner's bmc check. Wait for every
# explored endpoint to leave the reset before the runner looks.
echo "waiting for the initial DPU BMC resets to finish"
q="select count(*) from explored_endpoints where preingestion_state->>'state' in ('complete','initial')"
until [ "$(kubectl -n nico-system exec deploy/nico-go-postgres -- psql -U postgres -d nico -Atc "$q")" -ge 3000 ]; do sleep 20; done
sleep 120

helm upgrade --install scale-test helm/scale-test -n nico-mat \
  -f "$d/values/scale-test-common.yaml" -f "$d/values/scale-test-fleet-up.yaml" \
  -f "$d/values/scale-test-1000.yaml" --set runner.runId="fleet-up-$suffix" \
  --wait --wait-for-jobs --timeout 20m
kubectl -n nico-mat get configmap "fleet-up-$suffix-result" -o jsonpath='{.data.result\.json}'; echo

date -u
helm upgrade scale-test helm/scale-test -n nico-mat \
  -f "$d/values/scale-test-common.yaml" -f "$d/values/scale-test-ingestion.yaml" \
  -f "$d/values/scale-test-1000.yaml" --set runner.runId="ingestion-$suffix" \
  --wait --wait-for-jobs --timeout 5h
kubectl -n nico-mat get configmap "ingestion-$suffix-result" -o jsonpath='{.data.result\.json}'; echo
