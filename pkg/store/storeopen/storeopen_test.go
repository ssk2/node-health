package storeopen

import (
	"context"
	"errors"
	"testing"

	"github.com/ssk2/node-health/pkg/config"
)

func TestFromEnv(t *testing.T) {
	ctx := context.Background()

	t.Setenv(config.EnvStore, Memory)
	s, err := FromEnv(ctx)
	if err != nil || s == nil {
		t.Fatalf("memory: %v", err)
	}
	s.Close()

	t.Setenv(config.EnvStore, "postgres")
	if _, err := FromEnv(ctx); err == nil {
		t.Error("unknown store kind should fail")
	}

	// Spanner is the default and needs a database.
	t.Setenv(config.EnvStore, "")
	t.Setenv(config.EnvSpannerDatabase, "")
	if _, err := FromEnv(ctx); err == nil {
		t.Error("spanner without a database should fail")
	}
	t.Setenv(config.EnvSpannerDatabase, "projects/p/instances/i/databases/d")
	if _, err := FromEnv(ctx); err != nil && !errors.Is(err, ErrSpannerNotBuilt) {
		t.Errorf("spanner: %v", err)
	}
}
