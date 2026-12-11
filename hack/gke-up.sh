#!/usr/bin/env bash
# Bring up the GKE test bed in stages, so the part that costs money by the
# hour (the GPU node) is separate from the part that can sit idle.
#
#   hack/gke-up.sh base   APIs, cluster with a CPU pool, Spanner, evidence
#                         bucket, image registry, Workload Identity
#   hack/gke-up.sh gpu    one Spot H100 node, tainted untested
#
# Every step checks for the resource first, so a stage can be run again.
# Tear down with hack/gke-down.sh.
#
# ZONE is where the cluster and both node pools live. It defaults to
# ${REGION}-a. In us-central1 the H100 machine type (a3-highgpu-1g) is offered
# in zones a, b and c only, so if the CPU pool cannot get capacity in -a, set
# ZONE=us-central1-b or -c (and pass the same ZONE to hack/gke-down.sh). -f
# has e2 machines but no H100, so a cluster there cannot take the GPU pool.
#
# The kubeconfig gains a context for the cluster, but the current context is
# left as it was: use kubectl --context "$(hack/gke-up.sh context)".
set -euo pipefail

STAGE="${1:-}"
PROJECT="${PROJECT:-node-health-517400}"
REGION="${REGION:?set REGION to the region with GPU quota, e.g. REGION=us-central1}"
ZONE="${ZONE:-${REGION}-a}"
CLUSTER="${CLUSTER:-node-health}"
NAMESPACE="${NAMESPACE:-node-health}"
SPANNER_INSTANCE="${SPANNER_INSTANCE:-node-health}"
SPANNER_DATABASE="${SPANNER_DATABASE:-node-health-db}"
BUCKET="${BUCKET:-${PROJECT}-evidence}"
REPO="${REPO:-node-health}"
GPU_POOL="${GPU_POOL:-gpu-h100}"
GPU_MACHINE="${GPU_MACHINE:-a3-highgpu-1g}"
GPU_TYPE="${GPU_TYPE:-nvidia-h100-80gb}"
GPU_PROFILE="${GPU_PROFILE:-nvidia-h100-sxm-8}"
DOMAIN="node-health.io"
# The name gcloud gives the kubeconfig context for a zonal cluster.
CONTEXT="gke_${PROJECT}_${ZONE}_${CLUSTER}"

# kubectl reaches GKE through gke-gcloud-auth-plugin. gcloud installs it next
# to itself (gcloud components install gke-gcloud-auth-plugin), which with a
# Homebrew gcloud is not a directory on PATH.
command -v gke-gcloud-auth-plugin >/dev/null ||
  PATH="$PATH:$(gcloud info --format='value(installation.sdk_root)')/bin"

g() { gcloud --project "$PROJECT" --quiet "$@"; }
exists() { "$@" >/dev/null 2>&1; }
step() { printf '\n== %s\n' "$*"; }
# retry CMD...: a service account just created is not always visible to the
# next IAM call, so give a binding a few attempts.
retry() {
  local n
  for n in 1 2 3 4 5; do
    "$@" && return 0
    sleep 5
  done
  "$@"
}

# credentials adds the cluster to the kubeconfig without changing the current
# context. get-credentials (like clusters create) always switches the current
# context and has no flag to prevent it, so it writes to a scratch file which
# is then merged in behind the existing kubeconfig: on a merge the first
# file's current-context wins.
credentials() {
  local main="${KUBECONFIG:-$HOME/.kube/config}" scratch merged prev
  main="${main%%:*}"
  mkdir -p "$(dirname "$main")"
  prev="$(kubectl config current-context --kubeconfig "$main" 2>/dev/null || true)"
  scratch="$(mktemp -d)/config"
  merged="$(mktemp "${main}.XXXXXX")"
  KUBECONFIG="$scratch" g container clusters get-credentials "$CLUSTER" --zone "$ZONE"
  KUBECONFIG="${main}:${scratch}" kubectl config view --flatten --raw >"$merged"
  [ -n "$prev" ] || kubectl config unset current-context --kubeconfig "$merged" >/dev/null
  mv "$merged" "$main"
  rm -rf "$(dirname "$scratch")"
  echo "kubeconfig context ${CONTEXT} added; current context is still '${prev}'"
}

base() {
  step "Enable APIs"
  # iam is for the service accounts and iamcredentials is what Workload
  # Identity calls to get their tokens.
  g services enable container.googleapis.com compute.googleapis.com \
    spanner.googleapis.com artifactregistry.googleapis.com \
    storage.googleapis.com iap.googleapis.com iam.googleapis.com \
    iamcredentials.googleapis.com

  step "Cluster ${CLUSTER} in ${ZONE} (CPU pool only)"
  # clusters create also writes a kubeconfig entry and switches the current
  # context to it, so it is pointed at a throwaway file; credentials does the
  # real kubeconfig.
  exists g container clusters describe "$CLUSTER" --zone "$ZONE" ||
    KUBECONFIG="$(mktemp)" g container clusters create "$CLUSTER" --zone "$ZONE" \
      --release-channel regular \
      --machine-type e2-standard-4 --num-nodes 2 \
      --workload-pool "${PROJECT}.svc.id.goog"
  credentials

  step "Spanner instance ${SPANNER_INSTANCE} (100 processing units)"
  exists g spanner instances describe "$SPANNER_INSTANCE" ||
    g spanner instances create "$SPANNER_INSTANCE" \
      --config "regional-${REGION}" --processing-units 100 \
      --description "node-health"
  exists g spanner databases describe "$SPANNER_DATABASE" --instance "$SPANNER_INSTANCE" ||
    g spanner databases create "$SPANNER_DATABASE" --instance "$SPANNER_INSTANCE"

  step "Evidence bucket gs://${BUCKET}"
  exists g storage buckets describe "gs://${BUCKET}" ||
    g storage buckets create "gs://${BUCKET}" --location "$REGION" \
      --uniform-bucket-level-access

  step "Image registry ${REGION}-docker.pkg.dev/${PROJECT}/${REPO}"
  exists g artifacts repositories describe "$REPO" --location "$REGION" ||
    g artifacts repositories create "$REPO" --location "$REGION" \
      --repository-format docker

  step "Workload Identity"
  # One Google service account per Kubernetes service account in the chart.
  # node-monitor and node-preflight write events; the controller also writes
  # state and evidence; the dashboard only reads.
  bind_sa node-monitor roles/spanner.databaseUser
  bind_sa node-preflight roles/spanner.databaseUser
  bind_sa node-health-controller roles/spanner.databaseUser
  bind_sa node-health-dash roles/spanner.databaseReader
  retry g storage buckets add-iam-policy-binding "gs://${BUCKET}" \
    --member "serviceAccount:node-health-controller@${PROJECT}.iam.gserviceaccount.com" \
    --role roles/storage.objectCreator >/dev/null

  cat <<MSG

Base is up. Not done by this script:
  - schema: run the controller once with NODE_HEALTH_STORE_MIGRATE=true using
    an identity that may update DDL (roles/spanner.databaseAdmin)
  - images: push to ${REGION}-docker.pkg.dev/${PROJECT}/${REPO}
  - helm install, with each service account annotated
      iam.gke.io/gcp-service-account=<name>@${PROJECT}.iam.gserviceaccount.com
  - IAP for the dashboard (needs an OAuth consent screen, set up by hand)
MSG
}

# bind_sa NAME ROLE: Google service account NAME with ROLE on the database
# (not the project), usable by the Kubernetes service account NAMESPACE/NAME.
bind_sa() {
  local name="$1" role="$2"
  local email="${name}@${PROJECT}.iam.gserviceaccount.com"
  exists g iam service-accounts describe "$email" ||
    g iam service-accounts create "$name" --display-name "node-health ${name}"
  retry g spanner databases add-iam-policy-binding "$SPANNER_DATABASE" \
    --instance "$SPANNER_INSTANCE" \
    --member "serviceAccount:${email}" --role "$role" >/dev/null
  retry g iam service-accounts add-iam-policy-binding "$email" \
    --member "serviceAccount:${PROJECT}.svc.id.goog[${NAMESPACE}/${name}]" \
    --role roles/iam.workloadIdentityUser >/dev/null
}

gpu() {
  step "GPU pool ${GPU_POOL}: one Spot ${GPU_MACHINE} in ${ZONE}"
  # Auto-repair is off because node-health is the thing deciding repairs.
  # The node joins tainted untested, like every node entering the fleet.
  exists g container node-pools describe "$GPU_POOL" --cluster "$CLUSTER" --zone "$ZONE" ||
    g container node-pools create "$GPU_POOL" --cluster "$CLUSTER" --zone "$ZONE" \
      --machine-type "$GPU_MACHINE" \
      --accelerator "type=${GPU_TYPE},count=1,gpu-driver-version=latest" \
      --spot --num-nodes 1 \
      --no-enable-autorepair \
      --node-labels "${DOMAIN}/profile=${GPU_PROFILE}" \
      --node-taints "${DOMAIN}/untested=true:NoSchedule"
  echo
  echo "This node bills by the hour. Remove it with: hack/gke-down.sh"
}

case "$STAGE" in
  base) base ;;
  gpu) gpu ;;
  context) echo "$CONTEXT" ;;
  *) echo "usage: REGION=<region> $0 base|gpu|context" >&2; exit 2 ;;
esac
