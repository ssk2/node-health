package store

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/ssk2/node-health/pkg/csp"
	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/store/schema"
)

func ddl(t *testing.T) []string {
	t.Helper()
	stmts, err := schema.Statements()
	if err != nil {
		t.Fatal(err)
	}
	return stmts
}

// TestSchemaObjects checks the DDL defines exactly the objects in the
// design's schema section.
func TestSchemaObjects(t *testing.T) {
	want := map[string][]string{
		"TABLE":         {"Machines", "NodeAttachments", "Devices", "HealthEvents", "StateTransitions", "RepairActions", "PreflightRuns", "PreflightResults", "CspCases", "ControllerState"},
		"INDEX":         {"MachinesByIdentity", "MachinesByState", "MachinesByInstance", "MachinesBySerial", "AttachmentsByMachine", "AttachmentsByInstance", "DevicesBySerial", "EventsBySignature", "EventsByIngest", "CasesByMachine", "OpenCases"},
		"CHANGE STREAM": {"HealthStream"},
	}
	re := regexp.MustCompile(`^CREATE (?:UNIQUE )?(?:NULL_FILTERED )?(TABLE|INDEX|CHANGE STREAM) (\w+)`)
	got := map[string][]string{}
	for _, s := range ddl(t) {
		m := re.FindStringSubmatch(s)
		if m == nil {
			t.Errorf("unexpected statement: %.60s", s)
			continue
		}
		got[m[1]] = append(got[m[1]], m[2])
		if strings.Contains(s, "--") || strings.HasSuffix(s, ";") {
			t.Errorf("%s %s: comments and semicolons should be stripped", m[1], m[2])
		}
	}
	for kind, names := range want {
		if strings.Join(got[kind], ",") != strings.Join(names, ",") {
			t.Errorf("%s: got %v, want %v", kind, got[kind], names)
		}
	}
}

// TestInstanceIsUniqueOnlyWhileAttached guards the hardware-replacement
// path: a repaired host keeps its instance ID and node name on new hardware,
// so Machines must accept a second row for them. Only the current mapping in
// NodeAttachments is unique. Machines is unique on the hardware identity and
// on nothing else.
func TestInstanceIsUniqueOnlyWhileAttached(t *testing.T) {
	unique := map[string]string{} // index name -> "Table(columns)"
	re := regexp.MustCompile(`^CREATE UNIQUE (?:NULL_FILTERED )?INDEX (\w+) ON (\w+\([^)]*\))`)
	for _, s := range ddl(t) {
		if m := re.FindStringSubmatch(s); m != nil {
			unique[m[1]] = m[2]
		}
	}
	want := map[string]string{
		"MachinesByIdentity":    "Machines(identity_key)",
		"AttachmentsByMachine":  "NodeAttachments(machine_id)",
		"AttachmentsByInstance": "NodeAttachments(csp, csp_instance_id)",
	}
	if len(unique) != len(want) {
		t.Errorf("unique indexes = %v, want %v", unique, want)
	}
	for name, on := range want {
		if unique[name] != on {
			t.Errorf("unique index %s is on %q, want %q", name, unique[name], on)
		}
	}
	for _, s := range ddl(t) {
		if strings.HasPrefix(s, "CREATE TABLE NodeAttachments ") && !strings.HasSuffix(s, "PRIMARY KEY (node_name)") {
			t.Errorf("NodeAttachments must be keyed by node_name alone:\n%s", s)
		}
	}
}

// columnLen returns the N of a "name STRING(N)" column in a table.
func columnLen(t *testing.T, table, column string) int {
	t.Helper()
	for _, s := range ddl(t) {
		if !strings.HasPrefix(s, "CREATE TABLE "+table+" ") {
			continue
		}
		m := regexp.MustCompile(`(?m)^\s*` + column + `\s+STRING\((\d+)\)`).FindStringSubmatch(s)
		if m == nil {
			break
		}
		n, _ := strconv.Atoi(m[1])
		return n
	}
	t.Fatalf("no STRING column %s.%s", table, column)
	return 0
}

// TestEnumsFitColumns checks every enum value we store fits its column, so a
// new state or status cannot be added without widening the schema.
func TestEnumsFitColumns(t *testing.T) {
	var values []struct{ table, column, value string }
	add := func(table, column string, vs ...string) {
		for _, v := range vs {
			values = append(values, struct{ table, column, value string }{table, column, v})
		}
	}
	for _, s := range fsm.States() {
		add("Machines", "state", string(s))
		add("StateTransitions", "from_state", string(s))
		add("StateTransitions", "to_state", string(s))
	}
	add("HealthEvents", "severity", string(events.Hard), string(events.Soft), string(events.Info))
	add("HealthEvents", "source", string(events.SourceNodeMonitor), string(events.SourcePreflight), string(events.SourceController), string(events.SourceUser))
	add("HealthEvents", "signature", strings.Repeat("x", events.MaxSignatureLen))
	add("RepairActions", "signature", strings.Repeat("x", events.MaxSignatureLen))
	add("Devices", "kind", string(events.DeviceGPU), string(events.DeviceNIC), string(events.DeviceNVSwitch), string(events.DeviceCPU), string(events.DeviceDIMM))
	add("RepairActions", "status", string(ActionPending), string(ActionRunning), string(ActionSucceeded), string(ActionFailed), string(ActionTimedOut))
	add("PreflightRuns", "trigger", string(TriggerNew), string(TriggerPostRepair), string(TriggerPeriodic), string(TriggerManual))
	add("PreflightRuns", "result", string(PreflightPass), string(PreflightFail), string(PreflightError))
	add("CspCases", "status", string(CaseOpen), string(CaseAcknowledged), string(CaseInRepair), string(CaseResolved), string(CaseRejected))
	add("CspCases", "fault_reason", string(csp.BehaviorPerformance), string(csp.BehaviorSilentDataCorruption), string(csp.BehaviorUnrecoverableGPU), string(csp.BehaviorChipError))

	for _, v := range values {
		if max := columnLen(t, v.table, v.column); len(v.value) > max {
			t.Errorf("%s.%s is STRING(%d), too short for %q", v.table, v.column, max, v.value)
		}
	}
}

func TestTransitionRequestValidate(t *testing.T) {
	m := Machine{ID: "m-1", State: fsm.Healthy, StateVersion: 4}
	good := TransitionRequest{MachineID: "m-1", ExpectedVersion: 4, To: fsm.Quarantined, Actor: ActorController}

	cases := []struct {
		name   string
		mutate func(*TransitionRequest)
		want   error // nil means any error is fine when ok is false
		ok     bool
	}{
		{"legal", func(r *TransitionRequest) {}, nil, true},
		{"legal with action", func(r *TransitionRequest) { r.Action = &RepairAction{MachineID: "m-1"} }, nil, true},
		{"stale version", func(r *TransitionRequest) { r.ExpectedVersion = 3 }, ErrVersionConflict, false},
		{"illegal edge", func(r *TransitionRequest) { r.To = fsm.Repairing }, fsm.ErrIllegalTransition, false},
		{"same state", func(r *TransitionRequest) { r.To = fsm.Healthy }, fsm.ErrIllegalTransition, false},
		{"no actor", func(r *TransitionRequest) { r.Actor = "" }, nil, false},
		{"wrong machine", func(r *TransitionRequest) { r.MachineID = "m-2" }, nil, false},
		{"action for another machine", func(r *TransitionRequest) { r.Action = &RepairAction{MachineID: "m-2"} }, nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := good
			c.mutate(&r)
			err := r.Validate(m)
			if (err == nil) != c.ok {
				t.Fatalf("err = %v, want ok=%v", err, c.ok)
			}
			if c.want != nil && !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
		})
	}
}

// TestAttachmentCheck covers the guard every node write must pass. The cases
// are the ways a node name can stop meaning the machine the controller is
// acting for.
func TestAttachmentCheck(t *testing.T) {
	a := Attachment{NodeName: "gpu-node-1", NodeUID: "uid-2", MachineID: "m-new"}
	cases := []struct {
		name               string
		machine, node, uid string
		ok                 bool
	}{
		{"attached", "m-new", "gpu-node-1", "uid-2", true},
		{"old hardware, same node name", "m-old", "gpu-node-1", "uid-2", false},
		{"node recreated under the same name", "m-new", "gpu-node-1", "uid-3", false},
		{"different node", "m-new", "gpu-node-9", "uid-2", false},
		{"no machine", "", "gpu-node-1", "uid-2", false},
		{"no node name", "m-new", "", "uid-2", false},
		{"no UID read from the live node", "m-new", "gpu-node-1", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := a.Check(c.machine, c.node, c.uid)
			if c.ok && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !c.ok && !errors.Is(err, ErrNotAttached) {
				t.Fatalf("want ErrNotAttached, got %v", err)
			}
		})
	}
	// A machine with no attachment at all (zero value) owns no node.
	if err := (Attachment{}).Check("m-new", "gpu-node-1", "uid-2"); !errors.Is(err, ErrNotAttached) {
		t.Errorf("zero attachment: want ErrNotAttached, got %v", err)
	}
}

// TestIdentityKey pins down what counts as the same hardware.
func TestIdentityKey(t *testing.T) {
	gpus := func(serials ...string) []Device {
		var out []Device
		for _, s := range serials {
			out = append(out, Device{Kind: events.DeviceGPU, Serial: s})
		}
		return out
	}
	cloud := Registration{CSP: "gcp", CSPPhysicalHost: "/a/b/c", HostSerial: "virtual", Devices: gpus("s1", "s2")}
	cases := []struct {
		name   string
		mutate func(*Registration)
		same   bool
	}{
		{"identical", func(r *Registration) {}, true},
		{"GPU order does not matter", func(r *Registration) { r.Devices = gpus("s2", "s1") }, true},
		{"virtual host serial is ignored on cloud", func(r *Registration) { r.HostSerial = "other" }, true},
		{"node name and instance are not identity", func(r *Registration) { r.NodeName, r.CSPInstanceID = "n9", "i9" }, true},
		{"a NIC is not identity", func(r *Registration) {
			r.Devices = append(gpus("s1", "s2"), Device{Kind: events.DeviceNIC, Serial: "n1"})
		}, true},
		{"one GPU swapped", func(r *Registration) { r.Devices = gpus("s1", "s3") }, false},
		{"a GPU missing", func(r *Registration) { r.Devices = gpus("s1") }, false},
		{"different physical host", func(r *Registration) { r.CSPPhysicalHost = "/a/b/d" }, false},
		{"different provider", func(r *Registration) { r.CSP = "aws" }, false},
	}
	want, err := IdentityKey(cloud)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		r := cloud
		c.mutate(&r)
		got, err := IdentityKey(r)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if (got == want) != c.same {
			t.Errorf("%s: same=%v, want %v", c.name, got == want, c.same)
		}
	}

	// Bare metal: the host serial is the identity, whatever the GPUs.
	a, _ := IdentityKey(Registration{HostSerial: "H1", Devices: gpus("s1")})
	b, _ := IdentityKey(Registration{HostSerial: "H1", Devices: gpus("s9")})
	c, _ := IdentityKey(Registration{HostSerial: "H2", Devices: gpus("s1")})
	if a != b || a == c {
		t.Errorf("bare-metal keys: %q %q %q", a, b, c)
	}
	for name, r := range map[string]Registration{
		"bare metal without a host serial": {Devices: gpus("s1")},
		"cloud without GPU serials":        {CSP: "gcp", CSPPhysicalHost: "/a/b/c"},
		"cloud with only blank serials":    {CSP: "gcp", Devices: gpus("")},
	} {
		if _, err := IdentityKey(r); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

func TestStatusHelpers(t *testing.T) {
	for s, want := range map[ActionStatus]bool{ActionPending: false, ActionRunning: false, ActionSucceeded: true, ActionFailed: true, ActionTimedOut: true} {
		if s.Finished() != want {
			t.Errorf("%s.Finished() = %v", s, !want)
		}
	}
	for s, want := range map[CaseStatus]bool{CaseOpen: false, CaseAcknowledged: false, CaseInRepair: false, CaseResolved: true, CaseRejected: true} {
		if s.Terminal() != want {
			t.Errorf("%s.Terminal() = %v", s, !want)
		}
	}
}
