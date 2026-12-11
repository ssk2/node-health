package dash

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"time"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/store"
	"net/url"
	"strings"
)

// Window is a time range the Signals page can show, cut into equal buckets
// for the heatmap.
type Window struct {
	Key    string
	Span   time.Duration
	Bucket time.Duration
}

// Buckets is the number of heatmap columns.
func (w Window) Buckets() int { return int(w.Span / w.Bucket) }

// Windows lists the selectable windows.
func Windows() []Window {
	return []Window{
		{Key: "1h", Span: time.Hour, Bucket: 5 * time.Minute},
		{Key: "24h", Span: 24 * time.Hour, Bucket: time.Hour},
		{Key: "7d", Span: 7 * 24 * time.Hour, Bucket: 6 * time.Hour},
	}
}

// DefaultWindow is the window shown when none, or an unknown one, is asked
// for.
const DefaultWindow = "24h"

// ParseWindow returns the window with the given key, or the default.
func ParseWindow(key string) Window {
	var def Window
	for _, w := range Windows() {
		if w.Key == key {
			return w
		}
		if w.Key == DefaultWindow {
			def = w
		}
	}
	return def
}

const (
	// TopSignatures is how many signatures the Signals page ranks and draws
	// in the heatmap.
	TopSignatures = 10
	// HeatLevels is the number of non-zero colour steps in the heatmap.
	HeatLevels = 4
	// GPUSlots is the number of GPU indexes always listed under hot spots
	// (gpu0..gpu7), whether or not they saw events.
	GPUSlots = 8
)

// SignatureCount is one row of the top-signatures table.
type SignatureCount struct {
	Signature string
	// Events is the number of events; RawSignals adds up their burst counts.
	Events     int
	RawSignals int64
	Machines   int
	LastAgo    string
	// Percent is Events relative to the top signature, for the bar.
	Percent int
}

// HeatCell is one bucket of one signature.
type HeatCell struct {
	Count int
	// Level is 0 for no events and 1..HeatLevels otherwise, scaled to the
	// busiest cell in the heatmap.
	Level int
	// Title describes the cell for a tooltip.
	Title string
}

// HeatRow is one signature across the window.
type HeatRow struct {
	Signature string
	Cells     []HeatCell
}

// HotSpot is the event count for one GPU index across the fleet.
type HotSpot struct {
	Device   string
	Events   int
	Machines int
	// Hot is set when at least HotSpotMinHosts machines saw events on this
	// index.
	Hot     bool
	Percent int
}

// Signals is the Signals page.
type Signals struct {
	Window  Window
	Windows []Window
	// Events is the number of events in the window.
	Events int
	Top    []SignatureCount
	// Columns labels the heatmap's buckets with the age of each bucket's
	// start; most are empty so the header stays readable.
	Columns  []string
	Heat     []HeatRow
	HotSpots []HotSpot
	// Hosts is the GPU grid: one row per host, one square per GPU. Its
	// columns are HotSpots, in order.
	Hosts []HostGPUs
}

// GPUCell is one GPU of one host in the grid.
type GPUCell struct {
	Device string
	// Present is false when the host has no GPU at this index; the square
	// is left out.
	Present bool
	Count   int
	// Level is 0 for no events and 1..HeatLevels otherwise, scaled to the
	// busiest GPU in the grid.
	Level int
	Title string
}

// HostGPUs is one host in the GPU grid.
type HostGPUs struct {
	Name   string // node name, or the short machine ID when it has none
	URL    string
	State  fsm.State
	Events int // events on its GPUs in the window
	Cells  []GPUCell
}

// SignalHost is what the GPU grid needs to know about a machine.
type SignalHost struct {
	Machine store.Machine
	// GPUs is how many GPUs the machine has registered.
	GPUs int
}

// GPUCount counts the GPUs among a machine's devices.
func GPUCount(devices []store.Device) int {
	n := 0
	for _, d := range devices {
		if gpuDevice.MatchString(d.DeviceID) {
			n++
		}
	}
	return n
}

// buildHosts lays the events out as one row per host and one cell per GPU
// index in cols. Hosts with the most GPU events come first. A retired
// machine is listed only if it saw events in the window.
func buildHosts(hosts []SignalHost, perGPU map[string]map[int]int, cols []HotSpot, w Window) []HostGPUs {
	maxCell := 0
	for _, byIdx := range perGPU {
		for _, c := range byIdx {
			maxCell = max(maxCell, c)
		}
	}
	var out []HostGPUs
	for _, h := range hosts {
		m := h.Machine
		row := HostGPUs{Name: m.NodeName, URL: "/machines/" + url.PathEscape(m.ID), State: m.State}
		if row.Name == "" {
			row.Name = ShortID(m.ID)
		}
		counts := perGPU[m.ID]
		for _, col := range cols {
			idx, _ := strconv.Atoi(strings.TrimPrefix(col.Device, "gpu"))
			c := counts[idx]
			cell := GPUCell{Device: col.Device, Present: idx < h.GPUs || c > 0, Count: c, Level: HeatLevel(c, maxCell)}
			switch {
			case !cell.Present:
			case c == 0:
				cell.Title = fmt.Sprintf("%s %s: no events in the last %s", row.Name, col.Device, w.Key)
			case c == 1:
				cell.Title = fmt.Sprintf("%s %s: 1 event in the last %s", row.Name, col.Device, w.Key)
			default:
				cell.Title = fmt.Sprintf("%s %s: %d events in the last %s", row.Name, col.Device, c, w.Key)
			}
			row.Events += c
			row.Cells = append(row.Cells, cell)
		}
		if m.State == fsm.Retired && row.Events == 0 {
			continue
		}
		out = append(out, row)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Events != out[j].Events {
			return out[i].Events > out[j].Events
		}
		return out[i].Name < out[j].Name
	})
	return out
}

var gpuDevice = regexp.MustCompile(`^gpu([0-9]+)$`)

// HeatLevel maps a cell count to a colour step, given the busiest cell.
func HeatLevel(count, max int) int {
	if count <= 0 || max <= 0 {
		return 0
	}
	if count >= max {
		return HeatLevels
	}
	// Round up, so any event at all is visible.
	return (count*HeatLevels + max - 1) / max
}

// BucketIndex returns the heatmap column for an event time, where the window
// ends at now. The last bucket includes now itself. It returns false for a
// time outside the window.
func BucketIndex(w Window, t, now time.Time) (int, bool) {
	start := now.Add(-w.Span)
	if t.Before(start) || t.After(now) {
		return 0, false
	}
	i := int(t.Sub(start) / w.Bucket)
	if n := w.Buckets(); i >= n {
		i = n - 1
	}
	return i, true
}

// BuildSignals builds the Signals page from fleet-wide events. Events outside
// the window are ignored, so callers may pass more than the window holds.
//
// hosts are the machines to draw in the GPU grid.
func BuildSignals(evs []events.Event, hosts []SignalHost, w Window, now time.Time) Signals {
	s := Signals{Window: w, Windows: Windows()}
	start := now.Add(-w.Span)
	n := w.Buckets()

	type sigStats struct {
		events   int
		raw      int64
		machines map[string]bool
		last     time.Time
		buckets  []int
	}
	type slotStats struct {
		events   int
		machines map[string]bool
	}
	sigs := map[string]*sigStats{}
	slots := map[int]*slotStats{}
	perGPU := map[string]map[int]int{} // machine ID, then GPU index
	for i := 0; i < GPUSlots; i++ {
		slots[i] = &slotStats{machines: map[string]bool{}}
	}

	for _, e := range evs {
		b, ok := BucketIndex(w, e.Time, now)
		if !ok {
			continue
		}
		s.Events++
		st := sigs[string(e.Signature)]
		if st == nil {
			st = &sigStats{machines: map[string]bool{}, buckets: make([]int, n)}
			sigs[string(e.Signature)] = st
		}
		st.events++
		st.raw += e.BurstCount
		st.machines[e.MachineID] = true
		st.buckets[b]++
		if e.Time.After(st.last) {
			st.last = e.Time
		}
		if m := gpuDevice.FindStringSubmatch(e.DeviceID); m != nil {
			idx, err := strconv.Atoi(m[1])
			if err != nil {
				continue
			}
			if slots[idx] == nil {
				slots[idx] = &slotStats{machines: map[string]bool{}}
			}
			slots[idx].events++
			slots[idx].machines[e.MachineID] = true
			if perGPU[e.MachineID] == nil {
				perGPU[e.MachineID] = map[int]int{}
			}
			perGPU[e.MachineID][idx]++
		}
	}

	// Top signatures: most events first, name as the tie-break.
	names := make([]string, 0, len(sigs))
	for name := range sigs {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		if sigs[names[i]].events != sigs[names[j]].events {
			return sigs[names[i]].events > sigs[names[j]].events
		}
		return names[i] < names[j]
	})
	if len(names) > TopSignatures {
		names = names[:TopSignatures]
	}
	maxCell := 0
	for _, name := range names {
		for _, c := range sigs[name].buckets {
			maxCell = max(maxCell, c)
		}
	}
	for _, name := range names {
		st := sigs[name]
		s.Top = append(s.Top, SignatureCount{
			Signature:  name,
			Events:     st.events,
			RawSignals: st.raw,
			Machines:   len(st.machines),
			LastAgo:    age(st.last, now),
			Percent:    percent(st.events, sigs[names[0]].events),
		})
		row := HeatRow{Signature: name}
		for i, c := range st.buckets {
			from := start.Add(time.Duration(i) * w.Bucket)
			row.Cells = append(row.Cells, HeatCell{
				Count: c,
				Level: HeatLevel(c, maxCell),
				Title: fmt.Sprintf("%s: %d between %s and %s ago", name, c,
					FormatDuration(now.Sub(from)), FormatDuration(now.Sub(from.Add(w.Bucket)))),
			})
		}
		s.Heat = append(s.Heat, row)
	}

	// Label about six columns, each with how long ago its bucket started.
	step := max(n/6, 1)
	for i := 0; i < n; i++ {
		label := ""
		if i%step == 0 {
			label = FormatDuration(w.Span - time.Duration(i)*w.Bucket)
		}
		s.Columns = append(s.Columns, label)
	}

	idxs := make([]int, 0, len(slots))
	maxSlot := 0
	for idx, st := range slots {
		idxs = append(idxs, idx)
		maxSlot = max(maxSlot, st.events)
	}
	sort.Ints(idxs)
	for _, idx := range idxs {
		st := slots[idx]
		s.HotSpots = append(s.HotSpots, HotSpot{
			Device:   "gpu" + strconv.Itoa(idx),
			Events:   st.events,
			Machines: len(st.machines),
			Hot:      len(st.machines) >= HotSpotMinHosts,
			Percent:  percent(st.events, maxSlot),
		})
	}
	s.Hosts = buildHosts(hosts, perGPU, s.HotSpots, w)
	return s
}

func percent(v, of int) int {
	if of <= 0 {
		return 0
	}
	return v * 100 / of
}
