package monitor

import (
	"context"
	"fmt"
	"strconv"

	"github.com/ssk2/node-health/pkg/config"
	"github.com/ssk2/node-health/pkg/nodeaction"
	"github.com/ssk2/node-health/pkg/policy"
	"github.com/ssk2/node-health/pkg/profile"
)

// ActionRequest is one repair action to run on this node, as the controller
// asks for it through the environment of an action Job (pkg/nodeaction).
type ActionRequest struct {
	Profile string
	Action  policy.Action
	// ActionID is the RepairActions row, for logs. The action writes
	// nothing to the store.
	ActionID string
	Target   profile.Target
}

// ActionRequestFromEnv builds the request from the environment the
// controller sets on the action container.
func ActionRequestFromEnv(getenv func(string) string) (ActionRequest, error) {
	r := ActionRequest{
		Profile:  getenv(config.EnvProfile),
		Action:   policy.Action(getenv(nodeaction.EnvAction)),
		ActionID: getenv(nodeaction.EnvActionID),
		Target: profile.Target{
			MachineID: getenv(nodeaction.EnvMachineID),
			NodeName:  getenv(config.EnvNodeName),
			DeviceID:  getenv(nodeaction.EnvDeviceID),
		},
	}
	// A dry run unless the controller said otherwise in as many words: a
	// missing or unreadable value must never turn into a real repair.
	r.Target.DryRun = true
	if dry, err := strconv.ParseBool(getenv(config.EnvDryRun)); err == nil {
		r.Target.DryRun = dry
	}
	for _, c := range []struct{ name, value string }{
		{config.EnvProfile, r.Profile},
		{config.EnvNodeName, r.Target.NodeName},
		{nodeaction.EnvAction, string(r.Action)},
		{nodeaction.EnvMachineID, r.Target.MachineID},
	} {
		if c.value == "" {
			return r, fmt.Errorf("monitor: %s is not set", c.name)
		}
	}
	return r, nil
}

// RunAction finds the profile's action and runs Precheck, Execute and
// Verify in order, stopping at the first failure. The error names the step
// that failed.
func RunAction(ctx context.Context, r ActionRequest) error {
	p, err := profile.Get(r.Profile)
	if err != nil {
		return err
	}
	return RunProfileAction(ctx, p, r)
}

// RunProfileAction is RunAction for a profile already in hand.
func RunProfileAction(ctx context.Context, p profile.Profile, r ActionRequest) error {
	var action profile.Action
	for _, a := range p.Actions() {
		if a.Name() == r.Action {
			action = a
			break
		}
	}
	if action == nil {
		return fmt.Errorf("monitor: profile %s has no action %q (have %v)", p.Name(), r.Action, profile.ActionNames(p))
	}
	steps := []struct {
		name string
		run  func(context.Context, profile.Target) error
	}{
		{"precheck", action.Precheck},
		{"execute", action.Execute},
		{"verify", action.Verify},
	}
	for _, s := range steps {
		if err := s.run(ctx, r.Target); err != nil {
			return fmt.Errorf("%s %s: %w", r.Action, s.name, err)
		}
	}
	return nil
}
