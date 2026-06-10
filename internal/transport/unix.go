package transport

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
)

// UnixTransport is a UNIX domain socket listener. It owns the socket-file
// housekeeping that used to live in cmd/voicegod/main.go: it creates the
// containing directory (0o755), removes a stale socket left by a crashed
// previous run, binds the listener, tightens the socket file to 0o600, and
// unlinks the socket file on Close.
//
// The configured path is taken verbatim. Env-var expansion of the path is
// the config package's job (config.Load runs os.ExpandEnv once); this
// transport does NOT expand again, so a literal "$VAR" in path stays literal.
type UnixTransport struct {
	path string

	mu       sync.Mutex
	listener net.Listener
	closed   bool
}

// NewUnix constructs a UNIX transport bound to path on Listen. path must be
// the already-env-expanded absolute socket path.
func NewUnix(path string) *UnixTransport {
	return &UnixTransport{path: path}
}

// Listen creates the socket directory, clears any stale socket file, binds
// the listener, and chmods the socket to 0o600. A chmod failure is not
// fatal (some filesystems reject it) but is surfaced as an error so the
// caller can decide; the listener is left open in that case for the caller
// to Close.
func (t *UnixTransport) Listen(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if t.path == "" {
		return errors.New("transport: unix: empty socket path")
	}

	if err := os.MkdirAll(filepath.Dir(t.path), 0o755); err != nil {
		return fmt.Errorf("transport: unix: mkdir socket dir: %w", err)
	}
	// A socket file left behind by a crashed previous run would make
	// net.Listen fail with EADDRINUSE; remove it first. A missing file is
	// fine, so only a non-ErrNotExist error is propagated.
	if err := os.Remove(t.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("transport: unix: remove stale socket %s: %w", t.path, err)
	}

	lc := &net.ListenConfig{}
	ln, err := lc.Listen(ctx, "unix", t.path)
	if err != nil {
		return fmt.Errorf("transport: unix: listen %s: %w", t.path, err)
	}

	if err := os.Chmod(t.path, 0o600); err != nil {
		_ = ln.Close()
		return fmt.Errorf("transport: unix: chmod socket %s: %w", t.path, err)
	}

	t.mu.Lock()
	t.listener = ln
	t.mu.Unlock()
	return nil
}

// Accept returns one accepted connection. Before Listen it returns an error
// wrapping net.ErrClosed so callers never block on an unbound transport.
func (t *UnixTransport) Accept() (net.Conn, error) {
	t.mu.Lock()
	ln := t.listener
	t.mu.Unlock()
	if ln == nil {
		return nil, fmt.Errorf("transport: unix: accept before listen: %w", net.ErrClosed)
	}
	return ln.Accept()
}

// Close closes the listener and unlinks the socket file. Idempotent.
func (t *UnixTransport) Close() error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.closed = true
	ln := t.listener
	t.mu.Unlock()

	var err error
	if ln != nil {
		if cerr := ln.Close(); cerr != nil && !errors.Is(cerr, net.ErrClosed) {
			err = fmt.Errorf("transport: unix: close listener: %w", cerr)
		}
	}
	// Unlink the socket file. net.UnixListener.Close already removes the
	// socket when it was created with Listen and Unlink semantics, but we
	// remove explicitly so the file is gone even if the listener was never
	// successfully bound or the runtime's unlink-on-close didn't fire.
	if rerr := os.Remove(t.path); rerr != nil && !errors.Is(rerr, os.ErrNotExist) && err == nil {
		err = fmt.Errorf("transport: unix: remove socket %s: %w", t.path, rerr)
	}
	return err
}

// Name returns "unix".
func (t *UnixTransport) Name() string { return "unix" }

// Addr returns the bound socket path (the configured path; UNIX listeners
// bind to exactly the requested path).
func (t *UnixTransport) Addr() string {
	t.mu.Lock()
	ln := t.listener
	t.mu.Unlock()
	if ln != nil {
		return ln.Addr().String()
	}
	return t.path
}
