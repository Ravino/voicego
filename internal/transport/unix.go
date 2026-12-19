package transport

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// UnixTransport is a UNIX domain socket listener. It owns the socket-file
// housekeeping that used to live in cmd/voicegod/main.go: it creates the
// containing directory (0o755), takes an exclusive advisory lock on
// "<path>.lock" so two instances cannot target the same socket, removes only
// a STALE socket left by a crashed previous run (a live listener or a
// non-socket path is refused, never unlinked), binds the listener, tightens
// the socket file to 0o600, and unlinks its own socket file on Close.
//
// The configured path is taken verbatim. Env-var expansion of the path is
// the config package's job (config.Load runs os.ExpandEnv once); this
// transport does NOT expand again, so a literal "$VAR" in path stays literal.
type UnixTransport struct {
	path string

	mu          sync.Mutex
	listener    net.Listener
	closed      bool
	ownedSocket bool
	socketID    socketIdentity
	lockFile    *os.File

	// prebound is an inherited systemd socket-activation listener claimed in
	// Listen (activated mode). activated switches off mkdir/stale-removal and
	// path unlinking on Close.
	prebound  *net.UnixListener
	activated bool
}

// socketIdentity identifies the socket inode we bound. Cleanup compares the
// current path's inode/device against it so Close never unlinks a file that a
// foreign process placed at the path after our bind.
type socketIdentity struct {
	dev uint64
	ino uint64
	ok  bool
}

func identityOfInfo(fi os.FileInfo) socketIdentity {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return socketIdentity{}
	}
	return socketIdentity{dev: uint64(st.Dev), ino: uint64(st.Ino), ok: true}
}

func identityOfPath(path string) (socketIdentity, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return socketIdentity{}, err
	}
	if fi.Mode()&os.ModeSocket == 0 {
		return socketIdentity{}, fmt.Errorf("%s is not a socket", path)
	}
	id := identityOfInfo(fi)
	if !id.ok {
		return socketIdentity{}, errors.New("unsupported stat format")
	}
	return id, nil
}

func (id socketIdentity) matches(fi os.FileInfo) bool {
	if !id.ok {
		return false
	}
	cur := identityOfInfo(fi)
	return cur.ok && cur.dev == id.dev && cur.ino == id.ino
}

// matchesPath reports whether path still names the inode described by id.
func (id socketIdentity) matchesPath(path string) bool {
	if !id.ok {
		return false
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return false
	}
	return id.matches(fi)
}

// NewUnix constructs a UNIX transport bound to path on Listen. path must be
// the already-env-expanded absolute socket path.
func NewUnix(path string) *UnixTransport {
	return &UnixTransport{path: path}
}

// NewUnixFromListener constructs a systemd-socket-activated UNIX transport
// that adopts ln instead of binding. Listen still takes the sidecar instance
// lock and validates path against ln.Addr() and the filesystem socket; it
// never creates the parent directory, never unlinks the socket on Close, and
// skips the stale-socket probe (systemd owns the path).
func NewUnixFromListener(path string, ln *net.UnixListener) *UnixTransport {
	return &UnixTransport{path: path, prebound: ln, activated: true}
}

// Listen creates the socket directory, takes the instance lock, removes a
// stale socket file (only if stale), binds the listener, and chmods the
// socket to 0o600. A chmod failure closes the listener and fails Listen.
func (t *UnixTransport) Listen(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if t.path == "" {
		return errors.New("transport: unix: empty socket path")
	}
	if t.prebound != nil {
		return t.listenActivated()
	}
	if t.activated {
		return errors.New("transport: unix: activated transport has no inherited listener")
	}

	if err := os.MkdirAll(filepath.Dir(t.path), 0o755); err != nil {
		return fmt.Errorf("transport: unix: mkdir socket dir: %w", err)
	}
	// Single-instance lock first: a second daemon pointing at the same socket
	// must fail loudly instead of racing the unlink/bind sequence and
	// unlinking the live daemon's socket.
	if err := t.acquireLock(); err != nil {
		return err
	}
	if err := t.removeStaleSocket(); err != nil {
		t.releaseLock()
		return err
	}

	lc := &net.ListenConfig{}
	ln, err := lc.Listen(ctx, "unix", t.path)
	if err != nil {
		t.releaseLock()
		return fmt.Errorf("transport: unix: listen %s: %w", t.path, err)
	}
	uln, ok := ln.(*net.UnixListener)
	if !ok {
		_ = ln.Close()
		t.releaseLock()
		return fmt.Errorf("transport: unix: listener %T is not a UNIX listener", ln)
	}
	// Disable the runtime's unlink-on-Close: it removes whatever file is at
	// the path when Close runs, even if a foreign process replaced our socket.
	// Close unlinks explicitly only when the path still names our inode.
	uln.SetUnlinkOnClose(false)

	// Record the bound socket's identity while the instance lock is still
	// held, immediately after bind. Cleanup compares this inode/device against
	// the path before unlinking.
	id, err := identityOfPath(t.path)
	if err != nil {
		_ = uln.Close()
		t.releaseLock()
		return fmt.Errorf("transport: unix: identify socket %s: %w", t.path, err)
	}

	if err := os.Chmod(t.path, 0o600); err != nil {
		_ = uln.Close()
		if id.matchesPath(t.path) {
			_ = os.Remove(t.path)
		}
		t.releaseLock()
		return fmt.Errorf("transport: unix: chmod socket %s: %w", t.path, err)
	}

	t.mu.Lock()
	t.listener = ln
	t.ownedSocket = true
	t.socketID = id
	t.mu.Unlock()
	return nil
}

// listenActivated adopts the inherited systemd listener: it does NOT mkdir
// the parent (systemd owns it), skips stale-socket removal, takes the sidecar
// flock, verifies the bound address/inode matches the configured path, and
// records ownedSocket=false so Close leaves the path untouched.
func (t *UnixTransport) listenActivated() error {
	ln := t.prebound
	t.prebound = nil
	if ln == nil {
		return errors.New("transport: unix: activated transport has no inherited listener")
	}
	addr, ok := ln.Addr().(*net.UnixAddr)
	if !ok {
		_ = ln.Close()
		return fmt.Errorf("transport: unix: inherited listener addr %v is not a UNIX address", ln.Addr())
	}
	bound := addr.Name
	if strings.HasPrefix(bound, "@") || strings.ContainsRune(bound, 0) {
		_ = ln.Close()
		return fmt.Errorf("socket activation: abstract-name socket %q is not supported", bound)
	}
	if filepath.Clean(bound) != filepath.Clean(t.path) {
		_ = ln.Close()
		return fmt.Errorf("socket activation: inherited fd is bound to %s but transports.unix.path is %s", bound, t.path)
	}
	if err := t.acquireLock(); err != nil {
		// Lock busy/creation failure: fail loudly and do not close or unlink
		// anything at the path (the inherited listener remains open until the
		// process exits; systemd still owns the socket).
		return err
	}
	if err := verifyActivatedSocketIdentity(ln, t.path); err != nil {
		t.releaseLock()
		_ = ln.Close()
		return err
	}
	t.mu.Lock()
	t.listener = ln
	t.ownedSocket = false
	t.mu.Unlock()
	return nil
}

// lockPath returns the sidecar flock path for the socket. Keeping the lock
// file persistent (not unlinked) avoids the classic flock+unlink race.
func (t *UnixTransport) lockPath() string { return t.path + ".lock" }

// acquireLock takes a non-blocking exclusive flock on the sidecar lock file.
// The descriptor stays open for the transport's lifetime; Close releases it.
func (t *UnixTransport) acquireLock() error {
	t.mu.Lock()
	existing := t.lockFile
	t.mu.Unlock()
	if existing != nil {
		return fmt.Errorf("transport: unix: %s already locked by this transport", t.lockPath())
	}
	f, err := os.OpenFile(t.lockPath(), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600) //nolint:gosec // operator-supplied socket path
	if err != nil {
		return fmt.Errorf("transport: unix: open lock %s: %w", t.lockPath(), err)
	}
	if fi, serr := f.Stat(); serr != nil {
		_ = f.Close()
		return fmt.Errorf("transport: unix: stat lock %s: %w", t.lockPath(), serr)
	} else if !fi.Mode().IsRegular() {
		_ = f.Close()
		return fmt.Errorf("transport: unix: lock %s is not a regular file", t.lockPath())
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return fmt.Errorf("transport: unix: another instance holds lock %s (socket %s in use)", t.lockPath(), t.path)
		}
		return fmt.Errorf("transport: unix: lock %s: %w", t.lockPath(), err)
	}
	t.mu.Lock()
	t.lockFile = f
	t.mu.Unlock()
	return nil
}

// releaseLock closes the lock file, releasing the flock. Idempotent.
func (t *UnixTransport) releaseLock() {
	t.mu.Lock()
	f := t.lockFile
	t.lockFile = nil
	t.mu.Unlock()
	if f != nil {
		_ = f.Close()
	}
}

// removeStaleSocket removes the socket path only when it is a socket with no
// live listener. A non-socket file is refused (never deleted), and a socket
// that still accepts connections belongs to another live process and is
// refused too. The inode is re-checked after the probe so a path replaced in
// between is refused rather than unlinked.
func (t *UnixTransport) removeStaleSocket() error {
	fi, err := os.Lstat(t.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("transport: unix: stat socket %s: %w", t.path, err)
	}
	if fi.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("transport: unix: %s exists and is not a socket; refusing to remove it", t.path)
	}
	staleID := identityOfInfo(fi)
	conn, derr := net.DialTimeout("unix", t.path, 200*time.Millisecond)
	if derr == nil {
		_ = conn.Close()
		return fmt.Errorf("transport: unix: socket %s is already in use by a live process", t.path)
	}
	if errors.Is(derr, os.ErrNotExist) {
		return nil
	}
	if !errors.Is(derr, syscall.ECONNREFUSED) {
		return fmt.Errorf("transport: unix: probe existing socket %s failed: %w", t.path, derr)
	}
	cur, err := os.Lstat(t.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("transport: unix: stat socket %s after probe: %w", t.path, err)
	}
	if cur.Mode()&os.ModeSocket == 0 || !staleID.matches(cur) {
		return fmt.Errorf("transport: unix: socket %s changed while probing; refusing to remove it", t.path)
	}
	if err := os.Remove(t.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("transport: unix: remove stale socket %s: %w", t.path, err)
	}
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

// Close closes the listener and unlinks the socket file, but only if the path
// still names the socket inode we bound (a foreign process may have replaced
// it after our bind). Idempotent.
func (t *UnixTransport) Close() error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.closed = true
	ln := t.listener
	owned := t.ownedSocket
	id := t.socketID
	t.ownedSocket = false
	t.socketID = socketIdentity{}
	t.mu.Unlock()

	var err error
	if ln != nil {
		if cerr := ln.Close(); cerr != nil && !errors.Is(cerr, net.ErrClosed) {
			err = fmt.Errorf("transport: unix: close listener: %w", cerr)
		}
	}
	// Unlink only the socket we actually bound. If Listen failed or never
	// ran, or the path was replaced after bind, it must not be touched.
	if owned && id.matchesPath(t.path) {
		if rerr := os.Remove(t.path); rerr != nil && !errors.Is(rerr, os.ErrNotExist) && err == nil {
			err = fmt.Errorf("transport: unix: remove socket %s: %w", t.path, rerr)
		}
	}
	t.releaseLock()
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
