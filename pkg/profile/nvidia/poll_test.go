package nvidia

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/profile"
)

func TestSMIPollHealthyNodeIsQuiet(t *testing.T) {
	e := newTestEnv(t)
	e.register(t)
	p, c := newPoller(e.sys), &collector{}
	for i := 0; i < 3; i++ {
		if err := p.cycle(ctx, c.emit); err != nil {
			t.Fatal(err)
		}
	}
	if got := c.take(); len(got) != 0 {
		t.Errorf("events on a healthy node: %v", got)
	}
}

// Each step changes what nvidia-smi reports and names the events the next
// poll must emit. A poll with nothing new emits nothing.
func TestSMIPollEmitsOnChangeOnly(t *testing.T) {
	e := newTestEnv(t)
	e.register(t)
	p, c := newPoller(e.sys), &collector{}
	health := func(i int, cells string) {
		t.Helper()
		lines := strings.Split(strings.TrimRight(e.smi.out["health"], "\n"), "\n")
		head := strings.SplitN(lines[i], ", ", 4)
		lines[i] = strings.Join(head[:3], ", ") + ", " + cells
		e.smi.set("health", strings.Join(lines, "\n")+"\n")
	}
	remap := func(i int, cells string) {
		t.Helper()
		lines := strings.Split(strings.TrimRight(e.smi.out["remap"], "\n"), "\n")
		head := strings.SplitN(lines[i], ", ", 3)
		lines[i] = strings.Join(head[:2], ", ") + ", " + cells
		e.smi.set("remap", strings.Join(lines, "\n")+"\n")
	}
	steps := []struct {
		name string
		do   func()
		want []string
	}{
		{"baseline", func() {}, nil},
		{"row remap pending on gpu4", func() { remap(4, "1, 0, Yes, No") }, []string{"gpu4 gpu:row_remap_pending"}},
		{"still pending: no repeat", func() {}, nil},
		{"pending state unknown: neither raised nor cleared", func() { remap(4, "1, 0, [N/A], [N/A]") }, nil},
		{"still pending after the unknown", func() { remap(4, "1, 0, Yes, No") }, nil},
		{"cleared by a reset", func() { remap(4, "1, 0, No, No") }, nil},
		{"pending again: a new crossing", func() { remap(4, "2, 0, Yes, No") }, []string{"gpu4 gpu:row_remap_pending"}},
		{"remap failure on gpu5", func() { remap(4, "2, 0, No, No"); remap(5, "8, 8, No, Yes") }, []string{"gpu5 gpu:row_remap_failure"}},
		{"uncorrected ECC on gpu1", func() { health(1, "43, 0, 0, 1, 1, Not Active, Not Active, Not Active") }, []string{"gpu1 gpu:ecc_uncorrected"}},
		{"same counts: no repeat", func() {}, nil},
		{"counters unknown: skipped, not read as zero", func() { health(1, "43, [N/A], [N/A], [N/A], [N/A], Not Active, Not Active, Not Active") }, nil},
		{"back at the same counts: no event", func() { health(1, "43, 0, 0, 1, 1, Not Active, Not Active, Not Active") }, nil},
		{"corrected ECC rises", func() { health(1, "43, 5, 5, 1, 1, Not Active, Not Active, Not Active") }, []string{"gpu1 gpu:ecc_corrected"}},
		{"driver reload zeroes the volatile count: a new baseline", func() { health(1, "43, 0, 5, 0, 1, Not Active, Not Active, Not Active") }, nil},
		{"and it counts up again", func() { health(1, "43, 0, 5, 1, 2, Not Active, Not Active, Not Active") }, []string{"gpu1 gpu:ecc_uncorrected"}},
		{"thermal throttle and temperature on gpu6", func() { health(6, "93, 0, 0, 0, 0, Active, Active, Not Active") },
			[]string{"gpu6 gpu:hw_slowdown", "gpu6 gpu:hw_thermal_slowdown", "gpu6 gpu:temperature_high"}},
		{"still hot: no repeat", func() { health(6, "95, 0, 0, 0, 0, Active, Active, Not Active") }, nil},
		{"just under the limit: not re-armed yet", func() { health(6, "88, 0, 0, 0, 0, Not Active, Not Active, Not Active") }, nil},
		{"over again without having cooled: no repeat", func() { health(6, "91, 0, 0, 0, 0, Not Active, Not Active, Not Active") }, nil},
		{"cooled down", func() { health(6, "60, 0, 0, 0, 0, Not Active, Not Active, Not Active") }, nil},
		{"hot again: a new crossing", func() { health(6, "90, 0, 0, 0, 0, Not Active, Not Active, Power Brake Unknown") }, []string{"gpu6 gpu:temperature_high"}},
		{"power brake", func() { health(6, "60, 0, 0, 0, 0, Not Active, Not Active, Active") }, []string{"gpu6 gpu:hw_power_brake"}},
	}
	for _, st := range steps {
		st.do()
		if err := p.cycle(ctx, c.emit); err != nil {
			t.Fatalf("%s: %v", st.name, err)
		}
		if got := c.take(); !reflect.DeepEqual(got, st.want) {
			t.Errorf("%s: events %v, want %v", st.name, got, st.want)
		}
	}
}

func TestSMIPollEventShape(t *testing.T) {
	e := newTestEnv(t)
	e.register(t)
	e.smi.edit(t, "remap", uuidOf(4)+", 00000000:86:00.0, 0, 0, No, No", uuidOf(4)+", 00000000:86:00.0, 3, 1, Yes, No")
	p, c := newPoller(e.sys), &collector{}
	if err := p.cycle(ctx, c.emit); err != nil {
		t.Fatal(err)
	}
	evs := c.all()
	if len(evs) != 1 {
		// A remap already pending at the first poll is raised: it was
		// recorded while node-monitor was down.
		t.Fatalf("events = %v", c.take())
	}
	ev := evs[0]
	if ev.Signature != SigRowRemapPending || ev.Severity != events.Soft || ev.DeviceID != "gpu4" || ev.BurstCount != 1 ||
		!ev.Time.Equal(testNow) || ev.Xid != nil || ev.Attributes["remapped_correctable"] != int64(3) || ev.Attributes["uuid"] != uuidOf(4) {
		t.Errorf("event = %+v", ev)
	}
	ev.MachineID, ev.ID, ev.Source = "m", "e", events.SourceNodeMonitor
	if err := ev.Validate(); err != nil {
		t.Error(err)
	}
	for _, sig := range []events.Signature{SigGPUMissing, SigSMIUnresponsive, SigRowRemapPending, SigRowRemapFailure,
		SigECCUncorrected, SigECCCorrected, SigHWSlowdown, SigHWThermalSlowdown, SigHWPowerBrake, SigTemperatureHigh} {
		if err := sig.Validate(); err != nil || sig.Domain() != events.DomainGPU {
			t.Errorf("signature %s: %v", sig, err)
		}
	}
}

func TestSMIPollMissingGPU(t *testing.T) {
	e := newTestEnv(t)
	e.register(t)
	p, c := newPoller(e.sys), &collector{}
	full := e.smi.out["health"]
	cycle := func(want ...string) {
		t.Helper()
		if err := p.cycle(ctx, c.emit); err != nil {
			t.Fatal(err)
		}
		if got := c.take(); !reflect.DeepEqual(got, want) {
			t.Errorf("events %v, want %v", got, want)
		}
	}
	cycle()

	// GPU 2 falls off the bus. nvidia-smi renumbers: the old gpu3 is now
	// index 2. The event still names gpu2, and gpu3 keeps its ID.
	var lines []string
	for i, l := range strings.Split(strings.TrimRight(full, "\n"), "\n") {
		if i == 2 {
			continue
		}
		cells := strings.SplitN(l, ", ", 2)
		lines = append(lines, string(rune('0'+len(lines)))+", "+cells[1])
	}
	lines[2] = strings.Replace(lines[2], ", 44, 0, 0, 0, 0,", ", 44, 0, 0, 3, 3,", 1) // the old gpu3
	e.smi.set("health", strings.Join(lines, "\n")+"\nUnable to determine the device handle for GPU0000:3B:00.0: Unknown Error\n")
	e.smi.fail("health", exit(15))
	if err := p.cycle(ctx, c.emit); err != nil {
		t.Fatal(err)
	}
	evs := c.all()
	if got := c.take(); !reflect.DeepEqual(got, []string{"gpu2 gpu:missing", "gpu3 gpu:ecc_uncorrected"}) {
		t.Fatalf("events %v", got)
	}
	if evs[0].Severity != events.Hard || evs[0].Attributes["serial"] != "1654922006585" || evs[0].Attributes["visible"] != 7 {
		t.Errorf("missing event = %+v", evs[0])
	}
	cycle() // once per crossing

	// It comes back, and is lost again: a second event.
	e.smi.set("health", full)
	e.smi.fail("health", nil)
	cycle()
	e.smi.set("health", "No devices were found\n")
	cycle("gpu0 gpu:missing", "gpu1 gpu:missing", "gpu2 gpu:missing", "gpu3 gpu:missing",
		"gpu4 gpu:missing", "gpu5 gpu:missing", "gpu6 gpu:missing", "gpu7 gpu:missing")
}

func TestSMIPollWithoutRegisteredInventoryComparesTheCount(t *testing.T) {
	e := newTestEnv(t)
	e.sys.StateDir = "" // no inventory anywhere
	e.sys.ExpectedGPUs = 8
	p, c := newPoller(e.sys), &collector{}
	lines := strings.Split(strings.TrimRight(e.smi.out["health"], "\n"), "\n")
	e.smi.set("health", strings.Join(lines[:7], "\n")+"\n")
	if err := p.cycle(ctx, c.emit); err != nil {
		t.Fatal(err)
	}
	if got := c.take(); !reflect.DeepEqual(got, []string{"- gpu:missing"}) {
		t.Errorf("events %v", got)
	}
}

func TestSMIPollUnresponsive(t *testing.T) {
	e := newTestEnv(t)
	e.register(t)
	p, c := newPoller(e.sys), &collector{}
	cycle := func(want ...string) {
		t.Helper()
		if err := p.cycle(ctx, c.emit); err != nil {
			t.Fatal(err)
		}
		if got := c.take(); !reflect.DeepEqual(got, want) {
			t.Errorf("events %v, want %v", got, want)
		}
	}
	cycle()
	good := e.sys.Runner
	e.sys.SMITimeout = 5 * time.Millisecond
	e.sys.Runner = hangingRunner{}
	if err := p.cycle(ctx, c.emit); err != nil {
		t.Fatal(err)
	}
	evs := c.all()
	if len(evs) != 1 || evs[0].Signature != SigSMIUnresponsive || evs[0].Severity != events.Hard ||
		evs[0].DeviceID != "" || evs[0].Attributes["reason"] != "timeout" {
		t.Fatalf("events = %+v", evs)
	}
	c.take()
	cycle() // still hung: once
	e.sys.Runner = good
	cycle() // recovered
	e.smi.set("health", "")
	e.smi.fail("health", exit(9))
	cycle("- gpu:smi_unresponsive")
}

func TestSMIPollRun(t *testing.T) {
	// It cannot start without nvidia-smi, and says so.
	e := newTestEnv(t)
	e.sys.SMI, e.sys.HostRoot = "", t.TempDir()
	d := &SMIPoll{sys: e.sys}
	err := d.Run(ctx, func(events.Event) {})
	if err == nil || !errors.Is(err, ErrSMINotFound) || !strings.Contains(err.Error(), "smi-poll detector cannot start") {
		t.Errorf("err = %v", err)
	}
	if errors.Is(err, profile.ErrNotImplemented) {
		t.Error("a detector that cannot start is not a stub")
	}
	// Nor when the driver is not answering.
	e = newTestEnv(t)
	e.smi.set("health", "NVIDIA-SMI has failed because it couldn't communicate with the NVIDIA driver.\n")
	e.smi.fail("health", exit(9))
	if err := (&SMIPoll{sys: e.sys}).Run(ctx, func(events.Event) {}); err == nil || !strings.Contains(err.Error(), "communicate with the NVIDIA driver") {
		t.Errorf("err = %v", err)
	}

	// Running, it polls on the interval and stops on cancel.
	e = newTestEnv(t)
	e.register(t)
	c := &collector{}
	stop := runDetector(t, &SMIPoll{sys: e.sys}, c)
	waitFor(t, "a few polls", func() bool { return e.smi.ran("--format=csv,noheader,nounits") >= 3 })
	e.smi.edit(t, "remap", "0, 0, No, No", "0, 0, Yes, No")
	waitFor(t, "the event", func() bool { return len(c.all()) > 0 })
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	if got := c.take(); !reflect.DeepEqual(got, []string{"gpu0 gpu:row_remap_pending"}) {
		t.Errorf("events %v", got)
	}
}
