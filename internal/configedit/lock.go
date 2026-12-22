package configedit

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Lock is a held flock on $XDG_STATE_HOME/voicego/mutation.lock.
type Lock struct {
	path string
	f    *os.File
}

const lockTimeoutReadOnly = 200 * time.Millisecond

// AcquireLock takes the single voicego mutation lock. timeout <= 0 makes the
// acquisition non-blocking; a positive timeout retries up to timeout before
// reporting busy. The lock file is created 0600 with O_NOFOLLOW and must be a
// regular file.
func AcquireLock(path string, timeout time.Duration) (*Lock, error) {
	if path == "" {
		return nil, errf(ExitOperational, "lock", "empty lock path")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, wrapErr(ExitOperational, "lock", err, "create state directory %s", dir)
	}
	// Tighten a newly created directory when umask allowed more.
	if fi, err := os.Lstat(dir); err == nil && fi.IsDir() && fi.Mode().Perm()&0o077 != 0 && fi.Mode().Perm()&0o022 == 0 {
		// Preserve 0755-like directories; only correct clearly private roots.
		if fi.Mode().Perm() == 0o700 || fi.Mode().Perm() == 0o750 || fi.Mode().Perm() == 0o755 {
			_ = os.Chmod(dir, 0o700)
		}
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, wrapErr(ExitOperational, "lock", err, "open lock file %s", path)
	}
	cleanup := func() { _ = f.Close() }
	fi, err := f.Stat()
	if err != nil {
		cleanup()
		return nil, wrapErr(ExitOperational, "lock", err, "stat lock file %s", path)
	}
	if !fi.Mode().IsRegular() {
		cleanup()
		return nil, errf(ExitConflict, "lock", "lock file %s is not a regular file", path)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		if err := f.Chmod(0o600); err != nil {
			cleanup()
			return nil, wrapErr(ExitOperational, "lock", err, "chmod lock file %s", path)
		}
	}
	deadline := time.Now().Add(timeout)
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			cleanup()
			return nil, wrapErr(ExitOperational, "lock", err, "flock %s", path)
		}
		if timeout <= 0 || time.Now().After(deadline) {
			pid := readPID(f)
			cleanup()
			if pid != "" {
				return nil, errf(ExitConflict, "lock", "another voicego operation is running (pid %s)", pid)
			}
			return nil, errf(ExitConflict, "lock", "another voicego operation is running")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := f.Truncate(0); err != nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		cleanup()
		return nil, wrapErr(ExitOperational, "lock", err, "truncate lock file %s", path)
	}
	if _, err := f.WriteAt([]byte(fmt.Sprintf("%d\n", os.Getpid())), 0); err != nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		cleanup()
		return nil, wrapErr(ExitOperational, "lock", err, "write pid to lock file %s", path)
	}
	return &Lock{path: path, f: f}, nil
}

func readPID(f *os.File) string {
	buf := make([]byte, 64)
	n, err := f.ReadAt(buf, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return ""
	}
	s := strings.TrimSpace(string(buf[:n]))
	if s == "" {
		return ""
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return ""
		}
	}
	return s
}

// Release unlocks and closes the lock file. The file itself is kept so that
// concurrent openers never race on lock inode identity.
func (l *Lock) Release() {
	if l == nil || l.f == nil {
		return
	}
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	_ = l.f.Close()
	l.f = nil
}

// Path returns the lock file path.
func (l *Lock) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

// acquireServiceLock acquires the service lock. timeout == -1 selects the
// read-only 200ms retry policy; other values are passed through.
func (s *Service) acquireServiceLock(timeout time.Duration) (*Lock, error) {
	if timeout == -1 {
		timeout = lockTimeoutReadOnly
	}
	return AcquireLock(s.paths().MutationLock(), timeout)
}
