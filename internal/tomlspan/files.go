package tomlspan

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// ErrUnsafeTarget marks a target that policy refuses to modify (non-regular
// file, unsafe mode bits, broken symlink).
var ErrUnsafeTarget = errors.New("tomlspan: unsafe target")

// Target is the inspected state of a configuration file target.
type Target struct {
	Logical  string // caller's absolute logical path (symlink preserved)
	Resolved string // symlink-resolved regular file path that is written
	Exists   bool
	Mode     os.FileMode // permission bits when Exists
	Data     []byte
	SHA256   string
}

// InspectTarget resolves path (following symlinks to the final regular file)
// and validates it. Missing targets are allowed: their parent symlinks are
// resolved and Exists is false. Existing non-regular files, broken symlinks
// and files with group/other write bits are rejected with ErrUnsafeTarget.
func InspectTarget(path string) (Target, error) {
	if strings.TrimSpace(path) == "" {
		return Target{}, fmt.Errorf("%w: empty path", ErrUnsafeTarget)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return Target{}, fmt.Errorf("tomlspan: resolve %s: %w", path, err)
	}
	abs = filepath.Clean(abs)
	t := Target{Logical: abs}
	_, lerr := os.Lstat(abs)
	switch {
	case lerr == nil:
		resolved, err := filepath.EvalSymlinks(abs)
		if err != nil {
			return Target{}, fmt.Errorf("%w: %s: %v", ErrUnsafeTarget, abs, err)
		}
		fi, err := os.Stat(resolved)
		if err != nil {
			return Target{}, fmt.Errorf("%w: %s: %v", ErrUnsafeTarget, abs, err)
		}
		if !fi.Mode().IsRegular() {
			return Target{}, fmt.Errorf("%w: %s is not a regular file", ErrUnsafeTarget, abs)
		}
		if fi.Mode().Perm()&0o022 != 0 {
			return Target{}, fmt.Errorf("%w: %s has unsafe mode %04o (group/world writable)", ErrUnsafeTarget, abs, fi.Mode().Perm())
		}
		data, err := os.ReadFile(resolved)
		if err != nil {
			return Target{}, fmt.Errorf("tomlspan: read %s: %w", abs, err)
		}
		t.Resolved = resolved
		t.Exists = true
		t.Mode = fi.Mode().Perm()
		t.Data = data
		t.SHA256 = SHA256Hex(data)
		return t, nil
	case errors.Is(lerr, fs.ErrNotExist):
		t.Resolved = resolveMissingPath(abs)
		return t, nil
	default:
		return Target{}, fmt.Errorf("tomlspan: stat %s: %w", abs, lerr)
	}
}

func resolveMissingPath(abs string) string {
	dir := filepath.Dir(abs)
	base := filepath.Base(abs)
	var suffix []string
	suffix = append(suffix, base)
	cur := dir
	for {
		if _, err := os.Lstat(cur); err == nil {
			if resolved, err := filepath.EvalSymlinks(cur); err == nil {
				parts := make([]string, 0, len(suffix)+1)
				parts = append(parts, resolved)
				for i := len(suffix) - 1; i >= 0; i-- {
					parts = append(parts, suffix[i])
				}
				return filepath.Join(parts...)
			}
			return abs
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		suffix = append(suffix, filepath.Base(cur))
		cur = parent
	}
}

// SHA256Hex returns the lowercase hex SHA-256 of data.
func SHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// WriteTempFile writes data to a same-directory temporary file named
// .<base>.voicego-tmp-<rand> with the given mode, fsyncs it, and returns the
// temp path. The caller renames it into place with RenameReplace.
func WriteTempFile(resolved string, data []byte, mode os.FileMode) (string, error) {
	dir := filepath.Dir(resolved)
	base := filepath.Base(resolved)
	var lastErr error
	for attempt := 0; attempt < 8; attempt++ {
		var rnd [8]byte
		if _, err := rand.Read(rnd[:]); err != nil {
			return "", fmt.Errorf("tomlspan: random temp name: %w", err)
		}
		tmp := filepath.Join(dir, "."+base+".voicego-tmp-"+hex.EncodeToString(rnd[:]))
		f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
		if err != nil {
			if errors.Is(err, fs.ErrExist) {
				lastErr = err
				continue
			}
			return "", fmt.Errorf("tomlspan: create temp %s: %w", tmp, err)
		}
		cleanup := func() {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
		if mode == 0 {
			mode = 0o600
		}
		if err := f.Chmod(mode.Perm()); err != nil {
			cleanup()
			return "", fmt.Errorf("tomlspan: chmod temp %s: %w", tmp, err)
		}
		if _, err := f.Write(data); err != nil {
			cleanup()
			return "", fmt.Errorf("tomlspan: write temp %s: %w", tmp, err)
		}
		if err := f.Sync(); err != nil {
			cleanup()
			return "", fmt.Errorf("tomlspan: fsync temp %s: %w", tmp, err)
		}
		if err := f.Close(); err != nil {
			_ = os.Remove(tmp)
			return "", fmt.Errorf("tomlspan: close temp %s: %w", tmp, err)
		}
		return tmp, nil
	}
	return "", fmt.Errorf("tomlspan: could not allocate temp file in %s: %v", dir, lastErr)
}

// RenameReplace atomically renames tmp over resolved and fsyncs the parent
// directory.
func RenameReplace(tmp, resolved string) error {
	if err := os.Rename(tmp, resolved); err != nil {
		return fmt.Errorf("tomlspan: rename %s -> %s: %w", tmp, resolved, err)
	}
	if err := SyncDir(filepath.Dir(resolved)); err != nil {
		return err
	}
	return nil
}

// WriteFileAtomic writes data atomically to resolved (temp + fsync + rename
// + directory fsync) with the exact permission bits mode.
func WriteFileAtomic(resolved string, data []byte, mode os.FileMode) error {
	tmp, err := WriteTempFile(resolved, data, mode)
	if err != nil {
		return err
	}
	if err := RenameReplace(tmp, resolved); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// SyncDir fsyncs a directory so renames/removals are durable.
func SyncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("tomlspan: open dir %s: %w", dir, err)
	}
	defer f.Close()
	if err := f.Sync(); err != nil {
		// Some filesystems return EINVAL for directory fsync; treat only that
		// as non-fatal.
		if errors.Is(err, syscall.EINVAL) {
			return nil
		}
		return fmt.Errorf("tomlspan: fsync dir %s: %w", dir, err)
	}
	return nil
}

// ModeString renders permission bits as a four-digit octal string.
func ModeString(mode os.FileMode) string {
	return fmt.Sprintf("%04o", mode.Perm())
}
