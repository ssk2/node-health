# Node health service design

Last updated: 2026-12-10. Delivery plan and infra checklist: [PLAN.md](PLAN.md).

## Summary

We build a closed-loop node health system for 8x H100 HGX nodes on Kubernetes: detect faults on the node, record them in Spanner against stable hardware IDs, drive each machine through an explicit state machine, and escalate to the CSP when local repair fails. Every node passes preflight before it takes work, and every repair decision is a pure function of the event history, so it can be replayed and audited.

**Goals**

- Catch hardware faults before a training job does, and keep bad nodes out of the scheduling pool.
- Make repair automatic for the common cases (reset GPU, reboot, recreate, RMA) with bounded retries and recidivism tracking.
- Key all history on the physical hardware (host serial, GPU serials, board/baseboard IDs), not the Kubernetes node name, which changes on every recreate.
- Keep accelerator-specific logic (XIDs, NVLink, DCGM) behind a plugin interface so TPU or Trainium can be added without touching the core state machine.

**Non-goals**

- Onboarding TPU or Trainium machines (the interfaces only).
- Reusable cluster-creation tooling.
- Job-level failure handling (checkpoint/restart) beyond surfacing which jobs were on a node when it failed.
- Alerting and paging. In production the fleet brake tripping and the controller being down should each raise an alert; for the demo, anything that needs a human shows as a flag on the dashboard.
- Filing real CSP cases. A case only ever goes to the mock CSP API; the real `reportHostAsFaulty` is never called. Local repairs do run for real, on GKE as in k3d, except `recreate` and evidence collection on GKE, which are recorded only: see "What runs for real".
- Operator hold (a flag that freezes automation on a machine while a human investigates). Useful in production, left out of the demo.
- Initial validation (burn-in) of newly delivered hardware. Early-life failures on the bathtub curve call for long acceptance testing before a node joins the fleet; preflight here is a fast gate, not a burn-in.
- A Pub/Sub or ingest buffer between node-monitor and Spanner. node-monitor writes directly with batching; a buffer is the scale-out path.

## Architecture

The core rule is **one writer per concern**: node-monitor only observes and reports, the controller is the only component that changes a machine's state, taints, or calls the CSP. That keeps the state machine auditable and makes the daemon safe to roll out fleet-wide.

```mermaid
flowchart LR
  subgraph GPU["GPU node · 8x H100"]
    NM["node-monitor (DaemonSet)<br/>kmsg, DCGM, NVML, sysfs"]
    PF["node-preflight (Job)<br/>DCGM diag, NCCL, checksum"]
  end
  K8S["Kubernetes API<br/>nodes, taints, Jobs"]
  subgraph CP["Control plane pool · CPU"]
    CTL["node-health-controller<br/>FSM, policy, actions<br/>single writer of state"]
    CSP["csp-mock<br/>reportHostAsFaulty"]
    DASH["node-health-dash"]
  end
  DB[("node-health-db · Cloud Spanner")]
  NM -- status --> K8S
  CTL -- taints, Jobs --> K8S
  K8S -- runs Job --> PF
  CTL -- report --> CSP
  NM -- events --> DB
  PF -- results --> DB
  CTL <-- state, actions --> DB
  DB -- reads --> DASH
```

node-monitor and preflight report into Spanner and node status; the controller reads that history and is the only writer of state, taints and CSP cases.

| Component | Runs as | Reads | Writes | Notes |
| --- | --- | --- | --- | --- |
| node-monitor | DaemonSet (privileged, hostPID, /dev/kmsg, DCGM socket) | kmsg (NVRM Xid lines), DCGM health watches and fields, NVML, journald (kubelet, containerd, fabricmanager), sysfs (PCIe AER, IB port counters), rasdaemon (MCE/EDAC) | Spanner `HealthEvents`; Kubernetes NodeConditions; Prometheus metrics | Detectors are plugins selected by accelerator type. Dedupes bursts (e.g. Xid 79 followed by dozens of follow-on errors) into one event with a count. |
| node-health-controller | Deployment, 2 replicas, leader-elected (controller-runtime) | Node objects, Spanner events (change stream or tail poll), preflight Job results | `Machines.state`, `StateTransitions`, `RepairActions`; taints, labels, cordon/drain; CSP API | Runs the per-machine FSM and the remediation policy. Actions are idempotent and resumable after a controller restart. If the controller is down, nothing changes state: bad nodes stay schedulable until it returns, node-monitor keeps writing events, and the controller resumes from a stored cursor (with the fleet brake on, so a backlog cannot drain the fleet). The dashboard shows the controller's last heartbeat. |
| node-preflight | Job per node, created by the controller from the node-monitor pod template (same host mounts and security context), run as the `node-preflight` service account | Node GPUs, NVLink, NICs | Spanner `PreflightRuns`; Job status | Gates the node via a startup taint. Same image runs as the post-repair check. |
| node-health-db | Cloud Spanner (GoogleSQL dialect) |  |  | Keyed on hardware identity, not node name. Change streams feed the controller and dashboards. Retention: raw events 400 days (row deletion policy); machines, devices, transitions, actions, preflight runs and CSP cases kept indefinitely, since they are small and carry the recidivism history. |
| node-health-dash | Deployment + Service | Spanner (read-only, stale reads) |  | Fleet state, machine timeline, a page per preflight run with every check result, XID heatmap, recidivism, CSP cases. |
| csp-mock | Deployment + Service |  | Its own in-memory or Spanner case store | Mirrors the GCE `reportHostAsFaulty` contract so the real API is a drop-in later. |
| nhctl | CLI (Go), run by operators and the demo script | Controller API | Controller API (quarantine, force preflight, retire); fault injector in k3d | Thin client, same calls as the dashboard buttons. Also drives fault injection for the test bed. |

**Extensibility.** Three interfaces carry everything accelerator-specific: `Detector` (turns raw signals into typed events), `PreflightSuite` (a list of checks with pass criteria), and `Action` (a repair step with preconditions and a verify step). An `AcceleratorProfile` (e.g. `nvidia-h100-sxm-8`) bundles the detectors, the preflight suite, the action set, and the policy rules for a machine type. The FSM, Spanner schema, CSP client and dashboard know nothing about XIDs. A TPU profile would add an ICI-link detector, a TPU preflight suite, and slice-aware actions, and nothing else. Each profile is a Go package (`pkg/profile/nvidia`) compiled into every binary and registered by name; its policy rules ship as a ConfigMap. A node's profile comes from a node pool label (`node-health.io/profile`), and node-monitor checks it against what NVML reports at startup.

**Topology.** Failure domains are modelled as a `TopologyGroup` (e.g. an NVLink domain, an A3 Mega placement block, a TPU slice). Policy can act on a group: on a TPU slice or a GB200 NVL72 rack, one bad host takes the whole group out of service. For 8x H100 HGX the group is the host itself, but the schema and the controller carry it from day one. In practice one bad GPU takes the whole host out of the training pool, because our training jobs use all 8 GPUs (open question 5).

**Write path.** For the demo, node-monitor writes to Spanner directly using Workload Identity, batching mutations every few seconds. At a few thousand nodes that is well inside Spanner's write capacity. A Pub/Sub buffer would decouple node-side writes from DB availability at larger scale; it is out of scope.

## Machine states

A machine has exactly one of seven states, stored in Spanner and mirrored to the node as a label (`node-health.io/state`) plus the taint for that state. Every path back to HEALTHY goes through UNTESTED, so no repaired machine takes work without passing preflight.

```mermaid
stateDiagram-v2
  [*] --> UNTESTED
  UNTESTED --> HEALTHY: preflight pass
  UNTESTED --> QUARANTINED: preflight fail
  HEALTHY --> DEGRADED: soft rule
  HEALTHY --> QUARANTINED: hard rule
  HEALTHY --> UNTESTED: node rejoined
  DEGRADED --> REPAIRING: drained or deadline
  DEGRADED --> QUARANTINED: escalation
  DEGRADED --> UNTESTED: node rejoined
  QUARANTINED --> REPAIRING: budget left
  REPAIRING --> QUARANTINED: failed or timeout
  REPAIRING --> UNTESTED: repair done, always re-test
  QUARANTINED --> CSP_REPAIR: budget spent
  CSP_REPAIR --> UNTESTED: repaired host returned
  CSP_REPAIR --> RETIRED: identity changed
  RETIRED --> [*]
```

Green is schedulable, amber is draining, red is evicted. Local repair loops between QUARANTINED and REPAIRING until the retry budget runs out, then the CSP takes over. Not drawn, to keep the diagram readable: `identity changed` leads to RETIRED from every other state, not only CSP\_REPAIR.

| State | Meaning | Kubernetes effect | Exits |
| --- | --- | --- | --- |
| UNTESTED | New, recreated, or just repaired. Preflight pending or running. | Taint `untested:NoSchedule` (registered at kubelet start) | HEALTHY on pass; QUARANTINED on fail |
| HEALTHY | In the schedulable pool. | No health taint; label `state=HEALTHY` | DEGRADED on a soft rule; QUARANTINED on a hard rule; UNTESTED if its node was deleted and the same hardware rejoins |
| DEGRADED | Usable, but a deferred action is owed (e.g. Xid 63 row remap needs a GPU reset; a NIC is flapping). | Taint `degraded:NoSchedule`; running pods finish | REPAIRING when idle or at the drain deadline; QUARANTINED on escalation; UNTESTED if its node was deleted and the same hardware rejoins |
| QUARANTINED | Hard fault. Waiting for the policy to pick an action. | Taint `quarantined:NoExecute`; pods evicted | REPAIRING if retry budget remains; CSP\_REPAIR if exhausted or the rule says go straight to the CSP |
| REPAIRING | A local action is in flight (GPU reset, reboot, recreate). | Cordoned; `quarantined:NoExecute` kept | UNTESTED on success; QUARANTINED on failure or timeout |
| CSP\_REPAIR | Reported to the CSP; waiting for host repair or replacement. | Cordoned; node may be deleted | UNTESTED when the same hardware returns; RETIRED if the node returns as different hardware |
| RETIRED | Terminal. The node this machine was on came back as different hardware. | None. The Node object now belongs to the replacement and is left alone. | None |

**Rules that keep it safe**

- **Fleet-wide brake.** The controller refuses to move more than N% of a pool (default 5%) into QUARANTINED or REPAIRING within a window. A driver bug or bad rollout looks like a mass hardware failure, and the brake halts automation and flags it on the dashboard instead of draining the fleet. The pool is the machines of one accelerator profile that have a node attached now; machines detached by a scale-down keep their rows but do not count, so a pool that shrinks does not keep its old allowance.
- **Retry budget per fault signature.** The budget is counted per (machine, signature) over a window, e.g. two reboots for the same Xid within 7 days, then CSP\_REPAIR. This is the "rebooted twice and the same error shows up, repair it" rule from the brief, expressed as data.
- **Identity change is a new machine.** node-monitor checks host and GPU serials at startup. If they differ from the Machine the node last mapped to (common after a GCE host repair, where the VM keeps its name), the old Machine is closed out as RETIRED, whatever state it was in, and a new Machine starts in UNTESTED. This is the only way to RETIRED: it is positive evidence the hardware is gone, and it is also the only replacement signal GCE gives, since `reportHostAsFaulty` returns an operation and never says "replaced". A machine that is merely absent is never retired. Serials live in Spanner (`Machines.host_serial`, `Devices.serial` and `Devices.uuid`). On cloud VMs the DMI host serial is virtual, so the identity check uses the set of GPU serials plus GCE's `physicalHost` attribute. Registering a machine is the one write node-monitor makes to `Machines`: for an identity it has not seen, it inserts the row in UNTESTED with its devices. It never changes the state of an existing row; closing out the old Machine is the controller's transition.
- **Check the attachment before touching a node.** Old and new hardware can share a node name, so a node name alone never authorises a write. Before any taint, label, cordon, drain, reboot or node deletion, the controller checks that `NodeAttachments` still maps that node to the machine it is acting for, and that the live Node object's UID is the one recorded there. If either differs, the node has moved on and the write is skipped. Retiring a machine never deletes a node.
- **Lost heartbeat.** A Node object that still exists but is NotReady past a grace period (default 10 minutes) raises a synthetic `host:node_unreachable` event and goes through the same policy as any other fault.
- **A deleted node is not a fault.** A scale-down or Spot preemption drains and deletes the Node object. The controller raises no event for a node that is gone or marked for deletion (a deletion timestamp, or the cluster autoscaler's `ToBeDeletedByClusterAutoscaler` taint), runs no ladder and counts nothing against the fleet brake. The machine keeps its state with `node_name` cleared, so its history stays with the hardware. The detach names the UID of the Node the controller saw deleted and only applies if the attachment still carries it, so a detach that arrives after the hardware has already registered again under a new Node does nothing. If the same hardware registers again, a machine that was HEALTHY or DEGRADED goes to UNTESTED and passes preflight again; one in any other state carries on where it was.

## Detection: candidate checks

Every check emits a typed event with a **signature** (e.g. `xid:79`, `nvlink:crc_rate`, `host:mce_uncorrected`), a severity, and the GPU or device it hit. Severity sets the default state change: **hard** goes to QUARANTINED, **soft** to DEGRADED, **info** is recorded only. The policy can override any default. Starting points below follow NVIDIA's [Xid catalog](https://docs.nvidia.com/deploy/xid-errors/analyzing-xid-catalog.html) guidance for H100 and need tuning against real fleet data.

### Signal sources and why each is there

The sources sit at different layers of the stack and overlap on purpose: push sources give speed, polled sources give completeness, and no single hang blinds node-monitor. Duplicates (e.g. the same Xid from kmsg and DCGM) are merged into one event.

| Source | What it is | Why we use it |
| --- | --- | --- |
| kmsg (`/dev/kmsg`) | Kernel log ring buffer, what `dmesg` shows | Push, immediate. The driver writes `NVRM: Xid` lines here. Keeps working when the driver or DCGM is wedged (Xid 79 often hangs NVML). Also carries MCE, PCIe AER and soft-lockup messages. |
| DCGM | NVIDIA's GPU health daemon and diagnostics | Structured health watches (ECC, NVLink, thermal, Xid) and counters without parsing text. Same engine runs `dcgmi diag` for preflight. |
| NVML | Library behind `nvidia-smi` | Direct reads of GPU count, row remaps, clock event reasons and serials. A call that hangs is itself a strong dead-GPU signal. |
| journald | systemd journal | Health of userspace daemons: kubelet, containerd, and fabric manager (NVSwitch SXid errors). |
| sysfs | Kernel counters under `/sys` | PCIe AER counts and InfiniBand/RoCE port error counters, which no GPU tool reports. |
| rasdaemon | Decoder for CPU and DIMM machine-check errors | Host memory and CPU faults, turned into readable events. |

### GPU: Xid events (from kmsg `NVRM: Xid` lines and DCGM `DCGM_FI_DEV_XID_ERRORS`)

| Xid | Meaning | NVIDIA guidance | Severity | Our default |
| --- | --- | --- | --- | --- |
| 13, 31 | Graphics engine exception; GPU memory page fault | Restart app | info | Attribute to the job. Escalate to soft only if 3+ distinct jobs hit the same GPU in 24h. |
| 43 | GPU stopped processing | Ignore | info | Record only. |
| 45 | Preemptive cleanup (follow-on) | n/a | info | Fold into the parent event. |
| 48 | Double-bit ECC | DBE workflow | hard | GPU reset, then expect Xid 63 and verify the remap. |
| 63 | Row remap recorded (pending) | Reset GPU, deferred | soft | DEGRADED; reset GPU when idle. |
| 64 | Row remap failure | Reset GPU; contact support | hard | CSP\_REPAIR directly. The bank is out of spare rows. |
| 74 | NVLink error | NVLink workflow | hard | GPU reset; on repeat, reboot (restarts fabric manager); then CSP. |
| 79 | GPU fallen off the bus | Contact support | hard | One reboot to collect evidence; on repeat within 7 days, CSP. |
| 92 | High single-bit ECC rate | Ignore; contact support | soft | Watch; DEGRADED if remaps are also pending. |
| 94 | Contained ECC error | Restart app | info | Count per GPU; feeds recidivism. |
| 95 | Uncontained ECC error | Reset GPU | hard | GPU reset. |
| 119, 120 | GSP RPC timeout; GSP error | Reset GPU or reboot | hard | Reboot (GPU reset often does not clear GSP state); on repeat, CSP. |
| 154 | GPU recovery action changed | Overrides others in burst | per action | Parse the recovery action the driver reports and use it in place of the rule above. |

### GPU: polled health (DCGM health watches, NVML)

| Check | Severity | Notes |
| --- | --- | --- |
| Visible GPU count below 8, or `nvidia-smi` / NVML call hangs past 30s | hard | Most reliable single signal of a dead GPU or driver. |
| Remapped rows: pending > 0, failure flag set | soft / hard | Polled twin of Xid 63 / 64; catches events missed while the daemon was down. |
| NVLink: link down, or CRC / replay / recovery counter rate above baseline | hard / soft | Rate, not absolute count. Counters reset on driver reload. |
| NVSwitch SXid errors, fabric manager not running | hard | HGX H100 cannot run multi-GPU work without fabric manager. |
| Clock event reasons: HW slowdown, HW thermal, power brake, sustained | soft | Points at cooling or power delivery. Shows up as stragglers, not crashes. |
| PCIe link below Gen5 x16, or replay counter rising | soft | Downtrained links halve host-device bandwidth silently. |
| ECC disabled, persistence mode off, unexpected MIG mode | hard | Config drift. Fails preflight. |
| Driver, VBIOS, fabric manager, or CUDA compat version differs from the golden set | soft | Catches partial rollouts. |

### Host and non-GPU

| Check | Source | Severity |
| --- | --- | --- |
| Uncorrectable MCE or EDAC memory error; correctable rate above threshold | rasdaemon, kmsg | hard / soft |
| PCIe AER fatal or non-fatal uncorrectable | kmsg, sysfs AER counters | hard |
| RDMA NIC: expected count missing, port not ACTIVE, `link_downed` or `symbol_error` rising | sysfs `/sys/class/infiniband`, ethtool | hard / soft |
| GPUDirect RDMA path missing (`nvidia-peermem` or dma-buf not available) | lsmod, preflight | hard |
| Kernel soft lockup, hung task, RCU stall | kmsg | hard |
| Local NVMe errors, filesystem remounted read-only, root or image disk over 90% | kmsg, smartctl, statfs | hard / soft |
| kubelet or containerd unhealthy, PLEG not healthy | kubelet healthz, journald | hard |
| Clock skew over 100 ms | chrony | soft |
| Shared filesystem mount stale (NFS, Lustre, GCS FUSE) | stat with timeout | soft |
| CSP maintenance notice for this host | GCE metadata `maintenance-event` | soft (drain ahead of it) |
| Node NotReady past grace period | Kubernetes API (controller side) | hard |

## Remediation: actions and policy

Remediation is an **escalation ladder per fault signature**, written as data. The controller picks the matching rule, counts prior attempts of each rung for that (machine, signature) in the window, and runs the first rung with budget left. An attempt only counts as a fix if the machine passes preflight and stays clean for a soak period set per rule (default 24h; intermittent faults such as Xid 79 or NVLink errors use 7 to 30 days); a recurrence inside the soak climbs the ladder.

### Core actions (every accelerator type)

| Action | What it does | Verify |
| --- | --- | --- |
| `cordon` / `taint` | Applies the state's taint and label | Node object reflects it |
| `drain` | Evicts pods, respecting PDBs, with a deadline; force after deadline for QUARANTINED | No non-DaemonSet pods left |
| `collect_evidence` | Snapshots logs and diagnostics to GCS before anything destructive | Bundle uploaded, URI on the action row |
| `reboot` | Soft reboot via a privileged one-shot Job on the node (`node-monitor host-reboot`): an orderly `systemctl reboot` of a real host, a container restart in k3d. The Job refuses unless its guards pass (see "What runs for real"). Falls back to CSP hard reset if the node is unreachable (not built) | The Job runs again after the restart and finds its tmpfs marker gone and its on-disk marker still there; node Ready |
| `recreate` | Deletes the VM so the managed instance group recreates it from the golden image. In k3d: deletes the Node object and restarts the node's container, so the kubelet registers a fresh Node. On GKE it is recorded and not run: a deleted Spot H100 VM may not get its capacity back | New node registers, enters UNTESTED |
| `run_preflight` | Creates the preflight Job for the node | Job result recorded |
| `csp_report` | Opens a CSP case with fault reason and evidence; polls it | Case ID recorded; case reaches a terminal state |
| `notify` | Sets a needs-human flag shown on the dashboard | Delivered |
| `retire` | Marks the Machine RETIRED. Never touches the Node object, which by then belongs to other hardware | Machine is RETIRED |

### What runs for real

Dry-run is the default: with `NODE_HEALTH_DRY_RUN` unset the controller records every repair and runs none, and each environment's values file switches real actions on explicitly.

| Action | k3d (`values-k3d.yaml`) | GKE (`values-gke.yaml`) |
| --- | --- | --- |
| `cordon`, `taint`, `drain` | Real | Real |
| `run_preflight` | Real (fake profile) | Real (NVIDIA profile, on the GPU) |
| `reboot` | Real: restarts the k3d node's container (`controller.infra: k3d`) | Real: orderly reboot of the VM (`controller.infra: host`) |
| `gpu_reset` | Real against the fake GPUs | Real: `nvidia-smi --gpu-reset` (`NODE_HEALTH_NVIDIA_ALLOW_REPAIR=true`) |
| `recreate` | Real: Node object deleted, container restarted | Recorded only. Deleting the VM of a Spot H100 node risks not getting the capacity back |
| `collect_evidence` | Recorded only | Recorded only |
| `csp_report` | Mock CSP | Mock CSP. The controller has no client for the real GCE API |
| `notify`, `retire` | Real (rows in the store) | Real |

**Guards on a real reboot.** The reboot is a Job on the node running `node-monitor host-reboot`, which refuses unless all of these hold:

- The controller is not in dry-run and its infra kind is `host`; an unknown kind stops the controller at start.
- The Job carries `NODE_HEALTH_ALLOW_REBOOT=host`. There is no default, and the k3d value does not pass on a real host (nor `host` on a k3d node or any Docker container).
- The pod runs on the node it was told to reboot: `NODE_NAME` equals the pod's own `spec.nodeName` from the downward API.
- Just before rebooting, the Node object carries the `node-health.io/profile` label and `node-health.io/state=REPAIRING`: only a node this system manages, and only while the controller has it cordoned and drained for a repair.
- The controller checks the node attachment (machine, node name, Node UID) before it creates the Job, as for every node write.

The reboot itself is `systemctl reboot` on the host, reached through PID 1's root from a privileged pod in the host's PID namespace, so the kubelet gets its graceful shutdown period; the kernel reboot call is the fallback. It needs no cloud API and no IAM. The Job leaves one marker on disk (`/var/lib/node-health/reboot`, which survives a reboot on Container-Optimized OS) and one on tmpfs (`/run`), and succeeds only on a later run that finds the tmpfs marker gone; the action is done when the Node is Ready again.

**Guards on a real GPU reset.** Two switches set in two places must agree: the controller is not in dry-run, so it creates the action Job and sets `NODE_HEALTH_DRY_RUN=false` on it (a Job without the variable is a dry run), and the node pool's environment carries `NODE_HEALTH_NVIDIA_ALLOW_REPAIR=true`. The precheck refuses while any compute process holds a GPU.

**Injecting a fault on real hardware.** `hack/gke-inject-xid.sh <xid> [gpu-pci]` appends a line in the driver's format to a file on the node, which the NVIDIA profile's `xid-inject` detector tails and runs through the same Xid parser as the kernel log. The detector exists only where `NODE_HEALTH_NVIDIA_XID_INJECT_FILE` is set (the GKE values), and its events carry `kmsg_origin=injected`. The fault is fake; what the controller then does is not. The injection does not go through `/dev/kmsg` because that turned out to be unsafe on GCE: an Xid 79 line written to the kernel log of the Spot `a3-highgpu-1g` node got the VM preempted by Compute Engine about four seconds later, twice out of two tries (2026-12-11; the instance's `preempted` metadata flipped before our own reboot Job had started, and the instance group replaced the VM with different hardware). We do not know what on Google's side reads the line. It also means the kernel log of a GCE GPU node is watched by more than us: a real Xid 79 there may take the VM away before the ladder's reboot runs, in which case the machine is detached and the replacement registers as a new machine. An Xid line a process does write to `/dev/kmsg` is still acted on, and marked `kmsg_origin=userspace` (the kernel files it under facility user, never kern).

### NVIDIA H100 actions (in the `nvidia-h100-sxm-8` profile)

| Action | What it does | Verify |
| --- | --- | --- |
| `gpu_reset` | Stops GPU clients (DCGM, persistence daemon), runs `nvidia-smi -r`, restarts clients | Row remap pending cleared; DCGM health passes |
| `restart_fabric_manager` | Restarts `nvidia-fabricmanager` | FM running; NVLink topology complete |
| `reload_driver` | Unloads and reloads the NVIDIA kernel modules | All 8 GPUs visible; versions match golden |
| `nvidia_bug_report` | Runs `nvidia-bug-report.sh`; used by `collect_evidence` | Archive uploaded |
| `dcgm_diag` | Targeted DCGM diagnostic on the suspect GPU | Pass at the requested level |

### Example rules

```yaml
profile: nvidia-h100-sxm-8
rules:
  - name: xid-79-fallen-off-bus
    soak: 720h   # intermittent; watch for 30 days
    match: { signature: "xid:79" }
    state: QUARANTINED
    ladder:
      - { action: reboot, max: 1, window: 168h }
      - { action: csp_report, reason: UNRECOVERABLE_GPU_ERROR }
  - name: row-remap-pending
    soak: 168h
    match: { signature: "xid:63" }
    state: DEGRADED
    drainDeadline: 12h
    ladder:
      - { action: gpu_reset, max: 2, window: 720h }
      - { action: csp_report, reason: CHIP_ERROR }
  - name: row-remap-failure
    match: { signature: "xid:64" }
    state: QUARANTINED
    ladder:
      - { action: csp_report, reason: CHIP_ERROR }
  - name: preflight-sdc
    match: { signature: "preflight:matmul_checksum_mismatch" }
    state: QUARANTINED
    ladder:
      - { action: reboot, max: 1, window: 168h }
      - { action: csp_report, reason: SILENT_DATA_CORRUPTION }
  - name: node-software-unhealthy   # kubelet, containerd, PLEG
    match: { signature: "host:kubelet_unhealthy" }
    state: QUARANTINED
    ladder:
      - { action: reboot, max: 1, window: 24h }
      - { action: recreate, max: 1, window: 168h }
      - { action: notify }   # software or image problem, not a CSP case
  - name: node-config-drift   # driver/VBIOS mismatch, ECC off, disk read-only
    match: { signature: "host:config_drift" }
    state: QUARANTINED
    ladder:
      - { action: recreate, max: 1, window: 168h }
      - { action: notify }
  - name: node-unreachable   # Node object exists but NotReady past the grace period
    soak: 168h
    match: { signature: "host:node_unreachable" }
    state: QUARANTINED
    ladder:
      - { action: reboot, max: 1, window: 168h }   # CSP hard reset, since the node cannot be reached
      - { action: csp_report, reason: PERFORMANCE }
```

When several events land in one burst, the highest-severity rule wins, and an Xid 154 recovery action overrides the Xid rules. `collect_evidence` runs implicitly before `reboot`, `recreate` and `csp_report`, so a CSP case always carries logs from the failure, not from a clean reboot. Rules live in a ConfigMap, are validated at load, and their version is stored on every action row so any decision can be replayed.

## Spanner schema

Everything about a machine is interleaved under `Machines`, keyed by a random UUID so writes spread across splits and a machine's whole history is one locality group. Time-ordered child keys use `event_time DESC` so "latest N events" is a prefix scan. Node name is an attribute, never a key: nodes come and go, hardware stays.

```sql
CREATE TABLE Machines (
  machine_id        STRING(36) NOT NULL,   -- UUIDv4
  accelerator_profile STRING(64) NOT NULL, -- e.g. nvidia-h100-sxm-8
  host_serial       STRING(128),
  csp               STRING(16),            -- gcp, aws, mock
  csp_instance_id   STRING(128),
  csp_physical_host STRING(256),           -- GCE resourceStatus.physicalHost
  zone              STRING(64),
  topology_group_id STRING(64),
  identity_key      STRING(MAX) NOT NULL,  -- store.IdentityKey of the hardware; what "same machine" means
  node_name         STRING(253),           -- last node this hardware ran as; current mapping is NodeAttachments
  state             STRING(16) NOT NULL,
  state_version     INT64 NOT NULL,        -- optimistic concurrency for the FSM
  state_since       TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp = true),  -- commit time of the latest transition
  first_seen        TIMESTAMP NOT NULL,
  last_heartbeat    TIMESTAMP,
  updated_at        TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp = true),
) PRIMARY KEY (machine_id);

CREATE UNIQUE INDEX MachinesByIdentity ON Machines(identity_key);  -- one row per piece of hardware, checked in the registering transaction
CREATE INDEX MachinesByState ON Machines(accelerator_profile, state) STORING (node_name, state_since);
CREATE NULL_FILTERED INDEX MachinesByInstance ON Machines(csp, csp_instance_id);  -- lookup; an instance outlives its hardware
CREATE NULL_FILTERED INDEX MachinesBySerial ON Machines(host_serial);  -- lookup; not unique across retired epochs

-- Which machine is on each node right now. Machines is the history of the
-- hardware; this is the only place a node or instance maps to one machine.
CREATE TABLE NodeAttachments (
  node_name       STRING(253) NOT NULL,
  node_uid        STRING(36) NOT NULL,   -- Kubernetes Node UID; changes when the Node object is recreated
  machine_id      STRING(36) NOT NULL,
  csp             STRING(16),
  csp_instance_id STRING(128),
  attached_at     TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp = true),
) PRIMARY KEY (node_name);

CREATE UNIQUE INDEX AttachmentsByMachine ON NodeAttachments(machine_id);
CREATE UNIQUE NULL_FILTERED INDEX AttachmentsByInstance ON NodeAttachments(csp, csp_instance_id);

CREATE TABLE Devices (
  machine_id   STRING(36) NOT NULL,
  device_id    STRING(32) NOT NULL,  -- gpu0..gpu7, nic0..nic7, nvswitch0..
  kind         STRING(16) NOT NULL,  -- GPU, NIC, NVSWITCH, CPU, DIMM
  serial       STRING(128),
  uuid         STRING(64),           -- GPU-xxxxxxxx
  pci_bus_id   STRING(32),
  model        STRING(64),
  firmware     STRING(64),           -- VBIOS / NIC FW
  first_seen   TIMESTAMP NOT NULL,
  last_seen    TIMESTAMP NOT NULL,
) PRIMARY KEY (machine_id, device_id),
  INTERLEAVE IN PARENT Machines ON DELETE CASCADE;

CREATE INDEX DevicesBySerial ON Devices(kind, serial);  -- follow a part across hosts

CREATE TABLE HealthEvents (
  machine_id     STRING(36) NOT NULL,
  event_time     TIMESTAMP NOT NULL,
  event_id       STRING(36) NOT NULL,
  source         STRING(32) NOT NULL,  -- node-monitor, preflight, controller
  signature      STRING(64) NOT NULL,  -- xid:79, nvlink:crc_rate, host:mce_uncorrected
  severity       STRING(8)  NOT NULL,  -- HARD, SOFT, INFO
  device_id      STRING(32),
  xid            INT64,
  burst_count    INT64 NOT NULL DEFAULT (1),
  message        STRING(MAX),
  attributes     JSON,                 -- raw fields, counters, pid, etc.
  node_name      STRING(253),
  workloads      JSON,                 -- pods/jobs on the node at event time
  driver_version STRING(32),
  ingested_at    TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp = true),
) PRIMARY KEY (machine_id, event_time DESC, event_id),
  INTERLEAVE IN PARENT Machines ON DELETE CASCADE,
  ROW DELETION POLICY (OLDER_THAN(event_time, INTERVAL 400 DAY));

CREATE INDEX EventsBySignature ON HealthEvents(signature, event_time DESC) STORING (severity, device_id);
-- Ingest order, for the controller's tail poll. The key only ever grows, so
-- writes land on the index's last split: fine at a few thousand nodes, and
-- the place to add a shard prefix (or switch to the change stream) beyond.
CREATE INDEX EventsByIngest ON HealthEvents(ingested_at, machine_id, event_id);

CREATE TABLE StateTransitions (
  machine_id        STRING(36) NOT NULL,
  transition_time   TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp = true),
  from_state        STRING(16) NOT NULL,
  to_state          STRING(16) NOT NULL,
  rule_name         STRING(128),
  policy_version    STRING(64),
  trigger_event_id  STRING(36),
  actor             STRING(128) NOT NULL,  -- controller or user email
  reason            STRING(MAX),
) PRIMARY KEY (machine_id, transition_time DESC),
  INTERLEAVE IN PARENT Machines ON DELETE CASCADE;

CREATE TABLE RepairActions (
  machine_id     STRING(36) NOT NULL,
  action_id      STRING(36) NOT NULL,
  signature      STRING(64) NOT NULL,  -- what the ladder is counting against
  rule_name      STRING(128) NOT NULL,
  rung           INT64 NOT NULL,
  action         STRING(64) NOT NULL,  -- reboot, gpu_reset, csp_report, ...
  status         STRING(16) NOT NULL,  -- PENDING, RUNNING, SUCCEEDED, FAILED, TIMED_OUT
  created_at     TIMESTAMP NOT NULL,
  finished_at    TIMESTAMP,
  soak_passed_at TIMESTAMP,            -- null until clean for the soak period
  evidence_uri   STRING(MAX),
  error          STRING(MAX),
  policy_version STRING(64) NOT NULL,
) PRIMARY KEY (machine_id, action_id),
  INTERLEAVE IN PARENT Machines ON DELETE CASCADE;

CREATE TABLE PreflightRuns (
  machine_id    STRING(36) NOT NULL,
  run_id        STRING(36) NOT NULL,
  trigger       STRING(16) NOT NULL,  -- NEW, POST_REPAIR, PERIODIC, MANUAL
  suite_version STRING(64) NOT NULL,
  started_at    TIMESTAMP NOT NULL,
  finished_at   TIMESTAMP,
  result        STRING(16),           -- PASS, FAIL, ERROR
) PRIMARY KEY (machine_id, run_id),
  INTERLEAVE IN PARENT Machines ON DELETE CASCADE;

-- One row per check and device. A check that could not run leaves a node-level row with
-- passed = false and details.error saying why; it raises no event.
CREATE TABLE PreflightResults (
  machine_id STRING(36) NOT NULL,
  run_id     STRING(36) NOT NULL,
  check_name STRING(64) NOT NULL,     -- dcgm_diag_r2, nccl_allreduce, matmul_checksum
  device_id  STRING(32) NOT NULL,     -- '*' for node-level checks
  passed     BOOL NOT NULL,
  value      FLOAT64,
  threshold  FLOAT64,
  unit       STRING(16),
  details    JSON,
) PRIMARY KEY (machine_id, run_id, check_name, device_id),
  INTERLEAVE IN PARENT PreflightRuns ON DELETE CASCADE;

CREATE TABLE CspCases (
  case_id       STRING(36) NOT NULL,
  machine_id    STRING(36) NOT NULL,
  csp           STRING(16) NOT NULL,
  csp_case_ref  STRING(128),          -- operation or ticket ID from the CSP
  fault_reason  STRING(32) NOT NULL,  -- PERFORMANCE, SILENT_DATA_CORRUPTION, UNRECOVERABLE_GPU_ERROR, CHIP_ERROR
  status        STRING(16) NOT NULL,  -- OPEN, ACKNOWLEDGED, IN_REPAIR, RESOLVED, REJECTED
  opened_at     TIMESTAMP NOT NULL,
  updated_at    TIMESTAMP NOT NULL,
  resolved_at   TIMESTAMP,
  resolution    STRING(MAX),
  evidence_uri  STRING(MAX),
) PRIMARY KEY (case_id);

CREATE INDEX CasesByMachine ON CspCases(machine_id, opened_at DESC);
CREATE INDEX OpenCases ON CspCases(status, opened_at);

-- One row per controller deployment: how far it has read the event stream,
-- when it last ran, and whether the fleet brake is on. The dashboard reads it.
CREATE TABLE ControllerState (
  controller_id      STRING(64) NOT NULL,   -- one per cluster, e.g. the cluster name
  cursor_ingested_at TIMESTAMP,             -- position in HealthEvents ingest order
  cursor_machine_id  STRING(36),
  cursor_event_id    STRING(36),
  leader             STRING(253),           -- pod name of the current leader
  last_heartbeat     TIMESTAMP NOT NULL,
  brake_tripped_at   TIMESTAMP,             -- null while the fleet brake is off
  brake_reason       STRING(MAX),
  updated_at         TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp = true),
) PRIMARY KEY (controller_id);

CREATE CHANGE STREAM HealthStream FOR HealthEvents, PreflightRuns, CspCases;
```

**Current mapping versus history.** A VM instance and its node name can outlive the hardware under them: after a GCE host repair the same instance ID comes back on different GPUs. So `Machines` allows many rows per instance and per node name, one per piece of hardware that has ever been there, and `NodeAttachments` holds the single current one. What is unique in `Machines` is `identity_key`, the hardware identity as one string (the host serial, or on a cloud VM the CSP physical host plus the sorted GPU serials), which is how a registration finds its row. When node-monitor registers, one transaction resolves the hardware identity to a `Machines` row (inserting it if new) and points the node's attachment at it. If the attachment pointed at another machine, that machine is now displaced: it is not RETIRED yet, but no node maps to it, and the controller retires it with `identity_changed`.

**Concurrency.** The controller updates `Machines.state` in a read-write transaction that checks `state_version`, inserts the `StateTransitions` row and any `RepairActions` row in the same commit. Two controller replicas, or a controller and a human in the dashboard, cannot race a machine into two states.

**Controller state.** The controller saves its event cursor, a heartbeat and the fleet brake's status in `ControllerState` as it works. After a restart it resumes from the cursor, reading `HealthEvents` in ingest order through `EventsByIngest`. Events written in one commit share a commit timestamp, so the cursor is the triple (ingested\_at, machine\_id, event\_id). The dashboard shows the heartbeat age and the brake, which is how a stopped controller or a tripped brake becomes visible without alerting.

**Migrations.** The DDL above is `pkg/store/schema/0001_init.sql`; later changes are added as further numbered files. A binary started with `NODE_HEALTH_STORE_MIGRATE=true` applies the files a database does not have yet and records each by name in a `SchemaMigrations` table, which it creates itself. On the Spanner emulator it also creates the instance and database.

**Recidivism** is a query, not a table: repair cycles per machine (and per GPU serial through `DevicesBySerial`) over 30 and 90 days, where a cycle is a HEALTHY to QUARANTINED transition. If the dashboard needs it fast at fleet scale we add a nightly rollup table.

## Preflight and scheduling

Nodes register with the taint `node-health.io/untested=true:NoSchedule` (node pool taint, so it is present before the scheduler ever sees the node). The controller creates a preflight Job pinned to the node that tolerates only that taint. On PASS the controller removes the taint and labels the node HEALTHY; on FAIL the failing check becomes a `preflight:*` event and goes through the normal policy.

**Assumption: preflight always runs** on every entry to UNTESTED (new node, any repair, CSP return), with no skip path. This is likely to become tunable per profile and per trigger, because preflight time is GPU time not spent on training. A lighter suite after a soft action (e.g. a GPU reset for Xid 63) or a skip for a node returning within minutes could trade a little detection for more usable capacity. The right setting comes from fleet data: how often a short suite misses faults that a full one catches.

**Gating in the scheduling loop.** Taints are the hard gate and need no cooperation from workloads. Two softer layers sit on top:

- Training jobs carry a required nodeAffinity on `node-health.io/state=HEALTHY`, which also protects against a node whose taint was removed by hand.
- If the cluster uses Kueue, a custom AdmissionCheck can hold a gang-scheduled workload until enough HEALTHY nodes exist for the whole gang, instead of letting it land partially.

**Suite v1 (fast, around 10 minutes, runs on every UNTESTED entry)**

| Check | What it catches | Pass criterion |
| --- | --- | --- |
| Inventory | Missing GPUs or NICs, wrong driver/VBIOS/FM versions, ECC off | Exact match to the profile's golden manifest |
| DCGM diag level 2 | PCIe, memory, basic compute and NVLink faults | All tests pass |
| Row remap and ECC counters | Pending remaps, remap failure, volatile DBE | Zero |
| Matmul with checksum | Silent data corruption | Bit-exact against a reference result per GPU |
| Intra-node NCCL all-reduce (nccl-tests) | NVLink or NVSwitch degradation | Bus bandwidth within X% of fleet baseline |
| GPU-to-NIC bandwidth (ib\_write\_bw or TCPX test) | GPUDirect RDMA path and NIC health | Within X% of baseline per NIC |

Thresholds are relative to a fleet baseline stored per profile, not hard-coded numbers, so they survive driver upgrades. The component suite adds targeted stressors in the extended preflight, which `NODE_HEALTH_PREFLIGHT_SUITE=extended` selects for every run (the chart's `preflight.suite`; on in k3d). The stressors run after the profile's own checks, and each host failure has a rule in the seeded policy: wrong answers from a CPU core, memory or the scratch disk go straight to the provider, and a slow component gets one reboot first. The GPU failures have no rules yet. It is one Rust binary, `node-component-preflight` (`preflight-rs/`, the one part not written in Go, because it is the part that stresses hardware), which prints a versioned JSON report; `pkg/preflight/component` runs it and turns each stressor into a preflight check, so a failure is a `preflight:<failure>` event like any other. The host stressors need no GPU: `cpu_compute` (the same integer and floating-point workload on every pinned core, each digest compared with the others and with an embedded known answer, so a core that corrupts data silently fails as `cpu<N>`, plus per-core throughput against the median), `memory_pattern` (walking ones, address-in-address and seeded random patterns with their inverses, reporting miscompares and bandwidth) and `storage_scratch` (write, fsync, read back and compare a scratch file, reporting throughput). The GPU stressors test every GPU the driver lists, as `gpu<N>`: `gpu_hbm_bandwidth` (the same patterns over 90% of each GPU's memory, written and verified by kernels on the GPU, then a timed device-to-device copy: miscompares with offset and bit, and bandwidth), `gpu_tensor_core` (the matmul with checksum of suite v1: an integer, f64 and f32 matmul whose digest must match a known answer computed on a CPU and the other GPUs, cycle after cycle, so silent corruption fails as `gpu_digest_mismatch`, plus throughput against peers), `gpu_power_thermal_soak` (every GPU at full load for the soak time while NVML is sampled, failing on thermal or power throttling, the slowdown temperature, a GPU drawing far less power than its peers, a throughput drop, or a wrong digest under heat), `gpu_nvlink_bandwidth` (verified peer-to-peer copies between every pair of GPUs) and `gpu_dcgm_diag` (`dcgmi diag`, mapped per GPU). They use no CUDA toolkit: the binary loads the driver's own `libcuda.so.1` and `libnvidia-ml.so.1` at run time and hands the driver its kernels as embedded PTX. That needs a dynamically linked binary, so the crate is built twice: a static musl binary in the node-health image, which runs the host stressors, and a glibc binary in the `component-preflight` image, which runs them all on a GPU node. A stressor that cannot run where it is asked for (no driver or GPU, the static build, one GPU for the pair test, no dcgmi) is a check error (run result ERROR), never a pass. On a real H100 the first three have run: the GPU's digests equal the CPU's bit for bit, floats included, and the soak holds about 660 W of the 700 W limit. The pair test and the DCGM wrapper have only been tested against a fake backend and fixtures, the float matmul exercises the SMs' ordinary datapaths rather than the tensor cores as such (FP8 and BF16 GEMM need cuBLAS), and NVLink error counters are not read. No profile includes the component suite yet (the NVIDIA profile's `matmul_checksum` slot is where `gpu_tensor_core` would go, mapping `gpu_digest_mismatch` to the seeded `matmul_checksum_mismatch` rule), and the fleet-baseline thresholds for bandwidth and throughput are parameters with no stored baseline behind them.

**Periodic preflight (out of scope).** Preflight runs only when a machine enters UNTESTED: new, after a repair, or back from the CSP. Nothing re-tests a HEALTHY machine on a schedule, so a fault that raises no event and appears between repairs, such as intermittent silent data corruption or a slowing NVLink, is caught only by the next preflight or by a user report. The fix would be to rerun the suite on idle HEALTHY nodes on a slow cadence; the `PERIODIC` trigger value is reserved for it and nothing sets it.

## Mock CSP API

The mock copies the shape of GCE's real fault-reporting call, [`instances.reportHostAsFaulty`](https://docs.cloud.google.com/sdk/gcloud/reference/compute/instances/report-host-as-faulty), so swapping in the real API later is a config change. The controller talks to a `CspClient` interface with `gcp` and `mock` implementations.

| Method | Path | Body / response |
| --- | --- | --- |
| POST | `/compute/v1/projects/{project}/zones/{zone}/instances/{instance}/reportHostAsFaulty` | `{"disruptionSchedule": "IMMEDIATE" or "FUTURE", "faultReasons": [{"behavior": "UNRECOVERABLE_GPU_ERROR", "description": "xid 79 x2 in 7d"}]}` returns an Operation |
| GET | `/compute/v1/projects/{project}/zones/{zone}/operations/{op}` | `{"status": "PENDING" or "RUNNING" or "DONE", "error": ...}` |
| GET | `/mock/v1/cases?status=OPEN` | Mock-only: list cases for the dashboard |
| POST | `/mock/v1/cases/{id}:resolve` | Mock-only: force an outcome during a demo |
| GET, PUT | `/mock/v1/config` | Mock-only: delays, outcome mix, error rate |

The real behaviors are `BEHAVIOR_UNSPECIFIED`, `PERFORMANCE`, `SILENT_DATA_CORRUPTION`, `UNRECOVERABLE_GPU_ERROR` and `CHIP_ERROR`. Our rules map onto them directly.

**Simulated outcomes**, chosen by weighted config so the demo shows every path:

- **Repaired in place.** Same host serial and GPU serials come back; machine goes to UNTESTED.
- **Host replaced.** The VM returns on a host with new serials. node-monitor detects the identity change, the old Machine is RETIRED and a new one starts UNTESTED.
- **No fault found.** The CSP rejects the case. The machine stays in CSP\_REPAIR with a `notify` to a human, because automatic re-entry is how a bad host bounces forever.
- **API error or timeout.** Exercises retry with backoff and idempotency (one open case per machine).

## Dashboard

node-health-dash is a small Go server rendering server-side HTML (htmx for live refresh), reading Spanner with 10-second stale reads so it never contends with the controller. Grafana stays the home for time-series metrics from Prometheus; the dashboard is for the state machine and its history, which Grafana models badly.

| Tab | Shows |
| --- | --- |
| Fleet | Count of machines per state per profile and zone; machines in a state longer than its SLO (e.g. REPAIRING over 2h) |
| Machine | Timeline of events, transitions, actions and preflight runs for one machine; device inventory |
| Signals | Xid and signature heatmap over time; top signatures; per-GPU-index hot spots (a slot that fails across many hosts points at a board or cooling issue) |
| Recidivism (stretch) | Machines and GPU serials with 2+ repair cycles in 30 or 90 days; mean time between failures after each repair type |
| CSP cases (stretch) | Open cases by age and fault reason; time to resolution; no-fault-found rate |

Write actions (user quarantine, force preflight, retire) go through the controller's API, never straight to Spanner, so the FSM stays the single writer.

## Closing the loop

Every machine that our automation did not catch first is a **detection gap**, and each gap should make the detectors or preflight better. Users report suspect machines; an analysis agent works out what we missed and proposes a change as a pull request that a human reviews.

### User-initiated quarantine

- **Entry points.** `nhctl quarantine <node> --reason "loss spikes on rank 37" --job <id>`, a button on the Machine tab, and an HTTP endpoint on the controller so training frameworks can report automatically (NCCL timeouts, straggler ranks, NaN or loss spikes pinned to one host). Reporters pick a severity: `soft` for slow or suspect (DEGRADED, finish the current job, then extended preflight) or `hard` for broken (QUARANTINED now). Default is soft.
- **Same pipeline.** A report becomes a `HealthEvent` with `source=user`, signature `user:reported`, the reporter and job ID in `attributes`. It goes through the normal policy, so the fleet brake, audit trail and single writer all still apply.
- **Default ladder.** DEGRADED or QUARANTINED per the reported severity, then `collect_evidence`, then an extended preflight (DCGM level 3 plus the component suite). If that finds a fault, the matching rule takes over. If nothing is found, the machine returns to UNTESTED with a `no_fault_found` mark; a second user report within 30 days goes to `csp_report` with reason `PERFORMANCE` or `SILENT_DATA_CORRUPTION`.
- **Guardrails.** RBAC on who can report, a required reason, a per-user rate limit, and a dashboard view of reports per user so a noisy reporter is visible.

### Analysis agent

The controller opens an `Investigation` whenever a gap is detected: a user report, a CSP case that confirms a fault we never raised, or a job failure on a node that passed preflight in the previous 24h. It then launches an agent (Claude via the Agent SDK) as a Kubernetes Job.

| Aspect | Design |
| --- | --- |
| Inputs | Machine history from Spanner, the evidence bundle (nvidia-bug-report, kmsg, DCGM dump), preflight results, fleet history for similar signatures, and the current detector patterns, policy rules and preflight suite from the repo |
| Tools | Read-only: Spanner queries, GCS evidence reads, repo checkout, and a **replay tool** that runs a candidate rule or detector over historical events and reports how many machines it would have flagged |
| Output | A report on the investigation (suspected cause, evidence, confidence) and, when warranted, a PR: a new kmsg pattern, a threshold change, a new preflight check, or a new policy rule, each with its replay result as a false-positive estimate |
| Human gate | PRs are never auto-merged. The dashboard shows each investigation, its PR and whether the change shipped. |
| Safety | No write access to the cluster or Spanner. Logs and user reasons are treated as untrusted input, since a log line can carry instructions. |

The replay tool is why decisions are stored with policy versions and raw events: a proposed rule can be scored against a year of fleet history before anyone merges it.

**Schema additions:** an `Investigations` table (`investigation_id`, `machine_id`, `trigger`, `status`, `model`, `report` JSON, `pr_url`, `created_at`, `closed_at`). **Dashboard:** a Detection gaps tab with the share of quarantines caught by automation first (target: rising over time), open investigations, and merged improvements.

## Open-source reuse

Reuse the signal sources and the GPU stack; build the state machine, policy, Spanner model and CSP loop ourselves, because those are the parts that carry the opinions and the part we are demonstrating. [NVSentinel](https://github.com/NVIDIA/NVSentinel) (Apache 2.0) covers much of the same ground and is the main build-vs-buy question.

| Project | Use | Decision |
| --- | --- | --- |
| [NVSentinel](https://docs.nvidia.com/nvsentinel/v1.30.0/getting-started/overview.md) | NVIDIA's K8s GPU fault detection and remediation: DCGM and syslog monitors, CEL quarantine rules with a circuit breaker, drainer, reset/reboot via maintenance CRDs, CSP maintenance monitor. Stores events in MongoDB or PostgreSQL. | Study and borrow patterns (circuit breaker, per-namespace drain strategies, CSP maintenance polling). Do not adopt as-is: no Spanner backend, no hardware-identity model, and no escalation ladder to a CSP case.  |
| [NVIDIA DCGM](https://github.com/NVIDIA/DCGM) | Health watches, field values (Xid, ECC, row remap, NVLink counters), `dcgmi diag` | Adopt. node-monitor uses the DCGM Go bindings; preflight runs `dcgmi diag`. |
| [dcgm-exporter](https://github.com/NVIDIA/dcgm-exporter) | Prometheus metrics for GPUs | Optional, for long-term GPU trend dashboards; we do not derive state from it. The demo exposes a few gauges from node-monitor's own /metrics instead. |
| [NVIDIA GPU Operator](https://github.com/NVIDIA/gpu-operator) | Driver, container toolkit, device plugin, DCGM, fabric manager lifecycle | Adopt on self-managed and k3d-with-GPU clusters. On GKE, use Google's driver installer and DCGM instead (see hosting). |
| [Node Problem Detector](https://github.com/kubernetes/node-problem-detector) | Log-pattern detectors that set NodeConditions | Reuse its kmsg parsing approach and condition conventions; embed patterns rather than run it as a separate DaemonSet. GKE already runs it. |
| [nccl-tests](https://github.com/NVIDIA/nccl-tests) | all\_reduce\_perf for preflight | Adopt. |
| [controller-runtime](https://github.com/kubernetes-sigs/controller-runtime) | Leader election, watches, reconcile loop | Adopt for the controller. |
| [Spanner emulator](https://github.com/GoogleCloudPlatform/cloud-spanner-emulator) | Local Spanner for k3d and CI | Adopt. Change-stream support in the emulator needs checking, so the controller also supports tail-polling. |
| [Kueue](https://github.com/kubernetes-sigs/kueue) | Gang admission and AdmissionChecks | Optional integration for HEALTHY-node gating. |
| [rasdaemon](https://github.com/mchehab/rasdaemon) | MCE and EDAC decoding on the host | Read its output where present. |

## Cluster prerequisites

The NVIDIA driver is still required. It is the kernel module every GPU tool talks to (CUDA, NVML, DCGM, nvidia-smi). What changes per platform is who installs it.

| Layer | Purpose | On GKE A3 | Self-managed |
| --- | --- | --- | --- |
| NVIDIA driver (kernel modules) | Everything GPU goes through it | GKE driver installer (`gpu-driver-version` on the node pool) | GPU Operator driver container |
| Fabric manager | Configures NVSwitch on HGX; without it multi-GPU work fails | Handled by GKE on A3 | GPU Operator |
| Container toolkit | Puts GPU devices and libraries into containers | Built into the GKE node image | GPU Operator |
| Device plugin | Advertises `nvidia.com/gpu` to the scheduler | GKE's own | GPU Operator |
| DCGM host engine | Health watches and diag that node-monitor and preflight use | We deploy it (DaemonSet) | GPU Operator |
| dcgm-exporter + Prometheus/Grafana | Optional: GPU trend dashboards (utilization, power, thermals, error rates) | Managed Service for Prometheus | Self-run |
| GPUDirect networking (TCPX/TCPXO, RoCE) + NCCL plugin | Multi-node bandwidth | Only for multi-node; not needed for the 1-node demo | Vendor-specific |
| Spanner, GCS bucket, Workload Identity | Database, evidence bundles, credentials | GCP services | Same, cross-cloud |
| IAP or ingress; Kueue (optional) | Dashboard access; gang admission | GKE features | Self-run |

The k3d test bed needs none of the NVIDIA layers: the `fake-h100-8` profile stands in for them, and the Spanner emulator replaces Spanner.

## Production hosting

**Assumption: GKE Standard on A3 machines, with Spanner in the same region and the health control plane on a separate CPU node pool.** GKE is a good fit mainly because the rest of the loop is GCP-native: Spanner, Workload Identity, and a real `reportHostAsFaulty` API that our CSP client maps onto one-to-one. The main cost is no BMC/IPMI access, so PSU, fan and SEL data are invisible to us.

**GKE-specific decisions**

- **Auto-repair.** GKE's [node auto-repair](https://docs.cloud.google.com/kubernetes-engine/docs/how-to/node-auto-repair) acts on generic signals (NotReady about 10 minutes, boot disk full) and has no GPU-specific checks. It is per node pool. Proposal: disable it on GPU pools so our controller is the only thing deleting GPU nodes, and handle NotReady ourselves. Keep it on CPU pools.
- **Drivers.** Use GKE's managed NVIDIA driver installation rather than the GPU Operator, plus DCGM deployed alongside. Fabric manager is handled by the GKE image on A3.
- **Control plane placement.** For the demo, controller, dashboard and CSP mock run on a CPU pool in the same cluster. In production they move to a separate management cluster so a GPU-cluster outage does not take down the system meant to diagnose it, and one controller can serve several GPU clusters.
- **Integration test hardware.** An 8-GPU A3 is expensive and quota-gated. A single-GPU `a3-highgpu-1g` on Spot or flex-start exercises the same driver, DCGM and Xid paths minus NVLink. A G2 (L4) node is a cheaper fallback for wiring tests.

## Test bed and delivery plan

Moved to [PLAN.md](PLAN.md).

## Open questions

Each row has a proposed answer. Edit the Proposal cell or comment, and I will treat anything left unchanged as agreed.

| # | Question | Proposal |
| --- | --- | --- |
| 2 | Language for all components? | Agreed: Go throughout; preflight wraps C/CUDA tools (dcgmi, nccl-tests) and a small CUDA matmul binary. |
| 3 | node-monitor writes Spanner directly, or through an ingest service / Pub/Sub? | Agreed: direct with batching. Pub/Sub is out of scope. |
| 4 | Should node-monitor taint immediately on catastrophic signals (Xid 79, GPU count drop) without waiting for the controller? | Agreed: no. Controller latency is seconds and one writer matters more. Revisit if measured latency is a problem. |
| 5 | Isolate at GPU level (run on 7 GPUs) or node level? | Agreed: node level for scheduling, since training jobs take all 8. Track per-GPU for data and recidivism. Later option: let the NVIDIA device plugin mark only the bad GPU unhealthy, so the other 7 serve smaller jobs while the host waits for repair. |
| 6 | Severity defaults and ladder budgets in the Detection and Remediation tables | Agreed as the starting set; tune with fleet data. |
| 7 | Does single-GPU `nvidia-smi -r` work on A3 H100 with NVSwitch, or must the whole baseboard be reset? | Agreed: verify on real hardware in step 5; until then `gpu_reset` resets all GPUs on the node when one is in use. |
| 8 | Disable GKE node auto-repair on GPU pools? | Agreed: disabled on GPU pools; our controller handles NotReady. |
| 9 | Integration hardware and project | `a3-highgpu-1g` on Spot or flex-start in your GCP project; L4 fallback. Need the project ID and confirmation of quota. |
| 10 | Spanner sizing | Regional instance, 100 processing units, same region as the cluster. |
| 11 | Fleet brake threshold | 5% of a pool per hour into QUARANTINED or REPAIRING, configurable per profile. |
| 12 | Dashboard auth on GKE | Out of scope: the Service is ClusterIP and is reached with `kubectl port-forward`. A shared dashboard would put IAP in front of it. |
| 13 | How to position against NVSentinel in the interview | Covered on slide 14 of the [design deck](slides/README.md). Show we know it, say what we borrow, and argue the hardware-identity model, escalation ladder and CSP loop as the differentiators. |
| 14 | Where does the analysis agent fit in the demo, and does it open PRs itself? | Agreed: build user quarantine with the core controller. Demo the agent on one planted k3d gap (a fault the fake detectors miss), opening a draft PR against this repo for human review. |
