// Package csp defines the cloud provider client the controller uses to report
// bad hosts. The contract copies GCE's instances.reportHostAsFaulty, so the
// mock and the real API are interchangeable (docs/DESIGN.md, "Mock CSP API").
//
// Implementations: pkg/csp/mock talks to cmd/csp-mock. A gcp implementation
// comes with the GKE integration step.
package csp

import (
	"context"
	"errors"
	"fmt"
)

// FaultBehavior is the reason a host is reported, using GCE's enum values.
// It is also what CspCases.fault_reason stores and what a csp_report ladder
// rung names in its reason field.
type FaultBehavior string

const (
	BehaviorUnspecified          FaultBehavior = "BEHAVIOR_UNSPECIFIED"
	BehaviorPerformance          FaultBehavior = "PERFORMANCE"
	BehaviorSilentDataCorruption FaultBehavior = "SILENT_DATA_CORRUPTION"
	BehaviorUnrecoverableGPU     FaultBehavior = "UNRECOVERABLE_GPU_ERROR"
	BehaviorChipError            FaultBehavior = "CHIP_ERROR"
)

// Reportable reports whether b is a behavior a rule may report. It excludes
// BEHAVIOR_UNSPECIFIED.
func (b FaultBehavior) Reportable() bool {
	switch b {
	case BehaviorPerformance, BehaviorSilentDataCorruption, BehaviorUnrecoverableGPU, BehaviorChipError:
		return true
	}
	return false
}

// DisruptionSchedule says when the provider may take the host away.
type DisruptionSchedule string

const (
	DisruptImmediate DisruptionSchedule = "IMMEDIATE"
	DisruptFuture    DisruptionSchedule = "FUTURE"
)

// FaultReason is one entry of the report body.
type FaultReason struct {
	Behavior    FaultBehavior `json:"behavior"`
	Description string        `json:"description,omitempty"`
}

// InstanceRef identifies a VM the way the GCE API does.
type InstanceRef struct {
	Project  string `json:"project"`
	Zone     string `json:"zone"`
	Instance string `json:"instance"`
}

// Validate checks all three parts are set.
func (r InstanceRef) Validate() error {
	if r.Project == "" || r.Zone == "" || r.Instance == "" {
		return fmt.Errorf("csp: instance ref needs project, zone and instance, got %+v", r)
	}
	return nil
}

// ReportRequest is the body of reportHostAsFaulty.
type ReportRequest struct {
	DisruptionSchedule DisruptionSchedule `json:"disruptionSchedule"`
	FaultReasons       []FaultReason      `json:"faultReasons"`
}

// Validate checks the request is one the API would accept.
func (r ReportRequest) Validate() error {
	if r.DisruptionSchedule != DisruptImmediate && r.DisruptionSchedule != DisruptFuture {
		return fmt.Errorf("csp: disruptionSchedule must be IMMEDIATE or FUTURE, got %q", r.DisruptionSchedule)
	}
	if len(r.FaultReasons) == 0 {
		return errors.New("csp: at least one fault reason is required")
	}
	for _, f := range r.FaultReasons {
		if !f.Behavior.Reportable() {
			return fmt.Errorf("csp: fault behavior %q is not reportable", f.Behavior)
		}
	}
	return nil
}

// OperationStatus is the state of a long-running operation.
type OperationStatus string

const (
	OperationPending OperationStatus = "PENDING"
	OperationRunning OperationStatus = "RUNNING"
	OperationDone    OperationStatus = "DONE"
)

// OperationError is set on a DONE operation that failed.
type OperationError struct {
	Errors []OperationErrorItem `json:"errors"`
}

// OperationErrorItem is one error on an operation.
type OperationErrorItem struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Operation is the long-running operation a report returns. Name is what
// CspCases.csp_case_ref stores.
type Operation struct {
	Name   string          `json:"name"`
	Zone   string          `json:"zone,omitempty"`
	Status OperationStatus `json:"status"`
	Error  *OperationError `json:"error,omitempty"`
}

// Done reports whether the operation has finished, successfully or not.
func (o Operation) Done() bool { return o.Status == OperationDone }

// Failed reports whether the operation finished with an error.
func (o Operation) Failed() bool {
	return o.Done() && o.Error != nil && len(o.Error.Errors) > 0
}

// OperationRef identifies an operation.
type OperationRef struct {
	Project   string
	Zone      string
	Operation string
}

// Client is what the controller needs from a cloud provider. Calls must be
// safe to retry: the controller keeps one open case per machine and may
// repeat a report after a timeout.
type Client interface {
	// Name is the provider name stored in Machines.csp and CspCases.csp
	// (gcp, aws, mock).
	Name() string
	// ReportHostAsFaulty opens a repair case for the host under the instance.
	ReportHostAsFaulty(ctx context.Context, ref InstanceRef, req ReportRequest) (Operation, error)
	// GetOperation polls an operation returned by ReportHostAsFaulty.
	GetOperation(ctx context.Context, ref OperationRef) (Operation, error)
}

// ErrNotFound is returned for an unknown instance, operation or case.
var ErrNotFound = errors.New("csp: not found")

// ReportPath is the URL path of reportHostAsFaulty. Shared by clients and
// csp-mock so the two cannot drift.
func ReportPath(ref InstanceRef) string {
	return fmt.Sprintf("/compute/v1/projects/%s/zones/%s/instances/%s/reportHostAsFaulty", ref.Project, ref.Zone, ref.Instance)
}

// OperationPath is the URL path of a zone operation.
func OperationPath(ref OperationRef) string {
	return fmt.Sprintf("/compute/v1/projects/%s/zones/%s/operations/%s", ref.Project, ref.Zone, ref.Operation)
}

// Route patterns for net/http's ServeMux, matching the paths above.
const (
	ReportRoute    = "POST /compute/v1/projects/{project}/zones/{zone}/instances/{instance}/reportHostAsFaulty"
	OperationRoute = "GET /compute/v1/projects/{project}/zones/{zone}/operations/{op}"
)
