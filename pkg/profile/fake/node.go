package fake

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// GPUCount is the number of synthetic GPUs on a fake node.
const GPUCount = 8

const (
	// DefaultDir is where a fake node keeps its files. node-monitor, the
	// preflight Job and action Jobs mount it from the node with hostPath, so
	// it lives and dies with the k3d node container.
	DefaultDir = "/var/lib/node-health/fake"
	// EnvDir overrides DefaultDir.
	EnvDir = "NODE_HEALTH_FAKE_DIR"
)

// Files in a fake node's directory.
const (
	// IdentityFile holds the host serial and the 8 GPU serials.
	IdentityFile = "identity.json"
	// StateFile holds the injected per-GPU flags and counters.
	StateFile = "state.json"
	// LogFile stands in for the kernel log: the injector appends NVRM: Xid
	// lines to it and the detector tails it.
	LogFile = "kmsg.log"
	// offsetFile is how far the detector has read LogFile.
	offsetFile = "kmsg.offset"
	lockFile   = ".lock"
)

// Node is a handle on one fake node's directory. Every process on the node
// (node-monitor, `node-monitor fake-inject`, preflight, action Jobs) opens
// its own; they coordinate through a file lock.
type Node struct {
	dir string
	now func() time.Time
}

// Open returns a handle on dir. Nothing is created until something is
// written.
func Open(dir string) *Node { return &Node{dir: dir, now: time.Now} }

// FromEnv returns the node at $NODE_HEALTH_FAKE_DIR, or DefaultDir.
func FromEnv() *Node { return Open(DirFromEnv()) }

// DirFromEnv returns $NODE_HEALTH_FAKE_DIR, or DefaultDir.
func DirFromEnv() string {
	if d := os.Getenv(EnvDir); d != "" {
		return d
	}
	return DefaultDir
}

// Dir returns the node's directory.
func (n *Node) Dir() string { return n.dir }

// LogPath returns the path of the synthetic kernel log.
func (n *Node) LogPath() string { return n.path(LogFile) }

func (n *Node) path(name string) string { return filepath.Join(n.dir, name) }

// locked runs fn holding the node's exclusive file lock, creating the
// directory first. The lock is per open file, so it also serialises
// goroutines within one process.
func (n *Node) locked(fn func() error) error {
	if err := os.MkdirAll(n.dir, 0o755); err != nil {
		return fmt.Errorf("fake: %w", err)
	}
	f, err := os.OpenFile(n.path(lockFile), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return fmt.Errorf("fake: %w", err)
	}
	defer f.Close()
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		return fmt.Errorf("fake: lock %s: %w", f.Name(), err)
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return fn()
}

// writeJSON replaces a file atomically, so a reader never sees half of it.
func (n *Node) writeJSON(name string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("fake: %w", err)
	}
	return n.writeFile(name, append(b, '\n'))
}

func (n *Node) writeFile(name string, b []byte) error {
	if err := os.MkdirAll(n.dir, 0o755); err != nil {
		return fmt.Errorf("fake: %w", err)
	}
	tmp, err := os.CreateTemp(n.dir, name+".tmp*")
	if err != nil {
		return fmt.Errorf("fake: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return fmt.Errorf("fake: %w", err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return fmt.Errorf("fake: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("fake: %w", err)
	}
	if err := os.Rename(tmp.Name(), n.path(name)); err != nil {
		return fmt.Errorf("fake: %w", err)
	}
	return nil
}

// readJSON reads a file into v. It returns an error wrapping os.ErrNotExist
// if the file is missing.
func (n *Node) readJSON(name string, v any) error {
	b, err := os.ReadFile(n.path(name))
	if err != nil {
		return fmt.Errorf("fake: %w", err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("fake: %s: %w", n.path(name), err)
	}
	return nil
}

// DeviceID returns the device ID of GPU i: gpu0..gpu7.
func DeviceID(i int) string { return fmt.Sprintf("gpu%d", i) }

// GPUIndex parses a device ID of the form gpu<i>.
func GPUIndex(deviceID string) (int, bool) {
	var i int
	if _, err := fmt.Sscanf(deviceID, "gpu%d", &i); err != nil || DeviceID(i) != deviceID {
		return 0, false
	}
	if i < 0 || i >= GPUCount {
		return 0, false
	}
	return i, true
}

func checkGPU(i int) error {
	if i < 0 || i >= GPUCount {
		return fmt.Errorf("fake: no GPU %d (have 0..%d)", i, GPUCount-1)
	}
	return nil
}
