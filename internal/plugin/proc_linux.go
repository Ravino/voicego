//go:build linux

package enginehost

import (
	"os/exec"
	"syscall"
	"time"
)

// applyProcAttrs configures the child process attributes required by the
// engine-plugin lifecycle contract (ADR-006):
//
//   - Pdeathsig=SIGKILL: a child dies with its parent even when the daemon is
//     SIGKILLed (delivered when the creating thread terminates; the pinned
//     launcher in launcher.go keeps that thread alive for the supervisor's
//     lifetime).
//   - Setpgid=true: the child becomes its own process-group leader so the
//     supervisor can kill the whole engine subtree with kill(-pid, SIGKILL).
//   - WaitDelay: a grandchild that inherits stdout/stderr pipes cannot make
//     cmd.Wait hang forever after the direct child is killed.
//
// Existing SysProcAttr fields (Credential, Setsid, ...) are preserved rather
// than clobbered; an explicit WaitDelay set by a caller is preserved too.
func applyProcAttrs(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	if cmd.SysProcAttr.Pdeathsig == 0 {
		cmd.SysProcAttr.Pdeathsig = syscall.SIGKILL
	}
	if !cmd.SysProcAttr.Setsid {
		cmd.SysProcAttr.Setpgid = true
	}
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = 2 * time.Second
	}
}

// killProcessGroup sends sig to the process group led by pid. pid must be a
// child the daemon started with Setpgid=true; never call it with an arbitrary
// pid. ESRCH (group already gone) is success.
func killProcessGroup(pid int, sig syscall.Signal) error {
	if pid <= 0 {
		return nil
	}
	err := syscall.Kill(-pid, sig)
	if err != nil && err != syscall.ESRCH {
		return err
	}
	return nil
}
