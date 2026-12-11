// Package config names the environment variables the binaries read. The Helm
// chart sets them; keeping the names here stops the chart and the code
// drifting apart.
package config

import (
	"os"
	"strconv"
)

const (
	// EnvProfile is the accelerator profile of the GPU pool
	// (fake-h100-8, nvidia-h100-sxm-8).
	EnvProfile = "NODE_HEALTH_PROFILE"
	// EnvNodeName is the Kubernetes node a node-side pod runs on, from the
	// downward API.
	EnvNodeName = "NODE_NAME"

	// EnvStore selects the store: "spanner" (default) or "memory".
	EnvStore = "NODE_HEALTH_STORE"
	// EnvSpannerDatabase is projects/P/instances/I/databases/D.
	EnvSpannerDatabase = "SPANNER_DATABASE"
	// EnvSpannerEmulatorHost is host:port of a Spanner emulator. The Spanner
	// client library reads it by itself.
	EnvSpannerEmulatorHost = "SPANNER_EMULATOR_HOST"
	// EnvStoreMigrate, when true, makes a binary apply the schema before it
	// opens the Spanner store.
	EnvStoreMigrate = "NODE_HEALTH_STORE_MIGRATE"

	// EnvControllerID names the controller deployment in ControllerState,
	// one per cluster.
	EnvControllerID = "NODE_HEALTH_CONTROLLER_ID"
	// EnvPolicyFile is the path of the mounted policy rules.
	EnvPolicyFile = "NODE_HEALTH_POLICY_FILE"
	// EnvDryRun makes the controller record repairs without running them
	// (default true). The controller also sets it, to false, on the action
	// Jobs it creates; there a missing value means a dry run.
	EnvDryRun = "NODE_HEALTH_DRY_RUN"
	// EnvPreflightImage is the image the controller uses for preflight Jobs.
	EnvPreflightImage = "NODE_HEALTH_PREFLIGHT_IMAGE"
	// EnvCSP is the CSP client to use: "mock" or "gcp".
	EnvCSP = "NODE_HEALTH_CSP"
	// EnvCSPURL is the base URL of csp-mock.
	EnvCSPURL = "NODE_HEALTH_CSP_URL"
	// EnvControllerURL is the base URL of the controller's API.
	EnvControllerURL = "NODE_HEALTH_CONTROLLER_URL"
)

// DefaultControllerID is used when EnvControllerID is unset.
const DefaultControllerID = "default"

// String returns the variable's value, or def if it is unset or empty.
func String(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

// Bool returns the variable parsed as a boolean, or def if it is unset or
// not a boolean.
func Bool(name string, def bool) bool {
	v, err := strconv.ParseBool(os.Getenv(name))
	if err != nil {
		return def
	}
	return v
}
