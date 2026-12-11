package spanstore

import (
	"context"
	"errors"
	"time"

	"cloud.google.com/go/spanner"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/store"
)

// HealthEvents: what the detectors saw.

const tableEvents = "HealthEvents"

var eventCols = []string{
	"machine_id", "event_time", "event_id", "source", "signature", "severity", "device_id", "xid", "burst_count",
	"message", "attributes", "node_name", "workloads", "driver_version", "ingested_at",
}

var (
	// By machine: a scan of that machine's rows, which the primary key
	// already holds in event_time DESC order.
	sqlListEventsByMachine = `SELECT ` + columns(eventCols, "") + `
		FROM HealthEvents WHERE machine_id = @machine`

	// Across machines: EventsBySignature is (signature, event_time DESC).
	sqlListEventsBySignature = `SELECT ` + columns(eventCols, "") + `
		FROM HealthEvents@{FORCE_INDEX=EventsBySignature} WHERE TRUE`

	// Ingest order is (ingested_at, machine_id, event_id). Every event of one
	// AppendEvents call has the same ingested_at (the commit timestamp), so
	// the cursor compares all three: a page may end in the middle of a
	// commit, and the next one carries on from there.
	//
	// A strong read sees every commit up to its own timestamp, and a later
	// commit gets a later timestamp, so nothing can appear behind a cursor
	// that has already been returned.
	//
	// The leading "ingested_at >= @at" is implied by the rest; it is there so
	// the scan starts at the cursor's position in the index.
	sqlTailEvents = `SELECT ` + columns(eventCols, "") + `
		FROM HealthEvents@{FORCE_INDEX=EventsByIngest}
		WHERE ingested_at >= @at
		  AND (ingested_at > @at
		    OR machine_id > @machine
		    OR (machine_id = @machine AND event_id > @event))
		ORDER BY ingested_at, machine_id, event_id`
)

func scanEvent(row *spanner.Row) (events.Event, error) {
	var (
		e                           events.Event
		source, signature, severity string
		device, message, node, drv  spanner.NullString
		xid                         spanner.NullInt64
		attributes, workloads       spanner.NullJSON
	)
	err := row.Columns(&e.MachineID, &e.Time, &e.ID, &source, &signature, &severity, &device, &xid, &e.BurstCount,
		&message, &attributes, &node, &workloads, &drv, &e.IngestedAt)
	if err != nil {
		return events.Event{}, err
	}
	e.Time, e.IngestedAt = e.Time.UTC(), e.IngestedAt.UTC()
	e.Source, e.Signature, e.Severity = events.Source(source), events.Signature(signature), events.Severity(severity)
	e.DeviceID, e.Message, e.NodeName, e.DriverVersion = device.StringVal, message.StringVal, node.StringVal, drv.StringVal
	e.Xid = intOf(xid)
	if err := jsonInto(attributes, &e.Attributes); err != nil {
		return events.Event{}, err
	}
	if err := jsonInto(workloads, &e.Workloads); err != nil {
		return events.Event{}, err
	}
	return e, nil
}

// eventIdent is an event's primary key as a comparable value.
type eventIdent struct {
	machine string
	at      int64 // UnixNano
	id      string
}

func identOf(machineID string, at time.Time, id string) eventIdent {
	return eventIdent{machineID, at.UnixNano(), id}
}

// --- Reader ---

func (s *Store) ListEvents(ctx context.Context, f store.EventFilter) ([]events.Event, error) {
	if f.MachineID == "" && f.Signature == "" {
		return nil, errors.New("spanstore: ListEvents needs a machine ID or a signature")
	}
	sql := sqlListEventsBySignature
	params := map[string]any{}
	if f.MachineID != "" {
		sql = sqlListEventsByMachine
		params["machine"] = f.MachineID
	}
	if f.Signature != "" {
		sql += " AND signature = @signature"
		params["signature"] = string(f.Signature)
	}
	if !f.Since.IsZero() {
		sql += " AND event_time >= @since"
		params["since"] = f.Since
	}
	sql += " ORDER BY event_time DESC, machine_id, event_id" + limitClause(f.Limit, params)
	return query(ctx, s.client.Single(), sql, params, scanEvent)
}

func (s *Store) TailEvents(ctx context.Context, after store.EventCursor, max int) ([]events.Event, store.EventCursor, error) {
	params := map[string]any{"at": after.IngestedAt, "machine": after.MachineID, "event": after.EventID}
	sql := sqlTailEvents + limitClause(max, params)
	evs, err := query(ctx, s.client.Single(), sql, params, scanEvent)
	if err != nil {
		return nil, after, err
	}
	next := after
	if n := len(evs); n > 0 {
		next = store.EventCursor{IngestedAt: evs[n-1].IngestedAt, MachineID: evs[n-1].MachineID, EventID: evs[n-1].ID}
	}
	return evs, next, nil
}

// --- NodeWriter ---

// AppendEvents implements store.NodeWriter. The batch is one commit: all of
// it is stored or none. Events already stored are left exactly as they are
// (same ingested_at), so a retried batch is not delivered to the controller
// a second time.
func (s *Store) AppendEvents(ctx context.Context, evs []events.Event) error {
	if len(evs) == 0 {
		return nil
	}
	var machines []string
	var keys []spanner.KeySet
	for _, e := range evs {
		if err := e.Validate(); err != nil {
			return err
		}
		machines = append(machines, e.MachineID)
		keys = append(keys, spanner.Key{e.MachineID, e.Time, e.ID})
	}
	_, err := s.client.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		if err := machinesExist(ctx, txn, machines...); err != nil {
			return err
		}
		stored := map[eventIdent]bool{}
		err := txn.Read(ctx, tableEvents, spanner.KeySets(keys...), []string{"machine_id", "event_time", "event_id"}).Do(func(row *spanner.Row) error {
			var machine, id string
			var at time.Time
			if err := row.Columns(&machine, &at, &id); err != nil {
				return err
			}
			stored[identOf(machine, at, id)] = true
			return nil
		})
		if err != nil {
			return err
		}
		var muts []*spanner.Mutation
		for _, e := range evs {
			ident := identOf(e.MachineID, e.Time, e.ID)
			if stored[ident] {
				continue // a retried batch, or a repeat within this one
			}
			stored[ident] = true
			muts = append(muts, spanner.Insert(tableEvents, eventCols, []any{
				e.MachineID, e.Time, e.ID, string(e.Source), string(e.Signature), string(e.Severity),
				nullString(e.DeviceID), nullInt(e.Xid), e.BurstCount, nullString(e.Message),
				nullJSON(e.Attributes, len(e.Attributes) == 0), nullString(e.NodeName),
				nullJSON(e.Workloads, len(e.Workloads) == 0), nullString(e.DriverVersion), spanner.CommitTimestamp,
			}))
		}
		return txn.BufferWrite(muts)
	})
	return wrap(err, "appending events")
}
