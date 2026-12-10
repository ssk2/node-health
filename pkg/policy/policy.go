// Package policy holds the remediation policy: an escalation ladder per fault
// signature, retry budgets, soak periods and the fleet brake, written as YAML
// (docs/DESIGN.md, "Remediation: actions and policy").
//
// This package defines the types and the loader. Deciding which rung to run
// from the event history belongs to the controller.
package policy

import (
	"fmt"
	"time"

	"github.com/ssk2/node-health/pkg/csp"
	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
)

// Action names a repair step. Core actions are listed below; accelerator
// profiles add their own (gpu_reset, reload_driver, ...).
type Action string

// Core actions, available for every accelerator type.
const (
	ActionCordon          Action = "cordon"
	ActionTaint           Action = "taint"
	ActionDrain           Action = "drain"
	ActionCollectEvidence Action = "collect_evidence"
	ActionReboot          Action = "reboot"
	ActionRecreate        Action = "recreate"
	ActionRunPreflight    Action = "run_preflight"
	ActionCSPReport       Action = "csp_report"
	ActionNotify          Action = "notify"
	ActionRetire          Action = "retire"
)

// CoreActions returns every core action.
func CoreActions() []Action {
	return []Action{
		ActionCordon, ActionTaint, ActionDrain, ActionCollectEvidence, ActionReboot,
		ActionRecreate, ActionRunPreflight, ActionCSPReport, ActionNotify, ActionRetire,
	}
}

// NeedsEvidence reports whether collect_evidence runs implicitly before a,
// so a CSP case carries logs from the failure and not from a clean reboot.
func (a Action) NeedsEvidence() bool {
	return a == ActionReboot || a == ActionRecreate || a == ActionCSPReport
}

// Defaults from the design.
const (
	// DefaultSoak is how long a machine must stay clean after a repair before
	// the attempt counts as a fix.
	DefaultSoak = 24 * time.Hour
	// DefaultBrakeMaxPercent and DefaultBrakeWindow bound how much of a pool
	// may move into QUARANTINED or REPAIRING before automation halts.
	DefaultBrakeMaxPercent = 5.0
	DefaultBrakeWindow     = time.Hour
)

// Policy is the rule set for one accelerator profile.
type Policy struct {
	// Profile is the accelerator profile the rules apply to.
	Profile    string     `yaml:"profile"`
	FleetBrake FleetBrake `yaml:"fleetBrake,omitempty"`
	Rules      []Rule     `yaml:"rules"`
	// Version identifies the exact rule text and is stored on every
	// transition and action row so a decision can be replayed. Set by the
	// loader.
	Version string `yaml:"-"`
}

// FleetBrake halts automation when too much of a pool goes bad at once.
// Zero values mean the defaults.
type FleetBrake struct {
	MaxPercent float64  `yaml:"maxPercent,omitempty"`
	Window     Duration `yaml:"window,omitempty"`
}

// Limits returns the brake settings with defaults applied.
func (b FleetBrake) Limits() (maxPercent float64, window time.Duration) {
	maxPercent, window = b.MaxPercent, b.Window.D()
	if maxPercent == 0 {
		maxPercent = DefaultBrakeMaxPercent
	}
	if window == 0 {
		window = DefaultBrakeWindow
	}
	return maxPercent, window
}

// Rule is the escalation ladder for one fault signature.
type Rule struct {
	Name string `yaml:"name"`
	// Soak overrides DefaultSoak. Intermittent faults use 7 to 30 days.
	Soak  Duration `yaml:"soak,omitempty"`
	Match Match    `yaml:"match"`
	// State is where the machine goes when the rule fires: DEGRADED or
	// QUARANTINED.
	State fsm.State `yaml:"state"`
	// DrainDeadline is how long a DEGRADED machine may wait to go idle
	// before the repair is forced.
	DrainDeadline Duration `yaml:"drainDeadline,omitempty"`
	Ladder        []Rung   `yaml:"ladder"`
}

// SoakPeriod returns the rule's soak, or the default.
func (r Rule) SoakPeriod() time.Duration {
	if r.Soak == 0 {
		return DefaultSoak
	}
	return r.Soak.D()
}

// Match selects the events a rule applies to.
type Match struct {
	Signature events.Signature `yaml:"signature"`
}

// Rung is one step of a ladder. The controller runs the first rung that has
// budget left for the (machine, signature).
type Rung struct {
	Action Action `yaml:"action"`
	// Max is how many attempts are allowed within Window. Zero means no
	// budget: the rung is terminal and must be last.
	Max    int      `yaml:"max,omitempty"`
	Window Duration `yaml:"window,omitempty"`
	// Reason is the fault behavior reported to the CSP. Required for
	// csp_report and not allowed elsewhere.
	Reason csp.FaultBehavior `yaml:"reason,omitempty"`
}

// Terminal reports whether the rung has no retry budget.
func (r Rung) Terminal() bool { return r.Max == 0 }

// RuleFor returns the rule that matches a signature.
func (p *Policy) RuleFor(sig events.Signature) (Rule, bool) {
	for _, r := range p.Rules {
		if r.Match.Signature == sig {
			return r, true
		}
	}
	return Rule{}, false
}

// DefaultState is the state change for an event no rule matches: HARD goes
// to QUARANTINED, SOFT to DEGRADED, and INFO is recorded only.
func DefaultState(sev events.Severity) (fsm.State, bool) {
	switch sev {
	case events.Hard:
		return fsm.Quarantined, true
	case events.Soft:
		return fsm.Degraded, true
	}
	return "", false
}

// Actions returns the distinct actions the ladders use, in first-use order.
func (p *Policy) Actions() []Action {
	seen := map[Action]bool{}
	var out []Action
	for _, r := range p.Rules {
		for _, g := range r.Ladder {
			if !seen[g.Action] {
				seen[g.Action] = true
				out = append(out, g.Action)
			}
		}
	}
	return out
}

// ValidateActions checks that every ladder action is a core action or one of
// the profile's own. The loader cannot do this, because it does not know the
// profile's action set.
func (p *Policy) ValidateActions(profileActions []Action) error {
	known := map[Action]bool{}
	for _, a := range CoreActions() {
		known[a] = true
	}
	for _, a := range profileActions {
		known[a] = true
	}
	for _, a := range p.Actions() {
		if !known[a] {
			return fmt.Errorf("policy: profile %s has no action %q", p.Profile, a)
		}
	}
	return nil
}

// Validate checks the policy's structure. The loader calls it.
func (p *Policy) Validate() error {
	if p.Profile == "" {
		return fmt.Errorf("policy: profile is required")
	}
	// Written as "not in range" so NaN, which fails every comparison, is
	// rejected too. A NaN threshold would make the brake never trip.
	if pct := p.FleetBrake.MaxPercent; !(pct >= 0 && pct <= 100) {
		return fmt.Errorf("policy: fleetBrake.maxPercent must be a number between 0 and 100, got %v", pct)
	}
	if len(p.Rules) == 0 {
		return fmt.Errorf("policy: at least one rule is required")
	}
	names := map[string]bool{}
	sigs := map[events.Signature]string{}
	for i, r := range p.Rules {
		if r.Name == "" {
			return fmt.Errorf("policy: rule %d has no name", i)
		}
		if names[r.Name] {
			return fmt.Errorf("policy: duplicate rule name %q", r.Name)
		}
		names[r.Name] = true
		if err := r.validate(); err != nil {
			return fmt.Errorf("policy: rule %q: %w", r.Name, err)
		}
		if other, dup := sigs[r.Match.Signature]; dup {
			return fmt.Errorf("policy: rules %q and %q both match %s", other, r.Name, r.Match.Signature)
		}
		sigs[r.Match.Signature] = r.Name
	}
	return nil
}

func (r Rule) validate() error {
	if err := r.Match.Signature.Validate(); err != nil {
		return err
	}
	if r.State != fsm.Degraded && r.State != fsm.Quarantined {
		return fmt.Errorf("state must be DEGRADED or QUARANTINED, got %q", r.State)
	}
	if r.DrainDeadline != 0 && r.State != fsm.Degraded {
		return fmt.Errorf("drainDeadline only applies to DEGRADED rules")
	}
	if len(r.Ladder) == 0 {
		return fmt.Errorf("ladder is empty")
	}
	for i, g := range r.Ladder {
		last := i == len(r.Ladder)-1
		switch {
		case g.Action == "":
			return fmt.Errorf("rung %d has no action", i)
		case g.Max < 0:
			return fmt.Errorf("rung %d (%s): max is negative", i, g.Action)
		case g.Max > 0 && g.Window <= 0:
			return fmt.Errorf("rung %d (%s): max needs a window", i, g.Action)
		case g.Max == 0 && g.Window != 0:
			return fmt.Errorf("rung %d (%s): window needs a max", i, g.Action)
		case g.Terminal() && !last:
			return fmt.Errorf("rung %d (%s) has no budget, so the rungs after it can never run", i, g.Action)
		case g.Action == ActionCSPReport && !g.Reason.Reportable():
			return fmt.Errorf("rung %d: csp_report needs a reportable reason, got %q", i, g.Reason)
		case g.Action != ActionCSPReport && g.Reason != "":
			return fmt.Errorf("rung %d (%s): reason only applies to csp_report", i, g.Action)
		}
	}
	return nil
}
