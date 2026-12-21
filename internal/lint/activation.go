package lint

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"

	"voicego/internal/config"
)

// maxListenFDs caps LISTEN_FDS entries accepted from the process environment.
// systemd's socket units pass a handful of descriptors; a huge value is
// untrusted input and must not cause unbounded slice allocation or a wide
// close loop.
const maxListenFDs = 1024

// errListenPIDMismatch reports that LISTEN_FDS is set but LISTEN_PID does not
// name this process. Callers log a WARN and fall back to a normal bind without
// closing any foreign descriptors.
var errListenPIDMismatch = errors.New("LISTEN_PID does not match this process")

// fdInfo is one inherited systemd socket-activation descriptor.
type fdInfo struct {
	FD   int
	Name string
}

// parseListenFDs parses the systemd sd_listen_fds(3) environment into the
// inherited descriptor set. It returns (nil, nil) when activation is not in
// use (LISTEN_FDS unset/empty/zero). A LISTEN_PID mismatch returns the
// errListenPIDMismatch sentinel so the caller can fall back gracefully.
//
// Names come from LISTEN_FDNAMES (colon-separated); missing entries default to
// "unknown" per systemd's padding rules.
func parseListenFDs(env map[string]string, pid int) ([]fdInfo, error) {
	raw, ok := env["LISTEN_FDS"]
	if !ok || strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < 0 {
		return nil, fmt.Errorf("invalid LISTEN_FDS %q", raw)
	}
	if n == 0 {
		return nil, nil
	}
	if n > maxListenFDs {
		return nil, fmt.Errorf("invalid LISTEN_FDS %q: exceeds maximum %d", raw, maxListenFDs)
	}
	pidStr := strings.TrimSpace(env["LISTEN_PID"])
	if pidStr == "" {
		return nil, errListenPIDMismatch
	}
	lp, err := strconv.Atoi(pidStr)
	if err != nil || lp != pid {
		return nil, errListenPIDMismatch
	}
	var names []string
	if rawNames := env["LISTEN_FDNAMES"]; rawNames != "" {
		names = strings.Split(rawNames, ":")
	}
	out := make([]fdInfo, 0, n)
	for i := 0; i < n; i++ {
		name := "unknown"
		if i < len(names) && names[i] != "" {
			name = names[i]
		}
		out = append(out, fdInfo{FD: 3 + i, Name: name})
	}
	return out, nil
}

// selectUnixFD chooses the UNIX listener descriptor by name order: exact
// "voicego", else "ssip", else the sole descriptor when N == 1. Ambiguous or
// unrecognised sets return an error naming the indices/names.
func selectUnixFD(fds []fdInfo) (fdInfo, error) {
	if len(fds) == 0 {
		return fdInfo{}, errors.New("socket activation: no inherited file descriptors")
	}
	for _, want := range []string{"voicego", "ssip"} {
		var matches []fdInfo
		for _, fi := range fds {
			if fi.Name == want {
				matches = append(matches, fi)
			}
		}
		if len(matches) == 1 {
			return matches[0], nil
		}
		if len(matches) > 1 {
			return fdInfo{}, fmt.Errorf("socket activation: multiple descriptors named %q: %s",
				want, describeFDs(matches))
		}
	}
	if len(fds) == 1 {
		return fds[0], nil
	}
	return fdInfo{}, fmt.Errorf("socket activation: no descriptor named voicego or ssip among %s",
		describeFDs(fds))
}

func describeFDs(fds []fdInfo) string {
	parts := make([]string, 0, len(fds))
	for i, fi := range fds {
		parts = append(parts, fmt.Sprintf("index=%d fd=%d name=%q", i, fi.FD, fi.Name))
	}
	return strings.Join(parts, ", ")
}

// socketActivation holds the parsed activation environment until the UNIX
// transport claims it.
type socketActivation struct {
	fds      []fdInfo
	fdClosed map[int]bool
	claimed  bool
	closed   bool
	ln       *net.UnixListener
}

// loadSocketActivation reads the process environment and parses LISTEN_FDS.
// LISTEN_PID mismatches log a WARN once and fall back to normal binding.
func loadSocketActivation(logger *slog.Logger) (*socketActivation, error) {
	env := make(map[string]string)
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	fds, err := parseListenFDs(env, os.Getpid())
	if errors.Is(err, errListenPIDMismatch) {
		if logger != nil {
			logger.Warn("socket activation: LISTEN_FDS set but LISTEN_PID does not match; ignoring inherited fds")
		}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(fds) == 0 {
		return nil, nil
	}
	return &socketActivation{fds: fds}, nil
}

// claim selects the UNIX descriptor, closes any unselected descriptors with a
// WARN, and turns the selected fd into a *net.UnixListener (duplicated with
// CLOEXEC, original fd closed). Claim is idempotent: a second call returns the
// already-claimed listener. On error every still-open inherited fd is closed
// exactly once.
func (a *socketActivation) claim(logger *slog.Logger) (*net.UnixListener, error) {
	if a == nil {
		return nil, errors.New("socket activation: nil activation")
	}
	if a.ln != nil {
		return a.ln, nil
	}
	if a.closed {
		return nil, errors.New("socket activation: already closed")
	}
	// Validate every listed descriptor before closing anything so an invalid
	// entry never causes a close of a number that was reused by another
	// goroutine/process.
	for _, fi := range a.fds {
		if !fdIsValid(fi.FD) {
			a.closeAll()
			a.closed = true
			return nil, fmt.Errorf("socket activation: invalid fd %d (%s)", fi.FD, fi.Name)
		}
	}
	sel, err := selectUnixFD(a.fds)
	if err != nil {
		a.closeAll()
		a.closed = true
		return nil, err
	}
	for _, fi := range a.fds {
		if fi.FD == sel.FD {
			continue
		}
		if logger != nil {
			logger.Warn("socket activation: closing unused inherited descriptor",
				slog.Int("fd", fi.FD), slog.String("name", fi.Name))
		}
		a.closeFD(fi.FD)
	}
	a.claimed = true
	f := os.NewFile(uintptr(sel.FD), "systemd-unix")
	if f == nil {
		a.closeFD(sel.FD)
		a.closed = true
		return nil, fmt.Errorf("socket activation: invalid fd %d", sel.FD)
	}
	fl, err := net.FileListener(f)
	// net.FileListener duplicates the descriptor; close the original so the
	// inherited fd number is released (and no child can inherit it).
	_ = f.Close()
	a.markClosed(sel.FD)
	if err != nil {
		a.closeAll()
		a.closed = true
		return nil, fmt.Errorf("socket activation: fd %d (%s): %w", sel.FD, sel.Name, err)
	}
	uln, ok := fl.(*net.UnixListener)
	if !ok {
		_ = fl.Close()
		a.closeAll()
		a.closed = true
		return nil, fmt.Errorf("socket activation: fd %d (%s) is %T, want UNIX stream listener", sel.FD, sel.Name, fl)
	}
	if addr, ok := uln.Addr().(*net.UnixAddr); ok {
		if strings.HasPrefix(addr.Name, "@") || strings.ContainsRune(addr.Name, 0) {
			_ = uln.Close()
			a.closeAll()
			a.closed = true
			return nil, fmt.Errorf("socket activation: abstract-namespace socket %q is not supported", addr.Name)
		}
	}
	uln.SetUnlinkOnClose(false)
	ensureCloexecListener(uln)
	a.ln = uln
	return uln, nil
}

// prepareSocketActivation parses the activation environment and claims the
// selected listener BEFORE any engine process can be spawned. This guarantees
// unselected inherited descriptors are closed and the selected one is replaced
// by a CLOEXEC duplicate, so eager engine children never inherit the daemon's
// listening socket (I-P4). Problems with the config/activation combination are
// reported here as well.
func prepareSocketActivation(root config.Root, logger *slog.Logger) (*socketActivation, error) {
	act, err := loadSocketActivation(logger)
	if err != nil || act == nil {
		return act, err
	}
	if !root.Transports.Unix.Enabled {
		closeActivationFDs(act, logger)
		return nil, errors.New("inherited UNIX listener passed but transports.unix.enabled is false")
	}
	if root.Transports.Unix.MTLSEnabled {
		closeActivationFDs(act, logger)
		return nil, errors.New("mTLS on an activated UNIX socket is not supported in this release")
	}
	if _, err := act.claim(logger); err != nil {
		return nil, err
	}
	return act, nil
}

// fdIsValid reports whether fd currently names an open descriptor.
func fdIsValid(fd int) bool {
	if fd < 0 {
		return false
	}
	_, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFD, 0)
	return errno == 0
}

func (a *socketActivation) markClosed(fd int) {
	if a.fdClosed == nil {
		a.fdClosed = make(map[int]bool)
	}
	a.fdClosed[fd] = true
}

func (a *socketActivation) isClosed(fd int) bool {
	return a.fdClosed != nil && a.fdClosed[fd]
}

// closeFD closes fd at most once and only while it is still a valid
// descriptor, so an error path can never close an fd number that was already
// closed and reused elsewhere.
func (a *socketActivation) closeFD(fd int) {
	if a.isClosed(fd) {
		return
	}
	if fdIsValid(fd) {
		_ = syscall.Close(fd)
	}
	a.markClosed(fd)
}

// closeAll best-effort closes every listed inherited fd not yet closed.
func (a *socketActivation) closeAll() {
	for _, fi := range a.fds {
		a.closeFD(fi.FD)
	}
}

// closeActivationFDs releases inherited fds on a startup error path before the
// transport claimed them. If the transport already claimed the listener, it
// closes that listener (the socket path stays intact; systemd owns it).
func closeActivationFDs(a *socketActivation, logger *slog.Logger) {
	if a == nil || a.closed {
		return
	}
	_ = logger
	if !a.claimed {
		a.closeAll()
		a.closed = true
		return
	}
	if a.ln != nil {
		_ = a.ln.Close()
		a.ln = nil
	}
	a.closed = true
}

// ensureCloexecListener sets FD_CLOEXEC on the listener's descriptor so engine
// children can never inherit it (the net.FileListener duplicate should already
// be close-on-exec; this is belt-and-braces).
func ensureCloexecListener(ln *net.UnixListener) {
	if ln == nil {
		return
	}
	if sc, err := ln.SyscallConn(); err == nil {
		_ = sc.Control(func(fd uintptr) {
			_, _, _ = syscall.Syscall(syscall.SYS_FCNTL, fd, syscall.F_SETFD, syscall.FD_CLOEXEC)
		})
	}
}
