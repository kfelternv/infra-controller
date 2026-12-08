#!/bin/bash
# README.md steps 1 to 6: a new single-node kind cluster with cert-manager,
# the PKI, Postgres, the DPF CRDs and simulator, nico-go and Prometheus.
# The six :scale images must already be built (README.md "Images").
# Run from the repository root. Usage: setup-kind.sh <cluster-name> <kubeconfig-file>
# The kubeconfig is written to its own file so the default one is not changed.
set -euo pipefail
name="${1:?usage: setup-kind.sh <cluster-name> <kubeconfig-file>}"
export KUBECONFIG="${2:?usage: setup-kind.sh <cluster-name> <kubeconfig-file>}"
d=nico-go/dev/scale-test

kind create cluster --name "$name" --kubeconfig "$KUBECONFIG"
for i in nico-go scale-test dpf-sim-controller mat-k8s-controller machine-a-tron site-health-probe; do
  kind load docker-image "$i:scale" --name "$name"
done

helm repo add jetstack https://charts.jetstack.io
helm install cert-manager jetstack/cert-manager -n cert-manager --create-namespace --set crds.enabled=true --wait
kubectl apply -f "$d/manifests/00-namespaces.yaml" -f "$d/manifests/10-pki.yaml"
kubectl -n nico-system wait certificate --all --for=condition=Ready --timeout=120s

kubectl apply -f "$d/manifests/20-postgres.yaml"
kubectl -n nico-system create secret generic nico-site-credentials \
  --from-file=credentials.yaml=nico-go/dev/credentials.sim.json
kubectl -n nico-system create configmap nico-go-config \
  --from-file="$d/config/site-config.kind.json" \
  --from-file=helm/charts/nico-api/files/casbin-policy.csv
kubectl -n nico-system rollout status deployment/nico-go-postgres --timeout=180s

make -C dev/k8s/dpf-sim-controller install-crds
kubectl create namespace dpf-operator-system
make -s -C dev/k8s/dpf-sim-controller render IMG=dpf-sim-controller:scale \
  | sed 's/imagePullPolicy: Always/imagePullPolicy: IfNotPresent/' | kubectl apply -f -
kubectl -n dpf-operator-system rollout status deployment/dpf-sim-controller --timeout=120s

kubectl apply -f "$d/manifests/30-nico-go.yaml"
kubectl -n nico-system rollout status deployment/nico-api --timeout=600s
kubectl apply -f "$d/manifests/40-prometheus.yaml"
