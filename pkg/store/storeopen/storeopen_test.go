package storeopen

import (
	"context"
	"errors"
	"os"
	"reflect"
	"testing"

	"github.com/ssk2/node-health/pkg/config"
	"github.com/ssk2/node-health/pkg/store"
	"github.com/ssk2/node-health/pkg/store/memstore"
)

// fakeSpanner replaces the two Spanner entry points and records the calls,
// so FromEnv can be tested with no emulator.
func fakeSpanner(t *testing.T, migrateErr error) *[]string {
	t.Helper()
	var calls []string
	oldOpen, oldEnsure := openSpanner, ensureSchema
	t.Cleanup(func() { openSpanner, ensureSchema = oldOpen, oldEnsure })
	openSpanner = func(_ context.Context, db string) (store.Store, error) {
		calls = append(calls, "open "+db)
		return memstore.New(), nil
	}
	ensureSchema = func(_ context.Context, db string) error {
		calls = append(calls, "migrate "+db)
		return migrateErr
	}
	return &calls
}

func TestFromEnv(t *testing.T) {
	ctx := context.Background()
	const db = "projects/p/instances/i/databases/d"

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
	calls := fakeSpanner(t, nil)
	t.Setenv(config.EnvStore, "")
	t.Setenv(config.EnvSpannerDatabase, "")
	t.Setenv(config.EnvStoreMigrate, "")
	if _, err := FromEnv(ctx); err == nil {
		t.Error("spanner without a database should fail")
	}
	if len(*calls) != 0 {
		t.Errorf("calls with no database: %v", *calls)
	}

	// Without the migrate flag the schema is not touched.
	t.Setenv(config.EnvSpannerDatabase, db)
	if s, err := FromEnv(ctx); err != nil || s == nil {
		t.Fatalf("spanner: %v", err)
	}
	if want := []string{"open " + db}; !reflect.DeepEqual(*calls, want) {
		t.Errorf("calls = %v, want %v", *calls, want)
	}

	// With it, the schema is ensured before the store is opened.
	*calls = nil
	t.Setenv(config.EnvStoreMigrate, "true")
	if _, err := FromEnv(ctx); err != nil {
		t.Fatalf("spanner with migrate: %v", err)
	}
	if want := []string{"migrate " + db, "open " + db}; !reflect.DeepEqual(*calls, want) {
		t.Errorf("calls = %v, want %v", *calls, want)
	}
}

func TestFromEnvMigrationFailure(t *testing.T) {
	boom := errors.New("boom")
	calls := fakeSpanner(t, boom)
	t.Setenv(config.EnvStore, Spanner)
	t.Setenv(config.EnvSpannerDatabase, "projects/p/instances/i/databases/d")
	t.Setenv(config.EnvStoreMigrate, "1")
	s, err := FromEnv(context.Background())
	if !errors.Is(err, boom) || s != nil {
		t.Errorf("FromEnv = %v, %v; want the migration error and no store", s, err)
	}
	if len(*calls) != 1 {
		t.Errorf("store opened after a failed migration: %v", *calls)
	}
}

// TestFromEnvEmulator is the real path end to end: a binary started against
// an empty emulator with the migrate flag gets a working store.
func TestFromEnvEmulator(t *testing.T) {
	if os.Getenv(config.EnvSpannerEmulatorHost) == "" {
		t.Skipf("%s is not set; skipping Spanner emulator test", config.EnvSpannerEmulatorHost)
	}
	t.Setenv(config.EnvStore, Spanner)
	t.Setenv(config.EnvSpannerDatabase, "projects/node-health-test/instances/test/databases/storeopen")
	t.Setenv(config.EnvStoreMigrate, "true")
	for i := 0; i < 2; i++ { // the second start finds the schema in place
		s, err := FromEnv(context.Background())
		if err != nil {
			t.Fatalf("start %d: %v", i+1, err)
		}
		if _, err := s.ListMachines(context.Background(), store.MachineFilter{}); err != nil {
			t.Errorf("start %d: ListMachines: %v", i+1, err)
		}
		s.Close()
	}
}
