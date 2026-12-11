package controller

import (
	"fmt"
	"os"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/ssk2/node-health/pkg/config"
	"github.com/ssk2/node-health/pkg/policy"
	"github.com/ssk2/node-health/pkg/preflight"
	"github.com/ssk2/node-health/pkg/preflight/component"
	"github.com/ssk2/node-health/pkg/profile"
)

// Environment variables only the controller reads. The shared names are in
// pkg/config.
const (
	EnvPodName                 = "POD_NAME"
	EnvPodNamespace            = "POD_NAMESPACE"
	EnvCSPProject              = "NODE_HEALTH_CSP_PROJECT"
	EnvCSPZone                 = "NODE_HEALTH_CSP_ZONE"
	EnvNotReadyGrace           = "NODE_HEALTH_NOT_READY_GRACE"
	EnvActionTimeout           = "NODE_HEALTH_ACTION_TIMEOUT"
	EnvPreflightTimeout        = "NODE_HEALTH_PREFLIGHT_TIMEOUT"
	EnvPreflightServiceAccount = "NODE_HEALTH_PREFLIGHT_SERVICE_ACCOUNT"
	EnvNodeMonitorDaemonSet    = "NODE_HEALTH_NODE_MONITOR_DAEMONSET"
	EnvNodeMonitorImage        = "NODE_HEALTH_NODE_MONITOR_IMAGE"
	// EnvInfra selects how reboot and recreate reach below Kubernetes:
	// "dry-run" (the default), "k3d" or "host". Dry-run mode overrides it.
	// See NewInfra.
	EnvInfra = "NODE_HEALTH_INFRA"
	// EnvJobHostPaths is a comma-separated list for Config.JobHostPaths.
	EnvJobHostPaths   = "NODE_HEALTH_JOB_HOST_PATHS"
	EnvPollInterval   = "NODE_HEALTH_POLL_INTERVAL"
	EnvResyncInterval = "NODE_HEALTH_RESYNC_INTERVAL"
)

// DefaultJobHostPath is where the fake profile keeps its state on a node.
const DefaultJobHostPath = "/var/lib/node-health/fake"

// Config is the controller's settings. Zero fields take the defaults in
// withDefaults.
type Config struct {
	// ControllerID names the ControllerState row.
	ControllerID string
	// PodName is recorded as the leader and used as the Lease identity.
	PodName string
	// Namespace is where preflight and action Jobs and the Lease live.
	Namespace string

	// Policies is the rule set per accelerator profile.
	Policies map[string]*policy.Policy
	// ProfileActions lists each profile's own actions, which run on the
	// node as a Job.
	ProfileActions map[string][]policy.Action

	PreflightImage          string
	PreflightServiceAccount string
	// NodeMonitorDaemonSet is the DaemonSet whose pod template (image,
	// mounts, security context) action Jobs copy. NodeMonitorImage is used
	// when it cannot be read.
	NodeMonitorDaemonSet string
	NodeMonitorImage     string
	// JobHostPaths are host directories mounted read-write, at the same
	// path, into every preflight and action Job. The default is where the
	// fake profile keeps its state on the node; a profile with other needs
	// supplies its own list. Set it to an empty, non-nil slice for none.
	JobHostPaths []string
	// JobEnv is added to every Job the controller creates: the store
	// settings the node-side binaries need.
	JobEnv []corev1.EnvVar

	// PollInterval is how often the event tail is read; ResyncInterval how
	// often every machine and Node is reconciled.
	PollInterval   time.Duration
	ResyncInterval time.Duration

	// NotReadyGrace is how long a Node may be NotReady before it is a fault.
	NotReadyGrace time.Duration

	PreflightTimeout     time.Duration
	MaxPreflightAttempts int
	PreflightEventWait   time.Duration

	// ActionTimeout is the default per-action timeout; ActionTimeouts
	// overrides it per action.
	ActionTimeout  time.Duration
	ActionTimeouts map[policy.Action]time.Duration
	// DrainTimeout is how long evictions respect PDBs before remaining pods
	// are deleted.
	DrainTimeout time.Duration

	// CSPProject and CSPZone build the csp.InstanceRef; the zone is only
	// used for a machine with none of its own.
	CSPProject    string
	CSPZone       string
	CSPBackoffMin time.Duration
	CSPBackoffMax time.Duration
	CSPTimeout    time.Duration
}

func (c Config) withDefaults() Config {
	def := func(d *time.Duration, v time.Duration) {
		if *d == 0 {
			*d = v
		}
	}
	str := func(s *string, v string) {
		if *s == "" {
			*s = v
		}
	}
	str(&c.ControllerID, config.DefaultControllerID)
	str(&c.Namespace, "node-health")
	str(&c.PreflightServiceAccount, "node-preflight")
	str(&c.NodeMonitorDaemonSet, "node-monitor")
	str(&c.CSPProject, "node-health")
	str(&c.CSPZone, "local")
	def(&c.PollInterval, 2*time.Second)
	def(&c.ResyncInterval, 10*time.Second)
	def(&c.NotReadyGrace, 10*time.Minute)
	def(&c.PreflightTimeout, 30*time.Minute)
	def(&c.PreflightEventWait, 15*time.Second)
	def(&c.ActionTimeout, 30*time.Minute)
	def(&c.DrainTimeout, 10*time.Minute)
	def(&c.CSPBackoffMin, 5*time.Second)
	def(&c.CSPBackoffMax, 5*time.Minute)
	def(&c.CSPTimeout, 30*time.Second)
	if c.JobHostPaths == nil {
		c.JobHostPaths = []string{DefaultJobHostPath}
	}
	if c.MaxPreflightAttempts == 0 {
		c.MaxPreflightAttempts = 3
	}
	return c
}

func (c Config) actionTimeout(a policy.Action) time.Duration {
	if d, ok := c.ActionTimeouts[a]; ok {
		return d
	}
	return c.ActionTimeout
}

func (c Config) isProfileAction(profileName string, a policy.Action) bool {
	for _, x := range c.ProfileActions[profileName] {
		if x == a {
			return true
		}
	}
	return false
}

func envDuration(name string) time.Duration {
	d, err := time.ParseDuration(os.Getenv(name))
	if err != nil || d < 0 {
		return 0
	}
	return d
}

// ConfigFromEnv builds the Config from the environment, loading the policy
// for every registered profile.
func ConfigFromEnv() (Config, error) {
	host, _ := os.Hostname()
	c := Config{
		ControllerID:            config.String(config.EnvControllerID, config.DefaultControllerID),
		PodName:                 config.String(EnvPodName, host),
		Namespace:               config.String(EnvPodNamespace, inClusterNamespace()),
		PreflightImage:          config.String(config.EnvPreflightImage, ""),
		PreflightServiceAccount: config.String(EnvPreflightServiceAccount, ""),
		NodeMonitorDaemonSet:    config.String(EnvNodeMonitorDaemonSet, ""),
		NodeMonitorImage:        config.String(EnvNodeMonitorImage, ""),
		CSPProject:              config.String(EnvCSPProject, ""),
		CSPZone:                 config.String(EnvCSPZone, ""),
		NotReadyGrace:           envDuration(EnvNotReadyGrace),
		ActionTimeout:           envDuration(EnvActionTimeout),
		PreflightTimeout:        envDuration(EnvPreflightTimeout),
		PollInterval:            envDuration(EnvPollInterval),
		ResyncInterval:          envDuration(EnvResyncInterval),
	}
	// The store, and which preflight suite to run and how big.
	forward := append([]string{config.EnvStore, config.EnvSpannerDatabase, config.EnvSpannerEmulatorHost, preflight.EnvSuite}, component.Env()...)
	for _, name := range forward {
		if v := os.Getenv(name); v != "" {
			c.JobEnv = append(c.JobEnv, corev1.EnvVar{Name: name, Value: v})
		}
	}
	if v, ok := os.LookupEnv(EnvJobHostPaths); ok {
		c.JobHostPaths = []string{}
		for _, p := range strings.Split(v, ",") {
			if p = strings.TrimSpace(p); p != "" {
				c.JobHostPaths = append(c.JobHostPaths, p)
			}
		}
	}
	var err error
	c.Policies, c.ProfileActions, err = LoadPolicies(config.String(config.EnvProfile, ""), config.String(config.EnvPolicyFile, ""))
	return c, err
}

func inClusterNamespace() string {
	b, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace")
	if err != nil {
		return ""
	}
	return string(b)
}

// LoadPolicies returns the policy and the profile actions for every
// registered profile. The pool's profile takes its rules from policyFile
// when that is set; every other profile uses its built-in default. Each
// policy is validated against its profile's action set.
//
// The Helm chart ships one rule file whatever the profile, so a file written
// for another profile is applied under the pool's profile name.
func LoadPolicies(poolProfile, policyFile string) (map[string]*policy.Policy, map[string][]policy.Action, error) {
	pols := map[string]*policy.Policy{}
	acts := map[string][]policy.Action{}
	if poolProfile != "" {
		if _, err := profile.Get(poolProfile); err != nil {
			return nil, nil, err
		}
	}
	for _, name := range profile.Names() {
		p, err := profile.Get(name)
		if err != nil {
			return nil, nil, err
		}
		var pol *policy.Policy
		if name == poolProfile && policyFile != "" {
			if pol, err = policy.LoadFile(policyFile); err != nil {
				return nil, nil, err
			}
			if pol.Profile != name {
				pol = pol.ForProfile(name)
			}
		} else if pol, err = p.DefaultPolicy(); err != nil {
			return nil, nil, fmt.Errorf("profile %s: %w", name, err)
		}
		acts[name] = profile.ActionNames(p)
		if err := pol.ValidateActions(acts[name]); err != nil {
			return nil, nil, err
		}
		pols[name] = pol
	}
	return pols, acts, nil
}
