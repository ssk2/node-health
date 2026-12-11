package dash

import (
	"time"

	"github.com/ssk2/node-health/pkg/fsm"
)

// stateSLO is how long a machine may sit in a state before the dashboard
// flags it. HEALTHY and RETIRED have no limit. These are the only copies of
// the numbers: change them here.
var stateSLO = map[fsm.State]time.Duration{
	fsm.Untested:    30 * time.Minute,
	fsm.Degraded:    12 * time.Hour,
	fsm.Quarantined: time.Hour,
	fsm.Repairing:   2 * time.Hour,
	fsm.CSPRepair:   7 * 24 * time.Hour,
}

// SLO returns the longest a machine should stay in s, and false if the state
// has no limit.
func SLO(s fsm.State) (time.Duration, bool) {
	d, ok := stateSLO[s]
	return d, ok
}

// OverSLO reports whether a machine that entered s at since has been there
// longer than the state's SLO. Exactly at the limit is still within it.
func OverSLO(s fsm.State, since, now time.Time) bool {
	d, ok := SLO(s)
	return ok && now.Sub(since) > d
}

const (
	// ControllerStaleAfter is the heartbeat age past which the banner warns
	// that the controller may be down.
	ControllerStaleAfter = 2 * time.Minute
	// HotSpotMinHosts is how many distinct machines must see events on the
	// same GPU index before the Signals page marks the slot as a hot spot.
	HotSpotMinHosts = 2
)
