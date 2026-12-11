// Package preflight is the contract between the controller, which creates a
// preflight Job for a node, and cmd/node-preflight, which runs in it.
//
// The division of work:
//
//   - The controller picks the run ID, creates the Job pinned to the node
//     with the environment below, and waits for the PreflightRuns row to get
//     a result. It never writes preflight rows.
//   - node-preflight calls StartPreflightRun, runs the profile's suite, and
//     calls FinishPreflightRun with the per-check results. For each failed
//     result it also appends a HealthEvent with source "preflight", severity
//     HARD and signature preflight:<CheckResult.Failure>, so the failure
//     goes through the normal policy. It never changes machine state.
//   - The run's result is PASS if every result passed, FAIL if any failed,
//     and ERROR if a check could not run. The controller moves the machine
//     to HEALTHY on PASS and QUARANTINED on FAIL, and retries on ERROR or
//     when the Job is lost.
//
// node-preflight exits 0 for PASS and FAIL alike: both mean the run
// finished and the result is in the store. A non-zero exit means ERROR.
package preflight

import (
	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
)

// Environment of the preflight container, on top of config.EnvProfile,
// config.EnvNodeName and the store variables.
const (
	EnvMachineID = "NODE_HEALTH_MACHINE_ID"
	EnvRunID     = "NODE_HEALTH_RUN_ID"
	// EnvSuite selects the suite. Unset or SuiteFast is the profile's own
	// suite; SuiteExtended adds the component stressors after it.
	EnvSuite = "NODE_HEALTH_PREFLIGHT_SUITE"
	// EnvTrigger is a store.PreflightTrigger: NEW, POST_REPAIR, PERIODIC or
	// MANUAL.
	EnvTrigger = "NODE_HEALTH_PREFLIGHT_TRIGGER"
)

// Labels on the Job and its pod.
const (
	LabelRunID     = fsm.Domain + "/preflight-run"
	LabelMachineID = fsm.Domain + "/machine-id"
)

// ContainerName is the name of the Job's one container.
const ContainerName = "preflight"

// JobName is the name of the Job for a run.
func JobName(runID string) string { return "preflight-" + runID }

// FailureSignature is the signature of the event for a failed check.
func FailureSignature(failure string) events.Signature {
	return events.PreflightSignature(failure)
}

// Values of EnvSuite.
const (
	SuiteFast     = "fast"
	SuiteExtended = "extended"
)
