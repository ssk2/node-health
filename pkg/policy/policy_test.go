package policy

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ssk2/node-health/pkg/csp"
	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
)

const day = 24 * time.Hour

// TestSeedRules checks every rule and every ladder rung of the design's
// example policy.
func TestSeedRules(t *testing.T) {
	p, err := Seed()
	if err != nil {
		t.Fatalf("Seed: %v", err)
	}
	if p.Profile != "nvidia-h100-sxm-8" {
		t.Errorf("profile = %q", p.Profile)
	}
	if !strings.HasPrefix(p.Version, "sha256:") {
		t.Errorf("version = %q", p.Version)
	}

	type rung struct {
		action Action
		max    int
		window time.Duration
		reason csp.FaultBehavior
	}
	cases := []struct {
		name          string
		signature     events.Signature
		state         fsm.State
		soak          time.Duration
		drainDeadline time.Duration
		ladder        []rung
	}{
		{"xid-79-fallen-off-bus", "xid:79", fsm.Quarantined, 30 * day, 0, []rung{
			{ActionReboot, 1, 7 * day, ""},
			{ActionCSPReport, 0, 0, csp.BehaviorUnrecoverableGPU},
		}},
		{"row-remap-pending", "xid:63", fsm.Degraded, 7 * day, 12 * time.Hour, []rung{
			{"gpu_reset", 2, 30 * day, ""},
			{ActionCSPReport, 0, 0, csp.BehaviorChipError},
		}},
		{"row-remap-failure", "xid:64", fsm.Quarantined, DefaultSoak, 0, []rung{
			{ActionCSPReport, 0, 0, csp.BehaviorChipError},
		}},
		{"preflight-sdc", events.SigPreflightSDC, fsm.Quarantined, DefaultSoak, 0, []rung{
			{ActionReboot, 1, 7 * day, ""},
			{ActionCSPReport, 0, 0, csp.BehaviorSilentDataCorruption},
		}},
		{"node-software-unhealthy", events.SigHostKubeletUnhealthy, fsm.Quarantined, DefaultSoak, 0, []rung{
			{ActionReboot, 1, day, ""},
			{ActionRecreate, 1, 7 * day, ""},
			{ActionNotify, 0, 0, ""},
		}},
		{"node-config-drift", events.SigHostConfigDrift, fsm.Quarantined, DefaultSoak, 0, []rung{
			{ActionRecreate, 1, 7 * day, ""},
			{ActionNotify, 0, 0, ""},
		}},
		{"node-unreachable", events.SigHostNodeUnreachable, fsm.Quarantined, 7 * day, 0, []rung{
			{ActionReboot, 1, 7 * day, ""},
			{ActionCSPReport, 0, 0, csp.BehaviorPerformance},
		}},

		{"component-cpu-digest", "preflight:cpu_digest_mismatch", fsm.Quarantined, day, 0, []rung{{ActionCSPReport, 0, 0, csp.BehaviorSilentDataCorruption}}},
		{"component-cpu-known-answer", "preflight:cpu_known_answer_mismatch", fsm.Quarantined, day, 0, []rung{{ActionCSPReport, 0, 0, csp.BehaviorSilentDataCorruption}}},
		{"component-cpu-disagreement", "preflight:cpu_digest_disagreement", fsm.Quarantined, day, 0, []rung{{ActionCSPReport, 0, 0, csp.BehaviorSilentDataCorruption}}},
		{"component-memory-miscompare", "preflight:memory_miscompare", fsm.Quarantined, day, 0, []rung{{ActionCSPReport, 0, 0, csp.BehaviorSilentDataCorruption}}},
		{"component-storage-miscompare", "preflight:storage_miscompare", fsm.Quarantined, day, 0, []rung{{ActionCSPReport, 0, 0, csp.BehaviorSilentDataCorruption}}},
		{"component-storage-io-error", "preflight:storage_io_error", fsm.Quarantined, day, 0, []rung{{ActionCSPReport, 0, 0, csp.BehaviorPerformance}}},
		{"component-cpu-slow", "preflight:cpu_core_slow", fsm.Quarantined, day, 0, []rung{
			{ActionReboot, 1, 7 * day, ""}, {ActionCSPReport, 0, 0, csp.BehaviorPerformance}}},
		{"component-memory-slow", "preflight:memory_bandwidth_low", fsm.Quarantined, day, 0, []rung{
			{ActionReboot, 1, 7 * day, ""}, {ActionCSPReport, 0, 0, csp.BehaviorPerformance}}},
		{"component-storage-slow", "preflight:storage_throughput_low", fsm.Quarantined, day, 0, []rung{
			{ActionReboot, 1, 7 * day, ""}, {ActionCSPReport, 0, 0, csp.BehaviorPerformance}}},
	}
	if len(p.Rules) != len(cases) {
		t.Fatalf("seed has %d rules, want %d", len(p.Rules), len(cases))
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, ok := p.RuleFor(c.signature)
			if !ok {
				t.Fatalf("no rule for %s", c.signature)
			}
			if r.Name != c.name || r.State != c.state {
				t.Errorf("rule = %s/%s, want %s/%s", r.Name, r.State, c.name, c.state)
			}
			if r.SoakPeriod() != c.soak {
				t.Errorf("soak = %s, want %s", r.SoakPeriod(), c.soak)
			}
			if r.DrainDeadline.D() != c.drainDeadline {
				t.Errorf("drainDeadline = %s, want %s", r.DrainDeadline, c.drainDeadline)
			}
			if len(r.Ladder) != len(c.ladder) {
				t.Fatalf("ladder has %d rungs, want %d", len(r.Ladder), len(c.ladder))
			}
			for i, want := range c.ladder {
				got := r.Ladder[i]
				if got.Action != want.action || got.Max != want.max || got.Window.D() != want.window || got.Reason != want.reason {
					t.Errorf("rung %d = %+v, want %+v", i, got, want)
				}
				if got.Terminal() != (i == len(c.ladder)-1) {
					t.Errorf("rung %d: only the last rung should be terminal", i)
				}
			}
		})
	}

	if _, ok := p.RuleFor("xid:13"); ok {
		t.Error("xid:13 should have no rule")
	}
	if pct, window := p.FleetBrake.Limits(); pct != 5 || window != time.Hour {
		t.Errorf("fleet brake defaults = %v%%, %s", pct, window)
	}
}

func TestSeedActions(t *testing.T) {
	p, err := Seed()
	if err != nil {
		t.Fatal(err)
	}
	if err := p.ValidateActions([]Action{"gpu_reset"}); err != nil {
		t.Errorf("with gpu_reset: %v", err)
	}
	if err := p.ValidateActions(nil); err == nil {
		t.Error("gpu_reset is not a core action; validation should fail without it")
	}
}

func TestDefaultState(t *testing.T) {
	cases := []struct {
		sev  events.Severity
		want fsm.State
		ok   bool
	}{
		{events.Hard, fsm.Quarantined, true},
		{events.Soft, fsm.Degraded, true},
		{events.Info, "", false},
	}
	for _, c := range cases {
		got, ok := DefaultState(c.sev)
		if got != c.want || ok != c.ok {
			t.Errorf("DefaultState(%s) = %q, %v", c.sev, got, ok)
		}
	}
}

func TestNeedsEvidence(t *testing.T) {
	want := map[Action]bool{ActionReboot: true, ActionRecreate: true, ActionCSPReport: true}
	for _, a := range CoreActions() {
		if a.NeedsEvidence() != want[a] {
			t.Errorf("%s.NeedsEvidence() = %v", a, a.NeedsEvidence())
		}
	}
}

func TestParseOptionalFields(t *testing.T) {
	p, err := Parse([]byte(`
profile: fake-h100-8
fleetBrake: { maxPercent: 10, window: 30m }
rules:
  - name: r
    match: { signature: "xid:79" }
    state: QUARANTINED
    ladder:
      - { action: notify }
`))
	if err != nil {
		t.Fatal(err)
	}
	if pct, window := p.FleetBrake.Limits(); pct != 10 || window != 30*time.Minute {
		t.Errorf("fleet brake = %v%%, %s", pct, window)
	}
}

func TestParseRejects(t *testing.T) {
	rule := func(body string) string {
		return "profile: p\nrules:\n  - name: r\n" + body
	}
	cases := map[string]string{
		"empty":            ``,
		"no profile":       "rules:\n  - name: r\n    match: { signature: \"xid:79\" }\n    state: QUARANTINED\n    ladder: [{ action: notify }]\n",
		"no rules":         "profile: p\n",
		"unknown field":    rule("    match: { signature: \"xid:79\" }\n    state: QUARANTINED\n    laddder: [{ action: notify }]\n"),
		"bad signature":    rule("    match: { signature: \"xid79\" }\n    state: QUARANTINED\n    ladder: [{ action: notify }]\n"),
		"bad state":        rule("    match: { signature: \"xid:79\" }\n    state: HEALTHY\n    ladder: [{ action: notify }]\n"),
		"empty ladder":     rule("    match: { signature: \"xid:79\" }\n    state: QUARANTINED\n    ladder: []\n"),
		"no action":        rule("    match: { signature: \"xid:79\" }\n    state: QUARANTINED\n    ladder: [{ max: 1, window: 1h }]\n"),
		"max no window":    rule("    match: { signature: \"xid:79\" }\n    state: QUARANTINED\n    ladder: [{ action: reboot, max: 1 }, { action: notify }]\n"),
		"window no max":    rule("    match: { signature: \"xid:79\" }\n    state: QUARANTINED\n    ladder: [{ action: reboot, window: 1h }]\n"),
		"terminal first":   rule("    match: { signature: \"xid:79\" }\n    state: QUARANTINED\n    ladder: [{ action: notify }, { action: reboot, max: 1, window: 1h }]\n"),
		"csp no reason":    rule("    match: { signature: \"xid:79\" }\n    state: QUARANTINED\n    ladder: [{ action: csp_report }]\n"),
		"csp bad reason":   rule("    match: { signature: \"xid:79\" }\n    state: QUARANTINED\n    ladder: [{ action: csp_report, reason: MELTED }]\n"),
		"reason on reboot": rule("    match: { signature: \"xid:79\" }\n    state: QUARANTINED\n    ladder: [{ action: reboot, max: 1, window: 1h, reason: CHIP_ERROR }]\n"),
		"bad duration":     rule("    soak: 7d\n    match: { signature: \"xid:79\" }\n    state: QUARANTINED\n    ladder: [{ action: notify }]\n"),
		"drain on hard":    rule("    drainDeadline: 1h\n    match: { signature: \"xid:79\" }\n    state: QUARANTINED\n    ladder: [{ action: notify }]\n"),
		"duplicate name": "profile: p\nrules:\n" +
			"  - { name: r, match: { signature: \"xid:79\" }, state: QUARANTINED, ladder: [{ action: notify }] }\n" +
			"  - { name: r, match: { signature: \"xid:64\" }, state: QUARANTINED, ladder: [{ action: notify }] }\n",
		"duplicate signature": "profile: p\nrules:\n" +
			"  - { name: a, match: { signature: \"xid:79\" }, state: QUARANTINED, ladder: [{ action: notify }] }\n" +
			"  - { name: b, match: { signature: \"xid:79\" }, state: QUARANTINED, ladder: [{ action: notify }] }\n",
		"two documents":  "profile: p\nrules:\n  - { name: a, match: { signature: \"xid:79\" }, state: QUARANTINED, ladder: [{ action: notify }] }\n---\nprofile: q\n",
		"brake over 100": "profile: p\nfleetBrake: { maxPercent: 150 }\nrules:\n  - { name: a, match: { signature: \"xid:79\" }, state: QUARANTINED, ladder: [{ action: notify }] }\n",
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(src)); err == nil {
				t.Errorf("want error for:\n%s", src)
			}
		})
	}
}

// TestFleetBrakeRejectsInvalid covers settings that would disable the brake.
// NaN matters most: it passes a naive "< 0 || > 100" range check and then
// makes every threshold comparison false, so the brake would never trip.
func TestFleetBrakeRejectsInvalid(t *testing.T) {
	const rules = "rules:\n  - { name: a, match: { signature: \"xid:79\" }, state: QUARANTINED, ladder: [{ action: notify }] }\n"
	cases := []struct {
		brake string
		ok    bool
	}{
		{"{ maxPercent: 5, window: 1h }", true},
		{"{ maxPercent: 100 }", true},
		{"{ maxPercent: 0.5 }", true},
		{"{}", true},
		{"{ maxPercent: .nan }", false},
		{"{ maxPercent: .NaN }", false},
		{"{ maxPercent: .inf }", false},
		{"{ maxPercent: -.inf }", false},
		{"{ maxPercent: -1 }", false},
		{"{ maxPercent: 100.01 }", false},
		{"{ maxPercent: five }", false},
		{"{ window: -1h }", false},
		{"{ window: soon }", false},
		{"{ window: 3600 }", false},
		{"{ maxPercentage: 5 }", false},
	}
	for _, c := range cases {
		t.Run(c.brake, func(t *testing.T) {
			p, err := Parse([]byte("profile: p\nfleetBrake: " + c.brake + "\n" + rules))
			if (err == nil) != c.ok {
				t.Fatalf("err = %v, want ok=%v", err, c.ok)
			}
			if err != nil {
				return
			}
			pct, window := p.FleetBrake.Limits()
			if !(pct > 0 && pct <= 100) || window <= 0 {
				t.Errorf("Limits() = %v%%, %s: not a usable brake", pct, window)
			}
		})
	}
}

func TestVersionAndForProfile(t *testing.T) {
	a, _ := Seed()
	b, _ := Seed()
	if a.Version != b.Version {
		t.Error("version should be stable for the same bytes")
	}
	c, err := Parse(append(append([]byte{}, SeedYAML...), "# edited\n"...))
	if err != nil {
		t.Fatal(err)
	}
	if c.Version == a.Version {
		t.Error("version should change when the text changes")
	}
	f := a.ForProfile("fake-h100-8")
	if f.Profile != "fake-h100-8" || a.Profile != "nvidia-h100-sxm-8" || f.Version == a.Version {
		t.Errorf("ForProfile: got %s/%s, original %s/%s", f.Profile, f.Version, a.Profile, a.Version)
	}
	if len(f.Rules) != len(a.Rules) {
		t.Error("ForProfile should keep the rules")
	}
}

func TestLoadFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rules.yaml")
	if err := os.WriteFile(path, SeedYAML, 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := LoadFile(path)
	if err != nil || len(p.Rules) != 16 {
		t.Fatalf("LoadFile = %v, %v", p, err)
	}
	if _, err := LoadFile(filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
		t.Error("missing file should fail")
	}
}

// TestHelmCopyInSync fails when the chart's copy of the seed rules drifts
// from the embedded one. Fix with `make sync-policy`.
func TestHelmCopyInSync(t *testing.T) {
	chart, err := os.ReadFile("../../deploy/helm/node-health/files/policy/nvidia-h100-sxm-8.yaml")
	if err != nil {
		t.Fatalf("chart copy missing: %v", err)
	}
	if !bytes.Equal(chart, SeedYAML) {
		t.Error("deploy/helm/node-health/files/policy/nvidia-h100-sxm-8.yaml differs from pkg/policy/rules; run `make sync-policy`")
	}
}
