// Command csp-mock: mock CSP API modelled on GCE reportHostAsFaulty.
//
// The server is in pkg/csp/mock/server. See docs/DESIGN.md, "Mock CSP API".
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/ssk2/node-health/internal/stub"
	"github.com/ssk2/node-health/pkg/csp/mock/server"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(server.Main(ctx, "csp-mock", stub.Version, os.Args[1:], os.Stdout, os.Stderr))
}
