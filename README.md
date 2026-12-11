# node-health

**Find bad GPUs before your training job does.**

node-health watches every machine in an H100 fleet, catches GPU and host faults as they happen, and moves each machine through an explicit state machine: test it, quarantine it, repair it, retest it, and when local repairs run out, hand it to the cloud provider. History follows the hardware, not the node name, so a GPU that keeps failing gets noticed even after its VM is recreated.

- **Detect** Xids, ECC, NVLink, PCIe, InfiniBand and host faults from kmsg, DCGM, NVML, journald and sysfs.
- **Decide** with a YAML escalation ladder: retry budgets per fault signature, soak periods, and a fleet brake that stops automation if a bad rollout looks like mass hardware failure.
- **Repair** through GPU reset, reboot and recreate, always followed by preflight before a machine takes work again.
- **Escalate** to the CSP (modelled on GCE `reportHostAsFaulty`) once the retry budget is spent.

## Architecture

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

node-monitor and preflight only report. The controller reads that history and is the only thing that changes machine state, taints or CSP cases.

## Machine lifecycle

```mermaid
stateDiagram-v2
  [*] --> UNTESTED
  UNTESTED --> HEALTHY: preflight pass
  UNTESTED --> QUARANTINED: preflight fail
  HEALTHY --> DEGRADED: soft fault
  HEALTHY --> QUARANTINED: hard fault
  DEGRADED --> REPAIRING: drained
  QUARANTINED --> REPAIRING: budget left
  REPAIRING --> UNTESTED: always re-test
  QUARANTINED --> CSP_REPAIR: budget spent
  CSP_REPAIR --> UNTESTED: host returned
  CSP_REPAIR --> RETIRED: hardware replaced
```

Simplified; the full state table is in [the design doc](docs/DESIGN.md#machine-states).

## Components

| Binary | Role |
| --- | --- |
| `cmd/node-monitor` | DaemonSet that detects faults and writes events. Never changes state. |
| `cmd/node-preflight` | Correctness checks on every machine entering UNTESTED. |
| `cmd/node-health-controller` | State machine, escalation ladder, fleet brake, repairs, CSP client. |
| `cmd/node-health-dash` | Fleet dashboard over Spanner. |
| `cmd/csp-mock` | Mock CSP API modelled on GCE `reportHostAsFaulty`. |
| `cmd/nhctl` | Operator and demo CLI: inject faults, quarantine, inspect machines. |

Accelerator-specific code lives behind profiles in `pkg/profile/`, so the core knows nothing about Xids. Repairs run for real: on GKE the controller drains the node, reboots the VM and resets the GPU (recreate and evidence collection are recorded only); in k3d they act on the k3d node containers and the fake profile. CSP cases only ever go to the mock.

## Demo

The demo runs on a laptop in k3d: one server and four agent nodes, each pretending to be an 8x H100 machine through the fake accelerator profile. It needs Docker, k3d, kubectl, helm and Go.

```sh
make demo            # fresh cluster, stack deployed, waits for scenario 1 (about 4 minutes)
make dash            # dashboard on http://localhost:8088, in a second terminal
hack/demo.sh 2       # one scenario at a time
hack/demo.sh 3
hack/demo.sh 3b
hack/demo.sh 5
hack/demo.sh 4
hack/demo.sh status  # node states and machines, at any point
```

Run them in that order within 15 minutes. The k3d fleet brake allows two machines into repair per 15 minutes, so the single faults go through (scenario 5 reuses the machine from scenario 2) and scenario 4 trips it.

| Scenario | What happens | What it tests |
| --- | --- | --- |
| **1. New nodes** | All four nodes start UNTESTED and tainted, a preflight Job runs on each, and they become HEALTHY. | Nothing takes work until it has passed preflight. |
| **2. Soft fault** | Xid 63 (row remap pending) on one GPU of agent-0: HEALTHY → DEGRADED → REPAIRING (`gpu_reset`) → UNTESTED → HEALTHY. | A recoverable fault drains the node first, gets the cheapest repair, and is re-tested before it is trusted again. |
| **3. Hard fault, twice** | Xid 79 (GPU fell off the bus) on agent-2: QUARANTINED → REPAIRING (reboot) → UNTESTED → HEALTHY. The same fault again inside the soak period: the reboot budget is spent, so the machine goes to CSP_REPAIR and a case is opened with the mock CSP, which resolves it in about 30 seconds. | The escalation ladder and its retry budgets: a repeat fault climbs to the next rung, not round the same one. The reboot restarts the k3d node for real. |
| **3b. Hardware swap** | The hardware identity under agent-2 changes, as when a provider replaces a host. The old machine is RETIRED and a new machine goes UNTESTED → HEALTHY on the same node name. | History follows the hardware, not the node name. |
| **5. Bad memory** | A memory fault is planted on agent-0 and an Xid 63 sends it through a GPU reset. Back in UNTESTED, preflight's memory stressor (a real test in the pod, from the Rust component suite) finds the miscompare: QUARANTINED → CSP_REPAIR with no local repair tried. Once the fault is cleared and the mock CSP resolves the case, the machine is re-tested and returns to HEALTHY. | Preflight runs real stress tests, not only state checks, and a failure no reboot can fix goes straight to the provider. The run's page in the dashboard shows the failing check. |
| **4. Mass failure** | Xid 79 on three of the four nodes at once. The fleet brake trips: the dashboard shows "Fleet brake is ON" and the remaining machines are held, not repaired. | Automation stops itself when faults look like a bad rollout and not like hardware failing. |

`make k3d-down` deletes the cluster.

## Docs

[Design](docs/DESIGN.md) · [Plan](docs/PLAN.md) · [Slides](docs/slides/README.md)
