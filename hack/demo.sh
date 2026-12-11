#!/usr/bin/env bash
# The demo scenarios from docs/PLAN.md, against the k3d test bed.
#
#   make demo            create the cluster, deploy, wait for scenario 1
#   make dash            dashboard on http://localhost:8088
#   hack/demo.sh 2       Xid 63: degrade, GPU reset, re-test
#   hack/demo.sh 3       Xid 79 twice: reboot, then report to the CSP
#   hack/demo.sh 3b      swap the hardware under a node: retire and re-test
#   hack/demo.sh 5       bad memory found by preflight after a repair: straight to the CSP
#   hack/demo.sh 4       Xid 79 on three nodes at once: fleet brake
#   hack/demo.sh status  node states and machines
#
# Run 2, 3, 5, 4 in that order within 15 minutes: the brake in
# values-k3d.yaml allows two machines per 15 minutes, so the single faults
# go through (5 reuses the machine of 2) and scenario 4 trips it.
set -euo pipefail

CLUSTER="${CLUSTER:-node-health}"
NAMESPACE="${NAMESPACE:-node-health}"
CTX="k3d-${CLUSTER}"
NHCTL="${NHCTL:-bin/nhctl}"
node() { echo "k3d-${CLUSTER}-agent-$1"; }
k() { kubectl --context "$CTX" "$@"; }
inject() { "$NHCTL" inject "$(node "$1")" "${@:2}" --context "$CTX" --namespace "$NAMESPACE"; }
state() { k get node "$(node "$1")" -o jsonpath='{.metadata.labels.node-health\.io/state}'; }

# wait_state AGENT STATE [SECONDS]
wait_state() {
  local deadline=$((SECONDS + ${3:-120}))
  until [ "$(state "$1")" = "$2" ]; do
    [ "$SECONDS" -lt "$deadline" ] || { echo "  $(node "$1") is $(state "$1"), expected $2" >&2; return 1; }
    sleep 2
  done
  echo "  $(node "$1") is $2"
}

status() {
  k get nodes -L node-health.io/state
  echo
  k -n "$NAMESPACE" exec deploy/node-health-dash -- nhctl machines
}

case "${1:-}" in
  1)
    echo "Scenario 1: every new node is tested before it is trusted"
    for n in 0 1 2 3; do wait_state "$n" HEALTHY 240; done
    ;;
  2)
    echo "Scenario 2: Xid 63 (row remap pending) on agent-0, gpu3"
    inject 0 xid 63 --gpu 3
    echo "  expect HEALTHY -> DEGRADED -> REPAIRING (gpu_reset) -> UNTESTED -> HEALTHY"
    sleep 12
    wait_state 0 HEALTHY
    ;;
  3)
    echo "Scenario 3: Xid 79 (GPU fell off the bus) on agent-2, gpu2"
    inject 2 xid 79 --gpu 2
    echo "  expect QUARANTINED -> REPAIRING (reboot) -> UNTESTED -> HEALTHY"
    sleep 12
    wait_state 2 HEALTHY
    echo "It happens again inside the 30-day soak: the reboot budget is spent"
    inject 2 xid 79 --gpu 2
    wait_state 2 CSP_REPAIR
    echo "  reported to the CSP; the mock resolves the case in about 30s"
    ;;
  3b)
    echo "Scenario 3b: the provider swaps the host under agent-2"
    inject 2 new-identity
    echo "  expect the old machine RETIRED and a new machine UNTESTED -> HEALTHY"
    sleep 12
    wait_state 2 HEALTHY
    ;;
  5)
    echo "Scenario 5: agent-0 has bad memory, and a repair sends it back through preflight"
    inject 0 component 'memory_pattern:*'
    inject 0 xid 63 --gpu 3
    echo "  expect DEGRADED -> REPAIRING (gpu_reset) -> UNTESTED, then the memory stressor fails:"
    echo "  QUARANTINED -> CSP_REPAIR, with no local repair tried"
    wait_state 0 CSP_REPAIR
    echo "The provider replaces the memory; the mock resolves the case in about 30s"
    inject 0 clear
    sleep 12
    wait_state 0 HEALTHY
    ;;
  4)
    echo "Scenario 4: Xid 79 on three of four nodes at once"
    for n in 0 1 3; do inject "$n" xid 79 --gpu 5; done
    echo "  expect the fleet brake to trip and hold agent-1 and agent-3 in HEALTHY"
    sleep 20
    k -n "$NAMESPACE" logs deploy/node-health-controller --since=30s | grep -m2 'fleet brake' || true
    ;;
  status) status ;;
  *) sed -n '2,16p' "$0" | sed 's/^# \{0,1\}//'; exit 2 ;;
esac
