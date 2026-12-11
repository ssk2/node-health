package nvidia

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ssk2/node-health/pkg/config"
)

// Environment variables that configure the profile on a node. All are
// optional.
const (
	// EnvSMI is the path of nvidia-smi. Unset, it is looked up on PATH and
	// then in SMIDirs. With EnvHostRoot the path is inside the host root.
	EnvSMI = "NODE_HEALTH_NVIDIA_SMI"
	// EnvHostRoot is where the host's root filesystem is mounted in the
	// container (e.g. /host). When set, nvidia-smi runs chrooted into it, so
	// it finds the host's loader and libraries. The container must be
	// privileged.
	EnvHostRoot = "NODE_HEALTH_NVIDIA_HOST_ROOT"
	// EnvSys is where the host's /sys is mounted. Unset, /host/sys is used
	// if it exists, else /sys.
	EnvSys = "NODE_HEALTH_NVIDIA_SYS"
	// EnvKmsg is the kernel log device. Default /dev/kmsg.
	EnvKmsg = "NODE_HEALTH_NVIDIA_KMSG"
	// EnvXidInjectFile names a file whose appended lines the profile reads
	// as if the driver had logged them: fake Xids, for exercising the fault
	// loop on real hardware (hack/gke-inject-xid.sh). Unset, which is the
	// default, there is no such detector. See XidInjectDetector.
	EnvXidInjectFile = "NODE_HEALTH_NVIDIA_XID_INJECT_FILE"
	// EnvStateDir is a directory on the node (hostPath) shared by
	// node-monitor, the preflight Job and action Jobs. It holds the
	// registered inventory and the time of the last GPU reset.
	EnvStateDir = "NODE_HEALTH_NVIDIA_STATE_DIR"
	// EnvGPUCount overrides the manifest's GPU count for the checks, e.g. 1
	// on an a3-highgpu-1g integration node.
	EnvGPUCount = "NODE_HEALTH_NVIDIA_GPU_COUNT"
	// EnvGPUModel overrides the manifest's GPU model for the checks.
	EnvGPUModel = "NODE_HEALTH_NVIDIA_GPU_MODEL"
	// EnvPollInterval is the smi-poll interval, a Go duration.
	EnvPollInterval = "NODE_HEALTH_NVIDIA_POLL_INTERVAL"
	// EnvTempLimit is the GPU temperature, in C, above which smi-poll
	// raises gpu:temperature_high.
	EnvTempLimit = "NODE_HEALTH_NVIDIA_TEMP_LIMIT_C"
	// EnvChecks is the comma-separated list of preflight checks to run, in
	// place of DefaultChecks.
	EnvChecks = "NODE_HEALTH_NVIDIA_PREFLIGHT_CHECKS"
	// EnvDriverVersion is the golden driver version. Unset, the driver
	// check only requires every GPU to report the same one.
	EnvDriverVersion = "NODE_HEALTH_NVIDIA_DRIVER_VERSION"
	// EnvPersistenceMode and EnvComputeMode are the expected modes as
	// nvidia-smi prints them. "any" turns the comparison off.
	EnvPersistenceMode = "NODE_HEALTH_NVIDIA_PERSISTENCE_MODE"
	EnvComputeMode     = "NODE_HEALTH_NVIDIA_COMPUTE_MODE"
	// EnvECCUncorrectedMax is the most volatile uncorrected ECC errors a
	// GPU may show and still pass row_remap_ecc. Default 0.
	EnvECCUncorrectedMax = "NODE_HEALTH_NVIDIA_ECC_UNCORRECTED_MAX"
	// EnvAllowRepair must be "true" for a state-changing command to run at
	// all. See System.mutate.
	EnvAllowRepair = "NODE_HEALTH_NVIDIA_ALLOW_REPAIR"
	// EnvMetadataHost is the GCE metadata server, host[:port]. It is the
	// variable Google's own clients read.
	EnvMetadataHost = "GCE_METADATA_HOST"
)

// Defaults.
const (
	DefaultStateDir      = "/var/lib/node-health/nvidia"
	DefaultKmsg          = "/dev/kmsg"
	DefaultPollInterval  = 30 * time.Second
	DefaultSMITimeout    = 30 * time.Second // the design's "hangs past 30s"
	DefaultInventoryTTL  = time.Minute
	DefaultTempLimit     = 90
	DefaultKmsgPoll      = 250 * time.Millisecond
	DefaultPersistence   = "Enabled"
	DefaultComputeMode   = "Default"
	DefaultMetadataHost  = "169.254.169.254"
	defaultMetadataLimit = 2 * time.Second
	anyValue             = "any"
)

// SMIDirs are where nvidia-smi is looked for after PATH. The first is where
// GKE's driver installer puts it on the host.
var SMIDirs = []string{"/home/kubernetes/bin/nvidia/bin", "/usr/local/nvidia/bin", "/usr/bin"}

// System is one node as the profile sees it: the external things it talks
// to, and its settings. The detectors, checks and actions of a Profile share
// one System.
type System struct {
	// Runner runs nvidia-smi.
	Runner Runner
	// SMI is the path of nvidia-smi (argv[0]). Empty means look it up.
	SMI string
	// HostRoot is the host root nvidia-smi is run in, or empty.
	HostRoot string
	// Kmsg opens the kernel log.
	Kmsg KmsgSource
	// Metadata is the cloud metadata server.
	Metadata MetadataSource
	// Now is the clock.
	Now func() time.Time
	// Uptime returns the time since boot, used to date kmsg records.
	Uptime func() (time.Duration, error)
	// DMIDir is .../class/dmi/id of the host's sysfs.
	DMIDir string
	// StateDir is the shared directory on the node. Empty turns persistence
	// off.
	StateDir string
	// NodeName is the node this process runs on, if known.
	NodeName string
	Log      *slog.Logger

	// ExpectedGPUs and ExpectedModel are what the checks compare against.
	ExpectedGPUs  int
	ExpectedModel string
	// PollInterval is the smi-poll interval; KmsgPoll how often an idle
	// kernel log is read again.
	PollInterval time.Duration
	KmsgPoll     time.Duration
	// SMITimeout bounds one nvidia-smi call.
	SMITimeout time.Duration
	// InventoryTTL is how long Inventory reuses its last answer.
	// node-monitor asks every few seconds; the hardware under a running VM
	// does not change that fast.
	InventoryTTL time.Duration
	// TempLimit is the temperature threshold in C.
	TempLimit int64
	// Checks are the preflight checks to run, by name.
	Checks []string
	// DriverVersion is the golden driver version, or empty.
	DriverVersion string
	// PersistenceMode and ComputeMode are the expected modes, or "any".
	PersistenceMode string
	ComputeMode     string
	// ECCUncorrectedMax is the row_remap_ecc threshold.
	ECCUncorrectedMax int64
	// XidInjectFile is the fault injection file, or empty for none.
	XidInjectFile string
	// AllowRepair lets state-changing commands run when the target is not a
	// dry run. False by default: repairs are never executed for real unless
	// the deployment says so in as many words.
	AllowRepair bool

	// fieldMu guards unsupported. It is separate from invMu because the
	// inventory runs a query while holding invMu.
	fieldMu     sync.Mutex
	unsupported map[string]bool // --query-gpu fields this driver rejects

	invMu   sync.Mutex
	inv     *Inventory // last registered inventory
	invAt   time.Time  // when inv was last confirmed against the hardware
	invNode string
}

// DefaultChecks is the suite run when EnvChecks is unset. matmul_checksum is
// not implemented, so a run of the default suite ends in ERROR, never PASS:
// a node is not called healthy on a suite that has no SDC check unless the
// deployment leaves the check out by name.
var DefaultChecks = []string{CheckInventory, CheckRowRemapECC, CheckDriver, CheckXidClean, CheckMatmulChecksum}

var (
	defaultOnce sync.Once
	defaultSys  *System
)

func defaultSystem() *System {
	defaultOnce.Do(func() { defaultSys = FromEnv(os.Getenv) })
	return defaultSys
}

// FromEnv builds the System for the node this process runs on.
func FromEnv(getenv func(string) string) *System {
	s := &System{
		SMI:             getenv(EnvSMI),
		HostRoot:        getenv(EnvHostRoot),
		StateDir:        getenv(EnvStateDir),
		XidInjectFile:   getenv(EnvXidInjectFile),
		NodeName:        getenv(config.EnvNodeName),
		DriverVersion:   getenv(EnvDriverVersion),
		PersistenceMode: getenv(EnvPersistenceMode),
		ComputeMode:     getenv(EnvComputeMode),
		ExpectedModel:   getenv(EnvGPUModel),
	}
	if s.StateDir == "" {
		s.StateDir = DefaultStateDir
	}
	sys := getenv(EnvSys)
	if sys == "" {
		sys = "/sys"
		if fi, err := os.Stat("/host/sys/class"); err == nil && fi.IsDir() {
			sys = "/host/sys"
		}
	}
	s.DMIDir = filepath.Join(sys, "class", "dmi", "id")
	kmsg := getenv(EnvKmsg)
	if kmsg == "" {
		kmsg = DefaultKmsg
	}
	s.Kmsg = DeviceKmsg(kmsg)
	host := getenv(EnvMetadataHost)
	if host == "" {
		host = DefaultMetadataHost
	}
	s.Metadata = NewGCEMetadata(host)
	if n, err := strconv.Atoi(getenv(EnvGPUCount)); err == nil && n > 0 {
		s.ExpectedGPUs = n
	}
	if d, err := time.ParseDuration(getenv(EnvPollInterval)); err == nil && d > 0 {
		s.PollInterval = d
	}
	if n, err := strconv.ParseInt(getenv(EnvTempLimit), 10, 64); err == nil && n > 0 {
		s.TempLimit = n
	}
	if n, err := strconv.ParseInt(getenv(EnvECCUncorrectedMax), 10, 64); err == nil && n >= 0 {
		s.ECCUncorrectedMax = n
	}
	if v := getenv(EnvChecks); v != "" {
		s.Checks = []string{}
		for _, c := range strings.Split(v, ",") {
			if c = strings.TrimSpace(c); c != "" {
				s.Checks = append(s.Checks, c)
			}
		}
	}
	// Only the exact word arms repairs. Anything else, including a value
	// that does not parse, leaves them off.
	s.AllowRepair = getenv(EnvAllowRepair) == "true"
	s.Runner = ExecRunner{HostRoot: s.HostRoot}
	s.Uptime = procUptime
	return s
}

// Accessors that apply the defaults, so a System built by hand in a test
// only sets what it cares about.

func (s *System) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *System) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

func (s *System) expectedGPUs() int {
	if s.ExpectedGPUs > 0 {
		return s.ExpectedGPUs
	}
	return GPUCount
}

func (s *System) expectedModel() string {
	if s.ExpectedModel != "" {
		return s.ExpectedModel
	}
	return GPUModel
}

func (s *System) pollInterval() time.Duration {
	if s.PollInterval > 0 {
		return s.PollInterval
	}
	return DefaultPollInterval
}

func (s *System) kmsgPoll() time.Duration {
	if s.KmsgPoll > 0 {
		return s.KmsgPoll
	}
	return DefaultKmsgPoll
}

func (s *System) smiTimeout() time.Duration {
	if s.SMITimeout > 0 {
		return s.SMITimeout
	}
	return DefaultSMITimeout
}

func (s *System) inventoryTTL() time.Duration {
	if s.InventoryTTL != 0 {
		return s.InventoryTTL // negative: never reuse
	}
	return DefaultInventoryTTL
}

func (s *System) tempLimit() int64 {
	if s.TempLimit > 0 {
		return s.TempLimit
	}
	return DefaultTempLimit
}

func (s *System) checks() []string {
	if s.Checks != nil {
		return s.Checks
	}
	return DefaultChecks
}

func (s *System) persistenceMode() string {
	if s.PersistenceMode != "" {
		return s.PersistenceMode
	}
	return DefaultPersistence
}

func (s *System) computeMode() string {
	if s.ComputeMode != "" {
		return s.ComputeMode
	}
	return DefaultComputeMode
}

// procUptime reads /proc/uptime.
func procUptime() (time.Duration, error) {
	b, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0, err
	}
	first, _, _ := strings.Cut(strings.TrimSpace(string(b)), " ")
	secs, err := strconv.ParseFloat(first, 64)
	if err != nil {
		return 0, err
	}
	return time.Duration(secs * float64(time.Second)), nil
}

// withSMITimeout bounds one nvidia-smi call.
func (s *System) withSMITimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, s.smiTimeout())
}
