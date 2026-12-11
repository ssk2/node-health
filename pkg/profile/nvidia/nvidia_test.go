package nvidia

import "testing"

// The manifest follows the deployment's overrides, so node-monitor's startup
// check and the preflight inventory check agree about a 1-GPU node.
func TestManifestFollowsOverrides(t *testing.T) {
	e := newTestEnv(t)
	if m := (Profile{Sys: e.sys}).Manifest(); m.GPUCount != GPUCount || m.GPUModel != GPUModel {
		t.Errorf("default manifest = %+v", m)
	}
	e.sys.ExpectedGPUs, e.sys.ExpectedModel = 1, "NVIDIA H200"
	if m := (Profile{Sys: e.sys}).Manifest(); m.GPUCount != 1 || m.GPUModel != "NVIDIA H200" {
		t.Errorf("overridden manifest = %+v", m)
	}
}
