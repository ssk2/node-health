package xid

import (
	"regexp"
	"sort"
	"strings"

	"github.com/ssk2/node-health/pkg/events"
)

// Info is the catalog entry for one Xid.
type Info struct {
	Xid      int64
	Severity events.Severity
	// Meaning is a short description for messages and the dashboard.
	Meaning string
	// FollowOn marks an Xid that only ever trails another error on the same
	// GPU. It is folded into the event before it instead of standing alone.
	FollowOn bool
	// PerAction marks an Xid whose severity depends on the recovery action
	// the driver reports in the message (Xid 154). Severity is the value
	// used when the message cannot be parsed.
	PerAction bool
	// Known is false for an Xid that is not in the catalog.
	Known bool
}

// The table in docs/DESIGN.md, "GPU: Xid events". Keep the two in step.
var catalog = map[int64]Info{
	13:  {Severity: events.Info, Meaning: "Graphics engine exception"},
	31:  {Severity: events.Info, Meaning: "GPU memory page fault"},
	43:  {Severity: events.Info, Meaning: "GPU stopped processing"},
	45:  {Severity: events.Info, Meaning: "Preemptive cleanup (follow-on)", FollowOn: true},
	48:  {Severity: events.Hard, Meaning: "Double-bit ECC"},
	63:  {Severity: events.Soft, Meaning: "Row remap recorded (pending)"},
	64:  {Severity: events.Hard, Meaning: "Row remap failure"},
	74:  {Severity: events.Hard, Meaning: "NVLink error"},
	79:  {Severity: events.Hard, Meaning: "GPU fallen off the bus"},
	92:  {Severity: events.Soft, Meaning: "High single-bit ECC rate"},
	94:  {Severity: events.Info, Meaning: "Contained ECC error"},
	95:  {Severity: events.Hard, Meaning: "Uncontained ECC error"},
	119: {Severity: events.Hard, Meaning: "GSP RPC timeout"},
	120: {Severity: events.Hard, Meaning: "GSP error"},
	154: {Severity: events.Info, Meaning: "GPU recovery action changed", PerAction: true},
}

// Lookup returns the catalog entry for an Xid. An Xid that is not in the
// catalog is INFO: recorded, never acted on.
func Lookup(n int64) Info {
	if info, ok := catalog[n]; ok {
		info.Xid, info.Known = n, true
		return info
	}
	return Info{Xid: n, Severity: events.Info, Meaning: "Unknown Xid"}
}

// Catalog returns every known Xid in numeric order.
func Catalog() []Info {
	out := make([]Info, 0, len(catalog))
	for n := range catalog {
		out = append(out, Lookup(n))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Xid < out[j].Xid })
	return out
}

// Signature returns the event signature for a line, e.g. xid:79.
func (l Line) Signature() events.Signature { return events.XidSignature(l.Xid) }

// Severity returns the severity of a parsed line: the catalog value, or for
// a per-action Xid (154) the severity of the recovery action it reports.
func (l Line) Severity() events.Severity {
	info := Lookup(l.Xid)
	if info.PerAction {
		if action, ok := RecoveryAction(l.Message); ok {
			return RecoveryActionSeverity(action)
		}
	}
	return info.Severity
}

// Xid 154: "GPU recovery action changed from 0x0 (None) to 0x2 (Node Reboot Required)".
var recoveryRE = regexp.MustCompile(`(?i)recovery action changed from .*? to (?:0x[0-9a-f]+ )?\(([^)]+)\)`)

// RecoveryAction returns the new recovery action named in an Xid 154
// message, e.g. "Node Reboot Required".
func RecoveryAction(message string) (string, bool) {
	m := recoveryRE.FindStringSubmatch(message)
	if m == nil {
		return "", false
	}
	return strings.TrimSpace(m[1]), true
}

// RecoveryActionSeverity maps an Xid 154 recovery action to a severity:
// "None" is INFO, an action that can wait for the workload to drain is SOFT,
// and anything else (GPU reset, node reboot, an action we do not know) is
// HARD.
func RecoveryActionSeverity(action string) events.Severity {
	a := strings.ToLower(strings.TrimSpace(action))
	switch {
	case a == "none":
		return events.Info
	case strings.HasPrefix(a, "drain"):
		return events.Soft
	}
	return events.Hard
}
