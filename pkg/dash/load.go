package dash

import (
	"context"
	"errors"
	"time"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/store"
)

// How much of one machine's history the Machine page reads.
const (
	TimelineEvents      = 200
	TimelineTransitions = 200
	TimelineRuns        = 50
)

// loader runs the store queries each page needs and hands the rows to the
// view-model builders. It only has a store.Reader: the dashboard never
// writes.
//
// Several pages need a query per machine because store.Reader has no
// fleet-wide form of it (latest repair action per machine, events across all
// machines). That is fine for a fleet of a few hundred and is the first
// thing to replace at scale.
type loader struct {
	r            store.Reader
	controllerID string
}

func (l loader) banner(ctx context.Context, now time.Time) Banner {
	cs, err := l.r.GetControllerState(ctx, l.controllerID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return BuildBanner(l.controllerID, nil, now)
	case err != nil:
		return Banner{ControllerID: l.controllerID, Err: err.Error()}
	}
	return BuildBanner(l.controllerID, &cs, now)
}

func (l loader) fleet(ctx context.Context, sortBy string, now time.Time) (Fleet, error) {
	machines, err := l.r.ListMachines(ctx, store.MachineFilter{})
	if err != nil {
		return Fleet{}, err
	}
	gone, err := l.r.ListDisplacedMachines(ctx)
	if err != nil {
		return Fleet{}, err
	}
	displaced := map[string]bool{}
	for _, m := range gone {
		displaced[m.ID] = true
	}
	needsHuman := map[string]bool{}
	for _, m := range machines {
		if m.State == fsm.Retired {
			continue // never flagged; see NeedsHuman
		}
		actions, err := l.r.ListRepairActions(ctx, store.ActionFilter{MachineID: m.ID})
		if err != nil {
			return Fleet{}, err
		}
		needsHuman[m.ID] = NeedsHuman(m, actions)
	}
	return BuildFleet(machines, needsHuman, displaced, sortBy, now), nil
}

// machine returns an error wrapping store.ErrNotFound for an unknown ID.
func (l loader) machine(ctx context.Context, id string, now time.Time) (MachineView, error) {
	m, err := l.r.GetMachine(ctx, id)
	if err != nil {
		return MachineView{}, err
	}
	d := MachineData{Machine: m}
	if m.NodeName != "" {
		a, err := l.r.GetAttachment(ctx, m.NodeName)
		switch {
		case errors.Is(err, store.ErrNotFound):
		case err != nil:
			return MachineView{}, err
		default:
			d.Attachment = &a
			d.Displaced = a.MachineID != m.ID && m.State != fsm.Retired
		}
	}
	if d.Devices, err = l.r.ListDevices(ctx, id); err != nil {
		return MachineView{}, err
	}
	t := &d.Timeline
	if t.Events, err = l.r.ListEvents(ctx, store.EventFilter{MachineID: id, Limit: TimelineEvents}); err != nil {
		return MachineView{}, err
	}
	if t.Transitions, err = l.r.ListTransitions(ctx, id, TimelineTransitions); err != nil {
		return MachineView{}, err
	}
	if t.Actions, err = l.r.ListRepairActions(ctx, store.ActionFilter{MachineID: id}); err != nil {
		return MachineView{}, err
	}
	if t.Runs, err = l.r.ListPreflightRuns(ctx, id, TimelineRuns); err != nil {
		return MachineView{}, err
	}
	t.Results = map[string][]store.PreflightResult{}
	for _, run := range t.Runs {
		if run.Result != store.PreflightFail && run.Result != store.PreflightError {
			continue
		}
		if t.Results[run.RunID], err = l.r.ListPreflightResults(ctx, id, run.RunID); err != nil {
			return MachineView{}, err
		}
	}
	if d.Cases, err = l.r.ListCspCases(ctx, store.CaseFilter{MachineID: id}); err != nil {
		return MachineView{}, err
	}
	return BuildMachine(d, now), nil
}

func (l loader) signals(ctx context.Context, w Window, now time.Time) (Signals, error) {
	// Retired machines are included: a slot that failed on hardware since
	// replaced still says something about the slot.
	machines, err := l.r.ListMachines(ctx, store.MachineFilter{})
	if err != nil {
		return Signals{}, err
	}
	var all []events.Event
	var hosts []SignalHost
	for _, m := range machines {
		evs, err := l.r.ListEvents(ctx, store.EventFilter{MachineID: m.ID, Since: now.Add(-w.Span)})
		if err != nil {
			return Signals{}, err
		}
		all = append(all, evs...)
		devices, err := l.r.ListDevices(ctx, m.ID)
		if err != nil {
			return Signals{}, err
		}
		hosts = append(hosts, SignalHost{Machine: m, GPUs: GPUCount(devices)})
	}
	return BuildSignals(all, hosts, w, now), nil
}

func (l loader) cases(ctx context.Context, now time.Time) (Cases, error) {
	cases, err := l.r.ListCspCases(ctx, store.CaseFilter{})
	if err != nil {
		return Cases{}, err
	}
	machines, err := l.r.ListMachines(ctx, store.MachineFilter{})
	if err != nil {
		return Cases{}, err
	}
	byID := make(map[string]store.Machine, len(machines))
	for _, m := range machines {
		byID[m.ID] = m
	}
	return BuildCases(cases, byID, now), nil
}
