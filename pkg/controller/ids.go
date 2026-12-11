package controller

import (
	"crypto/sha256"
	"fmt"
)

// Row IDs the controller creates are derived from the machine and the state
// version they belong to, not random. A machine's state version goes up by
// one on every transition, so (machine, version) names one stay in one state.
// That makes every write repeatable after a crash or a version conflict, and
// lets the controller find "the action of this stay" without extra state.

// deterministicID returns a UUID-shaped ID from the given parts.
func deterministicID(parts ...any) string {
	h := sha256.New()
	for _, p := range parts {
		fmt.Fprintf(h, "%v\x00", p)
	}
	b := h.Sum(nil)[:16]
	b[6] = b[6]&0x0f | 0x50 // version 5: name-based
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// stayActionID is the ID of the RepairActions row inserted by the transition
// that gives the machine state version v. A transition carries at most one.
func stayActionID(machineID string, v int64) string {
	return deterministicID("action", machineID, v)
}

// stayNotifyID is the ID of a notify row recorded during a stay, without a
// transition.
func stayNotifyID(machineID string, v int64) string {
	return deterministicID("notify", machineID, v)
}

// preflightRunID is the run ID of the n-th preflight attempt of a stay in
// UNTESTED.
func preflightRunID(machineID string, v int64, attempt int) string {
	return deterministicID("preflight", machineID, v, attempt)
}

// cspCaseID is the ID of the CSP case opened during a stay in QUARANTINED.
func cspCaseID(machineID string, v int64) string {
	return deterministicID("case", machineID, v)
}
