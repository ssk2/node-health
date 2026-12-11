package spanstore

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	instance "cloud.google.com/go/spanner/admin/instance/apiv1"
	"cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"

	"github.com/ssk2/node-health/pkg/config"
	"github.com/ssk2/node-health/pkg/store/schema"
)

// SchemaMigrations records which numbered files of pkg/store/schema a
// database has. EnsureSchema creates it; it is not part of any numbered file
// because it has to exist before the first one is applied.
const (
	tableMigrations = "SchemaMigrations"

	ddlMigrations = `CREATE TABLE SchemaMigrations (
  name       STRING(128) NOT NULL,
  applied_at TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp = true),
) PRIMARY KEY (name)`

	sqlUserTables        = `SELECT table_name FROM information_schema.tables WHERE table_schema = ''`
	sqlAppliedMigrations = `SELECT name FROM SchemaMigrations`
)

// dbName is a parsed projects/P/instances/I/databases/D.
type dbName struct{ project, instance, database string }

func (n dbName) instancePath() string {
	return "projects/" + n.project + "/instances/" + n.instance
}
func (n dbName) String() string { return n.instancePath() + "/databases/" + n.database }

var dbNameRE = regexp.MustCompile(`^projects/([^/]+)/instances/([^/]+)/databases/([^/]+)$`)

func parseDatabase(name string) (dbName, error) {
	m := dbNameRE.FindStringSubmatch(name)
	if m == nil {
		return dbName{}, fmt.Errorf("spanstore: database %q is not projects/P/instances/I/databases/D", name)
	}
	return dbName{m[1], m[2], m[3]}, nil
}

// onEmulator reports whether the client library will talk to an emulator.
func onEmulator() bool { return os.Getenv(config.EnvSpannerEmulatorHost) != "" }

// EnsureSchema brings a database up to the schema in pkg/store/schema. It
// applies, in order, every numbered file the database does not have yet and
// records each in SchemaMigrations, so running it again does nothing.
//
// On the emulator it first creates the instance and the database if they are
// missing. On Cloud Spanner both must already exist: creating them is infra
// turn-up, with choices (instance config, size) that do not belong here.
//
// A file is applied as one UpdateDatabaseDdl call, which is not atomic: if a
// statement fails, the ones before it stay. EnsureSchema then refuses to
// guess and reports a database with tables but no record of the file.
//
// Run it from one place (the controller, or a deploy-time Job), not from
// every pod of a DaemonSet: two concurrent first runs would both try to
// create the tables, and one would fail and need a restart.
func EnsureSchema(ctx context.Context, name string, opts ...option.ClientOption) error {
	db, err := parseDatabase(name)
	if err != nil {
		return err
	}
	migrations, err := schema.Migrations()
	if err != nil {
		return err
	}
	admin, err := database.NewDatabaseAdminClient(ctx, opts...)
	if err != nil {
		return fmt.Errorf("spanstore: database admin client: %w", err)
	}
	defer admin.Close()

	if _, err := admin.GetDatabase(ctx, &databasepb.GetDatabaseRequest{Name: db.String()}); err != nil {
		if spanner.ErrCode(err) != codes.NotFound {
			return fmt.Errorf("spanstore: looking up %s: %w", db, err)
		}
		if !onEmulator() {
			return fmt.Errorf("spanstore: %s does not exist; create the instance and database first: %w", db, err)
		}
		if err := createOnEmulator(ctx, admin, db, opts...); err != nil {
			return err
		}
	}

	client, err := spanner.NewClient(ctx, db.String(), opts...)
	if err != nil {
		return fmt.Errorf("spanstore: open %s: %w", db, err)
	}
	defer client.Close()

	tables, err := stringSet(ctx, client, sqlUserTables)
	if err != nil {
		return fmt.Errorf("spanstore: listing tables of %s: %w", db, err)
	}
	hasRecord := tables[tableMigrations]
	delete(tables, tableMigrations)
	applied := map[string]bool{}
	if hasRecord {
		if applied, err = stringSet(ctx, client, sqlAppliedMigrations); err != nil {
			return fmt.Errorf("spanstore: reading %s: %w", tableMigrations, err)
		}
	}
	if len(applied) == 0 && len(tables) > 0 {
		return fmt.Errorf("spanstore: %s has tables (%s) but no record in %s of how they got there: "+
			"a migration failed part-way or the schema was applied by hand; "+
			"finish it by hand and insert the file names into %s, or start from an empty database",
			db, strings.Join(sortedKeys(tables), ", "), tableMigrations, tableMigrations)
	}
	if !hasRecord {
		if err := applyDDL(ctx, admin, db, []string{ddlMigrations}); err != nil {
			return fmt.Errorf("spanstore: creating %s: %w", tableMigrations, err)
		}
	}

	for _, m := range migrations {
		if applied[m.Name] {
			continue
		}
		if err := applyDDL(ctx, admin, db, m.Statements); err != nil {
			return fmt.Errorf("spanstore: applying %s to %s: %w", m.Name, db, err)
		}
		_, err := client.Apply(ctx, []*spanner.Mutation{
			spanner.InsertOrUpdate(tableMigrations, []string{"name", "applied_at"}, []any{m.Name, spanner.CommitTimestamp}),
		})
		if err != nil {
			return fmt.Errorf("spanstore: recording %s in %s: %w", m.Name, tableMigrations, err)
		}
	}
	return nil
}

// applyDDL runs statements as one schema change and waits for it.
func applyDDL(ctx context.Context, admin *database.DatabaseAdminClient, db dbName, statements []string) error {
	op, err := admin.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{Database: db.String(), Statements: statements})
	if err != nil {
		return err
	}
	return op.Wait(ctx)
}

// createOnEmulator creates the instance and database. Either may already be
// there (another binary starting at the same moment), which is fine.
func createOnEmulator(ctx context.Context, admin *database.DatabaseAdminClient, db dbName, opts ...option.ClientOption) error {
	instances, err := instance.NewInstanceAdminClient(ctx, opts...)
	if err != nil {
		return fmt.Errorf("spanstore: instance admin client: %w", err)
	}
	defer instances.Close()

	iop, err := instances.CreateInstance(ctx, &instancepb.CreateInstanceRequest{
		Parent:     "projects/" + db.project,
		InstanceId: db.instance,
		Instance: &instancepb.Instance{
			Config:      "projects/" + db.project + "/instanceConfigs/emulator-config",
			DisplayName: db.instance,
			NodeCount:   1,
		},
	})
	if err == nil {
		_, err = iop.Wait(ctx)
	}
	if err != nil && spanner.ErrCode(err) != codes.AlreadyExists {
		return fmt.Errorf("spanstore: creating emulator instance %s: %w", db.instancePath(), err)
	}

	dop, err := admin.CreateDatabase(ctx, &databasepb.CreateDatabaseRequest{
		Parent:          db.instancePath(),
		CreateStatement: "CREATE DATABASE `" + db.database + "`",
	})
	if err == nil {
		_, err = dop.Wait(ctx)
	}
	if err != nil && spanner.ErrCode(err) != codes.AlreadyExists {
		return fmt.Errorf("spanstore: creating emulator database %s: %w", db, err)
	}
	return nil
}

// stringSet runs a query that returns one STRING column.
func stringSet(ctx context.Context, client *spanner.Client, sql string) (map[string]bool, error) {
	out := map[string]bool{}
	err := client.Single().Query(ctx, spanner.NewStatement(sql)).Do(func(row *spanner.Row) error {
		var s string
		if err := row.Columns(&s); err != nil {
			return err
		}
		out[s] = true
		return nil
	})
	return out, err
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
