# CLAUDE.md

Node health service for H100-class GPU fleets, built as an interview demo. It detects GPU and host faults, keeps every machine in an explicit state, escalates through repairs, and reports bad hardware to the cloud provider.

- **Design:** [docs/DESIGN.md](docs/DESIGN.md) is the agreed source of truth for states, schema, actions and policy. Read it before changing behaviour. If code needs to diverge from it, update the doc in the same PR.
- **Plan:** [docs/PLAN.md](docs/PLAN.md) has the test bed, demo script, delivery order and infra turn-up checklists. Tick items there as they land.

## Components

| Binary | Role |
| --- | --- |
| `cmd/node-monitor` | DaemonSet. Watches kmsg, DCGM/NVML, journald and sysfs; writes events to Spanner. Never changes node state. |
| `cmd/node-preflight` | Correctness checks run on every node entering UNTESTED (always runs). |
| `cmd/node-health-controller` | State machine, escalation ladder, fleet brake, repair actions, CSP client. The only writer of machine state, taints and labels. |
| `cmd/node-health-dash` | Dashboard over Spanner. |
| `cmd/csp-mock` | Mock CSP API modelled on GCE `reportHostAsFaulty`. |
| `cmd/nhctl` | Operator and demo CLI (inject faults, user quarantine, inspect machines). |

## Layout

```
cmd/<component>/        main packages, thin
pkg/fsm/                states and legal transitions
pkg/policy/             YAML escalation ladder, budgets, soak, fleet brake
pkg/store/              Spanner access; schema DDL in schema/, in-memory store in memstore/, conformance suite in storetest/
pkg/profile/            accelerator profiles: nvidia/, fake/ (google/, aws/ later)
pkg/csp/                CSP client interface, GCE and mock implementations
pkg/events/             shared event and signature types
pkg/config/             environment variable names shared by the binaries and the Helm chart
pkg/preflight/          contract between the controller and the preflight Job
pkg/nodeaction/         contract between the controller and a repair action Job on the node
preflight-rs/           Rust crate: node-component-preflight, the component suite's host and GPU stressors (adapter in pkg/preflight/component)
deploy/helm/            one chart for the stack
hack/                   one-off scripts (k3d cluster, GKE turn-up)
```

## Rules

- **Single writer.** Only the controller changes machine state, cordons, taints or labels. node-monitor and preflight write events and results only.
- **Every repair path returns through UNTESTED**, and preflight always runs there.
- **Accelerator-specific code lives in `pkg/profile/<vendor>`.** Core packages must not import a vendor profile; they use the profile interface.
- **Repairs run for real; CSP cases never do.** On GKE (`values-gke.yaml`) the controller cordons, taints and drains the GPU node, reboots the VM (`NODE_HEALTH_INFRA=host`) and resets its GPU (`NODE_HEALTH_NVIDIA_ALLOW_REPAIR=true`). Still recorded only on GKE: `recreate` (a deleted Spot H100 VM may not get its capacity back) and evidence collection. In k3d, reboot and recreate act on the k3d node containers and profile actions on the fake profile. A CSP case only ever goes to the in-cluster `csp-mock`: never call the real GCE `reportHostAsFaulty`. Dry-run stays the default everywhere (`NODE_HEALTH_DRY_RUN` unset means true, and a Job without it is a dry run); each real action is switched on explicitly in an environment's values file. See "What runs for real" in the design.
- **Never write a fake Xid to the kernel log of a GCE node.** An Xid 79 line in `/dev/kmsg` got the Spot H100 VM preempted by Compute Engine within seconds, twice. Inject with `hack/gke-inject-xid.sh`, which appends to the NVIDIA profile's injection file.
- **Machine identity is the hardware, not the node name.** Key by machine UUID; on cloud VMs identity is the GPU serial set plus GCE physicalHost.
- **Out of scope:** onboarding TPU/Trainium, reusable cluster-creation tooling, alerting and paging, filing real CSP cases, recreating real VMs, operator hold, burn-in of new hardware, Pub/Sub ingest, periodic re-testing of healthy machines, exposing the dashboard (IAP or any public endpoint).

## Development

- Go throughout (latest stable). Format with `gofmt`, vet with `go vet ./...`. The one exception is `preflight-rs/`, which is Rust because it stresses hardware and must be a small binary with no runtime: build and test it through Docker with `make rs-test` and `make rs-build` (no local Rust needed; `make test` does not cover it). Its GPU stressors are tested against a fake backend, so `make rs-test` needs no GPU either; they run for real only in the glibc build (`make rs-build-gpu`, `make component-image`) on a node with the NVIDIA driver. After changing `preflight-rs/kernels/stress.cu`, regenerate the PTX with `make rs-ptx` and commit both.
- `go test ./...` must pass without network or GPUs. Use the `fake` profile and the Spanner emulator (`SPANNER_EMULATOR_HOST`) for store tests; skip emulator tests when it is unset.
- Store behaviour is specified by the conformance suite in `pkg/store/storetest`. Every `store.Store` implementation runs it, and a behaviour the controller relies on gets a case there. Use `pkg/store/memstore` as the store in controller, dashboard and node-monitor tests.
- Table-driven tests for the FSM and policy: every transition and ladder step should have a case.
- Detector parsing tests use captured real log lines as fixtures under `testdata/`.
- Keep the demo path (`make demo` in k3d) working on main.

## Commits

- Commit regularly, in small self-contained steps: one piece of functionality per commit, together with its tests and any doc change it needs.
- Every commit must build and pass `go test ./...` by itself, so history can be bisected and a single commit reverted.
- Commit as each piece lands, not in one batch at the end of a task. Keep refactors and formatting separate from behaviour changes.
- Subject line says what the commit adds or changes, in the imperative ("Add pkg/fsm with the 7 states"); use the body for why, when it is not obvious.
