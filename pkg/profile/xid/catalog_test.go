package xid

import (
	"testing"

	"github.com/ssk2/node-health/pkg/events"
)

// TestCatalog pins the catalog to the table in docs/DESIGN.md, "GPU: Xid
// events".
func TestCatalog(t *testing.T) {
	tests := []struct {
		xid      int64
		severity events.Severity
		followOn bool
		known    bool
	}{
		{13, events.Info, false, true},
		{31, events.Info, false, true},
		{43, events.Info, false, true},
		{45, events.Info, true, true},
		{48, events.Hard, false, true},
		{63, events.Soft, false, true},
		{64, events.Hard, false, true},
		{74, events.Hard, false, true},
		{79, events.Hard, false, true},
		{92, events.Soft, false, true},
		{94, events.Info, false, true},
		{95, events.Hard, false, true},
		{119, events.Hard, false, true},
		{120, events.Hard, false, true},
		{154, events.Info, false, true}, // per action; INFO when the action cannot be read
		{62, events.Info, false, false},
		{0, events.Info, false, false},
		{9999, events.Info, false, false},
	}
	known := 0
	for _, tc := range tests {
		got := Lookup(tc.xid)
		if got.Xid != tc.xid || got.Severity != tc.severity || got.FollowOn != tc.followOn || got.Known != tc.known {
			t.Errorf("Lookup(%d) = %+v, want severity %s followOn %v known %v", tc.xid, got, tc.severity, tc.followOn, tc.known)
		}
		if got.Meaning == "" {
			t.Errorf("Lookup(%d) has no meaning", tc.xid)
		}
		if tc.known {
			known++
		}
	}
	all := Catalog()
	if len(all) != known {
		t.Errorf("Catalog() has %d entries, the design table has %d", len(all), known)
	}
	for i := 1; i < len(all); i++ {
		if all[i-1].Xid >= all[i].Xid {
			t.Errorf("Catalog() is not sorted at %d", i)
		}
	}
}

func TestRecoveryAction(t *testing.T) {
	tests := []struct {
		message  string
		action   string
		ok       bool
		severity events.Severity
	}{
		{"GPU recovery action changed from 0x0 (None) to 0x2 (Node Reboot Required)", "Node Reboot Required", true, events.Hard},
		{"GPU recovery action changed from 0x0 (None) to 0x1 (GPU Reset Required)", "GPU Reset Required", true, events.Hard},
		{"GPU recovery action changed from 0x0 (None) to 0x3 (Drain P2P)", "Drain P2P", true, events.Soft},
		{"GPU recovery action changed from 0x0 (None) to 0x4 (Drain and Reset)", "Drain and Reset", true, events.Soft},
		{"GPU recovery action changed from 0x1 (GPU Reset Required) to 0x0 (None)", "None", true, events.Info},
		{"something else entirely", "", false, events.Info},
	}
	for _, tc := range tests {
		action, ok := RecoveryAction(tc.message)
		if action != tc.action || ok != tc.ok {
			t.Errorf("RecoveryAction(%q) = %q, %v; want %q, %v", tc.message, action, ok, tc.action, tc.ok)
		}
		l := Line{Xid: 154, Message: tc.message}
		if got := l.Severity(); got != tc.severity {
			t.Errorf("severity of %q = %s, want %s", tc.message, got, tc.severity)
		}
	}
}
