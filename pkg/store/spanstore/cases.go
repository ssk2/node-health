package spanstore

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"cloud.google.com/go/spanner"

	"github.com/ssk2/node-health/pkg/csp"
	"github.com/ssk2/node-health/pkg/store"
)

// CspCases and ControllerState.

const (
	tableCases       = "CspCases"
	tableControllers = "ControllerState"
)

var (
	caseCols = []string{
		"case_id", "machine_id", "csp", "csp_case_ref", "fault_reason", "status", "opened_at", "updated_at",
		"resolved_at", "resolution", "evidence_uri",
	}
	controllerCols = []string{
		"controller_id", "cursor_ingested_at", "cursor_machine_id", "cursor_event_id", "leader", "last_heartbeat",
		"brake_tripped_at", "brake_reason", "updated_at",
	}
)

var sqlListCases = `SELECT ` + columns(caseCols, "") + ` FROM CspCases`

func scanCase(row *spanner.Row) (store.CspCase, error) {
	var (
		c                         store.CspCase
		reason, status            string
		ref, resolution, evidence spanner.NullString
		resolved                  spanner.NullTime
	)
	err := row.Columns(&c.CaseID, &c.MachineID, &c.CSP, &ref, &reason, &status, &c.OpenedAt, &c.UpdatedAt,
		&resolved, &resolution, &evidence)
	if err != nil {
		return store.CspCase{}, err
	}
	c.CSPCaseRef, c.Resolution, c.EvidenceURI = ref.StringVal, resolution.StringVal, evidence.StringVal
	c.FaultReason, c.Status = csp.FaultBehavior(reason), store.CaseStatus(status)
	c.OpenedAt, c.UpdatedAt, c.ResolvedAt = c.OpenedAt.UTC(), c.UpdatedAt.UTC(), timeOf(resolved)
	return c, nil
}

func scanController(row *spanner.Row) (store.ControllerState, error) {
	var (
		c                                       store.ControllerState
		cursorAt, brakeAt                       spanner.NullTime
		cursorMachine, cursorEvent, leader, why spanner.NullString
	)
	err := row.Columns(&c.ControllerID, &cursorAt, &cursorMachine, &cursorEvent, &leader, &c.LastHeartbeat,
		&brakeAt, &why, &c.UpdatedAt)
	if err != nil {
		return store.ControllerState{}, err
	}
	c.Cursor = store.EventCursor{IngestedAt: timeOf(cursorAt), MachineID: cursorMachine.StringVal, EventID: cursorEvent.StringVal}
	c.Leader, c.BrakeReason = leader.StringVal, why.StringVal
	c.LastHeartbeat, c.BrakeTrippedAt, c.UpdatedAt = c.LastHeartbeat.UTC(), timeOf(brakeAt), c.UpdatedAt.UTC()
	return c, nil
}

// --- Reader ---

func (s *Store) GetCspCase(ctx context.Context, caseID string) (store.CspCase, error) {
	row, err := s.client.Single().ReadRow(ctx, tableCases, spanner.Key{caseID}, caseCols)
	if err != nil {
		return store.CspCase{}, wrap(err, fmt.Sprintf("csp case %q", caseID))
	}
	return scanCase(row)
}

func (s *Store) ListCspCases(ctx context.Context, f store.CaseFilter) ([]store.CspCase, error) {
	var where []string
	params := map[string]any{}
	if f.MachineID != "" {
		where = append(where, "machine_id = @machine")
		params["machine"] = f.MachineID
	}
	if len(f.Statuses) > 0 {
		where = append(where, "status IN UNNEST(@statuses)")
		params["statuses"] = strs(f.Statuses)
	}
	sql := sqlListCases
	if len(where) > 0 {
		sql += " WHERE " + strings.Join(where, " AND ")
	}
	return query(ctx, s.client.Single(), sql+" ORDER BY opened_at DESC, case_id", params, scanCase)
}

func (s *Store) GetControllerState(ctx context.Context, controllerID string) (store.ControllerState, error) {
	row, err := s.client.Single().ReadRow(ctx, tableControllers, spanner.Key{controllerID}, controllerCols)
	if err != nil {
		return store.ControllerState{}, wrap(err, fmt.Sprintf("controller state %q", controllerID))
	}
	return scanController(row)
}

// --- ControllerWriter ---

func (s *Store) UpsertCspCase(ctx context.Context, c store.CspCase) error {
	if c.CaseID == "" {
		return errors.New("spanstore: csp case needs a case ID")
	}
	_, err := s.client.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		// CspCases is not interleaved in Machines, so nothing but this check
		// stops a case for a machine that does not exist.
		if err := machinesExist(ctx, txn, c.MachineID); err != nil {
			return err
		}
		return txn.BufferWrite([]*spanner.Mutation{
			spanner.InsertOrUpdate(tableCases, caseCols, []any{
				c.CaseID, c.MachineID, c.CSP, nullString(c.CSPCaseRef), string(c.FaultReason), string(c.Status),
				c.OpenedAt, c.UpdatedAt, nullTime(c.ResolvedAt), nullString(c.Resolution), nullString(c.EvidenceURI),
			}),
		})
	})
	return wrap(err, fmt.Sprintf("csp case %q", c.CaseID))
}

func (s *Store) SaveControllerState(ctx context.Context, c store.ControllerState) error {
	if c.ControllerID == "" {
		return errors.New("spanstore: controller state needs a controller ID")
	}
	// The whole row is written, so a cleared brake or cursor becomes NULL.
	_, err := s.client.Apply(ctx, []*spanner.Mutation{
		spanner.InsertOrUpdate(tableControllers, controllerCols, []any{
			c.ControllerID, nullTime(c.Cursor.IngestedAt), nullString(c.Cursor.MachineID), nullString(c.Cursor.EventID),
			nullString(c.Leader), c.LastHeartbeat, nullTime(c.BrakeTrippedAt), nullString(c.BrakeReason),
			spanner.CommitTimestamp,
		}),
	})
	return wrap(err, fmt.Sprintf("controller state %q", c.ControllerID))
}
