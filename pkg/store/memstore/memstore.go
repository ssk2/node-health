// Package memstore is an in-memory store.Store. It is the reference
// implementation of the contract: small enough to read in one sitting, and
// checked by the same conformance suite (pkg/store/storetest) the Spanner
// store must pass. Use it in controller, dashboard and node-monitor tests.
//
// It is not for production: nothing is persisted.
package memstore

import (
	"context"
	"crypto/rand"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/store"
)

// Store is an in-memory store.Store, safe for concurrent use. One mutex
// stands in for Spanner's transactions: every method is atomic.
type Store struct {
	mu sync.Mutex
	// now is the commit-timestamp clock. Commit timestamps are strictly
	// increasing, as Spanner's are.
	now        func() time.Time
	lastCommit time.Time

	machines    map[string]*store.Machine
	identities  map[string]string            // identity key -> machine ID
	attachments map[string]*store.Attachment // node name -> attachment
	devices     map[string]map[string]store.Device
	events      []events.Event // in ingest order
	eventKeys   map[string]bool
	transitions map[string][]store.Transition
	actions     map[string]map[string]store.RepairAction
	runs        map[string]map[string]store.PreflightRun
	results     map[string][]store.PreflightResult // machine/run -> results
	cases       map[string]store.CspCase
	controllers map[string]store.ControllerState
}

var _ store.Store = (*Store)(nil)

// New returns an empty store using the wall clock.
func New() *Store { return NewWithClock(time.Now) }

// NewWithClock returns an empty store whose commit timestamps come from now.
func NewWithClock(now func() time.Time) *Store {
	return &Store{
		now:         now,
		machines:    map[string]*store.Machine{},
		identities:  map[string]string{},
		attachments: map[string]*store.Attachment{},
		devices:     map[string]map[string]store.Device{},
		eventKeys:   map[string]bool{},
		transitions: map[string][]store.Transition{},
		actions:     map[string]map[string]store.RepairAction{},
		runs:        map[string]map[string]store.PreflightRun{},
		results:     map[string][]store.PreflightResult{},
		cases:       map[string]store.CspCase{},
		controllers: map[string]store.ControllerState{},
	}
}

// Close implements store.Store.
func (s *Store) Close() error { return nil }

// commit returns the next commit timestamp. Callers hold mu.
func (s *Store) commit() time.Time {
	t := s.now().UTC()
	if !t.After(s.lastCommit) {
		t = s.lastCommit.Add(time.Nanosecond)
	}
	s.lastCommit = t
	return t
}

func newID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func notFound(what, id string) error {
	return fmt.Errorf("memstore: %s %q: %w", what, id, store.ErrNotFound)
}

// --- Reader ---

func (s *Store) GetMachine(_ context.Context, machineID string) (store.Machine, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.machines[machineID]
	if !ok {
		return store.Machine{}, notFound("machine", machineID)
	}
	return *m, nil
}

func (s *Store) GetMachineByNode(_ context.Context, nodeName string) (store.Machine, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.attachments[nodeName]
	if !ok {
		return store.Machine{}, notFound("attachment for node", nodeName)
	}
	return *s.machines[a.MachineID], nil
}

func (s *Store) GetAttachment(_ context.Context, nodeName string) (store.Attachment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.attachments[nodeName]
	if !ok {
		return store.Attachment{}, notFound("attachment for node", nodeName)
	}
	return *a, nil
}

func (s *Store) ListDisplacedMachines(context.Context) ([]store.Machine, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.Machine
	for _, m := range s.machines {
		if m.State == fsm.Retired || m.NodeName == "" {
			continue
		}
		if a, ok := s.attachments[m.NodeName]; ok && a.MachineID != m.ID {
			out = append(out, *m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (s *Store) ListMachines(_ context.Context, f store.MachineFilter) ([]store.Machine, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.Machine
	for _, m := range s.machines {
		if f.Profile != "" && m.AcceleratorProfile != f.Profile {
			continue
		}
		if f.Zone != "" && m.Zone != f.Zone {
			continue
		}
		if len(f.States) > 0 && !contains(f.States, m.State) {
			continue
		}
		out = append(out, *m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (s *Store) ListDevices(_ context.Context, machineID string) ([]store.Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.Device
	for _, d := range s.devices[machineID] {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].DeviceID < out[j].DeviceID })
	return out, nil
}

func (s *Store) ListEvents(_ context.Context, f store.EventFilter) ([]events.Event, error) {
	if f.MachineID == "" && f.Signature == "" {
		return nil, fmt.Errorf("memstore: ListEvents needs a machine ID or a signature")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []events.Event
	for _, e := range s.events {
		if f.MachineID != "" && e.MachineID != f.MachineID {
			continue
		}
		if f.Signature != "" && e.Signature != f.Signature {
			continue
		}
		if !f.Since.IsZero() && e.Time.Before(f.Since) {
			continue
		}
		out = append(out, e)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time.After(out[j].Time) })
	return limit(out, f.Limit), nil
}

func (s *Store) TailEvents(_ context.Context, after store.EventCursor, max int) ([]events.Event, store.EventCursor, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := after
	var out []events.Event
	for _, e := range s.events {
		if !e.IngestedAt.After(after.IngestedAt) {
			continue
		}
		if max > 0 && len(out) == max {
			break
		}
		out = append(out, e)
		next = store.EventCursor{IngestedAt: e.IngestedAt, MachineID: e.MachineID, EventID: e.ID}
	}
	return out, next, nil
}

func (s *Store) ListTransitions(_ context.Context, machineID string, max int) ([]store.Transition, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := s.transitions[machineID]
	out := make([]store.Transition, 0, len(all))
	for i := len(all) - 1; i >= 0; i-- {
		out = append(out, all[i])
	}
	return limit(out, max), nil
}

func (s *Store) ListRepairActions(_ context.Context, f store.ActionFilter) ([]store.RepairAction, error) {
	if f.MachineID == "" {
		return nil, fmt.Errorf("memstore: ListRepairActions needs a machine ID")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.RepairAction
	for _, a := range s.actions[f.MachineID] {
		if f.Signature != "" && a.Signature != f.Signature {
			continue
		}
		if f.Action != "" && a.Action != f.Action {
			continue
		}
		if !f.Since.IsZero() && a.CreatedAt.Before(f.Since) {
			continue
		}
		if len(f.Statuses) > 0 && !contains(f.Statuses, a.Status) {
			continue
		}
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ActionID < out[j].ActionID
	})
	return out, nil
}

func (s *Store) ListPreflightRuns(_ context.Context, machineID string, max int) ([]store.PreflightRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.PreflightRun
	for _, r := range s.runs[machineID] {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].StartedAt.Equal(out[j].StartedAt) {
			return out[i].StartedAt.After(out[j].StartedAt)
		}
		return out[i].RunID < out[j].RunID
	})
	return limit(out, max), nil
}

func (s *Store) ListPreflightResults(_ context.Context, machineID, runID string) ([]store.PreflightResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := append([]store.PreflightResult(nil), s.results[machineID+"/"+runID]...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].CheckName != out[j].CheckName {
			return out[i].CheckName < out[j].CheckName
		}
		return out[i].DeviceID < out[j].DeviceID
	})
	return out, nil
}

func (s *Store) GetCspCase(_ context.Context, caseID string) (store.CspCase, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.cases[caseID]
	if !ok {
		return store.CspCase{}, notFound("csp case", caseID)
	}
	return c, nil
}

func (s *Store) ListCspCases(_ context.Context, f store.CaseFilter) ([]store.CspCase, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.CspCase
	for _, c := range s.cases {
		if f.MachineID != "" && c.MachineID != f.MachineID {
			continue
		}
		if len(f.Statuses) > 0 && !contains(f.Statuses, c.Status) {
			continue
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].OpenedAt.Equal(out[j].OpenedAt) {
			return out[i].OpenedAt.After(out[j].OpenedAt)
		}
		return out[i].CaseID < out[j].CaseID
	})
	return out, nil
}

func (s *Store) GetControllerState(_ context.Context, controllerID string) (store.ControllerState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.controllers[controllerID]
	if !ok {
		return store.ControllerState{}, notFound("controller state", controllerID)
	}
	return c, nil
}

// --- NodeWriter ---

func (s *Store) RegisterMachine(_ context.Context, r store.Registration) (store.Machine, error) {
	if err := r.Validate(); err != nil {
		return store.Machine{}, err
	}
	key, _ := store.IdentityKey(r)

	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.commit()

	// 1. Resolve the hardware identity to a machine, inserting it if new.
	m, known := s.machines[s.identities[key]]
	if !known {
		m = &store.Machine{
			ID:           newID(),
			State:        fsm.Initial,
			StateVersion: 1,
			StateSince:   now,
			FirstSeen:    r.SeenAt,
		}
		s.machines[m.ID] = m
		s.identities[key] = m.ID
		s.devices[m.ID] = map[string]store.Device{}
	}
	previousNode := m.NodeName
	m.AcceleratorProfile = r.AcceleratorProfile
	m.HostSerial = r.HostSerial
	m.CSP = r.CSP
	m.CSPInstanceID = r.CSPInstanceID
	m.CSPPhysicalHost = r.CSPPhysicalHost
	m.Zone = r.Zone
	m.TopologyGroupID = r.TopologyGroupID
	m.NodeName = r.NodeName
	m.UpdatedAt = now

	// 2. Record the inventory.
	for _, d := range r.Devices {
		d.MachineID = m.ID
		d.LastSeen = r.SeenAt
		if old, ok := s.devices[m.ID][d.DeviceID]; ok {
			d.FirstSeen = old.FirstSeen
		} else {
			d.FirstSeen = r.SeenAt
		}
		s.devices[m.ID][d.DeviceID] = d
	}

	// 3. Point the node's attachment at this machine. A machine has at most
	// one attachment, so drop the one it had under another node name. Any
	// machine previously attached to this node is displaced: its row is not
	// touched here, and the controller retires it.
	if previousNode != "" && previousNode != r.NodeName {
		if a, ok := s.attachments[previousNode]; ok && a.MachineID == m.ID {
			delete(s.attachments, previousNode)
		}
	}
	s.attachments[r.NodeName] = &store.Attachment{
		NodeName:      r.NodeName,
		NodeUID:       r.NodeUID,
		MachineID:     m.ID,
		CSP:           r.CSP,
		CSPInstanceID: r.CSPInstanceID,
		AttachedAt:    now,
	}
	return *m, nil
}

func (s *Store) Heartbeat(_ context.Context, machineID string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.machines[machineID]
	if !ok {
		return notFound("machine", machineID)
	}
	m.LastHeartbeat = at
	m.UpdatedAt = s.commit()
	return nil
}

func (s *Store) AppendEvents(_ context.Context, evs []events.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Validate the whole batch first: it is all or nothing.
	for _, e := range evs {
		if err := e.Validate(); err != nil {
			return err
		}
		if _, ok := s.machines[e.MachineID]; !ok {
			return notFound("machine", e.MachineID)
		}
	}
	for _, e := range evs {
		key := e.MachineID + "/" + e.Time.UTC().Format(time.RFC3339Nano) + "/" + e.ID
		if s.eventKeys[key] {
			continue // a retried batch
		}
		s.eventKeys[key] = true
		e.IngestedAt = s.commit()
		s.events = append(s.events, e)
	}
	return nil
}

func (s *Store) StartPreflightRun(_ context.Context, run store.PreflightRun) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.machines[run.MachineID]; !ok {
		return notFound("machine", run.MachineID)
	}
	if run.RunID == "" {
		return fmt.Errorf("memstore: preflight run needs a run ID")
	}
	if s.runs[run.MachineID] == nil {
		s.runs[run.MachineID] = map[string]store.PreflightRun{}
	}
	if _, dup := s.runs[run.MachineID][run.RunID]; dup {
		return fmt.Errorf("memstore: preflight run %s already exists", run.RunID)
	}
	run.Result, run.FinishedAt = "", time.Time{}
	s.runs[run.MachineID][run.RunID] = run
	return nil
}

func (s *Store) FinishPreflightRun(_ context.Context, run store.PreflightRun, results []store.PreflightResult) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, ok := s.runs[run.MachineID][run.RunID]
	if !ok {
		return notFound("preflight run", run.RunID)
	}
	if run.Result == "" || run.FinishedAt.IsZero() {
		return fmt.Errorf("memstore: finishing a preflight run needs a result and a finish time")
	}
	stored.Result, stored.FinishedAt = run.Result, run.FinishedAt
	s.runs[run.MachineID][run.RunID] = stored
	key := run.MachineID + "/" + run.RunID
	s.results[key] = nil
	for _, r := range results {
		r.MachineID, r.RunID = run.MachineID, run.RunID
		s.results[key] = append(s.results[key], r)
	}
	return nil
}

// --- ControllerWriter ---

func (s *Store) Transition(_ context.Context, req store.TransitionRequest) (store.Machine, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.machines[req.MachineID]
	if !ok {
		return store.Machine{}, notFound("machine", req.MachineID)
	}
	if err := req.Validate(*m); err != nil {
		return store.Machine{}, err
	}
	if req.Action != nil {
		if req.Action.ActionID == "" {
			return store.Machine{}, fmt.Errorf("memstore: repair action needs an action ID")
		}
		if _, dup := s.actions[m.ID][req.Action.ActionID]; dup {
			return store.Machine{}, fmt.Errorf("memstore: repair action %s already exists", req.Action.ActionID)
		}
	}
	now := s.commit()
	s.transitions[m.ID] = append(s.transitions[m.ID], store.Transition{
		MachineID:      m.ID,
		Time:           now,
		From:           m.State,
		To:             req.To,
		RuleName:       req.RuleName,
		PolicyVersion:  req.PolicyVersion,
		TriggerEventID: req.TriggerEventID,
		Actor:          req.Actor,
		Reason:         req.Reason,
	})
	m.State = req.To
	m.StateVersion++
	m.StateSince = now
	m.UpdatedAt = now
	if req.Action != nil {
		if s.actions[m.ID] == nil {
			s.actions[m.ID] = map[string]store.RepairAction{}
		}
		s.actions[m.ID][req.Action.ActionID] = *req.Action
	}
	return *m, nil
}

func (s *Store) DetachNode(_ context.Context, machineID, nodeUID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.machines[machineID]
	if !ok {
		return notFound("machine", machineID)
	}
	a, ok := s.attachments[m.NodeName]
	if !ok || a.MachineID != machineID || nodeUID == "" || a.NodeUID != nodeUID {
		// Compare-and-clear: the attachment is gone, belongs to another
		// machine, or was renewed under a new Node since the caller looked.
		return fmt.Errorf("memstore: machine %s is not attached under node UID %q: %w", machineID, nodeUID, store.ErrNotAttached)
	}
	delete(s.attachments, m.NodeName)
	m.NodeName = ""
	m.UpdatedAt = s.commit()
	return nil
}

func (s *Store) InsertRepairAction(_ context.Context, a store.RepairAction) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a.ActionID == "" {
		return fmt.Errorf("memstore: repair action needs an action ID")
	}
	if _, ok := s.machines[a.MachineID]; !ok {
		return notFound("machine", a.MachineID)
	}
	if _, dup := s.actions[a.MachineID][a.ActionID]; dup {
		return nil
	}
	if s.actions[a.MachineID] == nil {
		s.actions[a.MachineID] = map[string]store.RepairAction{}
	}
	s.actions[a.MachineID][a.ActionID] = a
	return nil
}

func (s *Store) UpdateRepairAction(_ context.Context, a store.RepairAction) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	old, ok := s.actions[a.MachineID][a.ActionID]
	if !ok {
		return notFound("repair action", a.ActionID)
	}
	// Only progress fields change; what the attempt was is immutable.
	old.Status = a.Status
	old.FinishedAt = a.FinishedAt
	old.SoakPassedAt = a.SoakPassedAt
	old.EvidenceURI = a.EvidenceURI
	old.Error = a.Error
	s.actions[a.MachineID][a.ActionID] = old
	return nil
}

func (s *Store) UpsertCspCase(_ context.Context, c store.CspCase) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.CaseID == "" {
		return fmt.Errorf("memstore: csp case needs a case ID")
	}
	if _, ok := s.machines[c.MachineID]; !ok {
		return notFound("machine", c.MachineID)
	}
	s.cases[c.CaseID] = c
	return nil
}

func (s *Store) SaveControllerState(_ context.Context, c store.ControllerState) error {
	if c.ControllerID == "" {
		return fmt.Errorf("memstore: controller state needs a controller ID")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c.UpdatedAt = s.commit()
	s.controllers[c.ControllerID] = c
	return nil
}

func contains[T comparable](xs []T, x T) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func limit[T any](xs []T, max int) []T {
	if max > 0 && len(xs) > max {
		return xs[:max]
	}
	return xs
}
