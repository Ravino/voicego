package pluginmgr

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// resolveContainedPath validates rel as a local relative path and returns the
// cleaned path joined under dir. Absolute paths, empty paths and traversal
// outside dir are rejected; callers must not touch the filesystem before this
// check passes.
func resolveContainedPath(dir, rel string) (string, error) {
	if dir == "" {
		return "", validationf("base directory is empty for path %q", rel)
	}
	if rel == "" || strings.ContainsAny(rel, "\\\x00") {
		return "", validationf("path %q is not a local relative path", rel)
	}
	local := filepath.FromSlash(rel)
	if !filepath.IsLocal(local) {
		return "", validationf("path %q is not a local relative path", rel)
	}
	base := filepath.Clean(dir)
	full := filepath.Clean(filepath.Join(base, local))
	inside, err := filepath.Rel(base, full)
	if err != nil || inside == "." || inside == ".." || !filepath.IsLocal(inside) {
		return "", validationf("path %q escapes directory %s", rel, dir)
	}
	return full, nil
}

// lstatContainedRegular resolves rel under dir and stats it without following
// symbolic links on any component below dir. It requires every intermediate
// component to be a real directory and the final component to be a regular
// file. Missing paths return an error matching os.ErrNotExist.
func lstatContainedRegular(dir, rel string) (string, os.FileInfo, error) {
	full, err := resolveContainedPath(dir, rel)
	if err != nil {
		return "", nil, err
	}
	base := filepath.Clean(dir)
	resolvedBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		return "", nil, err
	}
	inside, err := filepath.Rel(base, full)
	if err != nil {
		return "", nil, validationf("path %q escapes directory %s", rel, dir)
	}
	parts := strings.Split(filepath.ToSlash(inside), "/")
	cur := resolvedBase
	for i, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "", nil, validationf("path %q contains an unsafe component", rel)
		}
		cur = filepath.Join(cur, part)
		fi, lerr := os.Lstat(cur)
		if lerr != nil {
			return "", nil, lerr
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", nil, validationf("path %q traverses symbolic link %s", rel, cur)
		}
		if i == len(parts)-1 {
			if !fi.Mode().IsRegular() {
				return "", nil, validationf("path %q is not a regular file (%s)", rel, cur)
			}
			return filepath.Join(base, filepath.FromSlash(inside)), fi, nil
		}
		if !fi.IsDir() {
			return "", nil, validationf("path %q traverses non-directory %s", rel, cur)
		}
	}
	return "", nil, validationf("path %q is invalid", rel)
}

// maxContainedReadSize bounds contained regular file reads (config
// templates, manifests, signatures and configs). Archive entries may be
// larger, but these metadata files are at most 1 MiB.
const maxContainedReadSize = 1 << 20

// readContainedRegular reads rel below dir only after confirming it is a
// local path whose components are symlink-free real directories and whose
// final component is a regular file opened with O_NOFOLLOW. Reads are bounded
// by maxContainedReadSize.
func readContainedRegular(dir, rel string) ([]byte, error) {
	full, _, err := lstatContainedRegular(dir, rel)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(full, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, validationf("path %q is not a regular file", rel)
	}
	if fi.Size() > maxContainedReadSize {
		return nil, validationf("path %q exceeds size limit %d", rel, maxContainedReadSize)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxContainedReadSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxContainedReadSize {
		return nil, validationf("path %q exceeds size limit %d", rel, maxContainedReadSize)
	}
	return data, nil
}

// readRegularFileInDir reads a contained regular file; a missing path is
// reported as (nil, false, nil), while traversal, symlink escape and I/O
// errors are returned to the caller instead of being read.
func readRegularFileInDir(dir, rel string) ([]byte, bool, error) {
	data, err := readContainedRegular(dir, rel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return data, true, nil
}
