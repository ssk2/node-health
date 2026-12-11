// Command node-preflight: correctness checks run on every node entering UNTESTED.
//
// Stub until delivery step 3. See docs/DESIGN.md.
package main

import (
	"os"

	"github.com/ssk2/node-health/internal/stub"
	_ "github.com/ssk2/node-health/pkg/profile/all"
)

func main() {
	os.Exit(stub.OneShot("node-preflight", "correctness checks run on every node entering UNTESTED", os.Args[1:], os.Stdout))
}
