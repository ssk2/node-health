// Package profile defines the accelerator plugin contract. Everything that
// knows about a specific accelerator (Xids, NVLink, DCGM) lives behind these
// interfaces in pkg/profile/<vendor>; the FSM, store, CSP client and
// dashboard never import a vendor package.
//
// A profile bundles the detectors, the preflight suite, the action set and
// the default policy for one machine type, and is registered by name. Import
// pkg/profile/all to link every built-in profile into a binary.
package profile

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/policy"
)

// NodeLabel is the node pool label that names a node's profile. node-monitor
// checks it against what the hardware reports at startup.
const NodeLabel = fsm.Domain + "/profile"

// ErrNotImplemented is returned by stubs until the real code lands.
var ErrNotImplemented = errors.New("profile: not implemented")

// Profile is one machine type, e.g. nvidia-h100-sxm-8.
type Profile interface {
	// Name is the registry key and the value of NodeLabel.
	Name() string
	// Manifest is the golden inventory the preflight inventory check and
	// node-monitor's startup check compare against.
	Manifest() Manifest
	// Detectors turn raw node signals into typed events.
	Detectors() []Detector
	// Preflight is the suite run on every entry to UNTESTED.
	Preflight() PreflightSuite
	// Actions are the profile's own repair steps, on top of the core
	// actions in pkg/policy.
	Actions() []Action
	// DefaultPolicy is the built-in rule set. A ConfigMap can replace it.
	DefaultPolicy() (*policy.Policy, error)
}

// Manifest is the expected hardware of a machine type.
type Manifest struct {
	GPUCount int
	GPUModel string
	NICCount int
}

// Emit hands an event from a detector to node-monitor, which adds the
// machine ID and event ID, dedupes bursts and writes to the store.
type Emit func(events.Event)

// Detector watches one signal source (kmsg, DCGM, sysfs, ...).
type Detector interface {
	Name() string
	// Run watches until ctx is cancelled, calling emit for each event. It
	// returns nil on cancellation and an error if the source is lost.
	Run(ctx context.Context, emit Emit) error
}

// PreflightSuite is a versioned list of checks.
type PreflightSuite interface {
	// Version is stored on PreflightRuns.suite_version.
	Version() string
	Checks() []Check
}

// CheckResult is the outcome of one check on one device. It maps onto a
// PreflightResults row.
type CheckResult struct {
	// DeviceID is the device checked, or events.NodeLevelDevice.
	DeviceID  string
	Passed    bool
	Value     *float64
	Threshold *float64
	Unit      string
	Details   map[string]any
	// Failure is the name used in the preflight:<failure> event signature
	// when Passed is false, e.g. matmul_checksum_mismatch.
	Failure string
}

// Check is one preflight check.
type Check interface {
	// Name is stored on PreflightResults.check_name.
	Name() string
	// Run returns one result per device checked. An error means the check
	// could not run, which is an ERROR result for the suite, not a FAIL.
	Run(ctx context.Context) ([]CheckResult, error)
}

// Target is what an action acts on.
type Target struct {
	MachineID string
	NodeName  string
	// DeviceID narrows the action to one device where that makes sense.
	DeviceID string
	// DryRun records what would be done without doing it. Always set on GKE.
	DryRun bool
}

// Action is a repair step with a precondition and a verification.
type Action interface {
	Name() policy.Action
	// Precheck returns an error if the action cannot run now.
	Precheck(ctx context.Context, t Target) error
	// Execute runs the step. It must be safe to repeat after a controller
	// restart.
	Execute(ctx context.Context, t Target) error
	// Verify checks the step worked, e.g. row remap pending cleared.
	Verify(ctx context.Context, t Target) error
}

// ActionNames returns the names of a profile's actions.
func ActionNames(p Profile) []policy.Action {
	var out []policy.Action
	for _, a := range p.Actions() {
		out = append(out, a.Name())
	}
	return out
}

// Validate checks a profile's default policy against its action set.
func Validate(p Profile) error {
	pol, err := p.DefaultPolicy()
	if err != nil {
		return fmt.Errorf("profile %s: %w", p.Name(), err)
	}
	if pol.Profile != p.Name() {
		return fmt.Errorf("profile %s: default policy is for %q", p.Name(), pol.Profile)
	}
	return pol.ValidateActions(ActionNames(p))
}

var (
	mu       sync.RWMutex
	registry = map[string]Profile{}
)

// Register adds a profile. Vendor packages call it from init. It panics on a
// duplicate or empty name, which is a programming error.
func Register(p Profile) {
	mu.Lock()
	defer mu.Unlock()
	name := p.Name()
	if name == "" {
		panic("profile: Register with empty name")
	}
	if _, dup := registry[name]; dup {
		panic("profile: " + name + " registered twice")
	}
	registry[name] = p
}

// Get returns a registered profile.
func Get(name string) (Profile, error) {
	mu.RLock()
	defer mu.RUnlock()
	p, ok := registry[name]
	if !ok {
		return nil, fmt.Errorf("profile: %q is not registered (have %v)", name, namesLocked())
	}
	return p, nil
}

// Names returns the registered profile names, sorted.
func Names() []string {
	mu.RLock()
	defer mu.RUnlock()
	return namesLocked()
}

func namesLocked() []string {
	out := make([]string, 0, len(registry))
	for n := range registry {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}
