//go:build linux

package testutil

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// JackDummy owns one disposable, private `jackd -d dummy` server for live
// JACK tests. It is explicitly opt-in: callers must have checked
// VOICEGO_JACK_DUMMY_LIVE=1 (see JackDummyOptInEnv) before constructing it.
//
// Safety contract (CLAUDE.md / live-test skill):
//   - The server uses a unique, non-default server name; JACK_DEFAULT_SERVER
//     is pointed at it for the test process so libjack can never connect to
//     the owner's live PipeWire/JACK stack.
//   - jackd runs in its own process group (Setpgid), with a minimal
//     HOME/TMPDIR/XDG_RUNTIME_DIR under an isolated directory.
//   - Stop/Restart/cleanup signal only that process group by PID (never by
//     process name). The dummy backend needs no audio hardware and no root.
//   - Work/log files live under the project temp root (override with
//     VOICEGO_JACK_LIVE_TMP_ROOT) and are removed on test cleanup.
const (
	// JackDummyOptInEnv must be "1" before a live dummy-jackd test runs.
	JackDummyOptInEnv = "VOICEGO_JACK_DUMMY_LIVE"
	// JackLiveTmpRootEnv optionally overrides the isolated work root.
	JackLiveTmpRootEnv = "VOICEGO_JACK_LIVE_TMP_ROOT"
)

// RequireJackDummyOptIn skips unless VOICEGO_JACK_DUMMY_LIVE=1.
func RequireJackDummyOptIn(tb testing.TB) {
	tb.Helper()
	if os.Getenv(JackDummyOptInEnv) != "1" {
		tb.Skipf("%s!=1; skipping live dummy-jackd lifecycle test "+
			"(run scripts/test_jack_dummy_live.sh or export %s=1; "+
			"never point tests at the live JACK/PipeWire server)",
			JackDummyOptInEnv, JackDummyOptInEnv)
	}
}

// JackDummy is a private dummy jackd server and its isolated scratch dir.
type JackDummy struct {
	// Dir is the isolated 0700 scratch directory for this server's files/logs.
	Dir string
	// ServerName is the unique JACK server name (never "default").
	ServerName string

	tb       testing.TB
	jackdBin string
	runSeq   int
	cmd      *exec.Cmd
	waitDone chan error
	logPath  string
}

// StartJackDummy starts a private dummy jackd for tb and registers cleanup.
// It skips the test with a clear message when jackd is not installed.
func StartJackDummy(tb testing.TB) *JackDummy {
	tb.Helper()
	bin, err := exec.LookPath("jackd")
	if err != nil {
		tb.Skipf("jackd not installed on host (%v); skipping live dummy-jackd test "+
			"(install jackd2 to run this /live-test)", err)
	}
	root := os.Getenv(JackLiveTmpRootEnv)
	if root == "" {
		root = TmpRoot(tb)
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		tb.Fatalf("jackdummy: create root %s: %v", root, err)
	}
	dir, err := os.MkdirTemp(root, "jack-live-")
	if err != nil {
		tb.Fatalf("jackdummy: mkdtemp under %s: %v", root, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		tb.Fatalf("jackdummy: chmod %s: %v", dir, err)
	}

	var rnd [6]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		_ = os.RemoveAll(dir)
		tb.Fatalf("jackdummy: random suffix: %v", err)
	}
	name := fmt.Sprintf("voicego-jack-live-%d-%s", os.Getpid(), hex.EncodeToString(rnd[:]))
	if name == "" || name == "default" {
		_ = os.RemoveAll(dir)
		tb.Fatalf("jackdummy: refusing unsafe server name %q", name)
	}

	jd := &JackDummy{
		Dir:        dir,
		ServerName: name,
		tb:         tb,
		jackdBin:   bin,
	}
	// Point libjack at our private server for the entire test. t.Setenv also
	// restores the previous environment when the test ends.
	tb.Setenv("JACK_DEFAULT_SERVER", name)
	tb.Setenv("JACK_NO_START_SERVER", "1")
	tb.Cleanup(func() {
		jd.Stop()
		if jd.Dir != "" {
			_ = os.RemoveAll(jd.Dir)
		}
	})

	jd.Start()
	return jd
}

// Start launches jackd in a new process group. If a server is already running
// for this JackDummy it is stopped first.
func (j *JackDummy) Start() {
	j.tb.Helper()
	if j.cmd != nil {
		j.Stop()
	}
	j.runSeq++
	j.logPath = filepath.Join(j.Dir, fmt.Sprintf("jackd-%d.log", j.runSeq))
	logFile, err := os.OpenFile(j.logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		j.tb.Fatalf("jackdummy: open log %s: %v", j.logPath, err)
	}

	cmd := exec.Command(j.jackdBin,
		"-n", j.ServerName, // private server name
		"-d", "dummy", // no hardware backend
		"-r", "48000",
		"-p", "1024",
		"-n", "3",
	)
	cmd.Dir = j.Dir
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.Stdin = nil
	// Minimal environment: no inherited live JACK/DBus/Pulse/PipeWire vars.
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + j.Dir,
		"TMPDIR=" + j.Dir,
		"XDG_RUNTIME_DIR=" + j.Dir,
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
		"JACK_DEFAULT_SERVER=" + j.ServerName,
	}
	// Own process group so Stop/Restart can signal only our server.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		j.tb.Fatalf("jackdummy: start %s: %v", j.jackdBin, err)
	}
	_ = logFile.Close()
	j.cmd = cmd
	j.waitDone = make(chan error, 1)
	go func(c *exec.Cmd, done chan error) {
		done <- c.Wait()
	}(cmd, j.waitDone)
}

// Stop terminates only this JackDummy's process group (SIGTERM, then SIGKILL
// after a bounded wait). It is idempotent and safe to call from cleanup.
func (j *JackDummy) Stop() {
	if j.cmd == nil || j.cmd.Process == nil {
		return
	}
	cmd := j.cmd
	done := j.waitDone
	j.cmd = nil
	j.waitDone = nil
	pgid := cmd.Process.Pid // Setpgid makes the child its own group leader
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	if done != nil {
		select {
		case <-done:
			return
		case <-time.After(3 * time.Second):
		}
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	if done != nil {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	}
}

// Restart stops the current jackd (if any) and starts a fresh one with the
// same private server name. Callers should retry their JACK client Open until
// the new server is accepting connections.
func (j *JackDummy) Restart() {
	j.tb.Helper()
	j.Stop()
	j.Start()
}

// LogTail returns the tail of all jackd log files (for failure diagnostics).
func (j *JackDummy) LogTail() string {
	if j.Dir == "" {
		return ""
	}
	var b strings.Builder
	matches, _ := filepath.Glob(filepath.Join(j.Dir, "jackd-*.log"))
	for _, p := range matches {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		text := string(data)
		if len(text) > 4096 {
			text = text[len(text)-4096:]
		}
		fmt.Fprintf(&b, "--- %s ---\n%s\n", filepath.Base(p), text)
	}
	return b.String()
}
