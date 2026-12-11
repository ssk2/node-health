// Command nhctl: operator and demo CLI (inject faults, user quarantine, inspect machines).
//
// Stub until delivery step 3. See docs/DESIGN.md.
package main

import (
	"os"

	"github.com/ssk2/node-health/internal/stub"
	_ "github.com/ssk2/node-health/pkg/profile/all"
)

func main() {
	os.Exit(stub.OneShot("nhctl", "operator and demo CLI: inject faults, user quarantine, inspect machines", os.Args[1:], os.Stdout))
}
