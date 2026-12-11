// Package store is the data access contract for node-health-db. The Spanner
// implementation lands in delivery step 3; the schema it runs on is in
// pkg/store/schema. pkg/store/memstore is an in-memory implementation for
// tests, and pkg/store/storetest is the conformance suite both must pass.
//
// The interface is split by writer, to hold the single-writer rule in the
// type system: node-side components get a NodeWriter, which cannot change
// machine state, and only the controller gets a ControllerWriter.
package store

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/policy"
)

var (
	// ErrNotFound is returned when a row does not exist.
	ErrNotFound = errors.New("store: not found")
	// ErrVersionConflict is returned by Transition when the machine's
	// state_version is not the expected one: someone else moved it first.
	// The caller re-reads and decides again.
	ErrVersionConflict = errors.New("store: state version conflict")
	// ErrNotAttached is returned by Attachment.Check when a node is not, or
	// is no longer, the one attached to a machine. The caller must not write
	// to that Node object.
	ErrNotAttached = errors.New("store: machine is not attached to this node")
)

// Store is the full contract. Components should accept the narrowest of the
// interfaces below that they need.
type Store interface {
	Reader
	NodeWriter
	ControllerWriter
	Close() error
}

// MachineFilter narrows ListMachines. Zero fields match everything.
type MachineFilter struct {
	Profile string
	Zone    string
	States  []fsm.State
}

// EventFilter narrows ListEvents. MachineID or Signature must be set.
type EventFilter struct {
	MachineID string
	Signature events.Signature
	Since     time.Time
	Limit     int
}

// ActionFilter narrows ListRepairActions. MachineID is required. With
// Signature, Action and Since set it answers the ladder's question: how many
// attempts of this rung for this (machine, signature) in the window.
type ActionFilter struct {
	MachineID string
	Signature events.Signature
	Action    policy.Action
	Since     time.Time
	Statuses  []ActionStatus
}

// CaseFilter narrows ListCspCases. Zero fields match everything.
type CaseFilter struct {
	MachineID string
	Statuses  []CaseStatus
}

// EventCursor marks a position in ingest order for TailEvents. The zero
// value starts from the beginning.
type EventCursor struct {
	IngestedAt time.Time
	MachineID  string
	EventID    string
}

// Reader is the read side, used by the controller, dashboard and nhctl.
// Results are newest first unless stated otherwise.
type Reader interface {
	GetMachine(ctx context.Context, machineID string) (Machine, error)
	// GetMachineByNode returns the machine attached to a node right now, from
	// NodeAttachments. Earlier hardware under the same node name is ignored.
	GetMachineByNode(ctx context.Context, nodeName string) (Machine, error)
	// GetAttachment returns a node's current attachment.
	GetAttachment(ctx context.Context, nodeName string) (Attachment, error)
	// ListDisplacedMachines returns machines that are not RETIRED but whose
	// node is now attached to a different machine: the hardware under that
	// node changed. The controller retires each with fsm.IdentityChanged.
	ListDisplacedMachines(ctx context.Context) ([]Machine, error)
	ListMachines(ctx context.Context, f MachineFilter) ([]Machine, error)
	ListDevices(ctx context.Context, machineID string) ([]Device, error)

	ListEvents(ctx context.Context, f EventFilter) ([]events.Event, error)
	// TailEvents returns events ingested after the cursor, oldest first, and
	// the cursor to pass next time. It is the tail-poll path the controller
	// uses where change streams are not available.
	TailEvents(ctx context.Context, after EventCursor, limit int) ([]events.Event, EventCursor, error)

	ListTransitions(ctx context.Context, machineID string, limit int) ([]Transition, error)
	ListRepairActions(ctx context.Context, f ActionFilter) ([]RepairAction, error)

	ListPreflightRuns(ctx context.Context, machineID string, limit int) ([]PreflightRun, error)
	ListPreflightResults(ctx context.Context, machineID, runID string) ([]PreflightResult, error)

	GetCspCase(ctx context.Context, caseID string) (CspCase, error)
	ListCspCases(ctx context.Context, f CaseFilter) ([]CspCase, error)

	// GetControllerState returns a controller's saved state, or ErrNotFound
	// if it has never run.
	GetControllerState(ctx context.Context, controllerID string) (ControllerState, error)
}

// Registration is what node-monitor reports about the hardware it is running
// on at startup.
type Registration struct {
	AcceleratorProfile string
	HostSerial         string
	CSP                string
	CSPInstanceID      string
	CSPPhysicalHost    string
	Zone               string
	TopologyGroupID    string
	NodeName           string
	// NodeUID is the UID of the Kubernetes Node object node-monitor is
	// running on. Required.
	NodeUID string
	// Devices is the inventory. MachineID on each is ignored.
	Devices []Device
	SeenAt  time.Time
}

// IdentityKey returns the string that identifies a piece of hardware. Two
// registrations are the same machine if and only if their keys are equal, so
// every Store implementation must resolve identity with it.
//
// On a cloud VM (CSP set) the DMI host serial is virtual, so the key is the
// CSP physical host plus the sorted set of GPU serials. Elsewhere it is the
// host serial.
func IdentityKey(r Registration) (string, error) {
	if r.CSP == "" {
		if r.HostSerial == "" {
			return "", errors.New("store: registration needs a host serial")
		}
		return "host/" + r.HostSerial, nil
	}
	var serials []string
	for _, d := range r.Devices {
		if d.Kind == events.DeviceGPU && d.Serial != "" {
			serials = append(serials, d.Serial)
		}
	}
	if len(serials) == 0 {
		return "", errors.New("store: registration on a cloud VM needs GPU serials")
	}
	sort.Strings(serials)
	return r.CSP + "/" + r.CSPPhysicalHost + "/" + strings.Join(serials, ","), nil
}

// Validate checks the fields RegisterMachine needs.
func (r Registration) Validate() error {
	switch {
	case r.AcceleratorProfile == "":
		return errors.New("store: registration needs an accelerator profile")
	case r.NodeName == "" || r.NodeUID == "":
		return errors.New("store: registration needs the node name and node UID")
	case r.SeenAt.IsZero():
		return errors.New("store: registration needs a seen-at time")
	}
	_, err := IdentityKey(r)
	return err
}

// NodeWriter is the write side for node-monitor and node-preflight. Nothing
// here changes the state of an existing machine.
type NodeWriter interface {
	// RegisterMachine resolves a hardware identity to a machine, records its
	// inventory and attaches the node to it, all in one transaction.
	//
	// Identity is the host serial, or on cloud VMs the set of GPU serials
	// plus the CSP physical host. A known identity returns the existing
	// machine with node name, instance and device last_seen refreshed. An
	// unknown identity inserts a new machine in fsm.Initial (UNTESTED); that
	// insert is a registration, not a transition.
	//
	// The node's NodeAttachments row is then pointed at the machine, with the
	// Node UID from the registration. If it
	// pointed at another machine, that one is displaced: its row is left
	// untouched, it shows up in ListDisplacedMachines, and the controller
	// retires it. The node name and CSP instance ID may therefore repeat
	// across Machines rows, and are unique only in NodeAttachments. If the
	// machine was attached under another node name, that attachment is
	// removed.
	//
	// pkg/store/storetest holds the cases every implementation must pass,
	// including two hardware identities registering in turn under the same
	// node name and CSP instance ID.
	RegisterMachine(ctx context.Context, r Registration) (Machine, error)
	// Heartbeat sets Machines.last_heartbeat.
	Heartbeat(ctx context.Context, machineID string, at time.Time) error
	// AppendEvents inserts events in one batch. Each must pass
	// events.Event.Validate. Inserting the same (machine, time, id) twice is
	// not an error, so a batch can be retried.
	AppendEvents(ctx context.Context, evs []events.Event) error

	// StartPreflightRun inserts a run with no result yet.
	StartPreflightRun(ctx context.Context, run PreflightRun) error
	// FinishPreflightRun sets the run's result and finish time and inserts
	// its per-check results in one commit.
	FinishPreflightRun(ctx context.Context, run PreflightRun, results []PreflightResult) error
}

// TransitionRequest asks the store to move a machine to a new state.
type TransitionRequest struct {
	MachineID string
	// ExpectedVersion is the state_version the decision was based on.
	ExpectedVersion int64
	To              fsm.State
	RuleName        string
	PolicyVersion   string
	TriggerEventID  string
	// Actor is "controller" or the email of the user who asked.
	Actor  string
	Reason string
	// Action, if set, is inserted in the same commit as the transition.
	Action *RepairAction
}

// ActorController is the Actor for automatic transitions.
const ActorController = "controller"

// Validate checks the request against the machine's current state.
// Implementations call it inside the transaction, after reading the row.
func (r TransitionRequest) Validate(current Machine) error {
	if r.MachineID == "" || r.MachineID != current.ID {
		return fmt.Errorf("store: transition for machine %q does not match row %q", r.MachineID, current.ID)
	}
	if r.Actor == "" {
		return errors.New("store: transition needs an actor")
	}
	if r.ExpectedVersion != current.StateVersion {
		return fmt.Errorf("store: machine %s is at version %d, expected %d: %w",
			current.ID, current.StateVersion, r.ExpectedVersion, ErrVersionConflict)
	}
	if err := fsm.Validate(current.State, r.To); err != nil {
		return err
	}
	if r.Action != nil && r.Action.MachineID != r.MachineID {
		return fmt.Errorf("store: action is for machine %q, transition is for %q", r.Action.MachineID, r.MachineID)
	}
	return nil
}

// ControllerWriter is the write side for the controller, the only component
// allowed to change machine state.
type ControllerWriter interface {
	// Transition moves a machine to a new state in one read-write
	// transaction: check state_version, reject an illegal edge
	// (fsm.ErrIllegalTransition), bump the version, and insert the
	// StateTransitions row and any RepairActions row. It returns the updated
	// machine, or ErrVersionConflict if the version has moved.
	Transition(ctx context.Context, req TransitionRequest) (Machine, error)
	// DetachNode deletes the machine's NodeAttachments row and clears
	// Machines.node_name when its Node object was deleted without a fault
	// (scale-down, Spot preemption). The state and state_version do not
	// change.
	//
	// nodeUID is the UID of the Node the controller saw deleted. The row is
	// only removed if it still carries that UID; otherwise the hardware has
	// registered again under a new Node since, and the call returns
	// ErrNotAttached and changes nothing. Without this a slow detach would
	// orphan a machine that had just come back.
	DetachNode(ctx context.Context, machineID, nodeUID string) error
	// InsertRepairAction records an action that comes with no state change,
	// such as a notify for a machine that stays where it is. The machine
	// must exist (ErrNotFound). Inserting an action ID the machine already
	// has changes nothing and is not an error, so a retry is safe.
	InsertRepairAction(ctx context.Context, a RepairAction) error
	// UpdateRepairAction writes an action's progress: status, finish time,
	// soak, evidence URI and error.
	UpdateRepairAction(ctx context.Context, a RepairAction) error
	// UpsertCspCase inserts or updates a CSP case.
	UpsertCspCase(ctx context.Context, c CspCase) error
	// SaveControllerState writes the whole row: cursor, heartbeat and brake.
	// The controller calls it after handling a batch of events and on a
	// timer, so the heartbeat advances even when nothing happens.
	SaveControllerState(ctx context.Context, c ControllerState) error
}
