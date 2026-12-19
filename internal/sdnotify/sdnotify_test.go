package sdnotify

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "vgsd")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func recvDatagram(t *testing.T, conn *net.UnixConn, within time.Duration) string {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(within))
	buf := make([]byte, 1024)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("read datagram: %v", err)
	}
	return string(buf[:n])
}

func TestNotifyToUnixgram(t *testing.T) {
	dir := shortTempDir(t)
	path := filepath.Join(dir, "n.sock")
	addr := &net.UnixAddr{Name: path, Net: "unixgram"}
	conn, err := net.ListenUnixgram("unixgram", addr)
	if err != nil {
		t.Fatalf("ListenUnixgram: %v", err)
	}
	defer conn.Close()

	if err := NotifyTo(path, "READY=1"); err != nil {
		t.Fatalf("NotifyTo: %v", err)
	}
	if got := recvDatagram(t, conn, time.Second); got != "READY=1" {
		t.Fatalf("payload = %q, want READY=1", got)
	}
	if err := NotifyTo(path, "RELOADING=1\nREADY=1\n"); err != nil {
		t.Fatalf("NotifyTo multiline: %v", err)
	}
	if got := recvDatagram(t, conn, time.Second); got != "RELOADING=1\nREADY=1" {
		t.Fatalf("payload = %q, want newline-joined state", got)
	}
}

func TestNotifyToAbstractSocket(t *testing.T) {
	name := fmt.Sprintf("@voicego-sdnotify-test-%d", os.Getpid())
	addr := &net.UnixAddr{Name: "\x00" + name[1:], Net: "unixgram"}
	conn, err := net.ListenUnixgram("unixgram", addr)
	if err != nil {
		t.Fatalf("ListenUnixgram abstract: %v", err)
	}
	defer conn.Close()

	if err := NotifyTo(name, "WATCHDOG=1"); err != nil {
		t.Fatalf("NotifyTo abstract: %v", err)
	}
	if got := recvDatagram(t, conn, time.Second); got != "WATCHDOG=1" {
		t.Fatalf("payload = %q, want WATCHDOG=1", got)
	}
}

func TestNotifyNoSocketAndDeadline(t *testing.T) {
	t.Setenv("NOTIFY_SOCKET", "")
	sent, err := Notify("READY=1")
	if sent || err != nil {
		t.Fatalf("Notify with empty NOTIFY_SOCKET = (%v, %v), want (false, nil)", sent, err)
	}

	// A missing socket path is best-effort: sent=false, nil error, and quick.
	t.Setenv("NOTIFY_SOCKET", filepath.Join(shortTempDir(t), "absent.sock"))
	start := time.Now()
	sent, err = Notify("READY=1")
	if sent || err != nil {
		t.Fatalf("Notify with absent socket = (%v, %v), want (false, nil)", sent, err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("Notify with absent socket took %s", elapsed)
	}
}

func TestWatchdogParse(t *testing.T) {
	pid := os.Getpid()
	cases := []struct {
		name     string
		usec     string
		pid      string
		wantOn   bool
		wantIntv time.Duration
	}{
		{"unset", "", "", false, 0},
		{"zero", "0", "", false, 0},
		{"malformed", "abc", "", false, 0},
		{"negative", "-5", "", false, 0},
		{"one second", "1000000", "", true, 500 * time.Millisecond},
		{"clamp low", "1000", "", true, 100 * time.Millisecond},
		{"clamp high", "999999999999999", "", true, 30 * time.Second},
		{"pid match", "2000000", fmt.Sprintf("%d", pid), true, time.Second},
		{"pid mismatch", "2000000", fmt.Sprintf("%d", pid+1), false, 0},
		{"pid malformed", "2000000", "notapid", false, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("WATCHDOG_USEC", tc.usec)
			t.Setenv("WATCHDOG_PID", tc.pid)
			got, ok := Watchdog()
			if ok != tc.wantOn || got != tc.wantIntv {
				t.Fatalf("Watchdog() = (%s, %v), want (%s, %v)", got, ok, tc.wantIntv, tc.wantOn)
			}
		})
	}
}
