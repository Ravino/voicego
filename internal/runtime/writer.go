package runtime

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

const maxRuntimeFileBytes = 4 << 20

// WriteRuntime atomically writes dir/runtime.json (schema 1) after ensuring
// dir is a private 0700 directory. It normalizes nil slices to empty JSON
// arrays; the caller owns all timestamps/fields.
func WriteRuntime(dir string, rt *RuntimeFile) error {
	if dir == "" {
		return fmt.Errorf("runtime: empty runtime dir")
	}
	if err := EnsureRuntimeDir(dir); err != nil {
		return err
	}
	return WriteRuntimeFile(RuntimeFilePath(dir), rt)
}

// WriteRuntimeFile atomically writes the runtime status file at path:
// ensure 0700 parent, create temp `.runtime.json.tmp-<rand>` in the same
// directory (0600), write pretty JSON, fsync file, close, rename over path,
// fsync parent directory. On any error the temp file is removed.
func WriteRuntimeFile(path string, rt *RuntimeFile) error {
	if path == "" {
		return fmt.Errorf("runtime: empty runtime file path")
	}
	if rt == nil {
		return fmt.Errorf("runtime: nil runtime file")
	}
	dir := filepath.Dir(path)
	if err := EnsureRuntimeDir(dir); err != nil {
		return err
	}

	out := *rt
	if out.SchemaVersion == 0 {
		out.SchemaVersion = SchemaVersion
	}
	if out.SchemaVersion != SchemaVersion {
		return fmt.Errorf("runtime: unsupported schema_version %d (want %d)", out.SchemaVersion, SchemaVersion)
	}
	normalizeRuntimeSlices(&out)

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(&out); err != nil {
		return fmt.Errorf("runtime: encode runtime file: %w", err)
	}

	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("runtime: create temp runtime file in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return fmt.Errorf("runtime: chmod temp runtime file: %w", err)
	}
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		return fmt.Errorf("runtime: write temp runtime file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("runtime: fsync temp runtime file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("runtime: close temp runtime file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("runtime: rename temp runtime file to %s: %w", path, err)
	}
	cleanup = false
	if err := fsyncDir(dir); err != nil {
		return fmt.Errorf("runtime: fsync runtime dir %s: %w", dir, err)
	}
	return nil
}

func normalizeRuntimeSlices(rt *RuntimeFile) {
	if rt.LoadedDropinDirs == nil {
		rt.LoadedDropinDirs = []string{}
	}
	if rt.SearchDirs == nil {
		rt.SearchDirs = []string{}
	}
	if rt.Engines == nil {
		rt.Engines = []EngineRuntime{}
	}
	if rt.LastReload != nil {
		lr := *rt.LastReload
		if lr.Changed == nil {
			lr.Changed = []string{}
		}
		if lr.Errors == nil {
			lr.Errors = []Diagnostic{}
		}
		if lr.Warnings == nil {
			lr.Warnings = []Diagnostic{}
		}
		if lr.RestartRequired == nil {
			lr.RestartRequired = []string{}
		}
		if lr.RestartRequiredFiles == nil {
			lr.RestartRequiredFiles = []string{}
		}
		rt.LastReload = &lr
	}
}

func fsyncDir(dir string) error {
	fd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer syscall.Close(fd)
	return syscall.Fsync(fd)
}

// RemoveRuntime removes dir/runtime.json only when its recorded pid and
// start_time_ticks still match (best-effort graceful shutdown removal). It is
// a convenience wrapper around RemoveRuntimeFile.
func RemoveRuntime(dir string, pid int, startTimeTicks uint64) (bool, error) {
	if dir == "" {
		return false, fmt.Errorf("runtime: empty runtime dir")
	}
	return RemoveRuntimeFile(RuntimeFilePath(dir), pid, startTimeTicks)
}

// RemoveRuntimeFile removes path only if it is a regular file (not a symlink)
// containing our pid and start_time_ticks. Missing file returns (false, nil);
// content belonging to another process or unsafe file type leaves it untouched
// and returns (false, nil) for mismatch or an error for unsafe/unreadable.
func RemoveRuntimeFile(path string, pid int, startTimeTicks uint64) (bool, error) {
	if path == "" {
		return false, fmt.Errorf("runtime: empty runtime file path")
	}
	if pid <= 0 {
		return false, fmt.Errorf("runtime: invalid pid %d", pid)
	}
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return false, nil
		}
		if errors.Is(err, syscall.ELOOP) {
			return false, fmt.Errorf("%w: %s is a symlink", ErrUnsafeRuntimeFile, path)
		}
		return false, fmt.Errorf("runtime: open %s: %w", path, err)
	}
	f := os.NewFile(uintptr(fd), path)
	// f owns fd now; Close below.
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return false, fmt.Errorf("runtime: stat %s: %w", path, err)
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return false, fmt.Errorf("%w: %s is not a regular file", ErrUnsafeRuntimeFile, path)
	}
	data, err := readLimited(f)
	_ = f.Close()
	if err != nil {
		return false, fmt.Errorf("runtime: read %s: %w", path, err)
	}
	var rt RuntimeFile
	if err := json.Unmarshal(data, &rt); err != nil {
		return false, nil // not our parseable runtime file: leave it
	}
	if rt.PID != pid || rt.StartTimeTicks != startTimeTicks {
		return false, nil
	}
	// Mitigate replace-after-read: only unlink if path still names the inode
	// we inspected (a racing writer can still replace between check and unlink;
	// the daemon's single runtime-dir limitation is documented in ADR-0017).
	cur, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("runtime: lstat %s: %w", path, err)
	}
	if !os.SameFile(fi, cur) {
		return false, nil
	}
	if err := os.Remove(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("runtime: remove %s: %w", path, err)
	}
	return true, nil
}

func readLimited(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxRuntimeFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxRuntimeFileBytes {
		return nil, fmt.Errorf("runtime file exceeds %d bytes", maxRuntimeFileBytes)
	}
	return data, nil
}
