package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestIsChild(t *testing.T) {
	cases := []struct {
		value string
		want  bool
	}{
		{"", false},
		{"0", false},
		{"true", false},
		{"1", true},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("value=%q", tc.value), func(t *testing.T) {
			t.Setenv(envSentinel, tc.value)
			if got := IsChild(); got != tc.want {
				t.Fatalf("IsChild() with %s=%q = %v, want %v", envSentinel, tc.value, got, tc.want)
			}
		})
	}
}

func TestWritePIDFile(t *testing.T) {
	t.Run("empty path is a no-op", func(t *testing.T) {
		if err := WritePIDFile(""); err != nil {
			t.Fatalf("WritePIDFile(\"\") = %v, want nil", err)
		}
	})

	t.Run("creates parent dirs and writes current pid", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "nested", "dir", "voicegod.pid")
		if err := WritePIDFile(path); err != nil {
			t.Fatalf("WritePIDFile: %v", err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read pidfile: %v", err)
		}
		if got, want := string(data), strconv.Itoa(os.Getpid())+"\n"; got != want {
			t.Errorf("pidfile contents = %q, want %q", got, want)
		}
		info, err := os.Stat(filepath.Dir(path))
		if err != nil || !info.IsDir() {
			t.Fatalf("parent dir not created: info=%v err=%v", info, err)
		}
	})

	t.Run("error when parent path is a file", func(t *testing.T) {
		dir := t.TempDir()
		blocker := filepath.Join(dir, "not-a-dir")
		if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(blocker, "sub", "voicegod.pid")
		if err := WritePIDFile(path); err == nil {
			t.Fatal("WritePIDFile under a regular file succeeded, want error")
		}
	})
}

func TestRemovePIDFile(t *testing.T) {
	t.Run("empty path is a no-op", func(t *testing.T) {
		RemovePIDFile("")
	})

	t.Run("removes existing file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "voicegod.pid")
		if err := os.WriteFile(path, []byte("1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		RemovePIDFile(path)
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("pidfile still present after RemovePIDFile (err=%v)", err)
		}
	})

	t.Run("missing file is ignored", func(t *testing.T) {
		RemovePIDFile(filepath.Join(t.TempDir(), "missing.pid"))
	})
}

func TestDaemonizeLogDirError(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Daemonize must fail while creating the log parent directory, before
	// re-exec'ing anything.
	if err := Daemonize(filepath.Join(blocker, "logs", "voicegod.log")); err == nil {
		t.Fatal("Daemonize with a file as log parent succeeded, want error")
	}
}

// TestDaemonizeChildProcess is the re-exec helper for
// TestDaemonizeSpawnsDetachedChild. It is a no-op in a normal test run and
// only acts when the parent sets VOICEGO_DAEMON_TEST_HELPER=1.
func TestDaemonizeChildProcess(t *testing.T) {
	if os.Getenv("VOICEGO_DAEMON_TEST_HELPER") != "1" {
		return
	}
	pidPath := os.Getenv("VOICEGO_DAEMON_TEST_PIDFILE")
	if pidPath == "" {
		fmt.Fprintln(os.Stderr, "helper: missing pidfile env")
		os.Exit(2)
	}
	// The child must observe the env sentinel set by Daemonize.
	body := fmt.Sprintf("%d %s", os.Getpid(), os.Getenv(envSentinel))
	if err := os.WriteFile(pidPath, []byte(body), 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "helper: write pidfile: %v\n", err)
		os.Exit(3)
	}
	fmt.Fprintln(os.Stdout, "daemonized-stdout-marker")
	fmt.Fprintln(os.Stderr, "daemonized-stderr-marker")
}

func TestDaemonizeSpawnsDetachedChild(t *testing.T) {
	cases := []struct {
		name    string
		withLog bool
	}{
		{"redirected to log file", true},
		{"stdout stderr to devnull", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			pidPath := filepath.Join(dir, "child.pid")
			t.Setenv("VOICEGO_DAEMON_TEST_HELPER", "1")
			t.Setenv("VOICEGO_DAEMON_TEST_PIDFILE", pidPath)

			oldArgs := os.Args
			os.Args = []string{os.Args[0], "-test.run=^TestDaemonizeChildProcess$"}
			defer func() { os.Args = oldArgs }()

			var logPath string
			if tc.withLog {
				logPath = filepath.Join(dir, "logs", "voicegod.log")
			}

			var childPID int
			reaped := false
			t.Cleanup(func() {
				if childPID > 0 && !reaped {
					_ = syscall.Kill(childPID, syscall.SIGKILL)
					var ws syscall.WaitStatus
					_, _ = syscall.Wait4(childPID, &ws, 0, nil)
				}
			})

			if err := Daemonize(logPath); err != nil {
				t.Fatalf("Daemonize: %v", err)
			}

			// Wait for the detached child to write its pid + sentinel.
			deadline := time.Now().Add(10 * time.Second)
			var body string
			for {
				data, err := os.ReadFile(pidPath)
				if err == nil && len(data) > 0 {
					body = string(data)
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("child never wrote pidfile (last err=%v)", err)
				}
				time.Sleep(10 * time.Millisecond)
			}
			fields := strings.Fields(body)
			if len(fields) != 2 {
				t.Fatalf("pidfile contents = %q, want \"<pid> <sentinel>\"", body)
			}
			pid, err := strconv.Atoi(fields[0])
			if err != nil || pid <= 0 {
				t.Fatalf("pidfile pid = %q: %v", fields[0], err)
			}
			childPID = pid
			if fields[1] != "1" {
				t.Fatalf("child saw %s=%q, want \"1\"", envSentinel, fields[1])
			}

			// Wait for the child to exit, then reap it (we started it; it is
			// not a production or unrelated process).
			for {
				var ws syscall.WaitStatus
				got, werr := syscall.Wait4(pid, &ws, syscall.WNOHANG, nil)
				if got == pid {
					reaped = true
					if !ws.Exited() || ws.ExitStatus() != 0 {
						t.Fatalf("daemonized child status = %v, want exit 0", ws)
					}
					break
				}
				if werr == syscall.ECHILD {
					reaped = true
					break
				}
				if werr != nil && werr != syscall.EINTR {
					t.Fatalf("wait4(pid=%d): %v", pid, werr)
				}
				if time.Now().After(deadline) {
					t.Fatalf("daemonized child pid %d did not exit", pid)
				}
				time.Sleep(10 * time.Millisecond)
			}

			if tc.withLog {
				data, err := os.ReadFile(logPath)
				if err != nil {
					t.Fatalf("read daemon log: %v", err)
				}
				logs := string(data)
				if !strings.Contains(logs, "daemonized-stdout-marker") ||
					!strings.Contains(logs, "daemonized-stderr-marker") {
					t.Fatalf("daemon log missing child stdout/stderr markers:\n%s", logs)
				}
			}
		})
	}
}
