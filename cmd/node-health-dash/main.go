// Command node-health-dash: the read-only dashboard over the node-health
// store. See docs/DESIGN.md ("Dashboard") and pkg/dash.
//
// To run it alone against a seeded in-memory fleet:
//
//	NODE_HEALTH_STORE=memory NODE_HEALTH_DASH_SEED=true node-health-dash --listen 127.0.0.1:18080
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ssk2/node-health/internal/stub"
	"github.com/ssk2/node-health/pkg/config"
	"github.com/ssk2/node-health/pkg/dash"
	"github.com/ssk2/node-health/pkg/store"
	"github.com/ssk2/node-health/pkg/store/storeopen"
)

const name = "node-health-dash"

// Dashboard-only environment.
const (
	// envSeed, with NODE_HEALTH_STORE=memory, fills the store with a small
	// demo fleet: "true", or "brake" for the same fleet with the fleet brake
	// tripped.
	envSeed = "NODE_HEALTH_DASH_SEED"
)

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	addr := fs.String("listen", ":8080", "address to serve the dashboard on")
	version := fs.Bool("version", false, "print version and exit")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *version {
		fmt.Println(name, stub.Version)
		return 0
	}

	log := slog.New(slog.NewJSONHandler(os.Stderr, nil)).With("component", name)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	controllerID := config.String(config.EnvControllerID, config.DefaultControllerID)
	st, seeded, err := openStore(ctx, controllerID)
	if err != nil {
		log.Error("open store failed", "err", err)
		return 1
	}
	defer st.Close()
	if seeded {
		log.Warn("serving a seeded in-memory demo fleet, not real data")
		go dash.KeepAlive(ctx, st, controllerID, 5*time.Second)
	}

	// The handler gets the read side only: the dashboard never writes.
	var reader store.Reader = st
	handler, err := dash.New(reader, dash.Options{ControllerID: controllerID, Version: stub.Version, Logger: log})
	if err != nil {
		log.Error("build handler failed", "err", err)
		return 1
	}

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Error("listen failed", "addr", *addr, "err", err)
		return 1
	}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	log.Info("started", "version", stub.Version, "addr", ln.Addr().String(), "controller_id", controllerID)

	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		log.Error("server stopped", "err", err)
		return 1
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdown); err != nil {
		log.Error("shutdown failed", "err", err)
		return 1
	}
	log.Info("stopped")
	return 0
}

// openStore returns the store from the environment, or a seeded memstore
// when the store is "memory" and envSeed asks for one. The seeded store is
// built by pkg/dash with its own clock, so its history lies in the past.
func openStore(ctx context.Context, controllerID string) (st store.Store, seeded bool, err error) {
	seed := os.Getenv(envSeed)
	wantSeed := seed == "brake" || config.Bool(envSeed, false)
	if wantSeed && config.String(config.EnvStore, storeopen.Spanner) == storeopen.Memory {
		mem, _, err := dash.NewSeededStore(ctx, time.Now(), dash.SeedOptions{ControllerID: controllerID, Brake: seed == "brake"})
		if err != nil {
			return nil, false, err
		}
		return mem, true, nil
	}
	st, err = storeopen.FromEnv(ctx)
	return st, false, err
}
