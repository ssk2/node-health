// Command nhctl is the operator and demo CLI: it injects faults into the
// k3d test bed and shows machines and their history from the store.
//
// See docs/DESIGN.md and docs/PLAN.md ("Test bed").
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"github.com/ssk2/node-health/internal/stub"
	_ "github.com/ssk2/node-health/pkg/profile/all"
	"github.com/ssk2/node-health/pkg/store"
	"github.com/ssk2/node-health/pkg/store/storeopen"
)

const name = "nhctl"

const usage = `nhctl: operator and demo CLI for node-health

Usage:
  nhctl machines [--state S] [--profile P]   list machines
  nhctl machine <id-or-node> [--events N]    one machine and its history
  nhctl inject <node> xid <n> --gpu <i>      log an Xid on a fake GPU
  nhctl inject <node> sdc --gpu <i>          plant silent data corruption (--unset removes it)
  nhctl inject <node> missing --gpu <i>      take a GPU out of the inventory (--unset restores it)
  nhctl inject <node> clear                  remove every injected fault
  nhctl inject <node> new-identity           simulate a host replacement
  nhctl inject <node> status                 show the node's fake identity and faults
  nhctl --version

machines and machine read the store named by NODE_HEALTH_STORE and
SPANNER_DATABASE (and SPANNER_EMULATOR_HOST for the emulator).

inject works on the fake profile only. It runs "node-monitor fake-inject" in
the node-monitor pod on the node with kubectl exec; --context, --namespace,
--selector, --container and --kubectl say where and how.
`

// runner runs an external command. Tests replace it; nothing in the tests
// runs kubectl.
type runner func(ctx context.Context, argv []string, stdout, stderr io.Writer) error

// deps are the process's surroundings, replaced in tests.
type deps struct {
	stdout, stderr io.Writer
	openStore      func(context.Context) (store.Store, error)
	run            runner
	now            func() time.Time
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], deps{
		stdout:    os.Stdout,
		stderr:    os.Stderr,
		openStore: storeopen.FromEnv,
		run:       execRunner,
		now:       time.Now,
	}))
}

func execRunner(ctx context.Context, argv []string, stdout, stderr io.Writer) error {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	return cmd.Run()
}

// errUsage marks an error in how the command was typed: exit code 2.
var errUsage = errors.New("usage")

func usagef(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errUsage, fmt.Sprintf(format, args...))
}

// run is main without the process: it returns the exit code.
func run(ctx context.Context, args []string, d deps) int {
	if len(args) == 0 {
		fmt.Fprint(d.stderr, usage)
		return 2
	}
	var err error
	switch args[0] {
	case "--version", "-version", "version":
		fmt.Fprintln(d.stdout, name, stub.Version)
	case "--help", "-h", "-help", "help":
		fmt.Fprint(d.stdout, usage)
	case "inject":
		err = cmdInject(ctx, args[1:], d)
	case "machines":
		err = cmdMachines(ctx, args[1:], d)
	case "machine":
		err = cmdMachine(ctx, args[1:], d)
	default:
		err = usagef("unknown command %q", args[0])
	}
	switch {
	case err == nil:
		return 0
	case errors.Is(err, flag.ErrHelp):
		fmt.Fprint(d.stdout, usage)
		return 0
	case errors.Is(err, errUsage):
		fmt.Fprintf(d.stderr, "%s: %v\n\n%s", name, err, usage)
		return 2
	}
	fmt.Fprintf(d.stderr, "%s: %v\n", name, err)
	return 1
}

// parseInterspersed parses flags that may come before, between or after the
// positional arguments, and returns the positionals. The flag package stops
// at the first positional by itself.
func parseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	fs.SetOutput(io.Discard)
	var pos []string
	for len(args) > 0 {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil, err
			}
			return nil, usagef("%v", err)
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
	return pos, nil
}
