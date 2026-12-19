package server

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"voicego/internal/metrics"
	"voicego/internal/transport"
	"voicego/internal/types"
)

func TestServerMetricsSessionsAndRequests(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "voicego-metrics.sock")

	_, disp := mustNewDispatcherR(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = disp.Shutdown(ctx)
	})

	m := metrics.New()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	tr := transport.NewUnix(sock)
	srv, err := New(ctx, []Listener{NewListener(tr, Policy{})}, disp, types.NewAtomicIDSource(),
		slog.New(slog.DiscardHandler), defaultSettings(), 0)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	srv.SetMetrics(m)

	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = srv.Serve(ctx)
	}()

	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && m.Snapshot().SessionsActive != 1 {
		time.Sleep(2 * time.Millisecond)
	}
	s := m.Snapshot()
	if s.SessionsConnected != 1 || s.SessionsActive != 1 {
		t.Fatalf("sessions connected/active = %d/%d, want 1/1", s.SessionsConnected, s.SessionsActive)
	}

	br := bufio.NewReader(conn)
	readUntilCode := func(code string) {
		t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				t.Fatalf("read waiting for %s: %v", code, err)
			}
			if strings.Contains(line, code) {
				return
			}
		}
	}

	// Notifications default off; subscribe to all events so 702 END is
	// emitted for each request.
	if _, err := io.WriteString(conn, "SET self NOTIFICATION all on\r\n"); err != nil {
		t.Fatalf("write SET NOTIFICATION: %v", err)
	}
	readUntilCode("220")

	if _, err := io.WriteString(conn, "SPEAK\r\nhello\r\n.\r\n"); err != nil {
		t.Fatalf("write SPEAK: %v", err)
	}
	readUntilCode("702")
	waitFor(t, func() bool { return m.Snapshot().RequestsCompleted == 1 })

	if _, err := io.WriteString(conn, "CHAR self a\r\n"); err != nil {
		t.Fatalf("write CHAR: %v", err)
	}
	readUntilCode("702")
	waitFor(t, func() bool { return m.Snapshot().RequestsCompleted == 2 })

	if _, err := io.WriteString(conn, "KEY Return\r\n"); err != nil {
		t.Fatalf("write KEY: %v", err)
	}
	readUntilCode("702")
	waitFor(t, func() bool { return m.Snapshot().RequestsCompleted == 3 })

	if _, err := io.WriteString(conn, "SOUND_ICON bell\r\n"); err != nil {
		t.Fatalf("write SOUND_ICON: %v", err)
	}
	readUntilCode("702")
	waitFor(t, func() bool { return m.Snapshot().RequestsCompleted == 4 })

	s = m.Snapshot()
	if s.RequestsAccepted != (metrics.VerbCounts{Speak: 1, Char: 1, Key: 1, SoundIcon: 1}) {
		t.Errorf("accepted by verb = %+v, want 1 each", s.RequestsAccepted)
	}
	if s.RequestsCompleted != 4 {
		t.Errorf("completed = %d, want 4", s.RequestsCompleted)
	}
	if s.RequestsFailed.Total() != 0 || s.RequestsCancelled != 0 {
		t.Errorf("failed/cancelled = %d/%d, want 0/0", s.RequestsFailed.Total(), s.RequestsCancelled)
	}

	if _, err := io.WriteString(conn, "QUIT\r\n"); err != nil {
		t.Fatalf("write QUIT: %v", err)
	}
	_ = conn.Close()
	waitFor(t, func() bool { return m.Snapshot().SessionsActive == 0 })
	s = m.Snapshot()
	if s.SessionsConnected != 1 || s.SessionsActive != 0 {
		t.Errorf("sessions connected/active after quit = %d/%d, want 1/0",
			s.SessionsConnected, s.SessionsActive)
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer shutdownCancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	select {
	case <-serveDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return")
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for condition")
		}
		time.Sleep(2 * time.Millisecond)
	}
}
