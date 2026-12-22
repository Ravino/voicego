//go:build unix

package enginetest

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestCheckBinaryContextTimeoutKillsProcessGroup(t *testing.T) {
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("requires /proc to inspect child process state")
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	script := writeExecutableScript(t, dir, "voicego-engine-hang",
		"#!/bin/sh\nsleep 30 &\necho $! > \"$ENGINETEST_PIDFILE\"\nwait\n")

	var c ErrorCollector
	start := time.Now()
	err := CheckBinaryContext(context.Background(), CheckOptions{
		BinaryPath: script,
		Timeout:    1 * time.Second,
		Env:        []string{"ENGINETEST_PIDFILE=" + pidFile},
	}, &c)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("CheckBinaryContext(hanging plugin) = nil, want timeout error; diagnostics: %v", c.Errors())
	}
	if elapsed > 10*time.Second {
		t.Fatalf("CheckBinaryContext(hanging plugin) took %s, want bounded return", elapsed)
	}

	raw, readErr := os.ReadFile(pidFile)
	if readErr != nil {
		t.Fatalf("read child pid file: %v (diagnostics: %v)", readErr, c.Errors())
	}
	pid, convErr := strconv.Atoi(strings.TrimSpace(string(raw)))
	if convErr != nil || pid <= 0 {
		t.Fatalf("child pid %q invalid: %v", raw, convErr)
	}
	defer func() { _ = syscall.Kill(pid, syscall.SIGKILL) }()

	deadline := time.Now().Add(3 * time.Second)
	for processRunning(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("background child pid %d survived timeout cleanup; diagnostics: %v", pid, c.Errors())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestCheckBinaryContextStartFailureDrainsWithHelperChild(t *testing.T) {
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("requires /proc to inspect child process state")
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "helper.pid")
	// The helper keeps the shell's stderr pipe open after the script exits, so
	// go-plugin's stderr relay cannot finish until the process group is killed.
	script := writeExecutableScript(t, dir, "voicego-engine-failhelper",
		"#!/bin/sh\n"+
			"echo \"helper child stderr marker\" >&2\n"+
			"sleep 30 1>&- &\n"+
			"echo $! > \"$ENGINETEST_PIDFILE\"\n"+
			"exit 7\n")

	var c ErrorCollector
	start := time.Now()
	err := CheckBinaryContext(context.Background(), CheckOptions{
		BinaryPath: script,
		Timeout:    5 * time.Second,
		Env:        []string{"ENGINETEST_PIDFILE=" + pidFile},
	}, &c)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("CheckBinaryContext = nil, want start/handshake error; diagnostics: %v", c.Errors())
	}
	if !strings.Contains(err.Error(), "helper child stderr marker") {
		t.Fatalf("returned error = %v, want helper child stderr marker", err)
	}
	if elapsed > 4*time.Second {
		t.Fatalf("CheckBinaryContext took %s, want bounded return before the 5s timeout", elapsed)
	}

	raw, readErr := os.ReadFile(pidFile)
	if readErr != nil {
		t.Fatalf("read helper pid file: %v (diagnostics: %v)", readErr, c.Errors())
	}
	pid, convErr := strconv.Atoi(strings.TrimSpace(string(raw)))
	if convErr != nil || pid <= 0 {
		t.Fatalf("helper pid %q invalid: %v", raw, convErr)
	}
	defer func() { _ = syscall.Kill(pid, syscall.SIGKILL) }()
	deadline := time.Now().Add(3 * time.Second)
	for processRunning(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("helper child pid %d survived start-failure cleanup; diagnostics: %v", pid, c.Errors())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func processRunning(pid int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 || i+2 >= len(s) {
		return true
	}
	state := s[i+2]
	return state != 'Z' && state != 'X' && state != 'x'
}
