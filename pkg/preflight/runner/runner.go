// Package runner runs a profile's preflight suite on one node and records
// the outcome, following the contract in pkg/preflight: start the run, run
// every check, append one HARD preflight:<failure> event per failed result,
// and finish the run with the per-check results. It is the body of
// cmd/node-preflight.
//
// It only ever holds a store.NodeWriter, so it cannot change machine state.
package runner

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"runtime/debug"
	"strings"
	"time"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/preflight"
	"github.com/ssk2/node-health/pkg/profile"
	"github.com/ssk2/node-health/pkg/store"
)

// DefaultCheckTimeout bounds one check when Config.CheckTimeout is zero. The
// whole fast suite is meant to take around ten minutes.
const DefaultCheckTimeout = 10 * time.Minute

// Keys in the Attributes of a preflight failure event.
const (
	AttrRunID        = "run_id"
	AttrCheck        = "check"
	AttrTrigger      = "trigger"
	AttrSuiteVersion = "suite_version"
	AttrValue        = "value"
	AttrThreshold    = "threshold"
	AttrUnit         = "unit"
)

// Config says which run this is.
type Config struct {
	// MachineID and RunID are picked by the controller. Both are required.
	MachineID string
	RunID     string
	// Trigger is why the run was started. Required.
	Trigger store.PreflightTrigger
	// NodeName is recorded on failure events.
	NodeName string
	// CheckTimeout bounds each check. Zero means DefaultCheckTimeout.
	CheckTimeout time.Duration

	// Now is the clock for run and event times. Nil means time.Now.
	Now func() time.Time
	// NewID returns a fresh event ID. Nil means a random UUID.
	NewID func() string
	// Logger gets one line per check and per result. Nil discards.
	Logger *slog.Logger
}

// ValidTrigger reports whether t is a trigger the schema knows.
func ValidTrigger(t store.PreflightTrigger) bool {
	switch t {
	case store.TriggerNew, store.TriggerPostRepair, store.TriggerPeriodic, store.TriggerManual:
		return true
	}
	return false
}

// Validate checks the fields Run needs.
func (c Config) Validate() error {
	switch {
	case c.MachineID == "":
		return errors.New("preflight: machine ID is required")
	case c.RunID == "":
		return errors.New("preflight: run ID is required")
	case !ValidTrigger(c.Trigger):
		return fmt.Errorf("preflight: unknown trigger %q (want %s, %s, %s or %s)", c.Trigger,
			store.TriggerNew, store.TriggerPostRepair, store.TriggerPeriodic, store.TriggerManual)
	case c.CheckTimeout < 0:
		return fmt.Errorf("preflight: check timeout must not be negative, got %s", c.CheckTimeout)
	}
	return nil
}

// DetailError is the Details key of a result row that records why a check
// could not run. Such a row has Passed false and raised no event.
const DetailError = "error"

// CheckError is a check that could not run: it returned an error, timed
// out, panicked, or returned results that cannot be stored.
type CheckError struct {
	Check string
	Err   error
}

// Report is what a finished run wrote to the store.
type Report struct {
	Outcome store.PreflightOutcome
	Run     store.PreflightRun
	// Results are the rows stored for the run, in check order.
	Results []store.PreflightResult
	// Events are the failure events appended, one per failed result.
	Events []events.Event
	// Errors are the reasons for an ERROR outcome.
	Errors []CheckError
}

// Run runs the profile's suite and records it. It returns the report once
// the run's result is in the store: PASS if every result passed, FAIL if any
// failed, ERROR if any check could not run, the suite has no checks, or a
// check returned no results. ERROR wins over FAIL.
//
// The returned error is not about the checks. It is non-nil when the run
// could not be recorded (bad config, or a store write failed); the result is
// then not in the store and the controller retries with a new run.
//
// Every check runs, whatever the earlier ones did, so one run reports all it
// can. Failed results raise their events even when the outcome is ERROR.
// Events are written before the run is finished, so a result the controller
// can see always has its events behind it.
func Run(ctx context.Context, cfg Config, w store.NodeWriter, p profile.Profile) (Report, error) {
	var rep Report
	if err := cfg.Validate(); err != nil {
		return rep, err
	}
	if w == nil || p == nil {
		return rep, errors.New("preflight: a store and a profile are required")
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	newID := cfg.NewID
	if newID == nil {
		newID = newUUID
	}
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	timeout := cfg.CheckTimeout
	if timeout == 0 {
		timeout = DefaultCheckTimeout
	}

	suite := p.Preflight()
	if suite == nil {
		return rep, fmt.Errorf("preflight: profile %s has no preflight suite", p.Name())
	}
	rep.Run = store.PreflightRun{
		MachineID:    cfg.MachineID,
		RunID:        cfg.RunID,
		Trigger:      cfg.Trigger,
		SuiteVersion: suite.Version(),
		StartedAt:    now().UTC(),
	}
	log = log.With("machine", cfg.MachineID, "run", cfg.RunID, "node", cfg.NodeName)
	if err := w.StartPreflightRun(ctx, rep.Run); err != nil {
		return rep, fmt.Errorf("preflight: start run %s: %w", cfg.RunID, err)
	}
	checks := suite.Checks()
	log.Info("preflight started", "profile", p.Name(), "suite", rep.Run.SuiteVersion,
		"trigger", cfg.Trigger, "checks", len(checks), "checkTimeout", timeout)

	// failures[i] is the failure name for rep.Results[i], when it failed.
	failures := map[int]string{}
	seen := map[[2]string]bool{}
	fail := func(check string, err error) {
		rep.Errors = append(rep.Errors, CheckError{Check: check, Err: err})
		log.Error("check could not run", "check", check, "err", err)
		// Keep the reason with the run, so an ERROR can be read later
		// without the Job's log. It is a result row that did not pass and
		// raises no event: nothing was found wrong with the hardware.
		key := [2]string{check, events.NodeLevelDevice}
		if check == "" || seen[key] {
			return
		}
		seen[key] = true
		rep.Results = append(rep.Results, store.PreflightResult{
			MachineID: cfg.MachineID, RunID: cfg.RunID, CheckName: check, DeviceID: events.NodeLevelDevice,
			Details: map[string]any{DetailError: err.Error()},
		})
	}
	if len(checks) == 0 {
		fail("", errors.New("the suite has no checks"))
	}

	for _, check := range checks {
		name, results, err := runCheck(ctx, check, timeout)
		if err != nil {
			fail(name, err)
			continue
		}
		if len(results) == 0 {
			fail(name, errors.New("the check returned no results"))
			continue
		}
		log.Info("check finished", "check", name, "results", len(results))
		for _, r := range results {
			device := r.DeviceID
			if device == "" {
				device = events.NodeLevelDevice
			}
			// (check, device) is the key of the result row.
			if key := [2]string{name, device}; seen[key] {
				fail(name, fmt.Errorf("a second result for device %s; kept the first", device))
				continue
			} else {
				seen[key] = true
			}
			if !r.Passed {
				failures[len(rep.Results)] = r.Failure
			}
			rep.Results = append(rep.Results, store.PreflightResult{
				MachineID: cfg.MachineID,
				RunID:     cfg.RunID,
				CheckName: name,
				DeviceID:  device,
				Passed:    r.Passed,
				Value:     r.Value,
				Threshold: r.Threshold,
				Unit:      r.Unit,
				Details:   r.Details,
			})
			attrs := []any{"check", name, "device", device, "passed", r.Passed}
			if r.Value != nil {
				attrs = append(attrs, "value", *r.Value)
			}
			if r.Threshold != nil {
				attrs = append(attrs, "threshold", *r.Threshold)
			}
			if r.Unit != "" {
				attrs = append(attrs, "unit", r.Unit)
			}
			if r.Passed {
				log.Info("check result", attrs...)
			} else {
				log.Warn("check result", append(attrs, "failure", r.Failure)...)
			}
		}
	}

	finished := now().UTC()
	for i, r := range rep.Results {
		failure, failed := failures[i]
		if !failed {
			continue // it passed, or it could not run
		}
		rep.Events = append(rep.Events, failureEvent(cfg, rep.Run, r, failure, finished, newID()))
	}
	switch {
	case len(rep.Errors) > 0:
		rep.Outcome = store.PreflightError
	case len(rep.Events) > 0:
		rep.Outcome = store.PreflightFail
	default:
		rep.Outcome = store.PreflightPass
	}

	if len(rep.Events) > 0 {
		if err := w.AppendEvents(ctx, rep.Events); err != nil {
			return rep, fmt.Errorf("preflight: append %d failure events for run %s: %w", len(rep.Events), cfg.RunID, err)
		}
	}
	rep.Run.FinishedAt = finished
	rep.Run.Result = rep.Outcome
	if err := w.FinishPreflightRun(ctx, rep.Run, rep.Results); err != nil {
		return rep, fmt.Errorf("preflight: finish run %s: %w", cfg.RunID, err)
	}
	log.Info("preflight finished", "result", rep.Outcome, "results", len(rep.Results),
		"failed", len(rep.Events), "errors", len(rep.Errors), "duration", finished.Sub(rep.Run.StartedAt))
	return rep, nil
}

// runCheck runs one check with a timeout. A panic in the check comes back as
// an error. If the check ignores its context, runCheck stops waiting for it
// at the deadline and leaves it running; the process exits soon after.
func runCheck(ctx context.Context, check profile.Check, timeout time.Duration) (name string, results []profile.CheckResult, err error) {
	if check == nil {
		return "", nil, errors.New("the suite has a nil check")
	}
	name, err = checkName(check)
	if err != nil {
		return name, nil, err
	}

	if err := ctx.Err(); err != nil {
		return name, nil, fmt.Errorf("the run was cancelled: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	type outcome struct {
		results []profile.CheckResult
		err     error
	}
	done := make(chan outcome, 1)
	go func() {
		var out outcome
		defer func() {
			if r := recover(); r != nil {
				out = outcome{err: fmt.Errorf("the check panicked: %v\n%s", r, debug.Stack())}
			}
			done <- out
		}()
		out.results, out.err = check.Run(ctx)
	}()

	select {
	case out := <-done:
		return name, out.results, out.err
	case <-ctx.Done():
	}
	// Prefer an answer that arrived at the same moment as the deadline.
	select {
	case out := <-done:
		return name, out.results, out.err
	default:
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return name, nil, fmt.Errorf("the check timed out after %s", timeout)
	}
	return name, nil, fmt.Errorf("the run was cancelled: %w", ctx.Err())
}

func checkName(check profile.Check) (name string, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("the check's Name panicked: %v", r)
		}
	}()
	name = check.Name()
	if name == "" {
		return "", errors.New("the check has no name")
	}
	return name, nil
}

// failureEvent is the event for one failed result.
func failureEvent(cfg Config, run store.PreflightRun, r store.PreflightResult, failure string, at time.Time, id string) events.Event {
	attrs := map[string]any{
		AttrRunID:        cfg.RunID,
		AttrCheck:        r.CheckName,
		AttrTrigger:      string(cfg.Trigger),
		AttrSuiteVersion: run.SuiteVersion,
	}
	if r.Value != nil {
		attrs[AttrValue] = *r.Value
	}
	if r.Threshold != nil {
		attrs[AttrThreshold] = *r.Threshold
	}
	if r.Unit != "" {
		attrs[AttrUnit] = r.Unit
	}
	// An event's device is empty for the whole node; a result row uses "*".
	device, where := r.DeviceID, r.DeviceID
	if device == events.NodeLevelDevice {
		device, where = "", "the node"
	}
	return events.Event{
		MachineID:  cfg.MachineID,
		Time:       at,
		ID:         id,
		Source:     events.SourcePreflight,
		Signature:  preflight.FailureSignature(FailureName(r.CheckName, failure)),
		Severity:   events.Hard,
		DeviceID:   device,
		BurstCount: 1,
		Message:    fmt.Sprintf("preflight check %s failed on %s", r.CheckName, where),
		Attributes: attrs,
		NodeName:   cfg.NodeName,
	}
}

// maxFailureLen is what is left of a signature after "preflight:".
const maxFailureLen = events.MaxSignatureLen - len(events.DomainPreflight) - 1

// FailureName returns the name used in the preflight:<name> signature of a
// failed result. It is the check's own CheckResult.Failure when that makes a
// valid signature. An empty one becomes "<check>_failed", and anything a
// signature cannot hold (upper case, dashes, too long) is folded into the
// allowed characters, so the same failure always gets the same signature and
// one sloppy name cannot make the whole run unrecordable.
func FailureName(check, failure string) string {
	if failure == "" {
		failure = check + "_failed"
	}
	if preflight.FailureSignature(failure).Validate() == nil {
		return failure
	}
	var b strings.Builder
	for _, r := range strings.ToLower(failure) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := b.String()
	if len(out) > maxFailureLen {
		out = out[:maxFailureLen]
	}
	if strings.Trim(out, "_") == "" {
		return "check_failed"
	}
	return out
}

func newUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
