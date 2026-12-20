// Package logfile implements a small, stdlib-only size-based rotating log
// writer for the voicegod daemon.
//
// The Writer appends to a single active file (mode 0600, O_APPEND) and, when a
// write would take the active file past its configured size limit, rotates it
// to <path>.1, shifting older generations up to <path>.<keep>. keep == 0
// creates no rotated copies: the previous active file is discarded on rotation
// and pre-existing <path>.N files (for example left behind after lowering
// keep) are left untouched for the operator to remove.
//
// If a rotation cannot reopen the active file (parent removed, EACCES, ...),
// the affected Write returns the error and the writer stays open: each later
// Write retries the reopen once, with no internal busy loop, so logging
// recovers on its own once the filesystem is repaired.
//
// Security posture: the active file (and every rotation target) must be a
// regular file; symlinks are never followed. The final component is opened
// with O_NOFOLLOW (and O_NONBLOCK so a raced FIFO cannot block the open) and
// verified with fstat; parent directories are NOT created (the operator or
// packaging owns the directory and its permissions).
package logfile

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"sync"
	"syscall"
)

// Writer is a concurrency-safe rotating file writer implementing io.Writer.
// All state is guarded by mu; Write/Close are safe for concurrent use.
type Writer struct {
	mu sync.Mutex

	path     string
	maxBytes int64
	keep     int

	f      *os.File
	size   int64
	closed bool
}

// New opens (creating if needed) path for append and returns a rotating
// Writer that rotates once a write would exceed maxBytes. keep is the number
// of rotated files to retain (0..N). keep == 0 retains no rotated copies and,
// on rotation, removes the previous active file without touching pre-existing
// <path>.N files. The active file is created with mode 0600 and any
// pre-existing active file is chmod'ed to 0600. The parent directory must
// already exist.
func New(path string, maxBytes int64, keep int) (*Writer, error) {
	if path == "" {
		return nil, errors.New("logfile: empty log path")
	}
	if maxBytes <= 0 {
		return nil, fmt.Errorf("logfile: maxBytes must be > 0, got %d", maxBytes)
	}
	if keep < 0 {
		return nil, fmt.Errorf("logfile: keep must be >= 0, got %d", keep)
	}
	f, size, err := openRegularAppend(path)
	if err != nil {
		return nil, err
	}
	return &Writer{
		path:     path,
		maxBytes: maxBytes,
		keep:     keep,
		f:        f,
		size:     size,
	}, nil
}

// openRegularAppend opens path for append as a regular file, refusing symlinks
// and non-regular files. The returned size is the existing file size.
func openRegularAppend(path string) (*os.File, int64, error) {
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return nil, 0, fmt.Errorf("logfile: %s is a symlink (refusing to follow)", path)
		}
		if !fi.Mode().IsRegular() {
			return nil, 0, fmt.Errorf("logfile: %s is not a regular file", path)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, 0, fmt.Errorf("logfile: stat %s: %w", path, err)
	}

	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, 0, fmt.Errorf("logfile: open %s: %w", path, err)
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, fmt.Errorf("logfile: fstat %s: %w", path, err)
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, 0, fmt.Errorf("logfile: %s is not a regular file", path)
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return nil, 0, fmt.Errorf("logfile: chmod %s: %w", path, err)
	}
	return f, fi.Size(), nil
}

func rotationPath(path string, n int) string {
	return path + "." + strconv.Itoa(n)
}

// checkRegularOrAbsent verifies path is absent or a regular non-symlink file.
func checkRegularOrAbsent(path string) error {
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("logfile: lstat %s: %w", path, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("logfile: %s is a symlink", path)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("logfile: %s is not a regular file", path)
	}
	return nil
}

// moveRegular renames src to dst, skipping a missing src. Both src and dst
// (when present) must be regular files; symlinks are rejected.
func moveRegular(src, dst string) error {
	fi, err := os.Lstat(src)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("logfile: lstat %s: %w", src, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("logfile: %s is a symlink", src)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("logfile: %s is not a regular file", src)
	}
	if err := checkRegularOrAbsent(dst); err != nil {
		return err
	}
	if err := os.Rename(src, dst); err != nil {
		return fmt.Errorf("logfile: rename %s -> %s: %w", src, dst, err)
	}
	return nil
}

// rotateLocked closes the active file, shifts rotated generations and reopens
// a fresh active file. If the reopen fails the writer is left with f == nil
// and closed == false; Write retries the reopen on the next call. The rotation
// error is returned alongside (or instead of) the reopen error.
func (w *Writer) rotateLocked() error {
	if w.f != nil {
		_ = w.f.Close()
		w.f = nil
	}
	w.size = 0

	var rotErr error
	if w.keep == 0 {
		if err := os.Remove(w.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			rotErr = fmt.Errorf("logfile: remove %s: %w", w.path, err)
		}
	} else {
		oldest := rotationPath(w.path, w.keep)
		if err := checkRegularOrAbsent(oldest); err != nil {
			rotErr = err
		} else if err := os.Remove(oldest); err != nil && !errors.Is(err, os.ErrNotExist) {
			rotErr = fmt.Errorf("logfile: remove %s: %w", oldest, err)
		}
		if rotErr == nil {
			for i := w.keep - 1; i >= 1; i-- {
				if err := moveRegular(rotationPath(w.path, i), rotationPath(w.path, i+1)); err != nil {
					rotErr = err
					break
				}
			}
		}
		if rotErr == nil {
			rotErr = moveRegular(w.path, rotationPath(w.path, 1))
		}
	}

	f, size, openErr := openRegularAppend(w.path)
	if openErr != nil {
		if rotErr != nil {
			return fmt.Errorf("logfile: rotate %s: %v (reopen failed: %w)", w.path, rotErr, openErr)
		}
		return fmt.Errorf("logfile: reopen after rotate %s: %w", w.path, openErr)
	}
	w.f = f
	w.size = size
	if rotErr != nil {
		return fmt.Errorf("logfile: rotate %s: %w", w.path, rotErr)
	}
	return nil
}

// ensureOpenLocked reopens the active file after a failed rotation reopen.
// It performs at most one open attempt; callers decide whether to write again.
func (w *Writer) ensureOpenLocked() error {
	if w.f != nil {
		return nil
	}
	f, size, err := openRegularAppend(w.path)
	if err != nil {
		return fmt.Errorf("logfile: reopen %s: %w", w.path, err)
	}
	w.f = f
	w.size = size
	return nil
}

// Write appends p to the active file, rotating first when the write would
// exceed the configured maximum. It is safe for concurrent use. After a failed
// rotation reopen, each Write makes one reopen attempt (never a busy loop) and
// returns the open error until the filesystem recovers; only Write on a closed
// Writer returns os.ErrClosed.
func (w *Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return 0, fmt.Errorf("logfile: write after close: %w", os.ErrClosed)
	}
	if len(p) == 0 {
		return 0, nil
	}
	if err := w.ensureOpenLocked(); err != nil {
		return 0, err
	}
	if w.size > 0 && w.size+int64(len(p)) > w.maxBytes {
		if err := w.rotateLocked(); err != nil {
			return 0, err
		}
	}
	n, err := w.f.Write(p)
	if n > 0 {
		w.size += int64(n)
	}
	if err == nil && n < len(p) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return n, fmt.Errorf("logfile: write %s: %w", w.path, err)
	}
	return n, nil
}

// Close closes the active file. It is idempotent and safe for concurrent use
// with Write.
func (w *Writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return nil
	}
	w.closed = true
	if w.f == nil {
		return nil
	}
	err := w.f.Close()
	w.f = nil
	if err != nil {
		return fmt.Errorf("logfile: close %s: %w", w.path, err)
	}
	return nil
}
