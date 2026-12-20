package main

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func clearRunTestEnv(t *testing.T, dir string) {
	t.Helper()
	for _, k := range []string{"LISTEN_FDS", "LISTEN_PID", "LISTEN_FDNAMES", "WATCHDOG_USEC", "WATCHDOG_PID"} {
		t.Setenv(k, "")
	}
	t.Setenv("NOTIFY_SOCKET", "")
	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
}

// TestRunActiveUtteranceGraceExpiryExitsClean covers P1-3: SIGTERM while an
// utterance is active, with both the default and a short shutdown grace, must
// exit 0 (run returns nil) after bounded grace expiry rather than exit 1.
func TestRunActiveUtteranceGraceExpiryExitsClean(t *testing.T) {
	cases := []struct {
		name  string
		grace time.Duration
	}{
		{"short", 400 * time.Millisecond},
		{"default", shutdownGrace},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := shortActDir(t)
			rootPath := writeRunConfigWithEngine(t, dir,
				"mode = \"silence\"\nduration_per_char = \"10ms\"\nmin_duration = \"30s\"\n")
			clearRunTestEnv(t, dir)

			sigCh := make(chan os.Signal, 1)
			restore := stubRunSignalContext(t, sigCh)
			defer restore()
			done := make(chan error, 1)
			go func() { done <- run(context.Background(), rootPath, tc.grace) }()

			sockPath := filepath.Join(dir, "v.sock")
			deadline := time.Now().Add(10 * time.Second)
			for {
				c, err := net.DialTimeout("unix", sockPath, 100*time.Millisecond)
				if err == nil {
					_ = c.Close()
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("daemon never accepted connections: %v", err)
				}
				select {
				case err := <-done:
					t.Fatalf("run exited before ready: %v", err)
				default:
				}
				time.Sleep(10 * time.Millisecond)
			}
			client := dialUnixClient(t, sockPath)
			client.send(t, "HELLO")
			if _, err := client.expectCode(t, 2*time.Second, 200); err != nil {
				t.Fatalf("HELLO: %v", err)
			}
			client.sendSpeak(t, "hello")
			if _, err := client.expectCode(t, 2*time.Second, 225); err != nil {
				t.Fatalf("SPEAK ack 225: %v", err)
			}
			if _, err := client.expectCode(t, 3*time.Second, 701); err != nil {
				t.Fatalf("synth start 701: %v", err)
			}

			sigAt := time.Now()
			sigCh <- syscall.SIGTERM
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("run returned error on bounded shutdown grace expiry: %v", err)
				}
				if elapsed := time.Since(sigAt); elapsed > tc.grace+750*time.Millisecond {
					t.Errorf("shutdown took %s after SIGTERM, want <= grace+750ms (%s)", elapsed, tc.grace+750*time.Millisecond)
				}
			case <-time.After(tc.grace + 5*time.Second):
				t.Fatal("run did not return after SIGTERM")
			}
		})
	}
}

// TestRunShutdownGraceZeroNoSessionsExitsClean covers the documented
// -shutdown-grace <= 0 force-abort mode: with zero active sessions an
// intentional stop still exits 0 (no failed systemd unit).
func TestRunShutdownGraceZeroNoSessionsExitsClean(t *testing.T) {
	dir := shortActDir(t)
	rootPath := writeRunConfigWithEngine(t, dir, "mode = \"silence\"\nmin_duration = \"10ms\"\n")
	clearRunTestEnv(t, dir)

	sigCh := make(chan os.Signal, 1)
	restore := stubRunSignalContext(t, sigCh)
	defer restore()
	done := make(chan error, 1)
	go func() { done <- run(context.Background(), rootPath, 0) }()

	sockPath := filepath.Join(dir, "v.sock")
	deadline := time.Now().Add(10 * time.Second)
	for {
		c, err := net.DialTimeout("unix", sockPath, 100*time.Millisecond)
		if err == nil {
			_ = c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("daemon never accepted connections: %v", err)
		}
		select {
		case err := <-done:
			t.Fatalf("run exited before ready: %v", err)
		default:
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Let the probe connection's session retire so the daemon is idle.
	time.Sleep(50 * time.Millisecond)

	sigAt := time.Now()
	sigCh <- syscall.SIGTERM
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run returned error with -shutdown-grace 0 and zero sessions: %v", err)
		}
		if elapsed := time.Since(sigAt); elapsed > 750*time.Millisecond {
			t.Errorf("zero-grace shutdown took %s, want bounded/immediate", elapsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("run did not return after SIGTERM with grace 0")
	}
}
