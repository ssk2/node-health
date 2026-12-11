package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/profile/fake"
	"github.com/ssk2/node-health/pkg/store"
	"github.com/ssk2/node-health/pkg/store/memstore"
)

var t0 = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

func TestParseInjectAndCommands(t *testing.T) {
	const ns = "--namespace node-health"
	const sel = "--selector app.kubernetes.io/name=node-monitor"
	tests := []struct {
		name     string
		args     string
		wantFind string
		wantExec string // with the pod named POD
	}{
		{
			"xid on a gpu", "k3d-agent-0 xid 79 --gpu 3",
			"kubectl " + ns + " get pods " + sel + " --field-selector spec.nodeName=k3d-agent-0,status.phase=Running --output jsonpath={.items[*].metadata.name}",
			"kubectl " + ns + " exec POD --container node-monitor -- node-monitor fake-inject xid 79 --gpu 3",
		},
		{
			"flags before the node", "--gpu 0 k3d-agent-1 xid 63",
			"kubectl " + ns + " get pods " + sel + " --field-selector spec.nodeName=k3d-agent-1,status.phase=Running --output jsonpath={.items[*].metadata.name}",
			"kubectl " + ns + " exec POD --container node-monitor -- node-monitor fake-inject xid 63 --gpu 0",
		},
		{
			"sdc", "k3d-agent-0 sdc --gpu 5",
			"",
			"kubectl " + ns + " exec POD --container node-monitor -- node-monitor fake-inject sdc --gpu 5",
		},
		{
			"sdc unset", "k3d-agent-0 sdc --gpu 5 --unset",
			"",
			"kubectl " + ns + " exec POD --container node-monitor -- node-monitor fake-inject sdc --gpu 5 --unset",
		},
		{
			"missing", "k3d-agent-0 missing --gpu 7",
			"",
			"kubectl " + ns + " exec POD --container node-monitor -- node-monitor fake-inject missing --gpu 7",
		},
		{
			"clear", "k3d-agent-0 clear",
			"",
			"kubectl " + ns + " exec POD --container node-monitor -- node-monitor fake-inject clear",
		},
		{
			"new identity", "k3d-agent-0 new-identity",
			"",
			"kubectl " + ns + " exec POD --container node-monitor -- node-monitor fake-inject new-identity",
		},
		{
			"context and namespace are passed through",
			"k3d-agent-0 xid 79 --gpu 3 --context k3d-node-health --namespace nh",
			"kubectl --context k3d-node-health --namespace nh get pods " + sel + " --field-selector spec.nodeName=k3d-agent-0,status.phase=Running --output jsonpath={.items[*].metadata.name}",
			"kubectl --context k3d-node-health --namespace nh exec POD --container node-monitor -- node-monitor fake-inject xid 79 --gpu 3",
		},
		{
			"short namespace, other kubectl, selector and container",
			"-n nh --kubectl /opt/bin/kubectl --selector app=nm --container main k3d-agent-0 clear",
			"/opt/bin/kubectl --namespace nh get pods --selector app=nm --field-selector spec.nodeName=k3d-agent-0,status.phase=Running --output jsonpath={.items[*].metadata.name}",
			"/opt/bin/kubectl --namespace nh exec POD --container main -- node-monitor fake-inject clear",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in, err := parseInject(strings.Fields(tc.args))
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantFind != "" {
				if got := strings.Join(findPodCommand(in.Kubectl, in.Node), " "); got != tc.wantFind {
					t.Errorf("find command:\n got %s\nwant %s", got, tc.wantFind)
				}
			}
			execArgv := execCommand(in.Kubectl, "POD", in.Request)
			if got := strings.Join(execArgv, " "); got != tc.wantExec {
				t.Errorf("exec command:\n got %s\nwant %s", got, tc.wantExec)
			}
			// What nhctl sends must be what node-monitor fake-inject reads.
			i := indexOf(execArgv, fake.InjectSubcommand)
			back, err := fake.ParseInject(execArgv[i+1:])
			if err != nil || back != in.Request {
				t.Errorf("fake-inject would parse %v as %+v, %v; nhctl meant %+v", execArgv[i+1:], back, err, in.Request)
			}
		})
	}
}

func indexOf(xs []string, x string) int {
	for i, v := range xs {
		if v == x {
			return i
		}
	}
	return -1
}

func TestParseInjectErrors(t *testing.T) {
	for _, args := range []string{
		"",
		"k3d-agent-0",
		"k3d-agent-0 xid 79",         // no --gpu
		"k3d-agent-0 xid --gpu 3",    // no Xid
		"k3d-agent-0 xid 79 --gpu 8", // no such GPU
		"k3d-agent-0 xid abc --gpu 1",
		"k3d-agent-0 sdc",
		"k3d-agent-0 explode",
		"k3d-agent-0 clear extra",
		"k3d-agent-0 clear --unset",
		"k3d-agent-0 clear --namespace=",
		"k3d-agent-0 xid 79 --gpu 3 --bogus",
	} {
		if _, err := parseInject(strings.Fields(args)); !errors.Is(err, errUsage) {
			t.Errorf("parseInject(%q) = %v, want a usage error", args, err)
		}
	}
}

// fakeRunner stands in for kubectl.
type fakeRunner struct {
	calls   [][]string
	pods    string // what `get pods` prints
	findErr error
	execErr error
}

func (f *fakeRunner) run(_ context.Context, argv []string, stdout, stderr io.Writer) error {
	f.calls = append(f.calls, argv)
	if indexOf(argv, "get") >= 0 {
		if f.findErr != nil {
			fmt.Fprint(stderr, "error: context \"nope\" does not exist")
			return f.findErr
		}
		fmt.Fprint(stdout, f.pods)
		return nil
	}
	if f.execErr != nil {
		return f.execErr
	}
	fmt.Fprintln(stdout, "injected Xid 79 on gpu3")
	return nil
}

func runCLI(t *testing.T, st store.Store, r *fakeRunner, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	d := deps{
		stdout: &out,
		stderr: &errOut,
		openStore: func(context.Context) (store.Store, error) {
			if st == nil {
				return nil, errors.New("SPANNER_DATABASE is not set")
			}
			return st, nil
		},
		now: func() time.Time { return t0.Add(2 * time.Hour) },
	}
	if r != nil {
		d.run = r.run
	} else {
		d.run = func(context.Context, []string, io.Writer, io.Writer) error {
			t.Error("the command ran kubectl")
			return nil
		}
	}
	code := run(context.Background(), args, d)
	return code, out.String(), errOut.String()
}

func TestInject(t *testing.T) {
	r := &fakeRunner{pods: "node-monitor-abcde"}
	code, out, errOut := runCLI(t, nil, r, "inject", "k3d-agent-0", "xid", "79", "--gpu", "3", "--context", "k3d-nh")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if len(r.calls) != 2 {
		t.Fatalf("%d kubectl calls, want 2: %v", len(r.calls), r.calls)
	}
	wantExec := "kubectl --context k3d-nh --namespace node-health exec node-monitor-abcde --container node-monitor -- node-monitor fake-inject xid 79 --gpu 3"
	if got := strings.Join(r.calls[1], " "); got != wantExec {
		t.Errorf("exec:\n got %s\nwant %s", got, wantExec)
	}
	if !strings.Contains(out, "injected Xid 79 on gpu3") {
		t.Errorf("output = %q, want the pod's output passed through", out)
	}

	tests := []struct {
		name     string
		runner   *fakeRunner
		args     []string
		wantCode int
		wantErr  string
		calls    int
	}{
		{"no pod on the node", &fakeRunner{pods: ""}, []string{"inject", "k3d-agent-9", "clear"}, 1,
			`no running node-monitor pod on node "k3d-agent-9"`, 1},
		{"kubectl get fails", &fakeRunner{findErr: errors.New("exit status 1")}, []string{"inject", "n", "clear", "--context", "nope"}, 1,
			`context "nope" does not exist`, 1},
		{"exec fails", &fakeRunner{pods: "p1", execErr: errors.New("exit status 2")}, []string{"inject", "n", "clear"}, 1,
			"inject on n (pod p1): exit status 2", 2},
		{"two pods during a rollout: the first is used", &fakeRunner{pods: "p1 p2"}, []string{"inject", "n", "clear"}, 0, "", 2},
		{"usage error runs nothing", &fakeRunner{}, []string{"inject", "n", "xid", "79"}, 2, "needs --gpu", 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			code, _, errOut := runCLI(t, nil, tc.runner, tc.args...)
			if code != tc.wantCode || !strings.Contains(errOut, tc.wantErr) {
				t.Errorf("exit %d, stderr %q; want %d and %q", code, errOut, tc.wantCode, tc.wantErr)
			}
			if len(tc.runner.calls) != tc.calls {
				t.Errorf("%d kubectl calls, want %d", len(tc.runner.calls), tc.calls)
			}
		})
	}
}

// seed fills a memstore with two nodes: agent-0 whose hardware was replaced
// after an Xid 79 (so two machines share the node name), and agent-1 which
// is healthy.
func seed(t *testing.T) (st *memstore.Store, old, fresh, healthy string) {
	t.Helper()
	ctx := context.Background()
	now := t0
	st = memstore.NewWithClock(func() time.Time { return now })
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	reg := func(node, uid, host string) store.Machine {
		r := store.Registration{
			AcceleratorProfile: fake.Name, HostSerial: host, CSP: "mock", CSPInstanceID: node,
			CSPPhysicalHost: host, Zone: "k3d-a", TopologyGroupID: host, NodeName: node, NodeUID: uid, SeenAt: now,
		}
		for i := 0; i < 2; i++ {
			r.Devices = append(r.Devices, store.Device{
				DeviceID: fake.DeviceID(i), Kind: events.DeviceGPU, Serial: fmt.Sprintf("%s-S%d", host, i),
				UUID: fmt.Sprintf("GPU-%s-%d", host, i), PCIBusID: fmt.Sprintf("0000:%d0:00.0", i+1), Model: "Fake H100",
			})
		}
		m, err := st.RegisterMachine(ctx, r)
		must(err)
		return m
	}
	move := func(m store.Machine, to fsm.State, rule, reason string, action *store.RepairAction) store.Machine {
		m, err := st.Transition(ctx, store.TransitionRequest{
			MachineID: m.ID, ExpectedVersion: m.StateVersion, To: to, RuleName: rule,
			PolicyVersion: "v1", Actor: store.ActorController, Reason: reason, Action: action,
		})
		must(err)
		return m
	}

	a := reg("k3d-agent-0", "uid-a", "HOST-A")
	b := reg("k3d-agent-1", "uid-b", "HOST-B")
	must(st.Heartbeat(ctx, a.ID, now))
	must(st.Heartbeat(ctx, b.ID, now))

	// Preflight passes on both.
	for i, m := range []store.Machine{a, b} {
		run := store.PreflightRun{MachineID: m.ID, RunID: fmt.Sprintf("run-new-%d", i), Trigger: store.TriggerNew,
			SuiteVersion: fake.SuiteVersion, StartedAt: now}
		must(st.StartPreflightRun(ctx, run))
		run.Result, run.FinishedAt = store.PreflightPass, now.Add(time.Minute)
		must(st.FinishPreflightRun(ctx, run, []store.PreflightResult{
			{CheckName: fake.CheckInventory, DeviceID: events.NodeLevelDevice, Passed: true},
			{CheckName: fake.CheckMatmulChecksum, DeviceID: "gpu0", Passed: true},
		}))
	}
	now = t0.Add(time.Minute)
	a = move(a, fsm.Healthy, "", "preflight passed", nil)
	b = move(b, fsm.Healthy, "", "preflight passed", nil)

	// Xid 79 on agent-0: quarantined, rebooted, fails preflight with SDC.
	now = t0.Add(30 * time.Minute)
	x := int64(79)
	must(st.AppendEvents(ctx, []events.Event{{
		MachineID: a.ID, Time: now, ID: "ev-79", Source: events.SourceNodeMonitor, Signature: "xid:79",
		Severity: events.Hard, DeviceID: "gpu1", Xid: &x, BurstCount: 12, NodeName: "k3d-agent-0",
		Message: "GPU has fallen off the bus.",
	}}))
	now = t0.Add(31 * time.Minute)
	a = move(a, fsm.Quarantined, "xid-79-fallen-off-bus", "xid:79 on gpu1", nil)
	action := store.RepairAction{
		MachineID: a.ID, ActionID: "act-1", Signature: "xid:79", RuleName: "xid-79-fallen-off-bus", Rung: 0,
		Action: "reboot", Status: store.ActionRunning, CreatedAt: now, PolicyVersion: "v1",
	}
	a = move(a, fsm.Repairing, "xid-79-fallen-off-bus", "rung 0: reboot", &action)
	now = t0.Add(35 * time.Minute)
	action.Status, action.FinishedAt = store.ActionSucceeded, now
	must(st.UpdateRepairAction(ctx, action))
	a = move(a, fsm.Untested, "", "repair done", nil)
	run := store.PreflightRun{MachineID: a.ID, RunID: "run-post-repair", Trigger: store.TriggerPostRepair,
		SuiteVersion: fake.SuiteVersion, StartedAt: now}
	must(st.StartPreflightRun(ctx, run))
	run.Result, run.FinishedAt = store.PreflightFail, now.Add(time.Minute)
	must(st.FinishPreflightRun(ctx, run, []store.PreflightResult{
		{CheckName: fake.CheckInventory, DeviceID: events.NodeLevelDevice, Passed: true},
		{CheckName: fake.CheckMatmulChecksum, DeviceID: "gpu0", Passed: true},
		{CheckName: fake.CheckMatmulChecksum, DeviceID: "gpu1", Passed: false},
	}))
	now = t0.Add(36 * time.Minute)
	must(st.AppendEvents(ctx, []events.Event{{
		MachineID: a.ID, Time: now, ID: "ev-sdc", Source: events.SourcePreflight, Signature: events.SigPreflightSDC,
		Severity: events.Hard, DeviceID: "gpu1", BurstCount: 1, NodeName: "k3d-agent-0",
	}}))
	a = move(a, fsm.Quarantined, "preflight-sdc", "preflight failed", nil)

	// The host is replaced: new hardware registers under the same node.
	now = t0.Add(60 * time.Minute)
	c := reg("k3d-agent-0", "uid-a", "HOST-C")
	must(st.Heartbeat(ctx, c.ID, t0.Add(2*time.Hour-12*time.Second)))
	return st, a.ID, c.ID, b.ID
}

func TestMachinesTable(t *testing.T) {
	st, old, fresh, healthy := seed(t)
	code, out, errOut := runCLI(t, st, nil, "machines")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	// "now" in runCLI is t0+2h.
	want := []string{
		"ID NODE PROFILE STATE SINCE",
		fresh + " k3d-agent-0 fake-h100-8 UNTESTED 1h00m",
		old + " k3d-agent-0 fake-h100-8 QUARANTINED 1h24m",
		healthy + " k3d-agent-1 fake-h100-8 HEALTHY 1h59m",
	}
	if got := normalise(out); !reflect.DeepEqual(got, want) {
		t.Errorf("table:\n%s\nrows = %q\nwant   %q", out, got, want)
	}
	// Columns line up.
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	col := strings.Index(lines[0], "STATE")
	for _, l := range lines[1:] {
		if !strings.Contains("UQH", l[col:col+1]) {
			t.Errorf("STATE column is not aligned in %q", l)
		}
	}

	filters := []struct {
		args []string
		want []string // machine IDs, in order
	}{
		{[]string{"machines", "--state", "QUARANTINED"}, []string{old}},
		{[]string{"machines", "--state", "healthy,untested"}, []string{fresh, healthy}},
		{[]string{"machines", "--profile", "nvidia-h100-sxm-8"}, nil},
		{[]string{"machines", "--profile", fake.Name, "--state", "RETIRED"}, nil},
	}
	for _, f := range filters {
		code, out, errOut := runCLI(t, st, nil, f.args...)
		if code != 0 {
			t.Fatalf("%v: exit %d: %s", f.args, code, errOut)
		}
		var ids []string
		for _, row := range normalise(out)[1:] {
			if row != "no machines" {
				ids = append(ids, strings.Fields(row)[0])
			}
		}
		if !reflect.DeepEqual(ids, f.want) {
			t.Errorf("%v listed %v, want %v", f.args, ids, f.want)
		}
		if f.want == nil && !strings.Contains(out, "no machines") {
			t.Errorf("%v: empty result should say so:\n%s", f.args, out)
		}
	}
}

// normalise collapses runs of spaces so tables can be compared by content.
func normalise(out string) []string {
	var rows []string
	for _, l := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		rows = append(rows, strings.Join(strings.Fields(l), " "))
	}
	return rows
}

func TestMachineDetail(t *testing.T) {
	st, old, fresh, healthy := seed(t)

	code, out, errOut := runCLI(t, st, nil, "machine", old)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	want := strings.Split(strings.TrimSpace(`
Machine `+old+`
Node k3d-agent-0 (not attached now; last node this hardware ran as)
Profile fake-h100-8
State QUARANTINED for 1h24m (since 2026-12-10T12:36:00Z, version 6)
Host serial HOST-A
CSP mock instance=k3d-agent-0 physical host=HOST-A zone=k3d-a
Topology group HOST-A
First seen 2026-12-10T12:00:00Z
Last heartbeat 2026-12-10T12:00:00Z (2h00m ago)

Devices (2)
DEVICE KIND SERIAL UUID PCI MODEL
gpu0 GPU HOST-A-S0 GPU-HOST-A-0 0000:10:00.0 Fake H100
gpu1 GPU HOST-A-S1 GPU-HOST-A-1 0000:20:00.0 Fake H100

Events (2)
TIME SEVERITY SIGNATURE DEVICE COUNT SOURCE MESSAGE
2026-12-10T12:36:00Z HARD preflight:matmul_checksum_mismatch gpu1 1 preflight -
2026-12-10T12:30:00Z HARD xid:79 gpu1 12 node-monitor GPU has fallen off the bus.

Transitions (5)
TIME FROM TO RULE ACTOR REASON
2026-12-10T12:36:00Z UNTESTED QUARANTINED preflight-sdc controller preflight failed
2026-12-10T12:35:00Z REPAIRING UNTESTED - controller repair done
2026-12-10T12:31:00Z QUARANTINED REPAIRING xid-79-fallen-off-bus controller rung 0: reboot
2026-12-10T12:31:00Z HEALTHY QUARANTINED xid-79-fallen-off-bus controller xid:79 on gpu1
2026-12-10T12:01:00Z UNTESTED HEALTHY - controller preflight passed

Repair actions (1)
CREATED ACTION STATUS RUNG RULE SIGNATURE TOOK ERROR
2026-12-10T12:31:00Z reboot SUCCEEDED 0 xid-79-fallen-off-bus xid:79 4m00s -

Preflight runs (2)
STARTED RUN TRIGGER SUITE RESULT FAILED CHECKS
2026-12-10T12:35:00Z run-post-repair POST_REPAIR fake-h100-v1 FAIL matmul_checksum/gpu1
2026-12-10T12:00:00Z run-new-0 NEW fake-h100-v1 PASS -
`), "\n")
	if got := normalise(out); !reflect.DeepEqual(got, want) {
		t.Errorf("detail:\n%s", out)
		for i := 0; i < len(got) || i < len(want); i++ {
			var g, w string
			if i < len(got) {
				g = got[i]
			}
			if i < len(want) {
				w = want[i]
			}
			if g != w {
				t.Errorf("line %d:\n got %q\nwant %q", i, g, w)
			}
		}
	}

	// A node name resolves to the machine attached to it now.
	code, out, _ = runCLI(t, st, nil, "machine", "k3d-agent-0")
	if code != 0 || normalise(out)[0] != "Machine "+fresh ||
		!strings.Contains(out, "(attached 2026-12-10T13:00:00Z, node UID uid-a)") ||
		!strings.Contains(out, "(12s ago)") {
		t.Errorf("machine k3d-agent-0:\n%s", out)
	}
	for _, empty := range []string{"Events (none)", "Transitions (none)", "Repair actions (none)", "Preflight runs (none)"} {
		if !strings.Contains(out, empty) {
			t.Errorf("new machine's detail is missing %q:\n%s", empty, out)
		}
	}

	// A unique prefix of the ID works too.
	code, out, _ = runCLI(t, st, nil, "machine", healthy[:8])
	if code != 0 || normalise(out)[0] != "Machine "+healthy {
		t.Errorf("machine by ID prefix:\n%s", out)
	}

	// --events limits the history.
	code, out, _ = runCLI(t, st, nil, "machine", old, "--events", "1")
	if code != 0 || !strings.Contains(out, "Events (latest 1)") || strings.Contains(out, "node-monitor") ||
		!strings.Contains(out, "Transitions (latest 1)") {
		t.Errorf("machine --events 1:\n%s", out)
	}
}

func TestMachineErrors(t *testing.T) {
	st, _, _, _ := seed(t)
	tests := []struct {
		name     string
		st       store.Store
		args     []string
		wantCode int
		wantErr  string
	}{
		{"unknown machine", st, []string{"machine", "k3d-agent-9"}, 1, `no machine with ID or node name "k3d-agent-9"`},
		{"no argument", st, []string{"machine"}, 2, "needs one machine ID or node name"},
		{"bad limit", st, []string{"machine", "x", "--events", "0"}, 2, "--events must be at least 1"},
		{"machines with an argument", st, []string{"machines", "extra"}, 2, "takes no arguments"},
		{"store cannot be opened", nil, []string{"machines"}, 1, "SPANNER_DATABASE is not set"},
		{"unknown command", st, []string{"frobnicate"}, 2, `unknown command "frobnicate"`},
		{"no command", st, nil, 2, "Usage:"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			code, _, errOut := runCLI(t, tc.st, nil, tc.args...)
			if code != tc.wantCode || !strings.Contains(errOut, tc.wantErr) {
				t.Errorf("exit %d, stderr %q; want %d and %q", code, errOut, tc.wantCode, tc.wantErr)
			}
		})
	}
}

func TestVersionAndHelp(t *testing.T) {
	code, out, _ := runCLI(t, nil, nil, "--version")
	if code != 0 || !strings.HasPrefix(out, "nhctl ") {
		t.Errorf("--version: exit %d, %q", code, out)
	}
	for _, args := range [][]string{{"--help"}, {"machines", "--help"}, {"inject", "-h"}} {
		code, out, _ := runCLI(t, nil, nil, args...)
		if code != 0 || !strings.Contains(out, "nhctl inject <node> xid <n> --gpu <i>") {
			t.Errorf("%v: exit %d, %q", args, code, out)
		}
	}
}

func TestSince(t *testing.T) {
	tests := []struct {
		d    time.Duration
		want string
	}{
		{0, "0s"}, {42 * time.Second, "42s"}, {5*time.Minute + 3*time.Second, "5m03s"},
		{3*time.Hour + 12*time.Minute, "3h12m"}, {98 * time.Hour, "4d2h"}, {-time.Minute, "0s"},
	}
	for _, tc := range tests {
		if got := since(t0, t0.Add(tc.d)); got != tc.want {
			t.Errorf("since(%v) = %q, want %q", tc.d, got, tc.want)
		}
	}
	if since(time.Time{}, t0) != "-" {
		t.Error("zero time should render as -")
	}
}
