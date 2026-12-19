//go:build !linux

package enginehost

import (
	"os/exec"
	"syscall"
)

// applyProcAttrs is a no-op on non-Linux platforms (Pdeathsig/Setpgid are
// Linux-specific; systemd cgroups remain the backstop).
func applyProcAttrs(cmd *exec.Cmd) {}

// killProcessGroup is a no-op on non-Linux platforms.
func killProcessGroup(pid int, sig syscall.Signal) error { return nil }
