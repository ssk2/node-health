// Package spanstore is the Cloud Spanner store.Store (GoogleSQL dialect). It
// runs on the schema in pkg/store/schema and must behave as
// pkg/store/memstore does: both pass the conformance suite in
// pkg/store/storetest, this one against the Spanner emulator.
//
// Layout: one file per group of tables, each starting with that table's
// column list and SQL. Reads are strong, single-use reads. Every write that
// depends on what it read runs in one read-write transaction, which is what
// the single-writer and compare-and-set rules in store.go rest on.
//
// Timestamps the schema marks allow_commit_timestamp are written as the
// commit timestamp, so they are Spanner's clock, never the caller's.
package spanstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"cloud.google.com/go/spanner"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"

	"github.com/ssk2/node-health/pkg/store"
)

// Store is a store.Store on one Spanner database. It is safe for concurrent
// use.
type Store struct {
	client *spanner.Client
}

var _ store.Store = (*Store)(nil)

// Open connects to a database named projects/P/instances/I/databases/D and
// checks it answers. The client library uses the emulator by itself when
// SPANNER_EMULATOR_HOST is set. Open does not create or migrate anything:
// see EnsureSchema.
func Open(ctx context.Context, database string, opts ...option.ClientOption) (*Store, error) {
	if _, err := parseDatabase(database); err != nil {
		return nil, err
	}
	client, err := spanner.NewClient(ctx, database, opts...)
	if err != nil {
		return nil, fmt.Errorf("spanstore: open %s: %w", database, err)
	}
	// Fail now, not on the first write, if the database is missing or
	// unreachable.
	err = client.Single().Query(ctx, spanner.NewStatement("SELECT 1")).Do(func(*spanner.Row) error { return nil })
	if err != nil {
		client.Close()
		return nil, fmt.Errorf("spanstore: open %s: %w", database, err)
	}
	return &Store{client: client}, nil
}

// Close implements store.Store.
func (s *Store) Close() error {
	s.client.Close()
	return nil
}

// --- errors ---

func notFound(what, id string) error {
	return fmt.Errorf("spanstore: %s %q: %w", what, id, store.ErrNotFound)
}

// wrap turns a Spanner error into the store's: NotFound becomes
// store.ErrNotFound. Errors this package made itself pass through, so the
// sentinels a transaction body returns (ErrVersionConflict, ErrNotAttached,
// fsm.ErrIllegalTransition) reach the caller.
func wrap(err error, what string) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrVersionConflict), errors.Is(err, store.ErrNotAttached):
		return err
	case spanner.ErrCode(err) == codes.NotFound:
		return fmt.Errorf("spanstore: %s: %v: %w", what, err, store.ErrNotFound)
	case spanner.ErrCode(err) == codes.AlreadyExists:
		return fmt.Errorf("spanstore: %s already exists: %w", what, err)
	}
	return err
}

// --- reading ---

// querier is the read side shared by single-use reads and read-write
// transactions.
type querier interface {
	Query(ctx context.Context, stmt spanner.Statement) *spanner.RowIterator
	ReadRow(ctx context.Context, table string, key spanner.Key, columns []string) (*spanner.Row, error)
	Read(ctx context.Context, table string, keys spanner.KeySet, columns []string) *spanner.RowIterator
}

// collect runs an iterator to the end, scanning each row.
func collect[T any](iter *spanner.RowIterator, scan func(*spanner.Row) (T, error)) ([]T, error) {
	var out []T
	err := iter.Do(func(row *spanner.Row) error {
		v, err := scan(row)
		if err != nil {
			return err
		}
		out = append(out, v)
		return nil
	})
	return out, err
}

func query[T any](ctx context.Context, q querier, sql string, params map[string]any, scan func(*spanner.Row) (T, error)) ([]T, error) {
	return collect(q.Query(ctx, spanner.Statement{SQL: sql, Params: params}), scan)
}

// columns joins a column list for a SELECT, optionally qualified by a table
// alias.
func columns(cols []string, alias string) string {
	if alias == "" {
		return strings.Join(cols, ", ")
	}
	return alias + "." + strings.Join(cols, ", "+alias+".")
}

// limitClause returns " LIMIT @limit" and sets the parameter when max is
// positive. Zero means no limit, as in memstore.
func limitClause(max int, params map[string]any) string {
	if max <= 0 {
		return ""
	}
	params["limit"] = int64(max)
	return " LIMIT @limit"
}

// strs converts a slice of string-like values for an IN UNNEST(@p) parameter.
func strs[T ~string](xs []T) []string {
	out := make([]string, len(xs))
	for i, x := range xs {
		out[i] = string(x)
	}
	return out
}

// --- NULL mapping: zero Go values are NULL columns ---

func nullString(s string) spanner.NullString {
	return spanner.NullString{StringVal: s, Valid: s != ""}
}

func nullTime(t time.Time) spanner.NullTime {
	return spanner.NullTime{Time: t, Valid: !t.IsZero()}
}

func nullInt(p *int64) spanner.NullInt64 {
	if p == nil {
		return spanner.NullInt64{}
	}
	return spanner.NullInt64{Int64: *p, Valid: true}
}

func nullFloat(p *float64) spanner.NullFloat64 {
	if p == nil {
		return spanner.NullFloat64{}
	}
	return spanner.NullFloat64{Float64: *p, Valid: true}
}

// nullJSON stores v as a JSON column, or NULL when it is empty (a nil or
// empty map or slice).
func nullJSON(v any, empty bool) spanner.NullJSON {
	if empty {
		return spanner.NullJSON{}
	}
	return spanner.NullJSON{Value: v, Valid: true}
}

// timeOf returns a nullable timestamp as a Go time: zero for NULL, UTC
// otherwise.
func timeOf(t spanner.NullTime) time.Time {
	if !t.Valid {
		return time.Time{}
	}
	return t.Time.UTC()
}

func intOf(n spanner.NullInt64) *int64 {
	if !n.Valid {
		return nil
	}
	return &n.Int64
}

func floatOf(f spanner.NullFloat64) *float64 {
	if !f.Valid {
		return nil
	}
	return &f.Float64
}

// jsonInto decodes a JSON column into out, leaving it alone for NULL. The
// client hands back generic values, so it goes through encoding/json to get
// the caller's type.
func jsonInto(j spanner.NullJSON, out any) error {
	if !j.Valid {
		return nil
	}
	b, err := json.Marshal(j.Value)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}
