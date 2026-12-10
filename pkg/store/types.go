package store

import (
	"time"

	"github.com/ssk2/node-health/pkg/csp"
	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/policy"
)

// The types below map one-to-one onto the tables in pkg/store/schema. Zero
// values (empty string, zero time, nil pointer) stand for NULL columns.

// Machine is a Machines row: one piece of hardware, whatever node name it
// currently has.
type Machine struct {
	ID                 string
	AcceleratorProfile string
	HostSerial         string
	CSP                string // gcp, aws, mock
	CSPInstanceID      string
	CSPPhysicalHost    string
	Zone               string
	TopologyGroupID    string
	// NodeName is the last node this hardware ran as. It is history: the
	// node may now be attached to a different machine.
	NodeName string
	State    fsm.State
	// StateVersion is the optimistic concurrency token for the FSM. It goes
	// up by one on every transition.
	StateVersion  int64
	StateSince    time.Time
	FirstSeen     time.Time
	LastHeartbeat time.Time
	UpdatedAt     time.Time
}

// Attachment is a NodeAttachments row: the one machine on a node right now.
// Machines keeps every piece of hardware a node or instance has ever been;
// this is the current mapping.
type Attachment struct {
	NodeName      string
	MachineID     string
	CSP           string
	CSPInstanceID string
	AttachedAt    time.Time // commit timestamp
}

// Device is a Devices row.
type Device struct {
	MachineID string
	DeviceID  string // gpu0..gpu7, nic0..nic7, nvswitch0..
	Kind      events.DeviceKind
	Serial    string
	UUID      string // GPU-xxxxxxxx
	PCIBusID  string
	Model     string
	Firmware  string
	FirstSeen time.Time
	LastSeen  time.Time
}

// Transition is a StateTransitions row.
type Transition struct {
	MachineID      string
	Time           time.Time // commit timestamp
	From           fsm.State
	To             fsm.State
	RuleName       string
	PolicyVersion  string
	TriggerEventID string
	Actor          string // "controller" or a user email
	Reason         string
}

// ActionStatus is RepairActions.status.
type ActionStatus string

const (
	ActionPending   ActionStatus = "PENDING"
	ActionRunning   ActionStatus = "RUNNING"
	ActionSucceeded ActionStatus = "SUCCEEDED"
	ActionFailed    ActionStatus = "FAILED"
	ActionTimedOut  ActionStatus = "TIMED_OUT"
)

// Finished reports whether the action has stopped running.
func (s ActionStatus) Finished() bool {
	return s == ActionSucceeded || s == ActionFailed || s == ActionTimedOut
}

// RepairAction is a RepairActions row: one attempt at one ladder rung.
type RepairAction struct {
	MachineID string
	ActionID  string
	// Signature is what the ladder counts the attempt against.
	Signature     events.Signature
	RuleName      string
	Rung          int64
	Action        policy.Action
	Status        ActionStatus
	CreatedAt     time.Time
	FinishedAt    time.Time
	SoakPassedAt  time.Time // zero until clean for the soak period
	EvidenceURI   string
	Error         string
	PolicyVersion string
}

// PreflightTrigger is PreflightRuns.trigger.
type PreflightTrigger string

const (
	TriggerNew        PreflightTrigger = "NEW"
	TriggerPostRepair PreflightTrigger = "POST_REPAIR"
	TriggerPeriodic   PreflightTrigger = "PERIODIC"
	TriggerManual     PreflightTrigger = "MANUAL"
)

// PreflightOutcome is PreflightRuns.result.
type PreflightOutcome string

const (
	PreflightPass  PreflightOutcome = "PASS"
	PreflightFail  PreflightOutcome = "FAIL"
	PreflightError PreflightOutcome = "ERROR"
)

// PreflightRun is a PreflightRuns row.
type PreflightRun struct {
	MachineID    string
	RunID        string
	Trigger      PreflightTrigger
	SuiteVersion string
	StartedAt    time.Time
	FinishedAt   time.Time
	Result       PreflightOutcome // empty while running
}

// PreflightResult is a PreflightResults row: one check on one device.
type PreflightResult struct {
	MachineID string
	RunID     string
	CheckName string // dcgm_diag_r2, nccl_allreduce, matmul_checksum
	DeviceID  string // events.NodeLevelDevice for node-level checks
	Passed    bool
	Value     *float64
	Threshold *float64
	Unit      string
	Details   map[string]any
}

// CaseStatus is CspCases.status.
type CaseStatus string

const (
	CaseOpen         CaseStatus = "OPEN"
	CaseAcknowledged CaseStatus = "ACKNOWLEDGED"
	CaseInRepair     CaseStatus = "IN_REPAIR"
	CaseResolved     CaseStatus = "RESOLVED"
	CaseRejected     CaseStatus = "REJECTED"
)

// Terminal reports whether the case is closed.
func (s CaseStatus) Terminal() bool { return s == CaseResolved || s == CaseRejected }

// CspCase is a CspCases row.
type CspCase struct {
	CaseID      string
	MachineID   string
	CSP         string
	CSPCaseRef  string // operation or ticket ID from the CSP
	FaultReason csp.FaultBehavior
	Status      CaseStatus
	OpenedAt    time.Time
	UpdatedAt   time.Time
	ResolvedAt  time.Time
	Resolution  string
	EvidenceURI string
}
