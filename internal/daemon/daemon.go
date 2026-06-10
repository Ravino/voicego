package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
)

// Daemonize re-execs the current process detached from the controlling
// terminal (double-fork equivalent). The child inherits a sentinel env var
// so it knows not to daemonize again.
//
// Returns true in the parent (caller should exit 0); the child returns and
// continues execution.
const envSentinel = "VOICEGO_DAEMONIZED"

func IsChild() bool { return os.Getenv(envSentinel) == "1" }

func Daemonize(logPath string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	args := os.Args[1:]
	cmd := exec.Command(exe, args...)
	cmd.Env = append(os.Environ(), envSentinel+"=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	if logPath != "" {
		if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
			return err
		}
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		cmd.Stdout = f
		cmd.Stderr = f
	} else {
		devnull, _ := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
		cmd.Stdout = devnull
		cmd.Stderr = devnull
	}
	cmd.Stdin, _ = os.Open(os.DevNull)
	if err := cmd.Start(); err != nil {
		return err
	}
	// Release so the child outlives the parent.
	_ = cmd.Process.Release()
	return nil
}

// WritePIDFile writes the current PID to path, creating parent dirs as needed.
// Stale PIDs are simply overwritten — checking liveness is the caller's job.
func WritePIDFile(path string) error {
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o644)
}

func RemovePIDFile(path string) {
	if path != "" {
		_ = os.Remove(path)
	}
}
