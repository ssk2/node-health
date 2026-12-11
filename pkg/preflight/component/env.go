package component

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Environment of the preflight Job that sizes the component suite. All are
// optional; unset leaves the binary's default.
const (
	// EnvChecks is a comma-separated list of stressors, or "host", "gpu" or
	// "all". The default is the host stressors.
	EnvChecks       = "NODE_HEALTH_COMPONENT_CHECKS"
	EnvTimeBudget   = "NODE_HEALTH_COMPONENT_TIME_BUDGET"   // per stressor, a Go duration
	EnvMemoryBytes  = "NODE_HEALTH_COMPONENT_MEMORY_BYTES"  // bytes of memory to pattern-test
	EnvStorageBytes = "NODE_HEALTH_COMPONENT_STORAGE_BYTES" // bytes of scratch file
	EnvScratchDir   = "NODE_HEALTH_COMPONENT_SCRATCH_DIR"   // directory on the disk to test
)

// Env lists the variables above, for whatever forwards them to the Job.
func Env() []string {
	return []string{EnvChecks, EnvTimeBudget, EnvMemoryBytes, EnvStorageBytes, EnvScratchDir, EnvBinary}
}

// FaultSource is implemented by a profile that can plant faults in the
// component suite: the fake profile, for tests and the demo. Each fault is
// an --inject-fault spec, "<check>:<device>[:<kind>]".
type FaultSource interface {
	ComponentFaults() ([]string, error)
}

// FromEnv reads the suite's configuration and the stressors to run.
func FromEnv(getenv func(string) string) (Config, []string, error) {
	var c Config
	c.Binary = getenv(EnvBinary)
	c.ScratchDir = getenv(EnvScratchDir)
	if v := getenv(EnvTimeBudget); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return c, nil, fmt.Errorf("component: %s is %q; want a positive duration", EnvTimeBudget, v)
		}
		c.TimeBudget = d
	}
	for _, f := range []struct {
		name string
		dst  *uint64
	}{{EnvMemoryBytes, &c.MemoryBytes}, {EnvStorageBytes, &c.StorageBytes}} {
		v := getenv(f.name)
		if v == "" {
			continue
		}
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil || n == 0 {
			return c, nil, fmt.Errorf("component: %s is %q; want a positive number of bytes", f.name, v)
		}
		*f.dst = n
	}
	var names []string
	for _, n := range strings.Split(getenv(EnvChecks), ",") {
		switch n = strings.TrimSpace(n); n {
		case "", "host":
			names = append(names, HostChecks()...)
		case "gpu":
			names = append(names, GPUChecks()...)
		case "all":
			names = append(append(names, HostChecks()...), GPUChecks()...)
		default:
			names = append(names, n)
		}
	}
	seen := map[string]bool{}
	out := names[:0]
	for _, n := range names {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return c, out, nil
}
