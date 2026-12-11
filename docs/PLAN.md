# Node health plan

Test bed, delivery order and infrastructure turn-up for the design in [DESIGN.md](DESIGN.md).

## Test bed

The k3d test bed runs the real controller, Spanner emulator, dashboard and CSP mock unchanged. Only the node side is faked: a `fake-h100-8` accelerator profile gives each k3d agent 8 synthetic GPUs with stable serials, and its detectors read from a per-node fault injector instead of kmsg and DCGM.

- **Fake hardware identity.** k3d nodes have no serials, so the fake profile writes an identity file (host serial and 8 GPU serials) to the node's own filesystem on first start, and node-monitor reads it through a `hostPath` mount. It survives a container restart and goes away with the container on recreate. The fault injector deletes it to simulate a host replacement. Serials are never derived from the node name, which can survive a recreate.
- **Fault injection.** `nhctl inject <node> xid 79 --gpu 3` writes synthetic `NVRM: Xid` lines and counter changes that flow through the same parsing and dedupe code as production.
- **Actions are real where they can be.** `reboot` restarts the k3d agent container (new boot ID, node goes NotReady then Ready). `recreate` deletes the agent and adds a fresh one with new serials. `gpu_reset` clears the fake GPU's injected state.
- **Fake preflight** honours injected faults (e.g. a planted SDC flag fails the checksum test) so UNTESTED paths are exercised.

## Demo script

Run it with `make demo` (about 5 minutes): create a 1-server, 4-agent cluster; install everything; then walk four scenarios with the dashboard open.

1. New nodes boot UNTESTED, pass preflight, go HEALTHY.
2. Xid 63 on one GPU: DEGRADED, drain on idle, `gpu_reset`, re-preflight, HEALTHY.
3. Xid 79 twice in a week: QUARANTINED, `reboot`, recurrence, `csp_report`, mock replaces the host, old machine RETIRED, new machine UNTESTED.
4. Inject Xid 79 on 3 of 4 nodes at once: the fleet brake trips and halts automation instead of draining the cluster.

## Delivery order

1. [x] Agree the design doc (schema, actions, open questions).
2. [x] Scaffolding on one branch: Go monorepo (`cmd/` per component, `pkg/fsm`, `pkg/policy`, `pkg/store`, `pkg/profile/{nvidia,fake}`, `pkg/csp`), schema DDL, shared event types, Helm chart, k3d bootstrap. Contracts land first so parallel work does not drift.
3. [x] Parallel worktrees: node-monitor and fake profile; controller (FSM, policy, actions); Spanner store and migrations; dashboard; CSP mock and preflight.
4. [x] k3d test bed and demo script (`make demo`, `hack/demo.sh`). In k3d a reboot restarts the node's container for real, and a recreate also replaces its Node object.
5. GKE integration: one GPU node, real Spanner, real NVIDIA profile. The dashboard is reached with `kubectl port-forward`.
6. Stretch: component preflight suite; recidivism and CSP case tabs; user quarantine and the analysis agent (user quarantine is cheap and could move earlier).

## Follow-ups

Known gaps to fix, found while building. None blocks the k3d demo.

### Dashboard queries do not scale

The dashboard works through `store.Reader` as it stands, which has no fleet-wide queries, so two pages issue one query per machine on every refresh. That is fine for four nodes and wrong for a real fleet.

- [ ] Signals page: add a fleet-wide event query to the store (events since a time, or better a server-side count grouped by signature, device and time bucket) and use it in place of `ListEvents` per machine. The 7-day window is the first to hurt.
- [ ] Fleet page: get each machine's latest repair action in one query (or keep a needs-human flag on `Machines`, written by the controller) in place of `ListRepairActions` per machine every 5 seconds.
- [ ] Machine page: fetch failed preflight results for a machine in one query, and add limits to `ListRepairActions` and `ListCspCases`.
- [ ] Add each new method to `pkg/store/storetest`, memstore and the Spanner store together.
- [ ] Use stale reads for the dashboard (the design says 10 seconds); `store.Reader` has no way to ask for them yet.
- [ ] Run the dashboard against real Cloud Spanner. It has run against the emulator in k3d, which says nothing about query cost.

## Infrastructure turn-up

These are one-off scripts in `hack/`, not reusable cluster tooling (out of scope).

### Local (k3d)

- [ ] Install k3d, kubectl and helm (helm still to install)
- [x] Script a 1-server, 4-agent cluster with the GPU-pool taint and profile labels on agents (`hack/k3d-up.sh`, `make k3d-up`)
- [x] Local image registry wired into k3d (`node-health-registry`, host port 5111)
- [x] Spanner emulator Deployment, schema applied by a Job on `make deploy`
- [x] Install of the stack with the `fake-h100-8` profile (`make deploy` renders the chart and applies it)

### GCP (integration)

- [x] GCP project and billing; enable Compute, GKE, Spanner, Cloud Storage and Artifact Registry APIs (the IAP API was also enabled in the project and is unused)
- [x] GPU quota for `a3-highgpu-1g` (Spot) in us-central1
- [x] GKE Standard cluster with a CPU node pool for the controller, dashboard and CSP mock
- [x] GPU node pool: managed driver install, `untested` taint, profile label (`hack/gke-up.sh gpu`; one Spot node)
- [x] Disable GKE node auto-repair on the GPU pool (`--no-enable-autorepair`); leave it on for the CPU pool
- [ ] DCGM host engine DaemonSet on GPU nodes
- [x] Spanner regional instance (100 PU), database, schema applied (with `hack/gke-migrate`: the workload service accounts cannot run DDL, so the chart's migrate Job is off on GKE)
- [x] GCS bucket for evidence bundles
- [x] Workload Identity service accounts: node-monitor (Spanner write), controller (Spanner read-write, GCS write), dashboard (Spanner read)
- [x] Artifact Registry repo; build and push images (linux/amd64)
- [x] Helm install with the real NVIDIA profile (`deploy/helm/node-health/values-gke.yaml`; the H100 node went UNTESTED to HEALTHY on the four implemented checks)
- [x] Real repairs on the GKE node: host reboot and GPU reset switched on in the GKE values, CSP cases to the mock only. Injected Xid 79 (`hack/gke-inject-xid.sh 79`) went QUARANTINED, REPAIRING, a real reboot of the VM, UNTESTED, HEALTHY; a second one went to CSP_REPAIR through the mock
- [ ] Real `gpu_reset` on the GKE node has not been run yet (inject Xid 63)
- [ ] A machine whose CSP case is rejected (no fault found) stays in CSP_REPAIR with no way back short of new hardware; on a one-node pool that ends the demo. Needs an operator action
- IAP in front of the dashboard: out of scope. The dashboard Service stays ClusterIP and is reached with `kubectl port-forward`; nothing is exposed publicly.
- [ ] Optional: Managed Service for Prometheus
- [x] Teardown script, so the GPU node is not left running (`hack/gke-down.sh`). Run with `--all` on 2026-12-11: the GPU pool, cluster, Spanner instance, evidence bucket and registry are deleted, and the project was checked to hold no VMs, disks, addresses or load balancers afterwards. The project, its service accounts and enabled APIs remain; `hack/gke-up.sh` rebuilds the rest

