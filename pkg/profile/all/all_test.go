package all

import (
	"context"
	"go/build"
	"strings"
	"testing"

	"github.com/ssk2/node-health/pkg/profile"
	"github.com/ssk2/node-health/pkg/profile/fake"
	"github.com/ssk2/node-health/pkg/profile/nvidia"
)

func TestRegistry(t *testing.T) {
	want := []string{fake.Name, nvidia.Name}
	got := profile.Names()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("Names() = %v, want %v", got, want)
	}
	if _, err := profile.Get("tpu-v5"); err == nil {
		t.Error("Get should fail for an unregistered profile")
	}
}

func TestProfiles(t *testing.T) {
	for _, name := range profile.Names() {
		t.Run(name, func(t *testing.T) {
			p, err := profile.Get(name)
			if err != nil {
				t.Fatal(err)
			}
			if p.Name() != name {
				t.Errorf("Name() = %q", p.Name())
			}
			if p.Manifest().GPUCount != 8 {
				t.Errorf("GPU count = %d, want 8", p.Manifest().GPUCount)
			}
			if len(p.Detectors()) == 0 {
				t.Error("no detectors")
			}
			suite := p.Preflight()
			if suite.Version() == "" || len(suite.Checks()) == 0 {
				t.Errorf("suite %q has %d checks", suite.Version(), len(suite.Checks()))
			}
			// The default policy must only use actions this profile has.
			if err := profile.Validate(p); err != nil {
				t.Error(err)
			}
			// No action does anything for a target that names no node: a
			// stub says it is not implemented, a real action refuses.
			for _, a := range p.Actions() {
				if err := a.Execute(context.Background(), profile.Target{}); err == nil {
					t.Errorf("action %s: Execute succeeded on an empty target", a.Name())
				}
			}
		})
	}
}

// TestCoreDoesNotImportVendors enforces the rule that core packages reach
// accelerator code only through the profile interface.
func TestCoreDoesNotImportVendors(t *testing.T) {
	const mod = "github.com/ssk2/node-health/"
	core := []string{"pkg/fsm", "pkg/events", "pkg/policy", "pkg/store", "pkg/store/schema", "pkg/csp", "pkg/csp/mock", "pkg/profile"}
	for _, dir := range core {
		pkg, err := build.ImportDir("../../../"+dir, 0)
		if err != nil {
			t.Fatalf("%s: %v", dir, err)
		}
		for _, imp := range pkg.Imports {
			if strings.HasPrefix(imp, mod+"pkg/profile/") {
				t.Errorf("%s imports %s", dir, imp)
			}
		}
	}
}
