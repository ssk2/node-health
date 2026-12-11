package dash

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"time"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/preflight/runner"
	"github.com/ssk2/node-health/pkg/store"
)

// RunURL is the page of one preflight run.
func RunURL(machineID, runID string) string {
	return "/machines/" + url.PathEscape(machineID) + "/preflight/" + url.PathEscape(runID)
}

// ResultRow is one check on one device in a preflight run.
type ResultRow struct {
	Check  string
	Device string // empty for a node-level check
	// Outcome is PASS, FAIL, or ERROR for a check that could not run.
	Outcome   string
	Value     string // measured value with its unit, when recorded
	Threshold string
	// Error is why the check could not run.
	Error string
	// Details are the remaining recorded facts, sorted by name. A nested
	// value is shown as JSON.
	Details []DetailRow
}

// DetailRow is one recorded fact of a result.
type DetailRow struct{ Name, Value string }

// RunView is the Preflight run page.
type RunView struct {
	MachineID  string
	MachineURL string
	NodeName   string
	RunID      string
	Trigger    string
	Suite      string
	Result     string // PASS, FAIL, ERROR or RUNNING
	Started    string
	Took       string
	Passed     int
	Failed     int
	Errors     int
	Results    []ResultRow
}

// buildRun shapes a run and its results. Results that did not pass come
// first, then by check and device.
func buildRun(m store.Machine, run store.PreflightRun, results []store.PreflightResult) RunView {
	v := RunView{
		MachineID: m.ID, MachineURL: "/machines/" + url.PathEscape(m.ID), NodeName: m.NodeName,
		RunID: run.RunID, Trigger: string(run.Trigger), Suite: run.SuiteVersion,
		Result: string(run.Result), Started: formatTime(run.StartedAt),
	}
	if v.Result == "" {
		v.Result = "RUNNING"
	}
	if !run.FinishedAt.IsZero() {
		v.Took = FormatDuration(run.FinishedAt.Sub(run.StartedAt))
	}
	rank := map[string]int{"ERROR": 0, "FAIL": 1, "PASS": 2}
	for _, r := range results {
		row := buildResultRow(r)
		switch row.Outcome {
		case "PASS":
			v.Passed++
		case "FAIL":
			v.Failed++
		default:
			v.Errors++
		}
		v.Results = append(v.Results, row)
	}
	sort.SliceStable(v.Results, func(i, j int) bool {
		a, b := v.Results[i], v.Results[j]
		if rank[a.Outcome] != rank[b.Outcome] {
			return rank[a.Outcome] < rank[b.Outcome]
		}
		if a.Check != b.Check {
			return a.Check < b.Check
		}
		return a.Device < b.Device
	})
	return v
}

func buildResultRow(r store.PreflightResult) ResultRow {
	row := ResultRow{Check: r.CheckName, Outcome: "FAIL"}
	if r.Passed {
		row.Outcome = "PASS"
	}
	if r.DeviceID != events.NodeLevelDevice {
		row.Device = r.DeviceID
	}
	num := func(v *float64) string {
		if v == nil {
			return ""
		}
		s := strconv.FormatFloat(*v, 'g', 6, 64)
		if r.Unit != "" {
			s += " " + r.Unit
		}
		return s
	}
	row.Value, row.Threshold = num(r.Value), num(r.Threshold)
	keys := make([]string, 0, len(r.Details))
	for k := range r.Details {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		val := r.Details[k]
		if k == runner.DetailError && !r.Passed {
			row.Outcome, row.Error = "ERROR", fmt.Sprint(val)
			continue
		}
		text := fmt.Sprint(val)
		switch val.(type) {
		case map[string]any, []any:
			if b, err := json.Marshal(val); err == nil {
				text = string(b)
			}
		}
		row.Details = append(row.Details, DetailRow{Name: k, Value: text})
	}
	return row
}

// run loads one preflight run of a machine. The store lists a machine's
// runs newest first; the run is looked up among them.
func (l *loader) run(ctx context.Context, machineID, runID string) (RunView, error) {
	m, err := l.r.GetMachine(ctx, machineID)
	if err != nil {
		return RunView{}, err
	}
	runs, err := l.r.ListPreflightRuns(ctx, machineID, 0)
	if err != nil {
		return RunView{}, err
	}
	for _, run := range runs {
		if run.RunID != runID {
			continue
		}
		results, err := l.r.ListPreflightResults(ctx, machineID, runID)
		if err != nil {
			return RunView{}, err
		}
		return buildRun(m, run, results), nil
	}
	return RunView{}, fmt.Errorf("preflight run %s of machine %s: %w", runID, machineID, store.ErrNotFound)
}

func (s *server) preflightRun(ctx context.Context, r *http.Request, _ time.Time) (page, string, error) {
	id, run := r.PathValue("id"), r.PathValue("run")
	p := page{
		Title:          "Preflight run " + ShortID(run),
		Active:         "fleet",
		RefreshURL:     "/fragments" + RunURL(id, run),
		RefreshSeconds: RefreshSeconds,
	}
	data, err := s.load.run(ctx, id, run)
	p.Data = data
	return p, "preflight", err
}
