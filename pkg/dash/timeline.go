package dash

import (
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/store"
)

// Timeline row kinds.
const (
	KindEvent      = "event"
	KindTransition = "transition"
	KindAction     = "action"
	KindPreflight  = "preflight"
)

// kindRank breaks ties between rows with the same timestamp. The timeline is
// newest first, so an effect is listed above its cause: the action a
// transition started, then the transition, then the preflight run or event
// that triggered it.
var kindRank = map[string]int{KindAction: 0, KindTransition: 1, KindPreflight: 2, KindEvent: 3}

// CheckRow is one failed preflight check.
type CheckRow struct {
	Check  string
	Device string // empty for a node-level check
	Detail string // measured value against the threshold, when recorded
}

// TimelineRow is one entry in a machine's merged history. Kind says which
// group of fields is filled in.
type TimelineRow struct {
	Time string
	Ago  string
	Kind string

	// Event. Signature and Rule are also set for an action.
	Signature string
	Severity  string
	Device    string
	Burst     int64
	Source    string
	Message   string

	// Transition.
	From   fsm.State
	To     fsm.State
	Rule   string
	Reason string
	Actor  string

	// Action.
	Action      string
	Rung        int64
	Status      string
	EvidenceURI string
	Error       string
	// Took is how long a finished action or preflight run lasted.
	Took string

	// Preflight run.
	Trigger string
	// Result is PASS, FAIL or ERROR, or RUNNING while there is none.
	Result       string
	Suite        string
	FailedChecks []CheckRow
	// RunURL is the page with every check result of the run.
	RunURL string

	at time.Time
	id string
}

// TimelineData is the raw history of one machine.
type TimelineData struct {
	Events      []events.Event
	Transitions []store.Transition
	Actions     []store.RepairAction
	Runs        []store.PreflightRun
	// Results holds the per-check results of the runs that did not pass,
	// keyed by run ID.
	Results map[string][]store.PreflightResult
}

// BuildTimeline merges a machine's events, transitions, repair actions and
// preflight runs into one list, newest first. An action is placed at the
// time it was created and a preflight run at the time it started.
func BuildTimeline(d TimelineData, now time.Time) []TimelineRow {
	rows := make([]TimelineRow, 0, len(d.Events)+len(d.Transitions)+len(d.Actions)+len(d.Runs))
	for _, e := range d.Events {
		rows = append(rows, TimelineRow{
			Kind:      KindEvent,
			Signature: string(e.Signature),
			Severity:  string(e.Severity),
			Device:    e.DeviceID,
			Burst:     e.BurstCount,
			Source:    string(e.Source),
			Message:   e.Message,
			at:        e.Time,
			id:        e.ID,
		})
	}
	for _, t := range d.Transitions {
		rows = append(rows, TimelineRow{
			Kind:   KindTransition,
			From:   t.From,
			To:     t.To,
			Rule:   t.RuleName,
			Reason: t.Reason,
			Actor:  t.Actor,
			at:     t.Time,
		})
	}
	for _, a := range d.Actions {
		row := TimelineRow{
			Kind:        KindAction,
			Action:      string(a.Action),
			Rung:        a.Rung,
			Status:      string(a.Status),
			Signature:   string(a.Signature),
			Rule:        a.RuleName,
			EvidenceURI: a.EvidenceURI,
			Error:       a.Error,
			at:          a.CreatedAt,
			id:          a.ActionID,
		}
		// An action that finishes as it is recorded (notify) took no time
		// worth showing.
		if took := a.FinishedAt.Sub(a.CreatedAt); !a.FinishedAt.IsZero() && took >= time.Second {
			row.Took = FormatDuration(took)
		}
		rows = append(rows, row)
	}
	for _, r := range d.Runs {
		row := TimelineRow{
			Kind:    KindPreflight,
			Trigger: string(r.Trigger),
			Result:  string(r.Result),
			Suite:   r.SuiteVersion,
			RunURL:  RunURL(r.MachineID, r.RunID),
			at:      r.StartedAt,
			id:      r.RunID,
		}
		if row.Result == "" {
			row.Result = "RUNNING"
		}
		if !r.FinishedAt.IsZero() {
			row.Took = FormatDuration(r.FinishedAt.Sub(r.StartedAt))
		}
		for _, res := range d.Results[r.RunID] {
			if res.Passed {
				continue
			}
			row.FailedChecks = append(row.FailedChecks, buildCheckRow(res))
		}
		rows = append(rows, row)
	}
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if !a.at.Equal(b.at) {
			return a.at.After(b.at)
		}
		if kindRank[a.Kind] != kindRank[b.Kind] {
			return kindRank[a.Kind] < kindRank[b.Kind]
		}
		return a.id < b.id
	})
	for i := range rows {
		rows[i].Time = formatTime(rows[i].at)
		rows[i].Ago = age(rows[i].at, now)
	}
	return rows
}

func buildCheckRow(r store.PreflightResult) CheckRow {
	c := CheckRow{Check: r.CheckName}
	if r.DeviceID != events.NodeLevelDevice {
		c.Device = r.DeviceID
	}
	num := func(v float64) string { return strconv.FormatFloat(v, 'g', 6, 64) }
	unit := ""
	if r.Unit != "" {
		unit = " " + r.Unit
	}
	switch {
	case r.Value != nil && r.Threshold != nil:
		c.Detail = fmt.Sprintf("measured %s%s, threshold %s%s", num(*r.Value), unit, num(*r.Threshold), unit)
	case r.Value != nil:
		c.Detail = fmt.Sprintf("measured %s%s", num(*r.Value), unit)
	}
	keys := make([]string, 0, len(r.Details))
	for k := range r.Details {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if c.Detail != "" {
			c.Detail += ", "
		}
		c.Detail += fmt.Sprintf("%s=%v", k, r.Details[k])
	}
	return c
}
