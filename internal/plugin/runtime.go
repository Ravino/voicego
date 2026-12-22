package enginehost

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// processStart approximates the time this process started. Plugin runtime
// directories created after process start belong to a live supervisor (ours or
// a test binary's); only entries with a modification time before this instant
// are candidates for the startup stale reap.
var processStart = time.Now()

// resolveRuntimePluginDir creates and returns <runtimeBase>/plugins (0700).
// runtimeBase is Config.RuntimeBase when set (tests), else
// $XDG_RUNTIME_DIR/voicego when XDG_RUNTIME_DIR is set and usable, else
// os.TempDir()/voicego-<uid>.
func resolveRuntimePluginDir(runtimeBase string) (string, error) {
	base := runtimeBase
	if base == "" {
		if xdg := os.Getenv("XDG_RUNTIME_DIR"); xdg != "" {
			cand := filepath.Join(xdg, "voicego")
			if err := mkdirPrivate(cand); err == nil {
				base = cand
			}
		}
	}
	if base == "" {
		base = filepath.Join(os.TempDir(), fmt.Sprintf("voicego-%d", os.Getuid()))
	}
	if err := mkdirPrivate(base); err != nil {
		return "", fmt.Errorf("enginehost: runtime base %s: %w", base, err)
	}
	plugins := filepath.Join(base, "plugins")
	if err := mkdirPrivate(plugins); err != nil {
		return "", fmt.Errorf("enginehost: plugin runtime dir %s: %w", plugins, err)
	}
	return plugins, nil
}

// resolveIsolatedRuntimePluginDir creates a private per-supervisor plugin
// directory directly under <runtimeBase>. It is used when this supervisor does
// not hold the shared runtime-dir lock, so its go-plugin socket directories
// never live in the shared plugins/ namespace that a later lock holder reaps.
// ReapStaleRuntimeDirs only scans direct plugin-dir* entries of the shared
// plugins dir, so another owner can never reap a live sibling's isolated dir.
// The short "i-" prefix keeps the derived go-plugin UNIX socket path well under
// Linux's 108-byte sun_path limit.
func resolveIsolatedRuntimePluginDir(sharedPluginsDir string) (string, error) {
	base := filepath.Dir(sharedPluginsDir)
	dir, err := os.MkdirTemp(base, "i-")
	if err != nil {
		return "", fmt.Errorf("enginehost: isolated plugin runtime dir: %w", err)
	}
	if err := mkdirPrivate(dir); err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("enginehost: isolated plugin runtime dir %s: %w", dir, err)
	}
	return dir, nil
}

// mkdirPrivate creates dir with mode 0700 and verifies it is a real directory
// owned by our uid. A pre-existing directory owned by us is tightened to 0700;
// a symlink, non-directory, or foreign-owned directory is rejected so plugin
// sockets can never be placed under a directory another user controls.
func mkdirPrivate(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("not a real directory")
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("stat: missing uid")
	}
	if int(st.Uid) != os.Getuid() {
		return fmt.Errorf("owned by uid %d, want %d", st.Uid, os.Getuid())
	}
	if fi.Mode().Perm() != 0o700 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return fmt.Errorf("chmod 0700: %w", err)
		}
	}
	return nil
}

// acquireRuntimeLock takes an exclusive non-blocking flock on
// <pluginsDir>/.lock. The lock is held for the supervisor's lifetime (released
// when the fd is closed at Shutdown or process death) and proves this
// supervisor is the sole owner of the shared plugin runtime directory for
// reaping purposes. Returns (nil, false, nil) when another live owner holds the
// lock; the caller then skips stale reaping.
func acquireRuntimeLock(pluginsDir string) (*os.File, bool, error) {
	lockPath := filepath.Join(pluginsDir, ".lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, false, fmt.Errorf("enginehost: open runtime lock %s: %w", lockPath, err)
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, false, err
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, false, fmt.Errorf("enginehost: runtime lock %s is not a regular file", lockPath)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		_ = f.Close()
		return nil, false, fmt.Errorf("enginehost: runtime lock %s owned by uid %d", lockPath, st.Uid)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if err == syscall.EWOULDBLOCK || err == syscall.EAGAIN {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("enginehost: flock %s: %w", lockPath, err)
	}
	return f, true, nil
}

// releaseRuntimeLock closes the lock fd (releasing the flock). Safe on nil.
func releaseRuntimeLock(f *os.File) {
	if f == nil {
		return
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	_ = f.Close()
}

// ReapStaleRuntimeDirs removes stale go-plugin socket directories
// (plugin-dir*) and per-generation reconcile directories (g-*) under the
// runtime plugin dir. Reaping only happens while this
// supervisor holds the runtime-dir ownership lock, so a live sibling daemon
// sharing the same runtime base (a different socket path, TCP-only instance, or
// the /tmp fallback) can never have its plugin-dir* removed. Safety rules:
// never follow symlinks, only remove real directories owned by our uid that are
// not tracked by this supervisor and have a modification time older than this
// process start; any error is ignored per entry.
func (s *Supervisor) ReapStaleRuntimeDirs() {
	if s == nil {
		return
	}
	s.mu.RLock()
	dir := s.runtimePluginDir
	locked := s.runtimeLock != nil
	s.mu.RUnlock()
	if dir == "" {
		return
	}
	if !locked {
		s.log.Debug("skipping stale plugin runtime dir reap: runtime dir owned by another live process",
			"dir", dir)
		return
	}
	reapStalePluginDirs(dir, processStart, s.socketDirs, s.log)
}

func reapStalePluginDirs(dir string, before time.Time, tracked *socketDirTracker, log interface {
	Debug(string, ...any)
}) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var removed []string
	uid := os.Getuid()
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "plugin-dir") && !strings.HasPrefix(name, "g-") {
			continue
		}
		full := filepath.Join(dir, name)
		if tracked != nil && tracked.contains(full) {
			continue // our own live socket directory (never reap)
		}
		fi, err := os.Lstat(full)
		if err != nil {
			continue
		}
		// Never follow or remove symlinks; require a real directory.
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			continue
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != uid {
			continue
		}
		if !fi.ModTime().Before(before) {
			continue
		}
		if err := os.RemoveAll(full); err == nil {
			removed = append(removed, full)
			if log != nil {
				log.Debug("reaped stale plugin runtime dir", "dir", full)
			}
		}
	}
	return removed
}
