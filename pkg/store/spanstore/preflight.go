package spanstore

import (
	"context"
	"errors"
	"fmt"

	"cloud.google.com/go/spanner"

	"github.com/ssk2/node-health/pkg/store"
)

// PreflightRuns and PreflightResults.

const (
	tableRuns    = "PreflightRuns"
	tableResults = "PreflightResults"
)

var (
	runCols    = []string{"machine_id", "run_id", "trigger", "suite_version", "started_at", "finished_at", "result"}
	resultCols = []string{
		"machine_id", "run_id", "check_name", "device_id", "passed", "value", "threshold", "unit", "details",
	}
)

var (
	sqlListRuns = `SELECT ` + columns(runCols, "") + `
		FROM PreflightRuns WHERE machine_id = @machine ORDER BY started_at DESC, run_id`

	sqlListResults = `SELECT ` + columns(resultCols, "") + `
		FROM PreflightResults WHERE machine_id = @machine AND run_id = @run ORDER BY check_name, device_id`
)

func scanRun(row *spanner.Row) (store.PreflightRun, error) {
	var (
		r        store.PreflightRun
		trigger  string
		finished spanner.NullTime
		result   spanner.NullString
	)
	if err := row.Columns(&r.MachineID, &r.RunID, &trigger, &r.SuiteVersion, &r.StartedAt, &finished, &result); err != nil {
		return store.PreflightRun{}, err
	}
	r.Trigger, r.Result = store.PreflightTrigger(trigger), store.PreflightOutcome(result.StringVal)
	r.StartedAt, r.FinishedAt = r.StartedAt.UTC(), timeOf(finished)
	return r, nil
}

func scanResult(row *spanner.Row) (store.PreflightResult, error) {
	var (
		r                store.PreflightResult
		value, threshold spanner.NullFloat64
		unit             spanner.NullString
		details          spanner.NullJSON
	)
	err := row.Columns(&r.MachineID, &r.RunID, &r.CheckName, &r.DeviceID, &r.Passed, &value, &threshold, &unit, &details)
	if err != nil {
		return store.PreflightResult{}, err
	}
	r.Value, r.Threshold, r.Unit = floatOf(value), floatOf(threshold), unit.StringVal
	if err := jsonInto(details, &r.Details); err != nil {
		return store.PreflightResult{}, err
	}
	return r, nil
}

// --- Reader ---

func (s *Store) ListPreflightRuns(ctx context.Context, machineID string, max int) ([]store.PreflightRun, error) {
	params := map[string]any{"machine": machineID}
	sql := sqlListRuns + limitClause(max, params)
	return query(ctx, s.client.Single(), sql, params, scanRun)
}

func (s *Store) ListPreflightResults(ctx context.Context, machineID, runID string) ([]store.PreflightResult, error) {
	return query(ctx, s.client.Single(), sqlListResults, map[string]any{"machine": machineID, "run": runID}, scanResult)
}

// --- NodeWriter ---

func (s *Store) StartPreflightRun(ctx context.Context, run store.PreflightRun) error {
	if run.RunID == "" {
		return errors.New("spanstore: preflight run needs a run ID")
	}
	_, err := s.client.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		if err := machinesExist(ctx, txn, run.MachineID); err != nil {
			return err
		}
		// Insert: starting the same run twice fails. A run starts with no
		// result and no finish time, whatever the caller passed.
		return txn.BufferWrite([]*spanner.Mutation{
			spanner.Insert(tableRuns, runCols, []any{
				run.MachineID, run.RunID, string(run.Trigger), run.SuiteVersion, run.StartedAt,
				spanner.NullTime{}, spanner.NullString{},
			}),
		})
	})
	return wrap(err, fmt.Sprintf("preflight run %q", run.RunID))
}

func (s *Store) FinishPreflightRun(ctx context.Context, run store.PreflightRun, results []store.PreflightResult) error {
	_, err := s.client.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		key := spanner.Key{run.MachineID, run.RunID}
		if _, err := txn.ReadRow(ctx, tableRuns, key, []string{"run_id"}); err != nil {
			return wrap(err, fmt.Sprintf("preflight run %q", run.RunID))
		}
		if run.Result == "" || run.FinishedAt.IsZero() {
			return errors.New("spanstore: finishing a preflight run needs a result and a finish time")
		}
		muts := []*spanner.Mutation{
			spanner.Update(tableRuns, []string{"machine_id", "run_id", "finished_at", "result"},
				[]any{run.MachineID, run.RunID, run.FinishedAt, string(run.Result)}),
			// Finishing again replaces the earlier results.
			spanner.Delete(tableResults, key.AsPrefix()),
		}
		for _, r := range results {
			muts = append(muts, spanner.InsertOrUpdate(tableResults, resultCols, []any{
				run.MachineID, run.RunID, r.CheckName, r.DeviceID, r.Passed, nullFloat(r.Value), nullFloat(r.Threshold),
				nullString(r.Unit), nullJSON(r.Details, len(r.Details) == 0),
			}))
		}
		return txn.BufferWrite(muts)
	})
	return wrap(err, fmt.Sprintf("preflight run %q", run.RunID))
}
