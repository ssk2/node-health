#!/usr/bin/env bash
# Inject a FAKE NVIDIA Xid into the kernel log of the GKE GPU node, to
# exercise the fault loop on real hardware.
#
#   hack/gke-inject-xid.sh <xid> [gpu-pci]
#   hack/gke-inject-xid.sh 79               # first GPU the driver is bound to
#   hack/gke-inject-xid.sh 63 0000:04:00
#
# Nothing is wrong with the GPU and nothing is done to it. The script runs a
# short privileged pod on the node that writes two lines to /dev/kmsg: a
# notice that a fake fault follows, and one line in the driver's own format,
#
#   NVRM: Xid (PCI:0000:04:00): 79, pid='<unknown>', name=<unknown>, GPU has fallen off the bus.
#
# node-monitor's kmsg detector reads it as it would the driver's. The kernel
# files a line written by a process under facility "user", not "kern", so
# the event is recorded with the attribute kmsg_origin=userspace.
#
# What follows is NOT fake. With deploy/helm/node-health/values-gke.yaml the
# controller acts on the event for real: Xid 79 quarantines the node, drains
# it and REBOOTS THE VM. The line also stays in the kernel log until the next
# boot, and the xid_clean preflight check fails while a HARD or SOFT Xid is
# there.
#
# The kubeconfig's current context is not used or changed: the target is
# CONTEXT, by default the context gcloud names for PROJECT/ZONE/CLUSTER.
set -euo pipefail

XID="${1:-}"
PCI="${2:-}"
PROJECT="${PROJECT:-node-health-517400}"
ZONE="${ZONE:-us-central1-a}"
CLUSTER="${CLUSTER:-node-health}"
CONTEXT="${CONTEXT:-gke_${PROJECT}_${ZONE}_${CLUSTER}}"
NAMESPACE="${NAMESPACE:-node-health}"
IMAGE="${IMAGE:-busybox:1.36}"
DOMAIN="node-health.io"

usage() {
  sed -n '2,8p' "$0" | sed 's/^# \{0,1\}//' >&2
  exit 2
}
[[ "$XID" =~ ^[0-9]{1,3}$ ]] || usage
if [[ -n "$PCI" && ! "$PCI" =~ ^[0-9a-fA-F]{4,8}:[0-9a-fA-F]{2}:[0-9a-fA-F]{2}$ ]]; then
  echo "gpu-pci must look like 0000:04:00 (domain:bus:device, as the driver logs it), got '$PCI'" >&2
  exit 2
fi
case "$CONTEXT" in
  gke_*) ;;
  *) echo "CONTEXT '$CONTEXT' is not a GKE context: this script is for the GKE node only (in k3d use nhctl inject)" >&2; exit 2 ;;
esac

command -v gke-gcloud-auth-plugin >/dev/null ||
  PATH="$PATH:$(gcloud info --format='value(installation.sdk_root)' 2>/dev/null)/bin"
k() { kubectl --context "$CONTEXT" "$@"; }

# The text the driver prints after the Xid number, for the ones the policy
# has rules for. Anything else gets the two fields every Xid line carries.
case "$XID" in
  79) TEXT="pid='<unknown>', name=<unknown>, GPU has fallen off the bus." ;;
  63) TEXT="pid='<unknown>', name=<unknown>, Row Remapper: New row marked for remapping, reset gpu to activate." ;;
  64) TEXT="pid='<unknown>', name=<unknown>, Row Remapper: Failed to remap row, reset gpu to activate." ;;
  48) TEXT="pid='<unknown>', name=<unknown>, An uncorrectable double bit error (DBE) has been detected on GPU in the framebuffer at partition 0, subpartition 0." ;;
  *) TEXT="pid='<unknown>', name=<unknown>" ;;
esac

nodes="$(k get nodes -l "${DOMAIN}/profile" -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}')"
NODE="${NODE:-$(printf '%s\n' "$nodes" | head -n1)}"
if [[ -z "$NODE" ]]; then
  echo "no node with the ${DOMAIN}/profile label in $CONTEXT" >&2
  exit 1
fi
state="$(k get node "$NODE" -o jsonpath="{.metadata.labels.${DOMAIN//./\\.}/state}")"

cat <<EOF
==============================================================================
  INJECTING A FAKE FAULT. The GPU is fine; this writes a made-up Xid line.

  cluster   $CONTEXT
  node      $NODE   (state now: ${state:-none})
  Xid       $XID
  GPU       ${PCI:-the first GPU bound to the nvidia driver}

  The controller will act on it FOR REAL (for Xid 79: quarantine, drain and
  reboot of this VM). CSP cases go to the in-cluster mock only.
==============================================================================
EOF

POD="inject-xid-$(date +%s)"
# The pod's script: find the GPU if none was named, then write the notice and
# the Xid line. "<4>" is the level (warning), as the driver logs an Xid.
read -r -d '' SCRIPT <<'EOS' || true
set -eu
pci="$PCI"
if [ -z "$pci" ]; then
  for d in /sys/bus/pci/drivers/nvidia/*:*; do
    [ -e "$d" ] || continue
    pci="$(basename "$d")"; pci="${pci%.*}"
    break
  done
fi
if [ -z "$pci" ]; then
  echo "no PCI device is bound to the nvidia driver on this node; name one as the second argument" >&2
  exit 1
fi
echo "<4>node-health: FAKE fault injection: the next NVRM Xid $XID line was written by hack/gke-inject-xid.sh, not by the driver" > /dev/kmsg
echo "<4>NVRM: Xid (PCI:$pci): $XID, $TEXT" > /dev/kmsg
echo "wrote to /dev/kmsg: NVRM: Xid (PCI:$pci): $XID, $TEXT"
EOS

overrides="$(cat <<EOF
{
  "apiVersion": "v1",
  "spec": {
    "restartPolicy": "Never",
    "nodeName": "$NODE",
    "tolerations": [{"operator": "Exists"}],
    "terminationGracePeriodSeconds": 0,
    "containers": [{
      "name": "inject",
      "image": "$IMAGE",
      "command": ["sh", "-c", $(printf '%s' "$SCRIPT" | python3 -c 'import json,sys; print(json.dumps(sys.stdin.read()))')],
      "env": [
        {"name": "XID", "value": "$XID"},
        {"name": "PCI", "value": "$PCI"},
        {"name": "TEXT", "value": $(printf '%s' "$TEXT" | python3 -c 'import json,sys; print(json.dumps(sys.stdin.read()))')}
      ],
      "securityContext": {"privileged": true},
      "volumeMounts": [{"name": "kmsg", "mountPath": "/dev/kmsg"}]
    }],
    "volumes": [{"name": "kmsg", "hostPath": {"path": "/dev/kmsg"}}]
  }
}
EOF
)"

cleanup() { k -n "$NAMESPACE" delete pod "$POD" --ignore-not-found --wait=false >/dev/null 2>&1 || true; }
trap cleanup EXIT
k -n "$NAMESPACE" run "$POD" --image "$IMAGE" --restart=Never \
  --labels "${DOMAIN}/fake-fault-injection=true" --overrides "$overrides" >/dev/null

phase=""
for _ in $(seq 1 60); do
  phase="$(k -n "$NAMESPACE" get pod "$POD" -o jsonpath='{.status.phase}' 2>/dev/null || true)"
  [[ "$phase" == Succeeded || "$phase" == Failed ]] && break
  sleep 2
done
k -n "$NAMESPACE" logs "$POD" 2>/dev/null || true
if [[ "$phase" != Succeeded ]]; then
  echo "injection pod $POD ended in phase '${phase:-unknown}'" >&2
  exit 1
fi
echo "injected at $(date -u +%Y-%m-%dT%H:%M:%SZ). Watch: kubectl --context $CONTEXT get node $NODE -L ${DOMAIN}/state -w"
