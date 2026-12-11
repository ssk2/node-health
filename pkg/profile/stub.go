package profile

import (
	"context"

	"github.com/ssk2/node-health/pkg/policy"
)

// Placeholders that fix a name in the contract before the code behind it
// exists. Each returns ErrNotImplemented when run.

// StubAction returns an Action with the given name and no behaviour.
func StubAction(name policy.Action) Action { return stubAction(name) }

type stubAction policy.Action

func (a stubAction) Name() policy.Action                    { return policy.Action(a) }
func (a stubAction) Precheck(context.Context, Target) error { return ErrNotImplemented }
func (a stubAction) Execute(context.Context, Target) error  { return ErrNotImplemented }
func (a stubAction) Verify(context.Context, Target) error   { return ErrNotImplemented }

// StubDetector returns a Detector with the given name and no behaviour.
func StubDetector(name string) Detector { return stubDetector(name) }

type stubDetector string

func (d stubDetector) Name() string                    { return string(d) }
func (d stubDetector) Run(context.Context, Emit) error { return ErrNotImplemented }

// StubSuite returns a PreflightSuite whose checks have names only.
func StubSuite(version string, checks ...string) PreflightSuite {
	s := stubSuite{version: version}
	for _, c := range checks {
		s.checks = append(s.checks, stubCheck(c))
	}
	return s
}

type stubSuite struct {
	version string
	checks  []Check
}

func (s stubSuite) Version() string { return s.version }
func (s stubSuite) Checks() []Check { return s.checks }

type stubCheck string

func (c stubCheck) Name() string { return string(c) }
func (c stubCheck) Run(context.Context) ([]CheckResult, error) {
	return nil, ErrNotImplemented
}
