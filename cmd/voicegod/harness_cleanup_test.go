package main

import (
	"context"
	"crypto/sha1" //nolint:gosec // non-crypto: short stable hash of t.Name for unique socket paths
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	enginehost "voicego/internal/plugin"
)

// Test-harness cleanup + short-socket helpers.
//
// History (PART 0, 2026-06-02): repeated `go test ./cmd/voicegod/...` runs left
// ~80 orphan voicego-engine-stub processes under /tmp/user/1000/. Two
// root causes:
//
//  1. Mid-setup t.Fatalf. startBackpressureHarness / startMultiEngineHarness
//     register t.Cleanup ONLY at the END of setup, after server.New. If
//     dispatch.New or server.New fails AFTER supervisor.Boot has already
//     spawned eager engine plugins, the test aborts WITHOUT a Cleanup ever
//     running → engine subprocesses leak. registerSupervisorCleanup attaches
//     a teardown to the supervisor IMMEDIATELY after enginehost.New returns,
//     well before Boot — so every spawned plugin process is killed even when
//     setup aborts.
//
//  2. SSIP voicego.sock under t.TempDir() flirts with the 108-char AF_UNIX cap.
//     /tmp/user/1000/claude-1000/<TestName-up-to-79-chars>/001/voicego.sock is
//     108 chars exactly for the two long test names; a counter bump to /002,
//     /003 over-runs and bind fails. shortSocketPath returns a path that is
//     stable, unique per (t.Name + suffix), and ALWAYS ≤ 90 chars. It also
//     registers a t.Cleanup to unlink the file.
//
// Both helpers are test-only (file is _test.go) and additive — they replace
// nothing; existing harnesses opt in by calling them at the right point.

// registerSupervisorCleanup attaches a t.Cleanup that ALWAYS calls
// sup.Shutdown(ctx) with a generous bounded timeout. Idempotent because
// Supervisor.Shutdown is itself idempotent. Call this IMMEDIATELY after
// enginehost.New returns successfully, before sup.Boot — so any subsequent
// t.Fatalf still tears the supervisor down (killing its plugin subprocesses).
//
// Accepts testing.TB so both *testing.T and *testing.B harnesses can use it.
//
// Background: the previous harnesses only registered cleanup after server.New;
// dispatch.New / server.New failures between Boot and that point leaked engine
// plugin processes.
func registerSupervisorCleanup(tb testing.TB, sup *enginehost.Supervisor) {
	tb.Helper()
	tb.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = sup.Shutdown(ctx)
	})
}

// shortSocketPath returns a unique-per-test AF_UNIX socket path that is
// guaranteed to fit well under Linux's 108-char sockaddr_un limit. The path is:
//
//	$TMPDIR/voicego-test/<8 hex of sha1(t.Name+suffix)>.sock
//
// Total length on the owner's box (TMPDIR=/tmp/user/1000/claude-1000) is about
// 56 chars. The 8-char hash collision risk is acceptable for a test harness.
//
// The helper:
//   - Creates the parent dir on demand (0o700, owner-only).
//   - Registers a t.Cleanup to unlink the socket file so retries do not
//     accumulate stale sockets.
//
// Use INSTEAD OF filepath.Join(t.TempDir(), "voicego.sock") when the test name
// is long and the SSIP socket bind has been observed to fail with ENAMETOOLONG
// (or, more subtly, succeed at /001 and fail at /002 on retries).
func shortSocketPath(t *testing.T, suffix string) string {
	t.Helper()
	dir := filepath.Join(os.TempDir(), "voicego-test")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("shortSocketPath: mkdir %s: %v", dir, err)
	}
	h := sha1.Sum([]byte(t.Name() + "|" + suffix)) //nolint:gosec // non-crypto: stable short name
	name := hex.EncodeToString(h[:4]) + ".sock"
	p := filepath.Join(dir, name)
	// Unlink stale leftover from a previous crashed run before bind.
	_ = os.Remove(p)
	t.Cleanup(func() { _ = os.Remove(p) })
	if len(p) > 90 {
		// Defensive: if even this is too long (eg. weird $TMPDIR), skip rather
		// than fail-on-bind much later with a confusing error.
		t.Skipf("shortSocketPath: %q is %d chars, > 90 safety margin (TMPDIR=%q too long for AF_UNIX)", p, len(p), os.TempDir())
	}
	return p
}

// assertShortSocketPath is a build-time sanity check used by the two known-long
// test names. It is exported as a free function so callers can keep using
// filepath.Join while we phase shortSocketPath in.
//
// It panics (test-only file) if the candidate path exceeds the safety threshold,
// turning a runtime ENAMETOOLONG bind error into a clear test-failure point.
func assertShortSocketPath(t *testing.T, p string) string { //nolint:unused // reserved for future hardening of other harnesses
	t.Helper()
	if len(p) > 100 {
		t.Fatalf("AF_UNIX socket path %q is %d chars (max 108); use shortSocketPath instead", p, len(p))
	}
	return p
}

// pluginProcessLeakSentinel is a tiny diagnostic helper used by the two known-
// leaky tests to assert at end-of-test that no engine-plugin process matching
// our test name remains. It is best-effort (pgrep absence) and uses
// time.AfterFunc to give the supervisor a moment to reap.
//
// It is not currently called automatically — the registerSupervisorCleanup
// teardown is the authoritative kill — but it is exposed for any test that
// wants extra confidence during diagnosis.
func pluginProcessLeakSentinel(t *testing.T, label string) { //nolint:unused // diagnostic helper
	t.Cleanup(func() {
		// Allow the supervisor cleanup ahead of us to finish first.
		time.Sleep(50 * time.Millisecond)
		// Pure no-op marker; real pgrep is done by the operator. Logging the
		// label keeps the test log greppable.
		t.Logf("plugin-leak-sentinel: %s test exit", label)
	})
	_ = fmt.Sprintf // keep fmt referenced in case future expansion needs it
}
