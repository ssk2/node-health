package spanstore

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"cloud.google.com/go/spanner"
	"google.golang.org/grpc/codes"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/policy"
	"github.com/ssk2/node-health/pkg/store"
)

// StateTransitions and RepairActions: what the controller did to a machine.

const (
	tableTransitions = "StateTransitions"
	tableActions     = "RepairActions"
)

var (
	transitionCols = []string{
		"machine_id", "transition_time", "from_state", "to_state", "rule_name", "policy_version",
		"trigger_event_id", "actor", "reason",
	}
	actionCols = []string{
		"machine_id", "action_id", "signature", "rule_name", "rung", "action", "status", "created_at",
		"finished_at", "soak_passed_at", "evidence_uri", "error", "policy_version",
	}
	// actionProgressCols is what UpdateRepairAction may write. What the
	// attempt was (signature, rule, rung, action) is immutable.
	actionProgressCols = []string{
		"machine_id", "action_id", "status", "finished_at", "soak_passed_at", "evidence_uri", "error",
	}
)

var (
	// The key is (machine_id, transition_time DESC), so this is a prefix scan.
	sqlListTransitions = `SELECT ` + columns(transitionCols, "") + `
		FROM StateTransitions WHERE machine_id = @machine ORDER BY transition_time DESC`

	sqlListActions = `SELECT ` + columns(actionCols, "") + ` FROM RepairActions WHERE machine_id = @machine`
)

func scanTransition(row *spanner.Row) (store.Transition, error) {
	var (
		t                                 store.Transition
		from, to                          string
		rule, version, trigger, reasoning spanner.NullString
	)
	if err := row.Columns(&t.MachineID, &t.Time, &from, &to, &rule, &version, &trigger, &t.Actor, &reasoning); err != nil {
		return store.Transition{}, err
	}
	t.Time, t.From, t.To = t.Time.UTC(), fsm.State(from), fsm.State(to)
	t.RuleName, t.PolicyVersion, t.TriggerEventID, t.Reason = rule.StringVal, version.StringVal, trigger.StringVal, reasoning.StringVal
	return t, nil
}

func scanAction(row *spanner.Row) (store.RepairAction, error) {
	var (
		a                         store.RepairAction
		signature, action, status string
		finished, soak            spanner.NullTime
		evidence, errText         spanner.NullString
	)
	err := row.Columns(&a.MachineID, &a.ActionID, &signature, &a.RuleName, &a.Rung, &action, &status, &a.CreatedAt,
		&finished, &soak, &evidence, &errText, &a.PolicyVersion)
	if err != nil {
		return store.RepairAction{}, err
	}
	a.Signature, a.Action, a.Status = events.Signature(signature), policy.Action(action), store.ActionStatus(status)
	a.CreatedAt, a.FinishedAt, a.SoakPassedAt = a.CreatedAt.UTC(), timeOf(finished), timeOf(soak)
	a.EvidenceURI, a.Error = evidence.StringVal, errText.StringVal
	return a, nil
}

// --- Reader ---

func (s *Store) ListTransitions(ctx context.Context, machineID string, max int) ([]store.Transition, error) {
	params := map[string]any{"machine": machineID}
	sql := sqlListTransitions + limitClause(max, params)
	return query(ctx, s.client.Single(), sql, params, scanTransition)
}

func (s *Store) ListRepairActions(ctx context.Context, f store.ActionFilter) ([]store.RepairAction, error) {
	if f.MachineID == "" {
		return nil, errors.New("spanstore: ListRepairActions needs a machine ID")
	}
	where := []string{""}
	params := map[string]any{"machine": f.MachineID}
	if f.Signature != "" {
		where = append(where, "signature = @signature")
		params["signature"] = string(f.Signature)
	}
	if f.Action != "" {
		where = append(where, "action = @action")
		params["action"] = string(f.Action)
	}
	if !f.Since.IsZero() {
		where = append(where, "created_at >= @since")
		params["since"] = f.Since
	}
	if len(f.Statuses) > 0 {
		where = append(where, "status IN UNNEST(@statuses)")
		params["statuses"] = strs(f.Statuses)
	}
	sql := sqlListActions + strings.Join(where, " AND ") + " ORDER BY created_at DESC, action_id"
	return query(ctx, s.client.Single(), sql, params, scanAction)
}

// --- ControllerWriter ---

// Transition implements store.ControllerWriter. The row read, the version
// and edge check, and the writes are one read-write transaction: of two
// writers that read the same state_version, Spanner commits one and reruns
// the other, which then reads the new version and gets ErrVersionConflict.
func (s *Store) Transition(ctx context.Context, req store.TransitionRequest) (store.Machine, error) {
	if req.Action != nil && req.Action.ActionID == "" {
		return store.Machine{}, errors.New("spanstore: repair action needs an action ID")
	}
	var m store.Machine
	commit, err := s.client.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		var err error
		if m, err = readMachine(ctx, txn, req.MachineID); err != nil {
			return err
		}
		if err := req.Validate(m); err != nil {
			return err
		}
		muts := []*spanner.Mutation{
			spanner.Update(tableMachines,
				[]string{"machine_id", "state", "state_version", "state_since", "updated_at"},
				[]any{m.ID, string(req.To), m.StateVersion + 1, spanner.CommitTimestamp, spanner.CommitTimestamp}),
			spanner.Insert(tableTransitions, transitionCols, []any{
				m.ID, spanner.CommitTimestamp, string(m.State), string(req.To), nullString(req.RuleName),
				nullString(req.PolicyVersion), nullString(req.TriggerEventID), req.Actor, nullString(req.Reason),
			}),
		}
		if a := req.Action; a != nil {
			// Insert, not InsertOrUpdate: reusing an action ID fails the commit.
			muts = append(muts, insertAction(*a))
		}
		return txn.BufferWrite(muts)
	})
	if err != nil {
		if errors.Is(err, fsm.ErrIllegalTransition) {
			return store.Machine{}, err
		}
		return store.Machine{}, wrap(err, fmt.Sprintf("transition of machine %q", req.MachineID))
	}
	m.State = req.To
	m.StateVersion++
	m.StateSince, m.UpdatedAt = commit.UTC(), commit.UTC()
	return m, nil
}

func insertAction(a store.RepairAction) *spanner.Mutation {
	return spanner.Insert(tableActions, actionCols, []any{
		a.MachineID, a.ActionID, string(a.Signature), a.RuleName, a.Rung, string(a.Action), string(a.Status),
		a.CreatedAt, nullTime(a.FinishedAt), nullTime(a.SoakPassedAt), nullString(a.EvidenceURI),
		nullString(a.Error), a.PolicyVersion,
	})
}

func (s *Store) InsertRepairAction(ctx context.Context, a store.RepairAction) error {
	if a.ActionID == "" {
		return errors.New("spanstore: repair action needs an action ID")
	}
	_, err := s.client.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		if _, err := readMachine(ctx, txn, a.MachineID); err != nil {
			return err
		}
		_, err := txn.ReadRow(ctx, tableActions, spanner.Key{a.MachineID, a.ActionID}, []string{"action_id"})
		if err == nil {
			return nil // already recorded
		}
		if spanner.ErrCode(err) != codes.NotFound {
			return err
		}
		return txn.BufferWrite([]*spanner.Mutation{insertAction(a)})
	})
	if errors.Is(err, store.ErrNotFound) {
		return err
	}
	return wrap(err, fmt.Sprintf("repair action %q", a.ActionID))
}

func (s *Store) UpdateRepairAction(ctx context.Context, a store.RepairAction) error {
	_, err := s.client.Apply(ctx, []*spanner.Mutation{
		spanner.Update(tableActions, actionProgressCols, []any{
			a.MachineID, a.ActionID, string(a.Status), nullTime(a.FinishedAt), nullTime(a.SoakPassedAt),
			nullString(a.EvidenceURI), nullString(a.Error),
		}),
	})
	return wrap(err, fmt.Sprintf("repair action %q", a.ActionID))
}
