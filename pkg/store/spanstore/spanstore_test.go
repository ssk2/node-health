package spanstore_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"

	"github.com/ssk2/node-health/pkg/config"
	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/policy"
	"github.com/ssk2/node-health/pkg/store"
	"github.com/ssk2/node-health/pkg/store/schema"
	"github.com/ssk2/node-health/pkg/store/spanstore"
	"github.com/ssk2/node-health/pkg/store/storetest"
)

// These tests need the Spanner emulator:
//
//	docker run -d -p 9010:9010 gcr.io/cloud-spanner-emulator/emulator
//	SPANNER_EMULATOR_HOST=localhost:9010 go test ./pkg/store/spanstore/
//
// Without SPANNER_EMULATOR_HOST they skip. They never run against Cloud
// Spanner: each test creates and drops its own database.

var ctx = context.Background()

// newDatabase returns the name of a database that does not exist yet, and
// drops it when the test ends.
func newDatabase(t *testing.T) string {
	t.Helper()
	if os.Getenv(config.EnvSpannerEmulatorHost) == "" {
		t.Skipf("%s is not set; skipping Spanner emulator test", config.EnvSpannerEmulatorHost)
	}
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	name := "projects/node-health-test/instances/test/databases/t-" + hex.EncodeToString(b[:])
	t.Cleanup(func() {
		admin, err := database.NewDatabaseAdminClient(ctx)
		if err != nil {
			return
		}
		defer admin.Close()
		admin.DropDatabase(ctx, &databasepb.DropDatabaseRequest{Database: name})
	})
	return name
}

// open returns a store on a fresh database with the schema applied.
func open(t *testing.T) (*spanstore.Store, string) {
	t.Helper()
	name := newDatabase(t)
	if err := spanstore.EnsureSchema(ctx, name); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}
	s, err := spanstore.Open(ctx, name)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return s, name
}

func TestConformance(t *testing.T) {
	storetest.Run(t, func(t *testing.T) store.Store {
		s, _ := open(t)
		return s
	})
}

// queryStrings runs a one-column query directly, for checks on the schema.
func queryStrings(t *testing.T, name, sql string) []string {
	t.Helper()
	client, err := spanner.NewClient(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	var out []string
	err = client.Single().Query(ctx, spanner.NewStatement(sql)).Do(func(row *spanner.Row) error {
		var s string
		if err := row.Columns(&s); err != nil {
			return err
		}
		out = append(out, s)
		return nil
	})
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	sort.Strings(out)
	return out
}

// TestEnsureSchema: the DDL applies cleanly to an empty database (which
// EnsureSchema creates), every table and index is there afterwards, and
// running it again changes nothing.
func TestEnsureSchema(t *testing.T) {
	name := newDatabase(t)
	if err := spanstore.EnsureSchema(ctx, name); err != nil {
		t.Fatalf("first EnsureSchema: %v", err)
	}

	tables := queryStrings(t, name, `SELECT table_name FROM information_schema.tables WHERE table_schema = ''`)
	want := []string{
		"ControllerState", "CspCases", "Devices", "HealthEvents", "Machines", "NodeAttachments", "PreflightResults",
		"PreflightRuns", "RepairActions", "SchemaMigrations", "StateTransitions",
	}
	if !reflect.DeepEqual(tables, want) {
		t.Errorf("tables = %v, want %v", tables, want)
	}
	indexes := queryStrings(t, name, `SELECT index_name FROM information_schema.indexes
		WHERE table_schema = '' AND index_type = 'INDEX'`)
	wantIdx := []string{
		"AttachmentsByInstance", "AttachmentsByMachine", "CasesByMachine", "DevicesBySerial", "EventsByIngest",
		"EventsBySignature", "MachinesByIdentity", "MachinesByInstance", "MachinesBySerial", "MachinesByState", "OpenCases",
	}
	if !reflect.DeepEqual(indexes, wantIdx) {
		t.Errorf("indexes = %v, want %v", indexes, wantIdx)
	}
	streams := queryStrings(t, name, `SELECT change_stream_name FROM information_schema.change_streams`)
	if !reflect.DeepEqual(streams, []string{"HealthStream"}) {
		t.Errorf("change streams = %v", streams)
	}

	migrations, err := schema.Migrations()
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	for _, m := range migrations {
		files = append(files, m.Name)
	}
	applied := queryStrings(t, name, `SELECT name FROM SchemaMigrations`)
	if !reflect.DeepEqual(applied, files) {
		t.Errorf("recorded migrations = %v, want %v", applied, files)
	}
	stamp := queryStrings(t, name, `SELECT CAST(applied_at AS STRING) FROM SchemaMigrations`)

	// Again, with data in place: nothing is reapplied and nothing is lost.
	s, err := spanstore.Open(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	m, err := s.RegisterMachine(ctx, registration("a", "node-1", "uid-1"))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := spanstore.EnsureSchema(ctx, name); err != nil {
			t.Fatalf("EnsureSchema run %d: %v", i+2, err)
		}
	}
	if again := queryStrings(t, name, `SELECT CAST(applied_at AS STRING) FROM SchemaMigrations`); !reflect.DeepEqual(again, stamp) {
		t.Errorf("migration reapplied: applied_at %v -> %v", stamp, again)
	}
	if _, err := s.GetMachine(ctx, m.ID); err != nil {
		t.Errorf("machine lost after EnsureSchema: %v", err)
	}
}

// TestEnsureSchemaRefusesUnknownTables: a database that has tables but no
// migration record is left alone.
func TestEnsureSchemaRefusesUnknownTables(t *testing.T) {
	name := newDatabase(t)
	if err := spanstore.EnsureSchema(ctx, name); err != nil {
		t.Fatal(err)
	}
	client, err := spanner.NewClient(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if _, err := client.Apply(ctx, []*spanner.Mutation{spanner.Delete("SchemaMigrations", spanner.AllKeys())}); err != nil {
		t.Fatal(err)
	}
	if err := spanstore.EnsureSchema(ctx, name); err == nil {
		t.Error("EnsureSchema on tables with no migration record should fail")
	}
}

func TestOpenErrors(t *testing.T) {
	if _, err := spanstore.Open(ctx, "not-a-database-path"); err == nil {
		t.Error("Open with a malformed name should fail")
	}
	if err := spanstore.EnsureSchema(ctx, "not-a-database-path"); err == nil {
		t.Error("EnsureSchema with a malformed name should fail")
	}
	name := newDatabase(t) // skips without the emulator
	if _, err := spanstore.Open(ctx, name); err == nil {
		t.Error("Open of a database that does not exist should fail")
	}
}

var t0 = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

func registration(tag, node, uid string) store.Registration {
	r := store.Registration{
		AcceleratorProfile: "fake-h100-8",
		HostSerial:         "virtual",
		CSP:                "mock",
		CSPInstanceID:      "inst-" + node,
		CSPPhysicalHost:    "host-" + tag,
		Zone:               "zone-a",
		NodeName:           node,
		NodeUID:            uid,
		SeenAt:             t0,
	}
	for i := 0; i < 8; i++ {
		r.Devices = append(r.Devices, store.Device{
			DeviceID: fmt.Sprintf("gpu%d", i), Kind: events.DeviceGPU, Serial: fmt.Sprintf("%s-gpu-%d", tag, i),
		})
	}
	return r
}

// TestConcurrentTransitions: many writers act on the same view of one
// machine. Exactly one wins; every other gets ErrVersionConflict, and the
// history has one row.
func TestConcurrentTransitions(t *testing.T) {
	s, _ := open(t)
	defer s.Close()
	m, err := s.RegisterMachine(ctx, registration("a", "node-1", "uid-1"))
	if err != nil {
		t.Fatal(err)
	}

	const writers = 8
	errs := make([]error, writers)
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = s.Transition(ctx, store.TransitionRequest{
				MachineID: m.ID, ExpectedVersion: m.StateVersion, To: fsm.Quarantined,
				Actor: fmt.Sprintf("replica-%d", i),
				Action: &store.RepairAction{
					MachineID: m.ID, ActionID: fmt.Sprintf("act-%d", i), Signature: "xid:79", RuleName: "r",
					Action: policy.ActionReboot, Status: store.ActionPending, CreatedAt: t0, PolicyVersion: "v1",
				},
			})
		}()
	}
	wg.Wait()

	won := 0
	for i, err := range errs {
		switch {
		case err == nil:
			won++
		case !errors.Is(err, store.ErrVersionConflict):
			t.Errorf("writer %d: %v, want nil or ErrVersionConflict", i, err)
		}
	}
	if won != 1 {
		t.Errorf("%d writers won, want exactly 1", won)
	}
	got, _ := s.GetMachine(ctx, m.ID)
	if got.State != fsm.Quarantined || got.StateVersion != m.StateVersion+1 {
		t.Errorf("machine = %s v%d, want QUARANTINED v%d", got.State, got.StateVersion, m.StateVersion+1)
	}
	if tr, _ := s.ListTransitions(ctx, m.ID, 0); len(tr) != 1 {
		t.Errorf("%d transitions recorded, want 1", len(tr))
	}
	// The losers' actions were rolled back with their transitions.
	if acts, _ := s.ListRepairActions(ctx, store.ActionFilter{MachineID: m.ID}); len(acts) != 1 {
		t.Errorf("%d repair actions recorded, want 1", len(acts))
	}
}

// TestConcurrentRegistration: the same new hardware registers from several
// goroutines at once (a node-monitor restart loop, or a retry racing the
// original). It must resolve to one machine.
func TestConcurrentRegistration(t *testing.T) {
	s, _ := open(t)
	defer s.Close()

	const writers = 8
	ids := make([]string, writers)
	errs := make([]error, writers)
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m, err := s.RegisterMachine(ctx, registration("a", "node-1", "uid-1"))
			ids[i], errs[i] = m.ID, err
		}()
	}
	wg.Wait()
	for i := range ids {
		if errs[i] != nil {
			t.Fatalf("writer %d: %v", i, errs[i])
		}
		if ids[i] != ids[0] {
			t.Errorf("writer %d got machine %s, writer 0 got %s", i, ids[i], ids[0])
		}
	}
	all, err := s.ListMachines(ctx, store.MachineFilter{})
	if err != nil || len(all) != 1 {
		t.Fatalf("%d machines, %v; want 1", len(all), err)
	}
	if all[0].State != fsm.Initial || all[0].StateVersion != 1 {
		t.Errorf("machine = %s v%d", all[0].State, all[0].StateVersion)
	}
	if devs, _ := s.ListDevices(ctx, all[0].ID); len(devs) != 8 {
		t.Errorf("%d devices, want 8", len(devs))
	}
	if a, err := s.GetAttachment(ctx, "node-1"); err != nil || a.MachineID != all[0].ID {
		t.Errorf("attachment = %+v, %v", a, err)
	}
}

// TestTimestamps: caller-supplied times come back exactly, to the
// nanosecond and whatever their zone; commit timestamps are Spanner's, agree
// between the returned value and the stored rows, and line up across the
// rows of one commit.
func TestTimestamps(t *testing.T) {
	s, _ := open(t)
	defer s.Close()
	before := time.Now().Add(-time.Minute)

	// A time with nanoseconds, in a zone that is not UTC.
	seen := time.Date(2026, 12, 10, 4, 5, 6, 123456789, time.FixedZone("PST", -8*3600))
	r := registration("a", "node-1", "uid-1")
	r.SeenAt = seen
	m, err := s.RegisterMachine(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := s.GetMachine(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(m, stored) {
		t.Errorf("RegisterMachine returned %+v\nbut the row is     %+v", m, stored)
	}
	if !stored.FirstSeen.Equal(seen) || stored.FirstSeen.Location() != time.UTC {
		t.Errorf("first_seen = %v, want %v in UTC", stored.FirstSeen, seen)
	}
	if !stored.LastHeartbeat.IsZero() {
		t.Errorf("NULL last_heartbeat read as %v", stored.LastHeartbeat)
	}
	if stored.StateSince.Before(before) || !stored.StateSince.Equal(stored.UpdatedAt) {
		t.Errorf("state_since %v and updated_at %v should both be the commit time", stored.StateSince, stored.UpdatedAt)
	}
	a, _ := s.GetAttachment(ctx, "node-1")
	if !a.AttachedAt.Equal(stored.UpdatedAt) {
		t.Errorf("attached_at %v != machine updated_at %v, written in one commit", a.AttachedAt, stored.UpdatedAt)
	}
	devs, _ := s.ListDevices(ctx, m.ID)
	if len(devs) != 8 || !devs[0].FirstSeen.Equal(seen) || !devs[0].LastSeen.Equal(seen) {
		t.Errorf("device times = %v / %v, want %v", devs[0].FirstSeen, devs[0].LastSeen, seen)
	}

	// Transition: the returned machine carries the commit timestamp, which
	// is also the transition's key.
	moved, err := s.Transition(ctx, store.TransitionRequest{
		MachineID: m.ID, ExpectedVersion: m.StateVersion, To: fsm.Healthy, Actor: store.ActorController,
	})
	if err != nil {
		t.Fatal(err)
	}
	stored, _ = s.GetMachine(ctx, m.ID)
	if !reflect.DeepEqual(moved, stored) {
		t.Errorf("Transition returned %+v\nbut the row is %+v", moved, stored)
	}
	tr, _ := s.ListTransitions(ctx, m.ID, 0)
	if len(tr) != 1 || !tr[0].Time.Equal(stored.StateSince) || !stored.StateSince.After(m.StateSince) {
		t.Errorf("transition time %v, state_since %v (was %v)", tr, stored.StateSince, m.StateSince)
	}
	if !stored.FirstSeen.Equal(seen) {
		t.Errorf("transition changed first_seen to %v", stored.FirstSeen)
	}

	// Events: event_time is the caller's and part of the key; ingested_at is
	// one commit timestamp for the whole batch.
	xid := int64(79)
	at := seen.Add(time.Nanosecond)
	evs := []events.Event{
		{MachineID: m.ID, ID: "e-2", Time: at, Source: events.SourceNodeMonitor, Signature: "xid:79", Severity: events.Hard,
			BurstCount: 3, Xid: &xid, DeviceID: "gpu3", Message: "fell off the bus", NodeName: "node-1", DriverVersion: "550.54",
			Attributes: map[string]any{"pid": float64(42), "name": "python"},
			Workloads:  []events.Workload{{Namespace: "ml", Pod: "train-0", Job: "train"}}},
		{MachineID: m.ID, ID: "e-1", Time: at, Source: events.SourceNodeMonitor, Signature: "xid:63", Severity: events.Soft, BurstCount: 1},
	}
	if err := s.AppendEvents(ctx, evs); err != nil {
		t.Fatal(err)
	}
	got, err := s.ListEvents(ctx, store.EventFilter{MachineID: m.ID, Signature: "xid:79"})
	if err != nil || len(got) != 1 {
		t.Fatalf("ListEvents = %+v, %v", got, err)
	}
	want := evs[0]
	want.Time, want.IngestedAt = want.Time.UTC(), got[0].IngestedAt
	if !reflect.DeepEqual(got[0], want) {
		t.Errorf("event read back as %+v\nwant               %+v", got[0], want)
	}
	if got[0].IngestedAt.Before(before) {
		t.Errorf("ingested_at = %v", got[0].IngestedAt)
	}

	// One commit, one ingested_at: the tail orders the batch by event ID and
	// a one-event page resumes inside the commit without loss or repeat.
	page1, cur, err := s.TailEvents(ctx, store.EventCursor{}, 1)
	if err != nil || len(page1) != 1 || page1[0].ID != "e-1" {
		t.Fatalf("tail page 1 = %+v, %v", page1, err)
	}
	page2, cur2, err := s.TailEvents(ctx, cur, 1)
	if err != nil || len(page2) != 1 || page2[0].ID != "e-2" {
		t.Fatalf("tail page 2 = %+v, %v", page2, err)
	}
	if !page1[0].IngestedAt.Equal(page2[0].IngestedAt) {
		t.Errorf("one batch, two ingest times: %v and %v", page1[0].IngestedAt, page2[0].IngestedAt)
	}
	if page3, cur3, _ := s.TailEvents(ctx, cur2, 1); len(page3) != 0 || cur3 != cur2 {
		t.Errorf("tail past the end = %+v", page3)
	}
	// A retried batch keeps its ingest time, so the tail does not replay it.
	if err := s.AppendEvents(ctx, evs); err != nil {
		t.Fatal(err)
	}
	if again, _, _ := s.TailEvents(ctx, cur2, 10); len(again) != 0 {
		t.Errorf("retried batch was delivered again: %+v", again)
	}

	// NULL and set timestamps and numbers on the remaining tables.
	if err := s.Heartbeat(ctx, m.ID, seen); err != nil {
		t.Fatal(err)
	}
	if hb, _ := s.GetMachine(ctx, m.ID); !hb.LastHeartbeat.Equal(seen) {
		t.Errorf("heartbeat = %v, want %v", hb.LastHeartbeat, seen)
	}
	run := store.PreflightRun{MachineID: m.ID, RunID: "run-1", Trigger: store.TriggerNew, SuiteVersion: "v1", StartedAt: seen}
	if err := s.StartPreflightRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	run.Result, run.FinishedAt = store.PreflightPass, seen.Add(time.Minute)
	value, threshold := 0.5, 1.0
	results := []store.PreflightResult{
		{CheckName: "nccl_allreduce", DeviceID: events.NodeLevelDevice, Passed: true, Value: &value, Threshold: &threshold,
			Unit: "GB/s", Details: map[string]any{"ranks": float64(8), "hosts": []any{"a", "b"}}},
		{CheckName: "inventory", DeviceID: events.NodeLevelDevice, Passed: true},
	}
	if err := s.FinishPreflightRun(ctx, run, results); err != nil {
		t.Fatal(err)
	}
	runs, _ := s.ListPreflightRuns(ctx, m.ID, 0)
	if len(runs) != 1 || !runs[0].StartedAt.Equal(seen) || !runs[0].FinishedAt.Equal(run.FinishedAt) {
		t.Errorf("run = %+v", runs)
	}
	res, _ := s.ListPreflightResults(ctx, m.ID, "run-1")
	if len(res) != 2 || res[0].Value != nil || res[0].Details != nil {
		t.Fatalf("results = %+v", res)
	}
	if res[1].Value == nil || *res[1].Value != value || *res[1].Threshold != threshold || !reflect.DeepEqual(res[1].Details, results[0].Details) {
		t.Errorf("result with values = %+v", res[1])
	}

	if err := s.SaveControllerState(ctx, store.ControllerState{ControllerID: "c", Cursor: cur, LastHeartbeat: seen}); err != nil {
		t.Fatal(err)
	}
	cs, err := s.GetControllerState(ctx, "c")
	if err != nil {
		t.Fatal(err)
	}
	if cs.Cursor != cur || !cs.LastHeartbeat.Equal(seen) || !cs.BrakeTrippedAt.IsZero() || cs.UpdatedAt.Before(before) {
		t.Errorf("controller state = %+v, cursor want %+v", cs, cur)
	}
}

// TestInstanceOnTwoNodes pins a place where Spanner is stricter than
// memstore: AttachmentsByInstance is unique, so one CSP instance cannot be
// attached under two node names at once. The registration fails and changes
// nothing.
func TestInstanceOnTwoNodes(t *testing.T) {
	s, _ := open(t)
	defer s.Close()
	a := registration("a", "node-1", "uid-1")
	first, err := s.RegisterMachine(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	b := registration("b", "node-2", "uid-2")
	b.CSPInstanceID = a.CSPInstanceID
	if _, err := s.RegisterMachine(ctx, b); err == nil {
		t.Fatal("registering a second node on the same instance should fail")
	}
	if all, _ := s.ListMachines(ctx, store.MachineFilter{}); len(all) != 1 || all[0].ID != first.ID {
		t.Errorf("failed registration left machines behind: %+v", all)
	}
	if _, err := s.GetAttachment(ctx, "node-2"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("failed registration left an attachment: %v", err)
	}
}
