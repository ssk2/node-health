package runner

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/ssk2/node-health/pkg/config"
	"github.com/ssk2/node-health/pkg/preflight"
	"github.com/ssk2/node-health/pkg/preflight/component"
	"github.com/ssk2/node-health/pkg/profile"
	"github.com/ssk2/node-health/pkg/store"
)

// Exit codes of node-preflight. PASS and FAIL both exit 0: the run finished
// and its result is in the store. Anything else means the controller should
// retry with a new run.
const (
	ExitOK = 0
	// ExitError: the run ended in ERROR, or could not be recorded.
	ExitError = 1
	// ExitUsage: bad flags or environment. A retry will not help.
	ExitUsage = 2
)

// Env is what node-preflight reads from its environment.
type Env struct {
	Profile   string
	NodeName  string
	MachineID string
	RunID     string
	Trigger   store.PreflightTrigger
}

// ParseEnv reads the preflight Job's environment (pkg/preflight) through
// getenv. It names every missing variable at once, and rejects a trigger
// that is not a store.PreflightTrigger.
func ParseEnv(getenv func(string) string) (Env, error) {
	e := Env{
		Profile:   getenv(config.EnvProfile),
		NodeName:  getenv(config.EnvNodeName),
		MachineID: getenv(preflight.EnvMachineID),
		RunID:     getenv(preflight.EnvRunID),
		Trigger:   store.PreflightTrigger(getenv(preflight.EnvTrigger)),
	}
	var missing []string
	for _, v := range []struct{ name, value string }{
		{config.EnvProfile, e.Profile},
		{config.EnvNodeName, e.NodeName},
		{preflight.EnvMachineID, e.MachineID},
		{preflight.EnvRunID, e.RunID},
		{preflight.EnvTrigger, string(e.Trigger)},
	} {
		if v.value == "" {
			missing = append(missing, v.name)
		}
	}
	if len(missing) > 0 {
		return e, fmt.Errorf("required environment not set: %s", strings.Join(missing, ", "))
	}
	if !ValidTrigger(e.Trigger) {
		return e, fmt.Errorf("%s is %q; want %s, %s, %s or %s", preflight.EnvTrigger, e.Trigger,
			store.TriggerNew, store.TriggerPostRepair, store.TriggerPeriodic, store.TriggerManual)
	}
	return e, nil
}

// ExitCode maps the result of Run onto the process exit code.
func ExitCode(outcome store.PreflightOutcome, err error) int {
	if err != nil {
		return ExitError
	}
	switch outcome {
	case store.PreflightPass, store.PreflightFail:
		return ExitOK
	}
	return ExitError
}

// Options are the parts of the process Main does not own.
type Options struct {
	// Name and Version are printed by --version and logged.
	Name, Version string
	Args          []string
	Getenv        func(string) string
	// OpenStore opens the store; storeopen.FromEnv in the binary. Main
	// closes it.
	OpenStore func(context.Context) (store.Store, error)
	// Component runs the component preflight binary; nil runs the real
	// one. Tests set it.
	Component component.Runner
	// Stdout gets the --version line; Stderr gets usage and the JSON log.
	Stdout, Stderr io.Writer
}

// Main is the body of cmd/node-preflight: read the environment, look up the
// profile, open the store, run the suite and return the exit code. The
// profile must already be registered (the binary imports pkg/profile/all).
func Main(ctx context.Context, o Options) int {
	fs := flag.NewFlagSet(o.Name, flag.ContinueOnError)
	fs.SetOutput(o.Stderr)
	showVersion := fs.Bool("version", false, "print version and exit")
	timeout := fs.Duration("check-timeout", DefaultCheckTimeout, "time limit for each check")
	fs.Usage = func() {
		fmt.Fprintf(o.Stderr, "%s runs the preflight suite of the node's accelerator profile and records the result.\n\n"+
			"It is configured by the environment of the preflight Job: %s, %s, %s, %s, %s\nand the store variables (%s, %s).\n\nFlags:\n",
			o.Name, config.EnvProfile, config.EnvNodeName, preflight.EnvMachineID, preflight.EnvRunID, preflight.EnvTrigger,
			config.EnvStore, config.EnvSpannerDatabase)
		fs.PrintDefaults()
	}
	if err := fs.Parse(o.Args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if *showVersion {
		fmt.Fprintln(o.Stdout, o.Name, o.Version)
		return ExitOK
	}
	log := slog.New(slog.NewJSONHandler(o.Stderr, nil)).With("component", o.Name)
	if fs.NArg() > 0 {
		log.Error("unexpected arguments", "args", fs.Args())
		return ExitUsage
	}
	if *timeout <= 0 {
		log.Error("--check-timeout must be positive", "value", timeout.String())
		return ExitUsage
	}

	env, err := ParseEnv(o.Getenv)
	if err != nil {
		log.Error("bad environment", "err", err)
		return ExitUsage
	}
	p, err := profile.Get(env.Profile)
	if err != nil {
		log.Error("unknown profile", "err", err)
		return ExitUsage
	}
	switch suite := o.Getenv(preflight.EnvSuite); suite {
	case "", preflight.SuiteFast:
	case preflight.SuiteExtended:
		if p, err = extend(p, o); err != nil {
			log.Error("bad environment", "err", err)
			return ExitUsage
		}
	default:
		log.Error("bad environment", "err", fmt.Sprintf("%s is %q; want %s or %s",
			preflight.EnvSuite, suite, preflight.SuiteFast, preflight.SuiteExtended))
		return ExitUsage
	}
	s, err := o.OpenStore(ctx)
	if err != nil {
		log.Error("open store failed", "err", err)
		return ExitError
	}
	defer s.Close()

	log.Info("starting", "version", o.Version, "profile", env.Profile)
	rep, err := Run(ctx, Config{
		MachineID:    env.MachineID,
		RunID:        env.RunID,
		Trigger:      env.Trigger,
		NodeName:     env.NodeName,
		CheckTimeout: *timeout,
		Now:          time.Now,
		Logger:       log,
	}, s, p)
	if err != nil {
		log.Error("preflight could not be recorded", "err", err)
	}
	code := ExitCode(rep.Outcome, err)
	log.Info("exiting", "result", rep.Outcome, "code", code)
	return code
}

// extended is a profile whose preflight is its own suite followed by the
// component stressors.
type extended struct {
	profile.Profile
	suite profile.PreflightSuite
}

func (e extended) Preflight() profile.PreflightSuite { return e.suite }

// extend adds the component suite to p. A profile that can plant component
// faults (the fake one) has them passed to the stressors.
func extend(p profile.Profile, o Options) (profile.Profile, error) {
	cfg, names, err := component.FromEnv(o.Getenv)
	if err != nil {
		return nil, err
	}
	cfg.Runner = o.Component
	if src, ok := p.(component.FaultSource); ok {
		if cfg.InjectFaults, err = src.ComponentFaults(); err != nil {
			return nil, fmt.Errorf("reading injected component faults: %w", err)
		}
	}
	return extended{Profile: p, suite: component.Extend(p.Preflight(), cfg, names...)}, nil
}
