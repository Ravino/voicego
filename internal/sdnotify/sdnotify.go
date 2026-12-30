// Package sdnotify implements the small subset of systemd's sd_notify(3)
// protocol voicegod needs: READY=1, STOPPING=1 and WATCHDOG=1. It is stdlib
// only and has no global mutable state.
package sdnotify

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// notifyTimeout bounds one notification send so a stalled or invalid socket
// can never block startup or shutdown. ADR-0022 §2.4 raises it from 100ms to
// 1s so a keepalive write is not lost to brief host scheduling starvation
// (still bounded; applies to all notifications).
const notifyTimeout = 1 * time.Second

// Watchdog interval clamp bounds (contract §2.1).
const (
	minWatchdogInterval = 100 * time.Millisecond
	maxWatchdogInterval = 30 * time.Second
)

// Notify sends state (e.g. "READY=1") to $NOTIFY_SOCKET. It is best-effort: a
// missing socket (NOTIFY_SOCKET unset, or the socket path does not exist /
// refuses the datagram) returns (false, nil); a real write error is returned
// with sent=false, always bounded by a short write deadline.
func Notify(state string) (sent bool, err error) {
	sock := os.Getenv("NOTIFY_SOCKET")
	if sock == "" {
		return false, nil
	}
	if err := NotifyTo(sock, state); err != nil {
		if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED) ||
			errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.ENOTDIR) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// NotifyTo sends state to an explicit unixgram socket path. Names beginning
// with '@' map to the Linux abstract namespace. Each line of a multi-line
// state string is sent verbatim; an empty state sends nothing.
func NotifyTo(socketPath, state string) error {
	if socketPath == "" {
		return errors.New("sdnotify: empty socket path")
	}
	if state == "" {
		return nil
	}
	name := socketPath
	if strings.HasPrefix(name, "@") {
		name = "\x00" + name[1:]
	}
	addr := &net.UnixAddr{Name: name, Net: "unixgram"}
	conn, err := net.DialUnix("unixgram", nil, addr)
	if err != nil {
		return fmt.Errorf("sdnotify: dial %s: %w", socketPath, err)
	}
	defer conn.Close()
	if err := conn.SetWriteDeadline(time.Now().Add(notifyTimeout)); err != nil {
		return fmt.Errorf("sdnotify: deadline: %w", err)
	}
	if _, err := conn.Write([]byte(strings.TrimRight(state, "\n"))); err != nil {
		return fmt.Errorf("sdnotify: write: %w", err)
	}
	return nil
}

// Watchdog returns the keepalive interval (WATCHDOG_USEC/2) and true when the
// environment requests a watchdog for this pid. WATCHDOG_PID, if set, must
// equal os.Getpid(). The interval is clamped to [100ms, 30s]. Malformed or
// missing values disable the watchdog.
func Watchdog() (interval time.Duration, enabled bool) {
	usecStr := strings.TrimSpace(os.Getenv("WATCHDOG_USEC"))
	if usecStr == "" {
		return 0, false
	}
	if pidStr := strings.TrimSpace(os.Getenv("WATCHDOG_PID")); pidStr != "" {
		pid, err := strconv.Atoi(pidStr)
		if err != nil || pid != os.Getpid() {
			return 0, false
		}
	}
	usec, err := strconv.ParseInt(usecStr, 10, 64)
	if err != nil || usec <= 0 {
		return 0, false
	}
	// usec/2 microseconds; avoid time.Duration (ns) overflow (max ~292 years
	// but keep a generous guard against huge parse values).
	if usec > int64(maxWatchdogInterval)*2/int64(time.Microsecond) {
		usec = int64(maxWatchdogInterval) * 2 / int64(time.Microsecond)
	}
	d := time.Duration(usec/2) * time.Microsecond
	if d < minWatchdogInterval {
		d = minWatchdogInterval
	}
	if d > maxWatchdogInterval {
		d = maxWatchdogInterval
	}
	return d, true
}
