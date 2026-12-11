# Design slide deck

A short deck for presenting the design at the onsite. It summarises [DESIGN.md](../DESIGN.md): philosophy and goals, the key components, what we test for, closing the loop, and how we position against NVSentinel (open question 13).

- **Live deck:** https://claude.ai/artifact/V9isHtVJPAjg8gBas9gu4M (present, edit, or export to PDF or PowerPoint from there).
- **Source:** [deck/](deck/) holds the deck's files: `deck.json` (slide order and sections), `deck.css` (shared styles) and one HTML file per slide in `deck/slides/`. Speaker notes are the `<aside>` in each slide.

If the design changes, update the live deck and copy its files back here so the two stay in step.

## Slides and speaker notes

### Why node health matters and the principles behind the design

1. **Node health, closed loop** ([source](deck/slides/cover.html))
   Framing: this is a closed-loop system for 8x H100 HGX nodes on Kubernetes. Detect on the node, record against stable hardware IDs in Spanner, drive each machine through a state machine, escalate to the CSP when local repair fails. Every repair decision is a pure function of event history, so it can be replayed and audited.

2. **Catch the fault before the training job does** ([source](deck/slides/why.html))
   Six principles, each of which shows up concretely later. The one I'd stress most is hardware identity: on GCE a host repair keeps the VM name, so if you key on node name you lose the recidivism history exactly when you need it.

3. **Goals and non-goals** ([source](deck/slides/goals.html))
   The non-goals are deliberate for the demo. Real repairs are recorded but not executed. Burn-in matters in production because of the early-life end of the bathtub curve, but it's a different tool from a ten-minute preflight gate.

### The components, the machine states and how they fit together

4. **Observe on the node, decide in one place** ([source](deck/slides/arch.html))
   Data flow: node-monitor and preflight write events and results to Spanner. The controller reads that history, decides, and is the only thing that taints nodes, creates Jobs, or calls the CSP. Dashboard reads Spanner with stale reads so it never contends with the controller. If the controller is down nothing changes state, and it resumes from a stored cursor with the fleet brake on.

5. **Seven states; every repair is re-tested** ([source](deck/slides/states.html))
   Local repair loops between QUARANTINED and REPAIRING until the retry budget runs out, then the CSP takes over. RETIRED is reached only on positive evidence that the hardware changed (new GPU serials or physicalHost); a machine that is merely absent is never retired. Not drawn: HEALTHY or DEGRADED go back to UNTESTED if the node is deleted and the same hardware rejoins.

### What we test for: Xids, host checks and preflight, and how repairs escalate

6. **Overlapping sources, no single blind spot** ([source](deck/slides/signals.html))
   Push sources give speed, polled sources give completeness. Duplicates, like the same Xid from kmsg and DCGM, are merged into one event, and bursts (Xid 79 followed by dozens of follow-on errors) are deduped into one event with a count.

7. **Xid defaults follow NVIDIA’s catalog** ([source](deck/slides/xids.html))
   Starting points from NVIDIA's Xid catalog guidance for H100; they need tuning against real fleet data. Xid 79 gets one reboot purely to collect evidence; the CSP case should carry logs from the failure, not from a clean reboot. Xid 154 overrides the others in a burst.

8. **Polled GPU health and the host around it** ([source](deck/slides/checks.html))
   Polled checks are the safety net for missed push events: remapped rows catch an Xid 63 or 64 that happened while the daemon was down. NVLink uses rates, not counts, because counters reset on driver reload. Thermal and power slowdowns show up as stragglers, not crashes. Config drift (ECC off, persistence off, wrong MIG mode) fails preflight. NotReady is raised by the controller, not the node.

9. **A ten-minute gate before any work lands** ([source](deck/slides/preflight.html))
   Nodes register with an untested NoSchedule taint from the node pool, so the scheduler never sees them clean. The controller creates a preflight Job pinned to the node; on pass it removes the taint and labels HEALTHY, on fail the failing check becomes a preflight event and goes through normal policy. Always-on is an assumption: preflight time is GPU time, so this will likely become tunable per trigger once we have data on what a short suite misses. Stretch: component suite with HBM bandwidth, FP8/BF16 throughput, per-link NVLink, thermal soak, DCGM level 3 or 4.

10. **Escalation ladders, written as data** ([source](deck/slides/ladder.html))
   The controller matches the rule, counts prior attempts of each rung for that machine and signature in the window, and runs the first rung with budget left. Rule version is stored on every action row, so any decision can be replayed. Actions: cordon, drain, collect_evidence, reboot, recreate, run_preflight, csp_report, notify, plus NVIDIA ones: gpu_reset, restart_fabric_manager, reload_driver, dcgm_diag. The CSP call mirrors GCE reportHostAsFaulty, so the real API is a config change. Before any write the controller checks the node is still attached to the same hardware.

### Closing the loop: user-reported quarantine and an analysis agent that improves detection

11. **Every fault a user finds before we do is a detection gap** ([source](deck/slides/loop.html))
   This is the extension beyond the brief. The metric that matters: the share of quarantines caught by automation first, which should rise over time. Each gap should leave the detectors or preflight measurably better.

12. **User reports use the same pipeline** ([source](deck/slides/userq.html))
   Example: nhctl quarantine node-17 --reason "loss spikes on rank 37" --job 1234. Reporters choose soft (slow or suspect: DEGRADED, finish the current job, then extended preflight) or hard (broken: QUARANTINED now). Extended preflight is DCGM level 3 plus the component suite. The second-report rule goes to csp_report with reason PERFORMANCE or SILENT_DATA_CORRUPTION, because a machine users keep flagging is evidence even if our checks are blind to it.

13. **Each gap becomes a reviewed PR** ([source](deck/slides/agent.html))
   The replay tool is why we store raw events and the policy version on every decision: a proposed rule can be scored against fleet history before anyone merges it. Demo plan: plant one gap in k3d, a fault the fake detectors miss, and have the agent open a draft PR against this repo. New table: Investigations, with trigger, status, model, report and PR URL. New dashboard tab: Detection gaps.

### Where this sits next to NVSentinel, and the summary

14. **We know NVSentinel, and build where it stops** ([source](deck/slides/nvsentinel.html))
   Show we know it, say what we borrow, argue the differentiators. NVSentinel is the main build-versus-buy question, and it's a reasonable choice for a team that wants detection and basic remediation fast. Where it stops: it keys on nodes rather than hardware, so recidivism history breaks on a GCE host repair; it has no per-signature budget that ends in a CSP case; and it doesn't close the loop with the provider or with users. In production, a valid path is to run its monitors and feed our controller.

15. **What to take away** ([source](deck/slides/close.html))
   Wrap up and hand to the demo: inject a fault with nhctl, watch the machine walk the states on the dashboard, see the ladder escalate to a CSP case, and the planted gap turn into a draft PR.
