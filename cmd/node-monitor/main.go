// Command node-monitor: DaemonSet that watches kmsg, DCGM/NVML, journald and sysfs and writes events to Spanner. It never changes node state.
//
// Stub until delivery step 3. See docs/DESIGN.md.
package main

import (
	"os"

	"github.com/ssk2/node-health/internal/stub"
	_ "github.com/ssk2/node-health/pkg/profile/all"
)

func main() {
	os.Exit(stub.Service("node-monitor", ":8080", os.Args[1:]))
}
