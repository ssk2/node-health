// Command node-monitor is the DaemonSet on every GPU node. It registers the
// machine it runs on, runs the accelerator profile's detectors and writes
// their events to the store. It never changes node or machine state.
//
// Usage:
//
//	node-monitor [flags]            run the monitor (the DaemonSet)
//	node-monitor action             run one repair action (pkg/nodeaction)
//	node-monitor fake-inject ...    inject a fault into the fake profile
//
// See docs/DESIGN.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ssk2/node-health/internal/stub"
	"github.com/ssk2/node-health/pkg/config"
	"github.com/ssk2/node-health/pkg/monitor"
	"github.com/ssk2/node-health/pkg/nodeaction"
	"github.com/ssk2/node-health/pkg/nodeaction/reboot"
	"github.com/ssk2/node-health/pkg/profile"
	_ "github.com/ssk2/node-health/pkg/profile/all"
	"github.com/ssk2/node-health/pkg/profile/fake"
	"github.com/ssk2/node-health/pkg/store"
	"github.com/ssk2/node-health/pkg/store/storeopen"
)

const name = "node-monitor"

// deps are the process's surroundings, replaced in tests.
type deps struct {
	getenv         func(string) string
	stdout, stderr io.Writer
	// terminationPath is where a failed action writes its reason.
	terminationPath string
	openStore       func(context.Context) (store.Store, error)
	newKube         func() (monitor.Kube, error)
	// listening is told the address the HTTP server bound, if set.
	listening func(net.Addr)
	// rebootOptions, if set, adjusts the host-reboot options: tests point
	// the paths at a temp directory and replace the reboot itself.
	rebootOptions func(reboot.Options) reboot.Options
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], deps{
		getenv:          os.Getenv,
		stdout:          os.Stdout,
		stderr:          os.Stderr,
		terminationPath: nodeaction.TerminationMessagePath,
		openStore:       storeopen.FromEnv,
		newKube: func() (monitor.Kube, error) {
			k, err := monitor.NewClientKubeFromEnv()
			if err != nil {
				return nil, err
			}
			return k, nil
		},
	}))
}

// run is main without the process: it returns the exit code.
func run(ctx context.Context, args []string, d deps) int {
	if len(args) > 0 {
		switch args[0] {
		case nodeaction.Subcommand:
			return runAction(ctx, d)
		case fake.InjectSubcommand:
			return runInject(args[1:], d)
		case reboot.Subcommand:
			return runReboot(d)
		}
	}
	return serve(ctx, args, d)
}

// serve runs the monitor until ctx is cancelled.
func serve(ctx context.Context, args []string, d deps) int {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(d.stderr)
	addr := fs.String("listen", ":8080", "address for /healthz, /readyz and /metrics")
	dedupe := fs.Duration("dedupe-window", monitor.DefaultDedupeWindow, "merge repeats of one fault on one device within this window into one event")
	write := fs.Duration("write-interval", monitor.DefaultWriteInterval, "time between batched event writes")
	heartbeat := fs.Duration("heartbeat-interval", monitor.DefaultHeartbeatInterval, "time between heartbeats")
	identity := fs.Duration("identity-interval", monitor.DefaultIdentityInterval, "how often to check whether the hardware identity changed")
	version := fs.Bool("version", false, "print version and exit")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(d.stderr, "%s: unknown command %q (want %s or %s)\n", name, fs.Arg(0), nodeaction.Subcommand, fake.InjectSubcommand)
		return 2
	}
	if *version {
		fmt.Fprintln(d.stdout, name, stub.Version)
		return 0
	}

	log := slog.New(slog.NewJSONHandler(d.stderr, nil)).With("component", name)
	fail := func(msg string, err error) int {
		log.Error(msg, "err", err)
		return 1
	}

	profileName, nodeName := d.getenv(config.EnvProfile), d.getenv(config.EnvNodeName)
	if profileName == "" || nodeName == "" {
		return fail("missing environment", fmt.Errorf("%s and %s must both be set", config.EnvProfile, config.EnvNodeName))
	}
	p, err := profile.Get(profileName)
	if err != nil {
		return fail("unknown profile", err)
	}
	st, err := d.openStore(ctx)
	if err != nil {
		return fail("open store", err)
	}
	defer st.Close()
	kube, err := d.newKube()
	if err != nil {
		return fail("connect to Kubernetes", err)
	}
	eng, err := monitor.New(monitor.Options{
		Profile:           p,
		NodeName:          nodeName,
		Store:             st, // used as a store.NodeWriter: no way to change machine state
		Kube:              kube,
		Log:               log,
		DedupeWindow:      *dedupe,
		WriteInterval:     *write,
		HeartbeatInterval: *heartbeat,
		IdentityInterval:  *identity,
	})
	if err != nil {
		return fail("configure", err)
	}

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return fail("listen", err)
	}
	if d.listening != nil {
		d.listening(ln.Addr())
	}
	srv := &http.Server{Handler: eng.Handler(), ReadHeaderTimeout: 5 * time.Second}
	srvErr := make(chan error, 1)
	go func() { srvErr <- srv.Serve(ln) }()
	log.Info("started", "version", stub.Version, "addr", ln.Addr().String(), "profile", profileName, "node", nodeName)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	runErr := make(chan error, 1)
	go func() { runErr <- eng.Run(runCtx) }()

	code := 0
	select {
	case err := <-srvErr:
		code = fail("http server stopped", err)
		cancel()
		err = <-runErr
		if err != nil {
			log.Error("shutdown", "err", err)
		}
	case err := <-runErr:
		if err != nil {
			code = fail("stopped", err)
		}
	}
	shutdown, cancelShutdown := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelShutdown()
	_ = srv.Shutdown(shutdown)
	log.Info("stopped")
	return code
}

// runAction implements `node-monitor action` (pkg/nodeaction): run the
// action named by the environment and exit 0 if Precheck, Execute and Verify
// all pass. Otherwise the reason goes to the termination message, where the
// controller reads it, and the exit code is 1.
func runAction(ctx context.Context, d deps) int {
	req, err := monitor.ActionRequestFromEnv(d.getenv)
	if err == nil {
		err = monitor.RunAction(ctx, req)
	}
	if err != nil {
		fmt.Fprintf(d.stderr, "%s action failed: %v\n", name, err)
		writeTermination(d, err.Error())
		return 1
	}
	fmt.Fprintf(d.stdout, "%s on %s succeeded (action %s, machine %s)\n",
		req.Action, req.Target.NodeName, req.ActionID, req.Target.MachineID)
	return 0
}

// runReboot implements `node-monitor host-reboot`: restart the node from a
// Job on it. See pkg/nodeaction/reboot for the two modes and their guards.
func runReboot(d deps) int {
	node := d.getenv(config.EnvNodeName)
	o := reboot.FromEnv(d.getenv, node)
	if d.rebootOptions != nil {
		o = d.rebootOptions(o)
	}
	var kube monitor.Kube
	connect := func() (monitor.Kube, error) {
		if kube != nil {
			return kube, nil
		}
		var err error
		kube, err = d.newKube()
		return kube, err
	}
	if o.Allow == reboot.AllowHost {
		// A real host is only rebooted while its Node object says the
		// controller is repairing it.
		o.NodeLabels = func() (map[string]string, error) {
			k, err := connect()
			if err != nil {
				return nil, err
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			n, err := k.Node(ctx, node)
			return n.Labels, err
		}
	}
	if old := d.getenv(reboot.EnvWaitNodeUID); old != "" {
		// A recreate: wait for the controller to delete the Node object.
		k, err := connect()
		if err != nil {
			fmt.Fprintf(d.stderr, "%s %s: %v\n", name, reboot.Subcommand, err)
			return 1
		}
		uid := func() (string, bool, error) {
			n, err := k.Node(context.Background(), node)
			if apierrors.IsNotFound(err) {
				return "", false, nil
			}
			return n.UID, err == nil, err
		}
		o.BeforeReboot = reboot.WaitNodeGone(old, uid, 3*time.Minute, 250*time.Millisecond, time.Sleep)
	}
	if err := reboot.Run(o); err != nil {
		fmt.Fprintf(d.stderr, "%s %s: %v\n", name, reboot.Subcommand, err)
		writeTermination(d, err.Error())
		return 1
	}
	fmt.Fprintf(d.stdout, "%s: node %s has restarted\n", reboot.Subcommand, d.getenv(config.EnvNodeName))
	return 0
}

// maxTermination is the most Kubernetes keeps of a termination message.
const maxTermination = 4096

func writeTermination(d deps, reason string) {
	if d.terminationPath == "" {
		return
	}
	if len(reason) > maxTermination {
		reason = reason[:maxTermination]
	}
	if err := os.WriteFile(d.terminationPath, []byte(reason), 0o644); err != nil {
		fmt.Fprintf(d.stderr, "%s: could not write the termination message: %v\n", name, err)
	}
}

// runInject implements `node-monitor fake-inject`: apply one fault to the
// fake profile's files on this node. `nhctl inject` runs it with kubectl
// exec in the node-monitor pod.
func runInject(args []string, d deps) int {
	req, err := fake.ParseInject(args)
	if err != nil {
		fmt.Fprintf(d.stderr, "%s %s: %v\n", name, fake.InjectSubcommand, err)
		return 2
	}
	if err := fake.FromEnv().Apply(req, d.stdout); err != nil {
		fmt.Fprintf(d.stderr, "%s %s: %v\n", name, fake.InjectSubcommand, err)
		return 1
	}
	return 0
}
