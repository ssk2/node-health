// Command node-health-controller: state machine, escalation ladder, fleet brake, repair actions and CSP client. The only writer of machine state, taints and labels.
//
// Stub until delivery step 3. See docs/DESIGN.md.
package main

import (
	"os"

	"github.com/ssk2/node-health/internal/stub"
	_ "github.com/ssk2/node-health/pkg/profile/all"
)

func main() {
	os.Exit(stub.Service("node-health-controller", ":8080", os.Args[1:]))
}
