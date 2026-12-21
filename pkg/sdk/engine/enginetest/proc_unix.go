//go:build unix

package enginetest

import (
	"os/exec"
	"syscall"
)

// configureProcessGroup places the spawned plugin in its own process group so
// cleanup can terminate the plugin and any helper processes it started without
// signalling the test or daemon process.
func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killProcessGroup kills the spawned plugin's process group. It never signals
// the current process or any group other than the one created by
// configureProcessGroup.
func killProcessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid {
		return
	}
	pid := cmd.Process.Pid
	if pid <= 0 || pid == syscall.Getpid() {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}
