// Package storeopen builds the store a binary should use from its
// environment, so every main wires storage the same way.
package storeopen

import (
	"context"
	"errors"
	"fmt"

	"github.com/ssk2/node-health/pkg/config"
	"github.com/ssk2/node-health/pkg/store"
	"github.com/ssk2/node-health/pkg/store/memstore"
)

// Store kinds for config.EnvStore.
const (
	Spanner = "spanner"
	Memory  = "memory"
)

// ErrSpannerNotBuilt is returned for the Spanner store until it lands.
var ErrSpannerNotBuilt = errors.New("storeopen: the Spanner store is not built yet; set NODE_HEALTH_STORE=memory")

// FromEnv returns the store selected by NODE_HEALTH_STORE. The caller closes
// it.
//
// "memory" is a memstore private to the process: useful to run one binary by
// hand, useless across binaries. "spanner" (the default) connects to
// SPANNER_DATABASE, or to the emulator when SPANNER_EMULATOR_HOST is set.
func FromEnv(ctx context.Context) (store.Store, error) {
	switch kind := config.String(config.EnvStore, Spanner); kind {
	case Memory:
		return memstore.New(), nil
	case Spanner:
		db := config.String(config.EnvSpannerDatabase, "")
		if db == "" {
			return nil, fmt.Errorf("storeopen: %s is not set", config.EnvSpannerDatabase)
		}
		return openSpanner(ctx, db)
	default:
		return nil, fmt.Errorf("storeopen: unknown %s %q (want %q or %q)", config.EnvStore, kind, Spanner, Memory)
	}
}

// openSpanner is replaced by the Spanner store's constructor when it lands.
var openSpanner = func(ctx context.Context, database string) (store.Store, error) {
	return nil, ErrSpannerNotBuilt
}
