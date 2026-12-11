package component

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/profile"
)

// The document node-component-preflight prints, schema version 1. The field
// list is preflight-rs/src/schema.rs; preflight-rs/README.md describes it.
type report struct {
	SchemaVersion int           `json:"schema_version"`
	Tool          string        `json:"tool"`
	ToolVersion   string        `json:"tool_version"`
	Seed          uint64        `json:"seed"`
	Injected      bool          `json:"injected"`
	Injections    []string      `json:"injections"`
	Checks        []checkStatus `json:"checks"`
	Results       []result      `json:"results"`
}

type checkStatus struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Message    string `json:"message"`
	DurationMS int64  `json:"duration_ms"`
}

type result struct {
	Check     string         `json:"check"`
	Device    string         `json:"device"`
	Passed    bool           `json:"passed"`
	Failure   *string        `json:"failure"`
	Value     *float64       `json:"value"`
	Threshold *float64       `json:"threshold"`
	Unit      string         `json:"unit"`
	Details   map[string]any `json:"details"`
	Injected  bool           `json:"injected"`
}

// Statuses of a check in the document.
const (
	statusCompleted   = "completed"
	statusUnavailable = "unavailable"
	statusTimedOut    = "timed_out"
	statusCancelled   = "cancelled"
	statusError       = "error"
)

// parse reads the document strictly: one JSON object, a schema version this
// package knows, no unknown fields, nothing after it.
func parse(stdout []byte) (*report, error) {
	if len(bytes.TrimSpace(stdout)) == 0 {
		return nil, errors.New("the binary printed nothing")
	}
	// The version first, on its own: a newer document may have fields this
	// package does not know, and the useful error is about the version.
	var head struct {
		SchemaVersion *int `json:"schema_version"`
	}
	if err := json.Unmarshal(stdout, &head); err != nil {
		return nil, fmt.Errorf("output is not the JSON document: %w (%s)", err, excerpt(stdout))
	}
	if head.SchemaVersion == nil {
		return nil, fmt.Errorf("output has no schema_version (%s)", excerpt(stdout))
	}
	if *head.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("schema version %d is not supported (this adapter reads %d); "+
			"the binary and the adapter are from different builds", *head.SchemaVersion, SchemaVersion)
	}
	dec := json.NewDecoder(bytes.NewReader(stdout))
	dec.DisallowUnknownFields()
	var rep report
	if err := dec.Decode(&rep); err != nil {
		return nil, fmt.Errorf("output does not match schema version %d: %w", SchemaVersion, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("output has data after the JSON document")
	}
	return &rep, nil
}

// excerpt is the start of the output, for an error message.
func excerpt(b []byte) string {
	const max = 120
	b = bytes.TrimSpace(b)
	if len(b) > max {
		return fmt.Sprintf("%q...", b[:max])
	}
	return fmt.Sprintf("%q", b)
}

// results maps the document of a run of one check onto check results.
// injecting says whether the adapter asked for a fault to be injected.
func (r *report) results(check string, injecting bool) ([]profile.CheckResult, error) {
	if r.Injected && !injecting {
		// Never let a faked fault pass for a real one.
		return nil, fmt.Errorf("the document says faults were injected (%v) but none was asked for", r.Injections)
	}
	if len(r.Checks) != 1 || r.Checks[0].Name != check {
		names := make([]string, 0, len(r.Checks))
		for _, c := range r.Checks {
			names = append(names, c.Name)
		}
		return nil, fmt.Errorf("the document is about checks %v, want only %s", names, check)
	}
	st := r.Checks[0]
	switch st.Status {
	case statusCompleted:
		if len(r.Results) == 0 {
			return nil, errors.New("the check completed with no results")
		}
	case statusTimedOut:
		// A fault found before the time ran out is still a fault, and the
		// runner raises its event. With none found there is no verdict.
		if len(r.Results) == 0 {
			return nil, fmt.Errorf("the check ran out of time: %s", st.Message)
		}
	case statusUnavailable:
		return nil, fmt.Errorf("the check is not available: %s", st.Message)
	case statusCancelled:
		return nil, fmt.Errorf("the check was cancelled: %s", st.Message)
	case statusError:
		return nil, fmt.Errorf("the check could not run: %s", st.Message)
	default:
		return nil, fmt.Errorf("unknown check status %q", st.Status)
	}

	out := make([]profile.CheckResult, 0, len(r.Results))
	seen := map[string]bool{}
	for _, res := range r.Results {
		if res.Check != check {
			return nil, fmt.Errorf("a result for check %q in a run of %s", res.Check, check)
		}
		if res.Device == "" {
			return nil, errors.New("a result with no device")
		}
		if seen[res.Device] {
			return nil, fmt.Errorf("two results for device %s", res.Device)
		}
		seen[res.Device] = true
		cr := profile.CheckResult{
			DeviceID:  res.Device,
			Passed:    res.Passed,
			Value:     res.Value,
			Threshold: res.Threshold,
			Unit:      res.Unit,
			Details:   map[string]any{},
		}
		for k, v := range res.Details {
			cr.Details[k] = v
		}
		switch {
		case res.Passed && res.Failure != nil:
			return nil, fmt.Errorf("device %s passed but has failure %q", res.Device, *res.Failure)
		case res.Passed && st.Status == statusTimedOut:
			return nil, fmt.Errorf("device %s passed in a check that ran out of time", res.Device)
		case !res.Passed && res.Failure == nil:
			return nil, fmt.Errorf("device %s failed with no failure name", res.Device)
		case !res.Passed:
			if err := events.PreflightSignature(*res.Failure).Validate(); err != nil {
				return nil, fmt.Errorf("device %s: failure name %q cannot be a signature: %w", res.Device, *res.Failure, err)
			}
			cr.Failure = *res.Failure
		}
		if res.Injected {
			cr.Details[DetailInjected] = true
		}
		if st.Status != statusCompleted {
			cr.Details[DetailStatus] = st.Status
		}
		out = append(out, cr)
	}
	return out, nil
}
