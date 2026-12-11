// Package storeopen builds the store a binary should use from its
// environment, so every main wires storage the same way.
package storeopen

import (
	"context"
	"fmt"

	"github.com/ssk2/node-health/pkg/config"
	"github.com/ssk2/node-health/pkg/store"
	"github.com/ssk2/node-health/pkg/store/memstore"
	"github.com/ssk2/node-health/pkg/store/spanstore"
)

// Store kinds for config.EnvStore.
const (
	Spanner = "spanner"
	Memory  = "memory"
)

// FromEnv returns the store selected by NODE_HEALTH_STORE. The caller closes
// it.
//
// "memory" is a memstore private to the process: useful to run one binary by
// hand, useless across binaries. "spanner" (the default) connects to
// SPANNER_DATABASE, or to the emulator when SPANNER_EMULATOR_HOST is set.
//
// With NODE_HEALTH_STORE_MIGRATE=true the Spanner schema is brought up to
// date first (and on the emulator the instance and database are created).
// Set it on one component, not on every pod: see spanstore.EnsureSchema.
func FromEnv(ctx context.Context) (store.Store, error) {
	switch kind := config.String(config.EnvStore, Spanner); kind {
	case Memory:
		return memstore.New(), nil
	case Spanner:
		db := config.String(config.EnvSpannerDatabase, "")
		if db == "" {
			return nil, fmt.Errorf("storeopen: %s is not set", config.EnvSpannerDatabase)
		}
		if config.Bool(config.EnvStoreMigrate, false) {
			if err := ensureSchema(ctx, db); err != nil {
				return nil, err
			}
		}
		return openSpanner(ctx, db)
	default:
		return nil, fmt.Errorf("storeopen: unknown %s %q (want %q or %q)", config.EnvStore, kind, Spanner, Memory)
	}
}

// openSpanner and ensureSchema are variables so tests can stand in for
// Spanner.
var (
	openSpanner = func(ctx context.Context, database string) (store.Store, error) {
		s, err := spanstore.Open(ctx, database)
		if err != nil {
			return nil, err // not a non-nil interface holding a nil *Store
		}
		return s, nil
	}
	ensureSchema = func(ctx context.Context, database string) error {
		return spanstore.EnsureSchema(ctx, database)
	}
)
