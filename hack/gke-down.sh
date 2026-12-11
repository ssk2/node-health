#!/usr/bin/env bash
# Tear down the GKE test bed.
#
#   hack/gke-down.sh         delete the GPU node pool only (stops the hourly
#                            GPU cost; everything else stays)
#   hack/gke-down.sh --all   also delete the cluster, the Spanner instance and
#                            its data, the evidence bucket and the registry
set -euo pipefail

ALL=""
[ "${1:-}" = "--all" ] && ALL=1
PROJECT="${PROJECT:-node-health-517400}"
REGION="${REGION:?set REGION, e.g. REGION=us-central1}"
ZONE="${ZONE:-${REGION}-a}"
CLUSTER="${CLUSTER:-node-health}"
SPANNER_INSTANCE="${SPANNER_INSTANCE:-node-health}"
BUCKET="${BUCKET:-${PROJECT}-evidence}"
REPO="${REPO:-node-health}"
GPU_POOL="${GPU_POOL:-gpu-h100}"

g() { gcloud --project "$PROJECT" --quiet "$@"; }
exists() { "$@" >/dev/null 2>&1; }

if exists g container node-pools describe "$GPU_POOL" --cluster "$CLUSTER" --zone "$ZONE"; then
  echo "== Deleting GPU pool ${GPU_POOL}"
  g container node-pools delete "$GPU_POOL" --cluster "$CLUSTER" --zone "$ZONE"
else
  echo "== No GPU pool ${GPU_POOL}"
fi

[ -n "$ALL" ] || { echo "GPU pool gone. Use --all to delete everything else."; exit 0; }

printf 'Delete cluster %s, Spanner instance %s (all data), bucket gs://%s and registry %s in %s? Type the project ID to confirm: ' \
  "$CLUSTER" "$SPANNER_INSTANCE" "$BUCKET" "$REPO" "$PROJECT"
read -r answer
[ "$answer" = "$PROJECT" ] || { echo "Not confirmed; nothing else deleted."; exit 1; }

exists g container clusters describe "$CLUSTER" --zone "$ZONE" &&
  g container clusters delete "$CLUSTER" --zone "$ZONE"
exists g spanner instances describe "$SPANNER_INSTANCE" &&
  g spanner instances delete "$SPANNER_INSTANCE"
exists g storage buckets describe "gs://${BUCKET}" &&
  g storage rm --recursive "gs://${BUCKET}"
exists g artifacts repositories describe "$REPO" --location "$REGION" &&
  g artifacts repositories delete "$REPO" --location "$REGION"
echo "Done. Service accounts and enabled APIs are left in place; they cost nothing."
