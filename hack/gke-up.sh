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

g() { gcloud --project "$PROJECT" --quiet "$@"; }
exists() { "$@" >/dev/null 2>&1; }
step() { printf '\n== %s\n' "$*"; }

base() {
  step "Enable APIs"
  g services enable container.googleapis.com spanner.googleapis.com \
    artifactregistry.googleapis.com storage.googleapis.com iap.googleapis.com

  step "Cluster ${CLUSTER} in ${ZONE} (CPU pool only)"
  exists g container clusters describe "$CLUSTER" --zone "$ZONE" ||
    g container clusters create "$CLUSTER" --zone "$ZONE" \
      --release-channel regular \
      --machine-type e2-standard-4 --num-nodes 2 \
      --workload-pool "${PROJECT}.svc.id.goog"
  g container clusters get-credentials "$CLUSTER" --zone "$ZONE"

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
  g storage buckets add-iam-policy-binding "gs://${BUCKET}" \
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

# bind_sa NAME ROLE: Google service account NAME with ROLE on the project,
# usable by the Kubernetes service account NAMESPACE/NAME.
bind_sa() {
  local name="$1" role="$2"
  local email="${name}@${PROJECT}.iam.gserviceaccount.com"
  exists g iam service-accounts describe "$email" ||
    g iam service-accounts create "$name" --display-name "node-health ${name}"
  g projects add-iam-policy-binding "$PROJECT" \
    --member "serviceAccount:${email}" --role "$role" --condition None >/dev/null
  g iam service-accounts add-iam-policy-binding "$email" \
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
  *) echo "usage: REGION=<region> $0 base|gpu" >&2; exit 2 ;;
esac
