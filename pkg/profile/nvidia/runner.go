package nvidia

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ssk2/node-health/pkg/profile"
)

// Runner runs one command and returns its standard output. Stdout is
// returned even when the command fails: nvidia-smi prints the GPUs it could
// reach before it exits non-zero for the one it could not.
type Runner interface {
	Run(ctx context.Context, argv []string) (stdout []byte, err error)
}

// CmdError is a command that started and failed.
type CmdError struct {
	Argv     []string
	ExitCode int
	Stderr   string
	Err      error
}

func (e *CmdError) Error() string {
	msg := fmt.Sprintf("%s: %v", strings.Join(e.Argv, " "), e.Err)
	if s := strings.TrimSpace(e.Stderr); s != "" {
		msg += ": " + s
	}
	return msg
}

func (e *CmdError) Unwrap() error { return e.Err }

// Errors the callers tell apart.
var (
	// ErrSMINotFound means there is no nvidia-smi to run: the driver is not
	// installed (yet), or its directory is not mounted into the container.
	ErrSMINotFound = errors.New("nvidia: nvidia-smi not found")
	// ErrSMITimeout means nvidia-smi did not answer in time. A hung NVML
	// call is itself a strong dead-GPU signal.
	ErrSMITimeout = errors.New("nvidia: nvidia-smi timed out")
	// ErrRepairDisabled is returned for a state-changing command when the
	// deployment has not armed repairs (EnvAllowRepair).
	ErrRepairDisabled = errors.New("nvidia: real repairs are not enabled on this node (set " + EnvAllowRepair + "=true)")
)

// ExecRunner runs commands with os/exec.
type ExecRunner struct {
	// HostRoot, if set, is chrooted into before the command runs. argv[0] is
	// then a path inside it.
	HostRoot string
}

func (r ExecRunner) Run(ctx context.Context, argv []string) ([]byte, error) {
	if len(argv) == 0 {
		return nil, errors.New("nvidia: empty command")
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.WaitDelay = 2 * time.Second
	// nvidia-smi needs libnvidia-ml.so, which GKE installs next to it.
	lib := filepath.Join(filepath.Dir(filepath.Dir(argv[0])), "lib64")
	if cur := os.Getenv("LD_LIBRARY_PATH"); cur != "" {
		lib += ":" + cur
	}
	cmd.Env = append(os.Environ(), "LD_LIBRARY_PATH="+lib)
	if r.HostRoot != "" {
		cmd.SysProcAttr = &syscall.SysProcAttr{Chroot: r.HostRoot}
		cmd.Dir = "/"
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err == nil {
		return stdout.Bytes(), nil
	}
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s: %v", ErrSMINotFound, argv[0], err)
	}
	ce := &CmdError{Argv: argv, ExitCode: -1, Stderr: stderr.String(), Err: err}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		ce.ExitCode = ee.ExitCode()
	}
	return stdout.Bytes(), ce
}

// smiPath returns argv[0] for nvidia-smi, looking it up if it is not
// configured. It is looked up on every call until found: on a new GKE node
// the driver installer finishes minutes after the node joins.
func (s *System) smiPath() (string, error) {
	if s.SMI != "" {
		return s.SMI, nil
	}
	if s.HostRoot == "" {
		if p, err := exec.LookPath("nvidia-smi"); err == nil {
			return p, nil
		}
	}
	for _, dir := range SMIDirs {
		p := filepath.Join(dir, "nvidia-smi")
		if fi, err := os.Stat(filepath.Join(s.HostRoot, p)); err == nil && !fi.IsDir() {
			return p, nil
		}
	}
	where := "PATH or " + strings.Join(SMIDirs, ", ")
	if s.HostRoot != "" {
		where = strings.Join(SMIDirs, ", ") + " under " + s.HostRoot
	}
	return "", fmt.Errorf("%w in %s (set %s)", ErrSMINotFound, where, EnvSMI)
}

// readOnlyFlags are the nvidia-smi arguments the read path may use. Anything
// else, and --gpu-reset in particular, is refused there and has to go
// through mutate.
var readOnlyFlags = []string{"--query-gpu=", "--query-remapped-rows=", "--query-compute-apps=", "--format=", "--version"}

func readOnly(args []string) bool {
	for _, a := range args {
		ok := false
		for _, f := range readOnlyFlags {
			ok = ok || a == f || (strings.HasSuffix(f, "=") && strings.HasPrefix(a, f))
		}
		if !ok {
			return false
		}
	}
	return true
}

// smi runs a read-only nvidia-smi query. A call with no arguments is the
// plain status table, which is also read-only.
func (s *System) smi(ctx context.Context, args ...string) ([]byte, error) {
	if !readOnly(args) {
		return nil, fmt.Errorf("nvidia: refusing %q on the read-only path", strings.Join(args, " "))
	}
	if s.Runner == nil {
		return nil, fmt.Errorf("%w: no command runner", ErrSMINotFound)
	}
	path, err := s.smiPath()
	if err != nil {
		return nil, err
	}
	ctx, cancel := s.withSMITimeout(ctx)
	defer cancel()
	out, err := s.Runner.Run(ctx, append([]string{path}, args...))
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return out, fmt.Errorf("%w after %s: %v", ErrSMITimeout, s.smiTimeout(), err)
	}
	return out, err
}

// mutate is the one place a state-changing command is run. Every action goes
// through it, and it is the only caller of Runner.Run besides the read-only
// smi path.
//
// It runs nothing when the target is a dry run: it logs the command and
// returns ran=false. It also runs nothing unless repairs are armed for this
// node (AllowRepair, from EnvAllowRepair): `node-monitor action` treats a
// missing NODE_HEALTH_DRY_RUN as "not a dry run", so the target's flag alone
// is one forgotten variable away from a real reset.
func (s *System) mutate(ctx context.Context, t profile.Target, smiArgs ...string) (ran bool, err error) {
	path, perr := s.smiPath()
	if perr != nil {
		path = "nvidia-smi" // for the log line of a dry run
	}
	argv := append([]string{path}, smiArgs...)
	log := s.log().With("node", t.NodeName, "machine", t.MachineID, "command", strings.Join(argv, " "))
	if t.DryRun {
		log.Info("dry run: would run")
		return false, nil
	}
	if !s.AllowRepair {
		log.Warn("refused: real repairs are not enabled")
		return false, ErrRepairDisabled
	}
	if perr != nil {
		return false, perr
	}
	if s.Runner == nil {
		return false, fmt.Errorf("%w: no command runner", ErrSMINotFound)
	}
	log.Warn("running a state-changing command")
	out, err := s.Runner.Run(ctx, argv)
	if err != nil {
		return true, fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return true, nil
}
