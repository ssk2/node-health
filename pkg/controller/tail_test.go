package controller

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/store"
)

// failingTail serves one full page of events and then fails, as a store
// would if it dropped out half way through a long backlog.
type failingTail struct {
	store.Store
	calls int
}

func (s *failingTail) TailEvents(_ context.Context, after store.EventCursor, limit int) ([]events.Event, store.EventCursor, error) {
	s.calls++
	if s.calls > 1 {
		return nil, after, errors.New("store went away")
	}
	evs := make([]events.Event, limit)
	for i := range evs {
		evs[i] = events.Event{ID: fmt.Sprintf("e-%d", i), MachineID: "no-such-machine"}
	}
	return evs, store.EventCursor{IngestedAt: after.IngestedAt.Add(1), MachineID: "no-such-machine", EventID: "e-last"}, nil
}

// A failure part way through the tail must leave the cursor where it was:
// none of the machines read so far have been reconciled.
func TestTailFailureKeepsCursor(t *testing.T) {
	h := newHarness(t)
	h.settle()
	before := h.c.cursor

	ft := &failingTail{Store: h.mem}
	h.c.Store = ft
	if err := h.c.Step(ctx); err == nil {
		t.Fatal("Step succeeded although the second page failed")
	}
	if ft.calls != 2 {
		t.Fatalf("%d tail calls, want 2", ft.calls)
	}
	if h.c.cursor != before {
		t.Errorf("cursor moved to %+v after a failed scan; want %+v", h.c.cursor, before)
	}
}
