package server

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"time"
)

// shutdownGrace is how long in-flight requests get after a stop signal.
const shutdownGrace = 5 * time.Second

// Main is the body of cmd/csp-mock. It parses args, serves until ctx is
// cancelled (SIGTERM in the binary) and returns the process exit code. The
// version line goes to stdout and logs to stderr.
func Main(ctx context.Context, name, version string, args []string, stdout, stderr io.Writer) int {
	def := DefaultConfig()
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	addr := fs.String("listen", ":8080", "address to serve on")
	showVersion := fs.Bool("version", false, "print version and exit")
	ack := fs.Duration("ack-delay", seconds(def.AckDelaySeconds), "starting time a case spends in OPEN, and again in ACKNOWLEDGED")
	repair := fs.Duration("repair-delay", seconds(def.RepairDelaySeconds), "starting time a case spends in IN_REPAIR")
	errorRate := fs.Float64("error-rate", def.ErrorRate, "starting share (0 to 1) of GCE-shaped calls that fail with a 503")
	seed := fs.Uint64("seed", 0, "seed for outcome and error draws; 0 picks a random one")
	debug := fs.Bool("debug", false, "log at debug level (includes health probes)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *showVersion {
		fmt.Fprintln(stdout, name, version)
		return 0
	}

	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewJSONHandler(stderr, &slog.HandlerOptions{Level: level})).With("component", name)

	cfg := def
	cfg.AckDelaySeconds = ack.Seconds()
	cfg.RepairDelaySeconds = repair.Seconds()
	cfg.ErrorRate = *errorRate
	opts := []Option{WithConfig(cfg), WithLogger(log)}
	if *seed != 0 {
		opts = append(opts, WithSeed(*seed))
	}
	s, err := New(opts...)
	if err != nil {
		log.Error("invalid flags", "err", err)
		return 2
	}

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Error("listen failed", "addr", *addr, "err", err)
		return 1
	}
	log.Info("started", "version", version, "addr", ln.Addr().String(),
		"ackDelaySeconds", cfg.AckDelaySeconds, "repairDelaySeconds", cfg.RepairDelaySeconds,
		"outcomeWeights", cfg.OutcomeWeights, "errorRate", cfg.ErrorRate)
	if err := Serve(ctx, ln, s.Handler()); err != nil {
		log.Error("server stopped", "err", err)
		return 1
	}
	log.Info("stopped")
	return 0
}

// Serve serves h on ln until ctx is cancelled, then shuts down gracefully:
// it stops accepting, lets in-flight requests finish (up to a few seconds)
// and returns nil. It returns an error if the server fails by itself.
func Serve(ctx context.Context, ln net.Listener, h http.Handler) error {
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	if err := srv.Shutdown(shutdown); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	return nil
}
