// Command csp-mock: mock CSP API modelled on GCE reportHostAsFaulty.
//
// Stub until delivery step 3. See docs/DESIGN.md.
package main

import (
	"os"

	"github.com/ssk2/node-health/internal/stub"
	_ "github.com/ssk2/node-health/pkg/profile/all"
)

func main() {
	os.Exit(stub.Service("csp-mock", ":8080", os.Args[1:]))
}
