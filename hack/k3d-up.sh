#!/usr/bin/env bash
# Creates the local test bed: a k3d cluster with 1 server (the control plane
# pool) and 4 agents (the fake GPU pool), plus a local image registry.
#
# Agents register with the untested taint and the accelerator profile label,
# the same way a GKE GPU node pool would, so nothing schedules on them until
# the controller has run preflight.
#
# Usage: hack/k3d-up.sh
# Env:   CLUSTER (node-health), AGENTS (4), PROFILE (fake-h100-8),
#        REGISTRY_PORT (5111)
set -euo pipefail

CLUSTER="${CLUSTER:-node-health}"
AGENTS="${AGENTS:-4}"
PROFILE="${PROFILE:-fake-h100-8}"
REGISTRY_NAME="${CLUSTER}-registry"
REGISTRY_PORT="${REGISTRY_PORT:-5111}"
DOMAIN="nodehealth.mirendil.io"

for tool in k3d kubectl docker; do
  command -v "$tool" >/dev/null || { echo "error: $tool is not installed" >&2; exit 1; }
done
docker info >/dev/null 2>&1 || { echo "error: docker is not running" >&2; exit 1; }

if k3d cluster list "$CLUSTER" >/dev/null 2>&1; then
  echo "cluster $CLUSTER already exists; delete it with: k3d cluster delete $CLUSTER"
  exit 0
fi

k3d cluster create "$CLUSTER" \
  --servers 1 \
  --agents "$AGENTS" \
  --registry-create "${REGISTRY_NAME}:0.0.0.0:${REGISTRY_PORT}" \
  --k3s-node-label "${DOMAIN}/profile=${PROFILE}@agent:*" \
  --k3s-arg "--node-taint=${DOMAIN}/untested=true:NoSchedule@agent:*" \
  --wait

CONTEXT="k3d-${CLUSTER}"
kubectl --context "$CONTEXT" wait node --all --for=condition=Ready --timeout=120s
kubectl --context "$CONTEXT" get nodes \
  -L "${DOMAIN}/profile" \
  -o custom-columns='NAME:.metadata.name,PROFILE:.metadata.labels.nodehealth\.mirendil\.io/profile,TAINTS:.spec.taints[*].key'

cat <<MSG

Cluster ${CLUSTER} is up (kubectl context ${CONTEXT}).
Push images to localhost:${REGISTRY_PORT}/<component>:dev
Pods pull them as ${REGISTRY_NAME}:5000/<component>:dev
Delete with: k3d cluster delete ${CLUSTER}
MSG
