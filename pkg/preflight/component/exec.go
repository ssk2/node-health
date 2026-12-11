package component

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// Runner runs node-component-preflight once. Tests replace it with canned
// documents.
type Runner interface {
	// Run runs the binary with args, with env added to the environment,
	// and returns what it printed on stdout. It returns an error if the
	// binary could not be started, exited non-zero, or ctx ended first.
	Run(ctx context.Context, args, env []string) (stdout []byte, err error)
}

// ExecRunner runs the real binary.
type ExecRunner struct {
	// Path is the binary. Empty means $EnvBinary, then DefaultBinary on
	// PATH.
	Path string
	// Stderr gets the binary's log as it is written. Nil means os.Stderr,
	// so it lands in the preflight Job's log.
	Stderr io.Writer
}

// stopGrace is how long the binary gets after SIGTERM to stop its stressors
// and exit before it is killed.
const stopGrace = 5 * time.Second

// BinaryPath resolves the binary: path if set, else $EnvBinary, else
// DefaultBinary on PATH.
func BinaryPath(path string) (string, error) {
	if path == "" {
		path = os.Getenv(EnvBinary)
	}
	if path == "" {
		path = DefaultBinary
	}
	found, err := exec.LookPath(path)
	if err != nil {
		return "", fmt.Errorf("cannot find %s (set %s to its path): %w", path, EnvBinary, err)
	}
	return found, nil
}

// Run implements Runner. When ctx ends the binary gets SIGTERM, which makes
// it stop and clean up, and is killed if it is still there after stopGrace.
func (r ExecRunner) Run(ctx context.Context, args, env []string) ([]byte, error) {
	path, err := BinaryPath(r.Path)
	if err != nil {
		return nil, err
	}
	var stdout bytes.Buffer
	tail := &tailWriter{max: 2048}
	logTo := r.Stderr
	if logTo == nil {
		logTo = os.Stderr
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout = &stdout
	cmd.Stderr = io.MultiWriter(logTo, tail)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = stopGrace

	err = cmd.Run()
	if err == nil {
		return stdout.Bytes(), nil
	}
	if ctx.Err() != nil {
		return nil, fmt.Errorf("%s stopped: %w", DefaultBinary, ctx.Err())
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return nil, fmt.Errorf("%s exited with status %d: %s", DefaultBinary, exit.ExitCode(), tail.last())
	}
	return nil, fmt.Errorf("run %s: %w", path, err)
}

// tailWriter keeps the last max bytes written, for an error message.
type tailWriter struct {
	max int
	buf []byte
}

func (t *tailWriter) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.max; over > 0 {
		t.buf = t.buf[over:]
	}
	return len(p), nil
}

func (t *tailWriter) last() string {
	s := bytes.TrimSpace(t.buf)
	if len(s) == 0 {
		return "(nothing on stderr)"
	}
	return string(s)
}
