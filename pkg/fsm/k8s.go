package fsm

// Kubernetes mirror of a state: the label, taint and cordon the controller
// applies. Kept free of client-go types so this package stays dependency-free.

const (
	// Domain prefixes every label and taint this system owns.
	Domain = "nodehealth.mirendil.io"

	// StateLabel carries the machine state on the Node object.
	StateLabel = Domain + "/state"

	TaintUntested    = Domain + "/untested"
	TaintDegraded    = Domain + "/degraded"
	TaintQuarantined = Domain + "/quarantined"

	TaintValue = "true"
)

// TaintEffect mirrors the Kubernetes taint effects we use.
type TaintEffect string

const (
	NoSchedule TaintEffect = "NoSchedule"
	NoExecute  TaintEffect = "NoExecute"
)

// Taint is a node taint, shaped like corev1.Taint.
type Taint struct {
	Key    string
	Value  string
	Effect TaintEffect
}

// Effect is what a state means for the Node object.
type Effect struct {
	// Label is the value of StateLabel.
	Label string
	// Taint is the health taint for the state, or nil for none. The
	// controller removes any other health taint it owns.
	Taint *Taint
	// Cordon marks the node unschedulable.
	Cordon bool
}

// HealthTaintKeys lists every taint key the controller owns, so it can remove
// the ones that do not belong to the current state.
func HealthTaintKeys() []string {
	return []string{TaintUntested, TaintDegraded, TaintQuarantined}
}

// EffectOf returns the Kubernetes effect for a state, per the design's state
// table. The second result is false for RETIRED, which has no node effect:
// a machine is only retired once its node is attached to different hardware,
// so that Node object belongs to another machine and must not be touched.
//
// No state deletes a node. Deleting one is an explicit repair action
// (recreate), and like every node write it must first pass
// store.Attachment.Check.
func EffectOf(s State) (Effect, bool) {
	e := Effect{Label: string(s)}
	switch s {
	case Untested:
		e.Taint = &Taint{TaintUntested, TaintValue, NoSchedule}
	case Healthy:
	case Degraded:
		e.Taint = &Taint{TaintDegraded, TaintValue, NoSchedule}
	case Quarantined:
		e.Taint = &Taint{TaintQuarantined, TaintValue, NoExecute}
	case Repairing:
		e.Taint = &Taint{TaintQuarantined, TaintValue, NoExecute}
		e.Cordon = true
	case CSPRepair:
		e.Cordon = true
	default:
		return Effect{}, false
	}
	return e, true
}
