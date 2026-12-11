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

Accelerator-specific code lives behind profiles in `pkg/profile/`, so the core knows nothing about Xids. Repairs run dry-run on GKE and are simulated in k3d.

## Docs

[Design](docs/DESIGN.md) · [Plan](docs/PLAN.md) · [Slides](docs/slides/README.md)
