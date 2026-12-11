// Package stub is the shared body of the cmd/ mains until each component is
// built in delivery step 3. Long-running components serve health endpoints
// and block, so the Helm chart can deploy them; one-shot ones say what they
// will do and exit.
package stub

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ssk2/node-health/pkg/profile"
)

// Version is set at build time with -ldflags "-X .../internal/stub.Version=...".
var Version = "dev"

// Handler serves /healthz and /readyz, and a plain-text banner on /.
func Handler(name string) http.Handler {
	mux := http.NewServeMux()
	ok := func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") }
	mux.HandleFunc("GET /healthz", ok)
	mux.HandleFunc("GET /readyz", ok)
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, "%s %s: not implemented yet\n", name, Version)
	})
	return mux
}

// Service is the main of a long-running component. It returns the process
// exit code.
func Service(name, defaultAddr string, args []string) int {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	addr := fs.String("listen", defaultAddr, "address for health endpoints")
	version := fs.Bool("version", false, "print version and exit")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *version {
		fmt.Println(name, Version)
		return 0
	}

	log := slog.New(slog.NewJSONHandler(os.Stderr, nil)).With("component", name)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Error("listen failed", "addr", *addr, "err", err)
		return 1
	}
	srv := &http.Server{Handler: Handler(name), ReadHeaderTimeout: 5 * time.Second}
	log.Info("stub started; component is not implemented yet",
		"version", Version, "addr", ln.Addr().String(), "profiles", profile.Names())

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
	_ = srv.Shutdown(shutdown)
	log.Info("stopped")
	return 0
}

// OneShot is the main of a component that runs to completion (the preflight
// Job, the CLI). It prints what the component will do and returns the exit
// code.
func OneShot(name, summary string, args []string, out io.Writer) int {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(out)
	version := fs.Bool("version", false, "print version and exit")
	fs.Usage = func() {
		fmt.Fprintf(out, "%s: %s\n\nNot implemented yet.\n\nFlags:\n", name, summary)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *version {
		fmt.Fprintln(out, name, Version)
		return 0
	}
	fmt.Fprintf(out, "%s %s: not implemented yet (%s)\n", name, Version, summary)
	return 0
}
