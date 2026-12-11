// Command node-preflight: correctness checks run on every node entering UNTESTED.
//
// It runs in the Job the controller creates for a node (pkg/preflight). The
// runner is in pkg/preflight/runner. See docs/DESIGN.md, "Preflight and
// scheduling".
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/ssk2/node-health/internal/stub"
	"github.com/ssk2/node-health/pkg/preflight/runner"
	_ "github.com/ssk2/node-health/pkg/profile/all"
	"github.com/ssk2/node-health/pkg/store/storeopen"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := runner.Main(ctx, runner.Options{
		Name:      "node-preflight",
		Version:   stub.Version,
		Args:      os.Args[1:],
		Getenv:    os.Getenv,
		OpenStore: storeopen.FromEnv,
		Stdout:    os.Stdout,
		Stderr:    os.Stderr,
	})
	stop()
	os.Exit(code)
}
