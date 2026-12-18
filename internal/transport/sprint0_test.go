package transport

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type tempAcceptError struct{}

func (tempAcceptError) Error() string   { return "accept: too many open files" }
func (tempAcceptError) Timeout() bool   { return false }
func (tempAcceptError) Temporary() bool { return true }

// flakyBaseTransport returns transient accept errors for its first failures,
// then blocks until Close.
type flakyBaseTransport struct {
	accepts   atomic.Int32
	failures  int32
	closed    chan struct{}
	closeOnce sync.Once
}

func (f *flakyBaseTransport) Listen(context.Context) error { return nil }
func (f *flakyBaseTransport) Accept() (net.Conn, error) {
	n := f.accepts.Add(1)
	if n <= f.failures {
		return nil, tempAcceptError{}
	}
	<-f.closed
	return nil, net.ErrClosed
}
func (f *flakyBaseTransport) Close() error {
	f.closeOnce.Do(func() { close(f.closed) })
	return nil
}
func (f *flakyBaseTransport) Name() string { return "flaky" }
func (f *flakyBaseTransport) Addr() string { return "flaky" }

// TestTLSTransport_RetriesTransientAcceptErrors proves the mTLS accept pump
// keeps pumping after a transient base.Accept error instead of exiting and
// permanently disabling the listener.
func TestTLSTransport_RetriesTransientAcceptErrors(t *testing.T) {
	pki := newTestPKI(t)
	mgr, _, _ := newTestManager(t, pki, nil, nil)
	base := &flakyBaseTransport{failures: 2, closed: make(chan struct{})}
	tr := NewTLSTransport(base, mgr, nil)

	resultCh := make(chan error, 1)
	go func() {
		_, err := tr.Accept()
		resultCh <- err
	}()

	deadline := time.Now().Add(2 * time.Second)
	for base.accepts.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if got := base.accepts.Load(); got < 3 {
		_ = tr.Close()
		t.Fatalf("base.Accept calls = %d, want >= 3 (pump exited after one transient error)", got)
	}
	// No terminal error should have surfaced from the transient failures.
	select {
	case err := <-resultCh:
		_ = tr.Close()
		t.Fatalf("Accept returned early after transient errors: %v", err)
	case <-time.After(30 * time.Millisecond):
	}

	if err := tr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case err := <-resultCh:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("Accept after Close err = %v, want net.ErrClosed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Accept did not return after Close")
	}
}

// TestUnix_RefusesRegularFile: a non-socket path must never be deleted.
func TestUnix_RefusesRegularFile(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "voicego.sock")
	if err := os.WriteFile(sock, []byte("keep-me"), 0o600); err != nil {
		t.Fatalf("plant file: %v", err)
	}
	tr := NewUnix(sock)
	err := tr.Listen(t.Context())
	if err == nil {
		_ = tr.Close()
		t.Fatal("Listen over a regular file succeeded")
	}
	if !strings.Contains(err.Error(), "not a socket") {
		t.Errorf("error = %v, want a not-a-socket refusal", err)
	}
	data, rerr := os.ReadFile(sock)
	if rerr != nil || string(data) != "keep-me" {
		t.Fatalf("regular file was modified/removed: data=%q err=%v", data, rerr)
	}
}

// TestUnix_RefusesLiveForeignListener: a socket that another live process is
// serving (e.g. upstream speech-dispatcher autospawned on the same path) must
// not be unlinked.
func TestUnix_RefusesLiveForeignListener(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "voicego.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("foreign listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	tr := NewUnix(sock)
	if err := tr.Listen(t.Context()); err == nil {
		_ = tr.Close()
		t.Fatal("Listen unlinked a live socket instead of refusing")
	}
	conn, derr := net.DialTimeout("unix", sock, time.Second)
	if derr != nil {
		t.Fatalf("live foreign socket was removed: %v", derr)
	}
	_ = conn.Close()
}

// TestUnix_InstanceLockPreventsSecondBind: two transports on the same path
// cannot both bind; the second fails on the flock without unlinking the first.
func TestUnix_InstanceLockPreventsSecondBind(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "voicego.sock")
	tr1 := NewUnix(sock)
	if err := tr1.Listen(t.Context()); err != nil {
		t.Fatalf("first Listen: %v", err)
	}
	tr2 := NewUnix(sock)
	err := tr2.Listen(t.Context())
	if err == nil {
		_ = tr2.Close()
		_ = tr1.Close()
		t.Fatal("second Listen on the same socket path succeeded")
	}
	if !strings.Contains(err.Error(), "lock") {
		t.Errorf("second Listen error = %v, want instance-lock refusal", err)
	}
	if _, serr := os.Stat(sock); serr != nil {
		t.Fatalf("first instance's socket was removed: %v", serr)
	}
	// First instance still accepts connections.
	dialAndEcho(t, "unix", sock, tr1.Accept)
	if err := tr1.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}

	// The lock is released on Close, so a fresh instance can bind.
	tr3 := NewUnix(sock)
	if err := tr3.Listen(t.Context()); err != nil {
		t.Fatalf("Listen after first Close: %v", err)
	}
	_ = tr3.Close()
}

// TestUnix_CloseDoesNotUnlinkReplacedPath: if a foreign process replaces the
// socket path after Listen, Close must leave the replacement alone (neither
// the runtime's unlink-on-close nor our explicit unlink may remove it).
func TestUnix_CloseDoesNotUnlinkReplacedPath(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "voicego.sock")
	tr := NewUnix(sock)
	if err := tr.Listen(t.Context()); err != nil {
		t.Fatalf("Listen: %v", err)
	}

	if err := os.Remove(sock); err != nil {
		t.Fatalf("remove bound socket: %v", err)
	}
	if err := os.WriteFile(sock, []byte("replacement"), 0o600); err != nil {
		t.Fatalf("plant replacement: %v", err)
	}

	if err := tr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	data, err := os.ReadFile(sock)
	if err != nil || string(data) != "replacement" {
		t.Fatalf("replacement path was modified/removed by Close: data=%q err=%v", data, err)
	}
}

// TestUnix_LockRefusesSymlink: the lock sidecar must not follow a symlink.
func TestUnix_LockRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "voicego.sock")
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatalf("plant target: %v", err)
	}
	if err := os.Symlink(target, sock+".lock"); err != nil {
		t.Fatalf("plant symlink: %v", err)
	}

	tr := NewUnix(sock)
	if err := tr.Listen(t.Context()); err == nil {
		_ = tr.Close()
		t.Fatal("Listen with a symlinked lock file succeeded")
	}
	if _, err := os.Lstat(sock); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket was created despite lock refusal: %v", err)
	}
	data, err := os.ReadFile(target)
	if err != nil || string(data) != "keep" {
		t.Fatalf("symlink target was modified: data=%q err=%v", data, err)
	}
}
