package component

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// envHelper makes the test binary stand in for node-component-preflight, so
// ExecRunner is tested against a real process without the Rust binary.
const envHelper = "COMPONENT_TEST_HELPER"

func TestMain(m *testing.M) {
	switch os.Getenv(envHelper) {
	case "":
		os.Exit(m.Run())
	case "print":
		fmt.Fprintln(os.Stderr, "helper: log line")
		fmt.Printf("args=%s allow=%s", strings.Join(os.Args[1:], ","), os.Getenv(EnvAllowInjection))
	case "exit7":
		fmt.Fprintln(os.Stderr, "helper: unknown argument \"--bogus\"")
		os.Exit(7)
	case "hang":
		// Like the real binary: stop on SIGTERM, still print, exit 3.
		term := make(chan os.Signal, 1)
		signal.Notify(term, syscall.SIGTERM)
		fmt.Fprintln(os.Stderr, "helper: ready")
		<-term
		fmt.Print("stopped")
		os.Exit(3)
	}
	os.Exit(0)
}

func helper(mode string) (ExecRunner, []string, *bytes.Buffer) {
	var log bytes.Buffer
	return ExecRunner{Path: os.Args[0], Stderr: &log}, []string{envHelper + "=" + mode}, &log
}

func TestExecRunnerReturnsStdoutAndForwardsStderr(t *testing.T) {
	r, env, log := helper("print")
	out, err := r.Run(context.Background(), []string{"--checks", "cpu_compute"}, append(env, EnvAllowInjection+"=1"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(out), "args=--checks,cpu_compute allow=1"; got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
	if !strings.Contains(log.String(), "helper: log line") {
		t.Errorf("stderr was not forwarded: %q", log.String())
	}
}

func TestExecRunnerNonZeroExit(t *testing.T) {
	r, env, _ := helper("exit7")
	out, err := r.Run(context.Background(), nil, env)
	if err == nil || out != nil {
		t.Fatalf("out = %q, err = %v, want an error", out, err)
	}
	for _, want := range []string{"exited with status 7", `unknown argument "--bogus"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want it to contain %q", err, want)
		}
	}
}

func TestExecRunnerStopsTheBinaryOnTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no SIGTERM")
	}
	r, env, log := helper("hang")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	out, err := r.Run(ctx, nil, env)
	if !errors.Is(err, context.DeadlineExceeded) || out != nil {
		t.Fatalf("out = %q, err = %v, want the deadline", out, err)
	}
	// SIGTERM ended it; it did not take the kill after stopGrace.
	if took := time.Since(start); took > stopGrace-time.Second {
		t.Errorf("took %s: the binary was not stopped by SIGTERM", took)
	}
	if !strings.Contains(log.String(), "helper: ready") {
		t.Errorf("stderr = %q", log.String())
	}
}

func TestBinaryPath(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, DefaultBinary)
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, "other-build")
	if err := os.WriteFile(other, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Nothing set and nothing on PATH.
	t.Setenv("PATH", t.TempDir())
	t.Setenv(EnvBinary, "")
	if _, err := BinaryPath(""); err == nil || !strings.Contains(err.Error(), EnvBinary) {
		t.Errorf("err = %v, want it to name %s", err, EnvBinary)
	}
	// A Check with no binary is an error, not a pass.
	if _, err := Checks(Config{}, CheckCPUCompute)[0].Run(context.Background()); err == nil ||
		!strings.Contains(err.Error(), "cannot find") {
		t.Errorf("err = %v, want cannot find", err)
	}

	// Found on PATH by its default name.
	t.Setenv("PATH", dir)
	if got, err := BinaryPath(""); err != nil || got != bin {
		t.Errorf("BinaryPath() = %q, %v, want %q", got, err, bin)
	}
	// The environment beats PATH, and an explicit path beats both.
	t.Setenv(EnvBinary, other)
	if got, err := BinaryPath(""); err != nil || got != other {
		t.Errorf("BinaryPath() = %q, %v, want %q", got, err, other)
	}
	if got, err := BinaryPath(bin); err != nil || got != bin {
		t.Errorf("BinaryPath(%q) = %q, %v", bin, got, err)
	}
	if _, err := BinaryPath(filepath.Join(dir, "missing")); err == nil {
		t.Error("a missing explicit path was accepted")
	}
}
