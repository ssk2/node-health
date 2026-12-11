// Command gke-migrate applies the Spanner schema to a real Cloud Spanner
// database from an operator's machine. It is the same EnsureSchema the
// chart's migrate Job runs, with the operator's own credentials: on GKE the
// workloads' service accounts hold spanner.databaseUser, which cannot change
// the schema, and nothing in the cluster should be able to.
//
// Usage:
//
//	SPANNER_ACCESS_TOKEN=$(gcloud auth print-access-token) \
//	  go run ./hack/gke-migrate projects/P/instances/I/databases/D
//
// Without SPANNER_ACCESS_TOKEN it uses application default credentials. It
// is safe to run again: files already recorded in SchemaMigrations are
// skipped.
package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"golang.org/x/oauth2"
	"google.golang.org/api/option"

	"github.com/ssk2/node-health/pkg/config"
	"github.com/ssk2/node-health/pkg/store"
	"github.com/ssk2/node-health/pkg/store/spanstore"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "gke-migrate:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: gke-migrate projects/P/instances/I/databases/D")
	}
	if host := os.Getenv(config.EnvSpannerEmulatorHost); host != "" {
		return fmt.Errorf("%s is set (%s): this is for a real database", config.EnvSpannerEmulatorHost, host)
	}
	db := args[0]
	var opts []option.ClientOption
	if tok := os.Getenv("SPANNER_ACCESS_TOKEN"); tok != "" {
		opts = append(opts, option.WithTokenSource(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: tok})))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if err := spanstore.EnsureSchema(ctx, db, opts...); err != nil {
		return err
	}
	// Prove the store opens on the schema, as the migrate Job does.
	s, err := spanstore.Open(ctx, db, opts...)
	if err != nil {
		return err
	}
	defer s.Close()
	machines, err := s.ListMachines(ctx, store.MachineFilter{})
	if err != nil {
		return err
	}
	fmt.Printf("schema is up to date on %s (%d machines)\n", db, len(machines))
	return nil
}
