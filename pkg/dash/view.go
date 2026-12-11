// Package dash is the read-only dashboard over the node-health store
// (docs/DESIGN.md, "Dashboard").
//
// It is in three layers. The view models in view.go, timeline.go and
// signals.go are pure functions from store rows and a "now" to the structs
// the templates print, so the rules (SLO flags, needs-human, merge order,
// bucketing) are tested without HTML. load.go runs the store queries each
// page needs. server.go is the HTTP handler and the embedded templates and
// static files.
package dash

import (
	"sort"
	"time"

	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/policy"
	"github.com/ssk2/node-health/pkg/store"
)

// --- Controller banner ---

// Banner is the controller status strip shown on every page.
type Banner struct {
	ControllerID string
	// NeverRun is set when the controller has no state row.
	NeverRun bool
	// Stale is set when the heartbeat is older than ControllerStaleAfter.
	Stale        bool
	HeartbeatAge string
	Leader       string
	BrakeOn      bool
	BrakeReason  string
	BrakeSince   string // absolute time
	BrakeAge     string
	// Err is set when the controller state could not be read.
	Err string
}

// Warn reports whether the controller line should be shown as a warning.
func (b Banner) Warn() bool { return b.NeverRun || b.Stale }

// BuildBanner turns the controller's state row into the banner. cs is nil
// when the controller has never run.
func BuildBanner(controllerID string, cs *store.ControllerState, now time.Time) Banner {
	b := Banner{ControllerID: controllerID}
	if cs == nil {
		b.NeverRun = true
		return b
	}
	b.Leader = cs.Leader
	b.HeartbeatAge = age(cs.LastHeartbeat, now)
	b.Stale = cs.LastHeartbeat.IsZero() || now.Sub(cs.LastHeartbeat) > ControllerStaleAfter
	if cs.BrakeOn() {
		b.BrakeOn = true
		b.BrakeReason = cs.BrakeReason
		b.BrakeSince = formatTime(cs.BrakeTrippedAt)
		b.BrakeAge = age(cs.BrakeTrippedAt, now)
	}
	return b
}

// --- Fleet ---

// NeedsHuman reports whether automation has stopped for a machine: its most
// recent repair action is a notify. A RETIRED machine is never flagged, since
// the hardware is gone and there is nothing left for a person to do.
func NeedsHuman(m store.Machine, actions []store.RepairAction) bool {
	if m.State == fsm.Retired || len(actions) == 0 {
		return false
	}
	latest := actions[0]
	for _, a := range actions[1:] {
		if a.CreatedAt.After(latest.CreatedAt) ||
			a.CreatedAt.Equal(latest.CreatedAt) && a.ActionID < latest.ActionID {
			latest = a
		}
	}
	return latest.Action == policy.ActionNotify
}

// StateCount is the number of machines in one state.
type StateCount struct {
	State fsm.State
	Count int
}

// PoolCounts is one row of the counts table: machines per state for a
// profile and zone. Counts always holds all seven states, in fsm.States()
// order.
type PoolCounts struct {
	Profile string
	Zone    string
	Counts  []StateCount
	// Live is the number of machines that are not RETIRED.
	Live int
}

func newPoolCounts(profile, zone string) PoolCounts {
	p := PoolCounts{Profile: profile, Zone: zone}
	for _, s := range fsm.States() {
		p.Counts = append(p.Counts, StateCount{State: s})
	}
	return p
}

func (p *PoolCounts) add(s fsm.State) {
	for i := range p.Counts {
		if p.Counts[i].State == s {
			p.Counts[i].Count++
		}
	}
	if s != fsm.Retired {
		p.Live++
	}
}

// Count returns the count for one state.
func (p PoolCounts) Count(s fsm.State) int {
	for _, c := range p.Counts {
		if c.State == s {
			return c.Count
		}
	}
	return 0
}

// MachineRow is one machine in the fleet table, and the header of its own
// page.
type MachineRow struct {
	ID       string
	ShortID  string
	NodeName string
	Profile  string
	Zone     string
	State    fsm.State
	// InState is how long the machine has been in State.
	InState    string
	StateSince string
	// OverSLO is set when InState is longer than the state's SLO; SLO is
	// that limit, for the label.
	OverSLO bool
	SLO     string
	// Heartbeat is the age of the last node-monitor heartbeat, or "never".
	Heartbeat  string
	NeedsHuman bool
	// Displaced is set when the machine's node now runs different hardware
	// and the controller has not retired it yet.
	Displaced bool

	stateSince, lastHeartbeat time.Time
}

func buildMachineRow(m store.Machine, needsHuman, displaced bool, now time.Time) MachineRow {
	row := MachineRow{
		ID:            m.ID,
		ShortID:       ShortID(m.ID),
		NodeName:      m.NodeName,
		Profile:       m.AcceleratorProfile,
		Zone:          m.Zone,
		State:         m.State,
		InState:       age(m.StateSince, now),
		StateSince:    formatTime(m.StateSince),
		OverSLO:       OverSLO(m.State, m.StateSince, now),
		Heartbeat:     age(m.LastHeartbeat, now),
		NeedsHuman:    needsHuman,
		Displaced:     displaced,
		stateSince:    m.StateSince,
		lastHeartbeat: m.LastHeartbeat,
	}
	if d, ok := SLO(m.State); ok {
		row.SLO = FormatDuration(d)
	}
	return row
}

// Sort keys for the fleet table.
const (
	SortState     = "state"     // fsm.States() order, then node name
	SortNode      = "node"      // node name
	SortTime      = "time"      // longest in its state first
	SortHeartbeat = "heartbeat" // stalest heartbeat first
)

// SortKeys lists the fleet table's sort keys; the first is the default.
func SortKeys() []string { return []string{SortState, SortNode, SortTime, SortHeartbeat} }

// ParseSort returns v if it is a sort key, and the default otherwise.
func ParseSort(v string) string {
	for _, k := range SortKeys() {
		if v == k {
			return k
		}
	}
	return SortState
}

// Fleet is the Fleet page.
type Fleet struct {
	// Total counts every machine; Pools breaks it down by profile and zone.
	Total PoolCounts
	Pools []PoolCounts
	// Live is every machine that is not RETIRED, in Sort order. Retired is
	// kept apart so old hardware does not clutter the live fleet.
	Live    []MachineRow
	Retired []MachineRow
	Sort    string
	// OverSLO and NeedsHuman count the flagged live machines.
	OverSLO    int
	NeedsHuman int
}

// BuildFleet builds the Fleet page. needsHuman and displaced are keyed by
// machine ID.
func BuildFleet(machines []store.Machine, needsHuman, displaced map[string]bool, sortBy string, now time.Time) Fleet {
	f := Fleet{Total: newPoolCounts("", ""), Sort: ParseSort(sortBy)}
	type poolKey struct{ profile, zone string }
	pools := map[poolKey]*PoolCounts{}
	for _, m := range machines {
		f.Total.add(m.State)
		k := poolKey{m.AcceleratorProfile, m.Zone}
		if pools[k] == nil {
			p := newPoolCounts(k.profile, k.zone)
			pools[k] = &p
		}
		pools[k].add(m.State)

		row := buildMachineRow(m, needsHuman[m.ID], displaced[m.ID], now)
		if m.State == fsm.Retired {
			f.Retired = append(f.Retired, row)
			continue
		}
		f.Live = append(f.Live, row)
		if row.OverSLO {
			f.OverSLO++
		}
		if row.NeedsHuman {
			f.NeedsHuman++
		}
	}
	for _, p := range pools {
		f.Pools = append(f.Pools, *p)
	}
	sort.Slice(f.Pools, func(i, j int) bool {
		if f.Pools[i].Profile != f.Pools[j].Profile {
			return f.Pools[i].Profile < f.Pools[j].Profile
		}
		return f.Pools[i].Zone < f.Pools[j].Zone
	})
	sortRows(f.Live, f.Sort)
	// Retired machines: most recently retired first.
	sort.SliceStable(f.Retired, func(i, j int) bool {
		a, b := f.Retired[i], f.Retired[j]
		if !a.stateSince.Equal(b.stateSince) {
			return a.stateSince.After(b.stateSince)
		}
		return a.ID < b.ID
	})
	return f
}

func stateRank(s fsm.State) int {
	for i, k := range fsm.States() {
		if k == s {
			return i
		}
	}
	return len(fsm.States())
}

func sortRows(rows []MachineRow, key string) {
	byName := func(a, b MachineRow) bool {
		if a.NodeName != b.NodeName {
			return a.NodeName < b.NodeName
		}
		return a.ID < b.ID
	}
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		switch key {
		case SortNode:
		case SortTime:
			if !a.stateSince.Equal(b.stateSince) {
				return a.stateSince.Before(b.stateSince)
			}
		case SortHeartbeat:
			// A zero time (never heard from) sorts first, as the stalest.
			if !a.lastHeartbeat.Equal(b.lastHeartbeat) {
				return a.lastHeartbeat.Before(b.lastHeartbeat)
			}
		default:
			if ra, rb := stateRank(a.State), stateRank(b.State); ra != rb {
				return ra < rb
			}
		}
		return byName(a, b)
	})
}

// --- Machine ---

// DeviceRow is one device in a machine's inventory.
type DeviceRow struct {
	DeviceID string
	Kind     string
	Model    string
	Serial   string
	UUID     string
	PCIBusID string
	Firmware string
	LastSeen string
}

// MachineView is the Machine page.
type MachineView struct {
	MachineRow
	HostSerial      string
	CSP             string
	CSPInstanceID   string
	CSPPhysicalHost string
	TopologyGroup   string
	// Attached is set when a node maps to this machine right now. When it is
	// not, NodeName is only the last node the hardware ran as.
	Attached  bool
	FirstSeen string
	Devices   []DeviceRow
	Timeline  []TimelineRow
	Cases     []CaseRow
}

// MachineData is everything the store holds about one machine that the
// Machine page shows.
type MachineData struct {
	Machine store.Machine
	// Attachment is the attachment of the machine's node name, or nil if
	// that node has none. It may belong to a different machine.
	Attachment *store.Attachment
	Displaced  bool
	Devices    []store.Device
	// Timeline holds the machine's events, transitions, actions and
	// preflight runs. Its Actions also decide the needs-human flag.
	Timeline TimelineData
	Cases    []store.CspCase
}

// BuildMachine builds the Machine page.
func BuildMachine(d MachineData, now time.Time) MachineView {
	m := d.Machine
	v := MachineView{
		MachineRow:      buildMachineRow(m, NeedsHuman(m, d.Timeline.Actions), d.Displaced, now),
		HostSerial:      m.HostSerial,
		CSP:             m.CSP,
		CSPInstanceID:   m.CSPInstanceID,
		CSPPhysicalHost: m.CSPPhysicalHost,
		TopologyGroup:   m.TopologyGroupID,
		Attached:        d.Attachment != nil && d.Attachment.MachineID == m.ID,
		FirstSeen:       formatTime(m.FirstSeen),
		Timeline:        BuildTimeline(d.Timeline, now),
	}
	for _, dev := range d.Devices {
		v.Devices = append(v.Devices, DeviceRow{
			DeviceID: dev.DeviceID,
			Kind:     string(dev.Kind),
			Model:    dev.Model,
			Serial:   dev.Serial,
			UUID:     dev.UUID,
			PCIBusID: dev.PCIBusID,
			Firmware: dev.Firmware,
			LastSeen: age(dev.LastSeen, now),
		})
	}
	cases := BuildCases(d.Cases, map[string]store.Machine{m.ID: m}, now)
	v.Cases = append(cases.Open, cases.Recent...)
	return v
}

// --- CSP cases ---

// RecentCasesLimit is how many closed cases the CSP cases page lists.
const RecentCasesLimit = 50

// CaseRow is one CSP case.
type CaseRow struct {
	CaseID       string
	Ref          string // the CSP's operation or ticket ID
	MachineID    string
	MachineShort string
	NodeName     string
	CSP          string
	Reason       string
	Status       string
	Open         bool
	OpenedAt     string
	// Age is how long an open case has been open, or how long a closed case
	// took to close.
	Age         string
	UpdatedAgo  string
	Resolution  string
	EvidenceURI string

	openedAt time.Time
}

// Cases is the CSP cases page.
type Cases struct {
	// Open is every case the CSP has not closed, oldest first.
	Open []CaseRow
	// Recent is the latest closed cases, newest first.
	Recent []CaseRow
}

// BuildCases builds the CSP cases page. machines is keyed by machine ID and
// supplies the node name for each case's machine link.
func BuildCases(cases []store.CspCase, machines map[string]store.Machine, now time.Time) Cases {
	var out Cases
	for _, c := range cases {
		row := CaseRow{
			CaseID:       c.CaseID,
			Ref:          c.CSPCaseRef,
			MachineID:    c.MachineID,
			MachineShort: ShortID(c.MachineID),
			NodeName:     machines[c.MachineID].NodeName,
			CSP:          c.CSP,
			Reason:       string(c.FaultReason),
			Status:       string(c.Status),
			Open:         !c.Status.Terminal(),
			OpenedAt:     formatTime(c.OpenedAt),
			UpdatedAgo:   age(c.UpdatedAt, now),
			Resolution:   c.Resolution,
			EvidenceURI:  c.EvidenceURI,
			openedAt:     c.OpenedAt,
		}
		if row.Open {
			row.Age = age(c.OpenedAt, now)
			out.Open = append(out.Open, row)
			continue
		}
		closed := c.ResolvedAt
		if closed.IsZero() {
			closed = c.UpdatedAt
		}
		row.Age = FormatDuration(closed.Sub(c.OpenedAt))
		out.Recent = append(out.Recent, row)
	}
	sort.SliceStable(out.Open, func(i, j int) bool {
		a, b := out.Open[i], out.Open[j]
		if !a.openedAt.Equal(b.openedAt) {
			return a.openedAt.Before(b.openedAt)
		}
		return a.CaseID < b.CaseID
	})
	sort.SliceStable(out.Recent, func(i, j int) bool {
		a, b := out.Recent[i], out.Recent[j]
		if !a.openedAt.Equal(b.openedAt) {
			return a.openedAt.After(b.openedAt)
		}
		return a.CaseID < b.CaseID
	})
	if len(out.Recent) > RecentCasesLimit {
		out.Recent = out.Recent[:RecentCasesLimit]
	}
	return out
}
