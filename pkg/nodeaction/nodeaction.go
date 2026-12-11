// Package nodeaction is the contract between the controller and a repair
// action that has to run on the node itself.
//
// Core actions (cordon, drain, reboot, recreate, csp_report, notify) are run
// by the controller through the Kubernetes and CSP APIs. A profile's own
// actions (gpu_reset, reload_driver, ...) touch the node's hardware, so the
// controller runs each as a one-shot Job pinned to the node:
//
//   - The controller writes the RepairActions row, then creates the Job with
//     the environment below. The Job uses the node-monitor image and runs
//     `node-monitor action`, with the same host mounts as the DaemonSet.
//   - `node-monitor action` looks up the profile's action by name and calls
//     Precheck, Execute and Verify in order with a profile.Target built from
//     the environment. It writes nothing to the store.
//   - Exit 0 means all three passed. Any other exit means the action failed;
//     the reason is the container's termination message. The controller reads
//     the Job's outcome and updates the RepairActions row.
//
// In dry-run mode the controller creates no Job and records the action as
// succeeded. A Job it does create carries config.EnvDryRun=false; `node-monitor
// action` treats a missing or unreadable value as a dry run.
package nodeaction

import "github.com/ssk2/node-health/pkg/fsm"

// Subcommand of the node-monitor binary that runs one action.
const Subcommand = "action"

// Environment of the action container, on top of config.EnvProfile and
// config.EnvNodeName.
const (
	EnvAction    = "NODE_HEALTH_ACTION"     // a policy.Action name, e.g. gpu_reset
	EnvActionID  = "NODE_HEALTH_ACTION_ID"  // RepairActions.action_id
	EnvMachineID = "NODE_HEALTH_MACHINE_ID" // Machines.machine_id
	EnvDeviceID  = "NODE_HEALTH_DEVICE_ID"  // optional: gpu3; empty means the whole node
)

// Labels on the Job and its pod.
const (
	LabelActionID  = fsm.Domain + "/action-id"
	LabelMachineID = fsm.Domain + "/machine-id"
)

// ContainerName is the name of the Job's one container.
const ContainerName = "action"

// TerminationMessagePath is where a failed action writes its reason.
const TerminationMessagePath = "/dev/termination-log"

// JobName is the name of the Job for an action.
func JobName(actionID string) string { return "action-" + actionID }
