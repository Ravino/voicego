//go:build linux

package transport

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func shortSocketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "vg-t-")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func newParentListener(t *testing.T, path string) *net.UnixListener {
	t.Helper()
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	uln := ln.(*net.UnixListener)
	uln.SetUnlinkOnClose(false)
	t.Cleanup(func() { _ = uln.Close() })
	return uln
}

func TestActivatedTransportAdoptsInheritedListener(t *testing.T) {
	path := filepath.Join(shortSocketDir(t), "s.sock")
	ln := newParentListener(t, path)
	ctx := context.Background()
	tr := NewUnixFromListener(path, ln)
	if err := tr.Listen(ctx); err != nil {
		t.Fatalf("Listen activated: %v", err)
	}
	if got := tr.Name(); got != "unix" {
		t.Errorf("Name = %q, want unix", got)
	}
	// Client connects via the path and the adopted listener accepts.
	client, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()
	_ = client.SetDeadline(time.Now().Add(2 * time.Second))
	serverCh := make(chan net.Conn, 1)
	errCh := make(chan error, 1)
	go func() {
		c, aerr := tr.Accept()
		if aerr != nil {
			errCh <- aerr
			return
		}
		serverCh <- c
	}()
	var server net.Conn
	select {
	case server = <-serverCh:
	case err := <-errCh:
		t.Fatalf("Accept: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("Accept timed out")
	}
	defer server.Close()
	if _, err := io.WriteString(client, "ping"); err != nil {
		t.Fatalf("client write: %v", err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(server, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("server read = %q err=%v", buf, err)
	}
	if _, err := io.WriteString(server, "pong"); err != nil {
		t.Fatalf("server write: %v", err)
	}
	if _, err := io.ReadFull(client, buf); err != nil || string(buf) != "pong" {
		t.Fatalf("client read = %q err=%v", buf, err)
	}
	// Close must leave the socket path intact (systemd owns it).
	if err := tr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if fi, err := os.Lstat(path); err != nil || fi.Mode()&os.ModeSocket == 0 {
		t.Fatalf("activated Close removed or changed socket path: fi=%v err=%v", fi, err)
	}
}

func TestActivatedTransportPathMismatchFails(t *testing.T) {
	dir := shortSocketDir(t)
	path := filepath.Join(dir, "real.sock")
	other := filepath.Join(dir, "other.sock")
	ln := newParentListener(t, path)
	tr := NewUnixFromListener(other, ln)
	err := tr.Listen(context.Background())
	if err == nil {
		t.Fatal("Listen succeeded with a mismatched configured path")
	}
	if !strings.Contains(err.Error(), "inherited fd is bound to") {
		t.Errorf("Listen error = %v, want inherited-fd path mismatch", err)
	}
	if _, statErr := os.Lstat(path); statErr != nil {
		t.Errorf("original socket path disturbed: %v", statErr)
	}
}

func TestActivatedTransportRejectsReplacedPath(t *testing.T) {
	dir := shortSocketDir(t)
	path := filepath.Join(dir, "s.sock")
	ln := newParentListener(t, path)
	// Replace the socket file at the path with a new listener before the
	// activated transport verifies identity.
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove: %v", err)
	}
	ln2, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("rebind: %v", err)
	}
	ln2.(*net.UnixListener).SetUnlinkOnClose(false)
	t.Cleanup(func() { _ = ln2.Close() })

	tr := NewUnixFromListener(path, ln)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err = tr.Listen(ctx)
	if err == nil {
		t.Fatal("Listen succeeded although the path was replaced by another socket")
	}
	if !strings.Contains(err.Error(), "identity does not match") {
		t.Errorf("Listen error = %v, want identity mismatch", err)
	}
	// The replacement path must not be unlinked.
	if fi, statErr := os.Lstat(path); statErr != nil || fi.Mode()&os.ModeSocket == 0 {
		t.Fatalf("replacement socket path was disturbed: fi=%v err=%v", fi, statErr)
	}
}

func TestActivatedTransportMissingPathFails(t *testing.T) {
	dir := shortSocketDir(t)
	path := filepath.Join(dir, "gone.sock")
	ln := newParentListener(t, path)
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove: %v", err)
	}
	tr := NewUnixFromListener(path, ln)
	err := tr.Listen(context.Background())
	if err == nil {
		t.Fatal("Listen succeeded with a missing socket path")
	}
	if !strings.Contains(err.Error(), "missing") && !strings.Contains(err.Error(), "identity") {
		t.Errorf("Listen error = %v, want missing/mismatch", err)
	}
}

func TestActivatedTransportLockBusyDoesNotUnlink(t *testing.T) {
	path := filepath.Join(shortSocketDir(t), "s.sock")
	ln1 := newParentListener(t, path)
	// Duplicate the listener fd so a second UnixListener targets the same
	// socket/path while the first transport holds the sidecar flock.
	f, err := ln1.File()
	if err != nil {
		t.Fatalf("ln.File: %v", err)
	}
	fl, err := net.FileListener(f)
	_ = f.Close()
	if err != nil {
		t.Fatalf("FileListener: %v", err)
	}
	ln2 := fl.(*net.UnixListener)
	ln2.SetUnlinkOnClose(false)
	t.Cleanup(func() { _ = ln2.Close() })

	t1 := NewUnixFromListener(path, ln1)
	if err := t1.Listen(context.Background()); err != nil {
		t.Fatalf("t1.Listen: %v", err)
	}
	t2 := NewUnixFromListener(path, ln2)
	err = t2.Listen(context.Background())
	if err == nil {
		t.Fatal("second activated transport acquired the lock")
	}
	if !strings.Contains(err.Error(), "lock") {
		t.Errorf("second Listen error = %v, want lock contention", err)
	}
	if fi, statErr := os.Lstat(path); statErr != nil || fi.Mode()&os.ModeSocket == 0 {
		t.Fatalf("socket path removed/changed by failed second listener: fi=%v err=%v", fi, statErr)
	}
	// The first listener still works.
	client, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		t.Fatalf("dial after lock failure: %v", err)
	}
	defer client.Close()
	accCh := make(chan net.Conn, 1)
	go func() {
		c, _ := t1.Accept()
		accCh <- c
	}()
	select {
	case c := <-accCh:
		if c != nil {
			_ = c.Close()
		}
	case <-time.After(2 * time.Second):
		t.Fatal("t1.Accept timed out after failed second listener")
	}
	if err := t1.Close(); err != nil {
		t.Fatalf("t1.Close: %v", err)
	}
	if _, statErr := os.Lstat(path); statErr != nil {
		t.Fatalf("activated Close removed socket path: %v", statErr)
	}
}

func TestVerifyViaProcNetUnixDetectsRebind(t *testing.T) {
	path := filepath.Join(shortSocketDir(t), "s.sock")
	ln := newParentListener(t, path)
	var sockIno uint64
	rc, err := ln.SyscallConn()
	if err != nil {
		t.Fatalf("SyscallConn: %v", err)
	}
	if err := rc.Control(func(fd uintptr) {
		var st syscall.Stat_t
		if serr := syscall.Fstat(int(fd), &st); serr == nil {
			sockIno = uint64(st.Ino)
		}
	}); err != nil {
		t.Fatalf("Control: %v", err)
	}
	if err := verifyViaProcNetUnix(sockIno, path); err != nil {
		t.Fatalf("verify via proc on intact socket: %v", err)
	}
	// Rebind the same path: the old socket keeps its name in /proc/net/unix,
	// so two listening entries share it and the fallback must reject.
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove: %v", err)
	}
	ln2, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("rebind: %v", err)
	}
	ln2.(*net.UnixListener).SetUnlinkOnClose(false)
	t.Cleanup(func() { _ = ln2.Close() })
	if err := verifyViaProcNetUnix(sockIno, path); err == nil {
		t.Fatal("verifyViaProcNetUnix accepted a rebound path")
	}
}
