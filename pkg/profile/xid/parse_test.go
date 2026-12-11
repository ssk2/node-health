package xid

import (
	"bufio"
	"os"
	"strings"
	"testing"

	"github.com/ssk2/node-health/pkg/events"
)

// fixtureLines returns the non-comment lines of a testdata file.
func fixtureLines(t *testing.T, path string) []string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if l := sc.Text(); l != "" && !strings.HasPrefix(l, "#") {
			out = append(out, l)
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestParseFixture(t *testing.T) {
	type want struct {
		ok       bool
		pci      string
		xid      int64
		pid      int64
		hasPID   bool
		process  string
		message  string // prefix of the message
		severity events.Severity
	}
	// One entry per line of testdata/xid_lines.log, in order.
	wants := []want{
		{true, "0000:3b:00", 79, 1234, true, "python", "GPU has fallen off the bus.", events.Hard},
		{true, "0000:3b:00", 79, 0, false, "", "GPU has fallen off the bus.", events.Hard},
		{true, "0000:86:00", 63, 0, false, "", "Row Remapper: New row marked for remapping, reset gpu to activate.", events.Soft},
		{true, "0000:af:00", 64, 0, false, "", "Row Remapper: Failed to remap row in bank 3.", events.Hard},
		{true, "0000:18:00", 48, 88123, true, "python3", "An uncorrectable double bit error (DBE)", events.Hard},
		{true, "0000:5e:00", 13, 2345, true, "python3", "Graphics SM Warp Exception on (GPC 0, TPC 1, SM 0): Out Of Range Address", events.Info},
		{true, "0000:5e:00", 31, 2345, true, "python3", "Ch 00000013, intr 10000000. MMU Fault:", events.Info},
		{true, "0000:5e:00", 45, 2345, true, "python3", "Ch 00000013", events.Info},
		{true, "0000:d8:00", 74, 0, false, "", "NVLink: fatal error detected on link 2(0x10000, 0x0,", events.Hard},
		{true, "0000:3b:00", 119, 9912, true, "nvidia-smi", "Timeout after 6s of waiting for RPC response", events.Hard},
		{true, "0000:3b:00", 154, 0, false, "", "GPU recovery action changed from 0x0 (None) to 0x2 (Node Reboot Required)", events.Hard},
		{true, "0000:18:00", 94, 4410, true, "trainer", "Contained: SBE", events.Info},
		{true, "0000:18:00", 95, 4410, true, "trainer", "Uncontained: LTC TAG (0x2,0x0).", events.Hard},
		{true, "0000:86:00", 43, 771, true, "python", "Ch 00000008", events.Info},
		{true, "0000:86:00", 79, 0, false, "", "GPU has fallen off the bus.", events.Hard},
		{true, "0000:86:00", 92, 0, false, "", "", events.Soft},
		{true, "0000:86:00", 62, 0, false, "", "2059c4e8 00000000", events.Info}, // not in the catalog
		{ok: false},
		{ok: false},
		{ok: false},
		{ok: false},
	}
	lines := fixtureLines(t, "testdata/xid_lines.log")
	if len(lines) != len(wants) {
		t.Fatalf("fixture has %d lines, test has %d expectations", len(lines), len(wants))
	}
	for i, line := range lines {
		w := wants[i]
		got, ok := Parse(line)
		if ok != w.ok {
			t.Errorf("line %d: Parse ok = %v, want %v\n%s", i, ok, w.ok, line)
			continue
		}
		if !ok {
			continue
		}
		if got.PCIBusID != w.pci || got.Xid != w.xid || got.PID != w.pid || got.HasPID != w.hasPID || got.Process != w.process {
			t.Errorf("line %d: got %+v, want pci=%s xid=%d pid=%d hasPID=%v process=%q\n%s",
				i, got, w.pci, w.xid, w.pid, w.hasPID, w.process, line)
		}
		if !strings.HasPrefix(got.Message, w.message) || (w.message == "" && got.Message != "") {
			t.Errorf("line %d: message = %q, want prefix %q", i, got.Message, w.message)
		}
		if got.Severity() != w.severity {
			t.Errorf("line %d: severity = %s, want %s", i, got.Severity(), w.severity)
		}
		if err := got.Signature().Validate(); err != nil {
			t.Errorf("line %d: %v", i, err)
		}
	}
}

func TestParseEdgeCases(t *testing.T) {
	tests := []struct {
		name string
		line string
		ok   bool
		want Line
	}{
		{"empty", "", false, Line{}},
		{"trailing newline", "NVRM: Xid (PCI:0000:3b:00): 79, pid=1, name=a, msg\n", true,
			Line{PCIBusID: "0000:3b:00", Xid: 79, PID: 1, HasPID: true, Process: "a", Message: "msg"}},
		{"quoted numeric pid", "NVRM: Xid (PCI:0000:3b:00): 79, pid='4321', name=python, msg", true,
			Line{PCIBusID: "0000:3b:00", Xid: 79, PID: 4321, HasPID: true, Process: "python", Message: "msg"}},
		{"pid without name", "NVRM: Xid (PCI:0000:05:00): 48, pid=1234, An uncorrectable double bit error", true,
			Line{PCIBusID: "0000:05:00", Xid: 48, PID: 1234, HasPID: true, Message: "An uncorrectable double bit error"}},
		{"name with spaces", "NVRM: Xid (PCI:0000:05:00): 13, pid=7, name=my trainer, Ch 1", true,
			Line{PCIBusID: "0000:05:00", Xid: 13, PID: 7, HasPID: true, Process: "my trainer", Message: "Ch 1"}},
		{"upper-case bus", "NVRM: Xid (PCI:0000:AF:00): 79, GPU has fallen off the bus.", true,
			Line{PCIBusID: "0000:af:00", Xid: 79, Message: "GPU has fallen off the bus."}},
		{"number only", "NVRM: Xid (PCI:0000:af:00): 79", true, Line{PCIBusID: "0000:af:00", Xid: 79}},
		{"no number", "NVRM: Xid (PCI:0000:af:00): GPU fell over", false, Line{}},
		{"huge number", "NVRM: Xid (PCI:0000:af:00): 99999999999999999999999, x", false, Line{}},
		{"sxid", "nvidia-nvswitch0: SXid (PCI:0000:c4:00.0): 24007, Fatal", false, Line{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := Parse(tc.line)
			if ok != tc.ok || got != tc.want {
				t.Errorf("Parse = %+v, %v; want %+v, %v", got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestSamePCIDevice(t *testing.T) {
	tests := []struct {
		a, b string
		want bool
	}{
		{"0000:3b:00", "0000:3b:00.0", true},
		{"0000:3b:00", "00000000:3B:00.0", true},
		{"0000:3b:00", "3b:00.0", true},
		{"0000:3b:00", "0000:3c:00.0", false},
		{"0001:3b:00", "0000:3b:00.0", false},
		{"", "", false},
		{"garbage", "garbage", false},
	}
	for _, tc := range tests {
		if got := SamePCIDevice(tc.a, tc.b); got != tc.want {
			t.Errorf("SamePCIDevice(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}
