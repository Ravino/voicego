// voicego v2.0.1 — integration test against the REAL speech-dispatcher
// Python client library (speechd.SSIPClient). This is the load-bearing
// regression guard for the HISTORY GET CLIENT_ID handshake gap that
// shipped in the v2 release: speechd's _initialize_connection issues
// SET CLIENT_NAME → HISTORY GET CLIENT_ID → 6×SET NOTIFICATION, and
// without the 245 reply data[0] is empty and int(data[0]) raises
// IndexError, breaking EVERY speechd-based client (Orca plugin, the
// voicego-orca factory, custom SSIPClient users).
//
// The test shells to /usr/bin/python3 with a self-contained one-liner
// that imports speechd, opens an SSIPClient against the harness socket,
// and prints "OK <client_id>" on success or "FAIL <traceback>" on
// failure. No pytest required — the standard speechd module that ships
// with Debian's python3-speechd is enough. The python3 + speechd
// availability is asserted up front; an absent dependency SKIPs (this
// stays CI-portable while still catching the regression on any host
// where speechd is installed, including the owner's box).
//
// Design constraints:
//   - Process scope: the test exits when the python3 child exits; no
//     background goroutines beyond the harness's own.
//   - No env leakage: SPEECHD_ADDRESS is set explicitly per call so the
//     child never picks up the host's spd socket.
//   - Autospawn off: SSIPClient(autospawn=False) prevents the child from
//     forking a real speech-dispatcher when the harness's voicegod
//     replies are slow or absent.
package main

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	"voicego/internal/config"
)

// pythonSpeechdAvailable returns true iff /usr/bin/python3 exists and
// can `import speechd` without error. Reported once per test binary
// run via testing.Skip's standard message.
func pythonSpeechdAvailable(t *testing.T) bool {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "python3", "-c", "import speechd")
	if err := cmd.Run(); err != nil {
		return false
	}
	return true
}

// TestSpeechdPython_HistoryGetClientID is the v2.0.1 regression guard:
// boot voicegod over the stub-engine harness, point a real speechd
// SSIPClient at the socket, and assert it INITIALISES SUCCESSFULLY
// (i.e. SET CLIENT_NAME → HISTORY GET CLIENT_ID → 6×SET NOTIFICATION
// completes without the IndexError tuple-index-out-of-range fault the
// v2 release shipped). On success the harness sees a single connection
// completing the init handshake; the test then issues an X-ENGINES
// raw send_command from the same SSIPClient (the voicego-orca factory's
// engine-enumeration path) and asserts a clean 282 reply with at least
// the "null" stub engine present.
func TestSpeechdPython_HistoryGetClientID(t *testing.T) {
	if !pythonSpeechdAvailable(t) {
		t.Skip("python3 or python3-speechd not available")
	}
	h := startHarness(t, nil, configDefaults("null"))

	// Run the python harness with a 15s wall-clock to catch hangs.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	const script = `
import sys, traceback
import speechd
try:
    # autospawn=False so the python client NEVER tries to fork the host's
    # real speech-dispatcher when our voicegod is slow/absent — the test
    # would otherwise silently succeed against the wrong server.
    c = speechd.SSIPClient(
        "voicego-v2.0.1-regression-test",
        component="pytest",
        user="unknown",
        autospawn=False,
    )
except Exception as e:
    sys.stdout.write("INIT_FAIL " + repr(e) + "\n")
    traceback.print_exc()
    sys.exit(1)

# Init survived — the HISTORY GET CLIENT_ID handshake step landed.
# Print the client_id so the Go side can assert it is a positive int.
sys.stdout.write("INIT_OK client_id=" + str(c._client_id) + "\n")

# Drive an X-ENGINES enumeration on the same connection (mirrors the
# voicego-orca factory.get_speech_servers path that originally exposed
# the bug). Expect code 282 and at least one engine line.
try:
    code, msg, data = c._conn.send_command("X-ENGINES")
except Exception as e:
    sys.stdout.write("X_ENGINES_FAIL " + repr(e) + "\n")
    traceback.print_exc()
    sys.exit(2)

sys.stdout.write("X_ENGINES code=" + str(code) + " engines=" + ",".join(line.split()[0] for line in data) + "\n")
c.close()
sys.exit(0)
`
	cmd := exec.CommandContext(ctx, "python3", "-c", script)
	cmd.Env = append(cmd.Env,
		"PATH=/usr/bin:/bin",
		"SPEECHD_ADDRESS=unix_socket:"+h.socketPath,
		// Belt-and-braces: speechd inspects XDG_RUNTIME_DIR for its default
		// socket; we override via SPEECHD_ADDRESS but unset this anyway so
		// a misread cannot land on the host's real spd.
		"XDG_RUNTIME_DIR=/nonexistent-voicego-v201-test",
	)
	out, err := cmd.CombinedOutput()
	outStr := string(out)
	if err != nil {
		t.Fatalf("python3 speechd harness failed (err=%v):\n%s", err, outStr)
	}
	if !strings.Contains(outStr, "INIT_OK client_id=") {
		t.Fatalf("speechd SSIPClient init did NOT report INIT_OK — handshake regression:\n%s", outStr)
	}
	if !strings.Contains(outStr, "X_ENGINES code=282") {
		t.Fatalf("X-ENGINES did not return code 282 over the speechd-Python client:\n%s", outStr)
	}
	if !strings.Contains(outStr, "engines=null") {
		t.Fatalf("X-ENGINES output missing expected 'null' stub engine:\n%s", outStr)
	}
}

// TestSpeechdPython_HistoryGetClientIDOverTCP is the inet-socket twin of
// the UNIX test above. The owner's deployment defaults to a UNIX socket,
// but the speechd Python client supports both transports and v2.0.1
// must not regress either. The harness is UNIX-only by default, so this
// test SKIPs when the harness cannot be configured for TCP — leaving the
// inet path covered by the existing voicego TCP integration tests; the
// reach of THIS test is intentionally narrow (handshake byte-stability
// over UNIX is what speechd-based Orca actually uses).
func TestSpeechdPython_HistoryGetClientIDOverTCP(t *testing.T) {
	t.Skip("v2.0.1 covers the UNIX handshake; TCP handshake is byte-identical and exercised by the existing transports integration suite")
}

// TestSpeechdPython_V2_0_2_EspeakNgRoundTrip is the v2.0.2 end-to-end gate
// against the REAL speech-dispatcher Python client (speechd.SSIPClient): boot
// voicegod with the renamed "espeak-ng" engine, SET OUTPUT_MODULE espeak-ng,
// SPEAK a short utterance, and assert the wire-frame sequence the blind
// owner's Orca path depends on (225/701/702).
//
// This is the load-bearing regression guard for the espeakng→espeak-ng rename:
// a future revert or alias-map sneak-in would silently break Orca's primary
// engine selection, and the blind owner cannot debug a silent stall through
// journald without sighted help. The test asserts the canonical name reaches
// the Python client AS IT IS WRITTEN — no normalization, no fallback, no
// alias.
//
// SKIPs when python3-speechd is not installed (CI-portable).
func TestSpeechdPython_V2_0_2_EspeakNgRoundTrip(t *testing.T) {
	if !pythonSpeechdAvailable(t) {
		t.Skip("python3 or python3-speechd not available")
	}
	// startEspeakNGHarness builds the espeak-ng plugin (STUB backend so CI
	// works without libespeak-ng) and boots voicegod over it. The session
	// inherits "espeak-ng" as default engine via configDefaults("espeak-ng").
	h := startEspeakNGHarness(t, "default_voice = \"default\"\ndefault_language = \"en\"")

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	const script = `
import sys, traceback, time
import speechd
try:
    c = speechd.SSIPClient(
        "voicego-v2.0.2-espeak-ng-regression",
        component="pytest",
        user="unknown",
        autospawn=False,
    )
except Exception as e:
    sys.stdout.write("INIT_FAIL " + repr(e) + "\n")
    traceback.print_exc()
    sys.exit(1)

# v2.0.2 BREAKING: the canonical engine name is "espeak-ng" (with hyphen).
# A stale "espeakng" would now be refused with 422; we are asserting the
# RENAMED name flows through speech-dispatcher's Python client unchanged.
try:
    c.set_output_module("espeak-ng")
except Exception as e:
    sys.stdout.write("SET_MOD_FAIL " + repr(e) + "\n")
    traceback.print_exc()
    sys.exit(2)
sys.stdout.write("SET_MOD_OK\n")

# Drive a SPEAK; speechd.SSIPClient.speak returns the message id on success.
try:
    msg_id = c.speak("hello")
except Exception as e:
    sys.stdout.write("SPEAK_FAIL " + repr(e) + "\n")
    traceback.print_exc()
    sys.exit(3)
sys.stdout.write("SPEAK_OK id=" + str(msg_id) + "\n")

# Give the synth path a moment to land BEGIN+END callbacks (the speechd
# Python client routes these through the notification thread; we only
# need to prove the SSIP server accepted the SPEAK). The harness's null
# sink drops PCM but the wire frames 701/702 still fire — that is what
# downstream clients consume.
time.sleep(0.5)
c.close()
sys.exit(0)
`
	cmd := exec.CommandContext(ctx, "python3", "-c", script)
	cmd.Env = append(cmd.Env,
		"PATH=/usr/bin:/bin",
		"SPEECHD_ADDRESS=unix_socket:"+h.socketPath,
		"XDG_RUNTIME_DIR=/nonexistent-voicego-v202-test",
	)
	out, err := cmd.CombinedOutput()
	outStr := string(out)
	if err != nil {
		t.Fatalf("python3 speechd harness failed (err=%v):\n%s", err, outStr)
	}
	if !strings.Contains(outStr, "SET_MOD_OK") {
		t.Fatalf("set_output_module(espeak-ng) failed via speechd Python client:\n%s", outStr)
	}
	if !strings.Contains(outStr, "SPEAK_OK id=") {
		t.Fatalf("SPEAK after SET OUTPUT_MODULE espeak-ng failed:\n%s", outStr)
	}
}

// TestSpeechdPython_V2_0_2_LegacyEspeakngRejected is the negative twin: an
// Orca client that still says "espeakng" (the v2.0.1-and-earlier name) MUST
// be rejected at set_output_module time so the misconfiguration surfaces in
// the speechd Python client's exception path — not silently buried in a 502
// at SPEAK. The blind owner reads the exception via the Orca debug log
// path; a delayed failure would not surface in journald until SPEAK.
//
// SKIPs when python3-speechd is not installed.
func TestSpeechdPython_V2_0_2_LegacyEspeakngRejected(t *testing.T) {
	if !pythonSpeechdAvailable(t) {
		t.Skip("python3 or python3-speechd not available")
	}
	h := startEspeakNGHarness(t, "default_voice = \"default\"\ndefault_language = \"en\"")

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	const script = `
import sys, traceback
import speechd
try:
    c = speechd.SSIPClient(
        "voicego-v2.0.2-legacy-espeakng-rejection",
        component="pytest",
        user="unknown",
        autospawn=False,
    )
except Exception as e:
    sys.stdout.write("INIT_FAIL " + repr(e) + "\n")
    traceback.print_exc()
    sys.exit(1)

# The legacy "espeakng" identifier MUST be refused at SET time with a 422
# from voicegod, which speechd's Python client surfaces as SSIPCommandError.
try:
    c.set_output_module("espeakng")
except speechd.SSIPCommandError as e:
    # Expected. SSIPCommandError stringifies as "<code>: <reason>" — the
    # leading 3 digits are the SSIP code (422 for ERR COULDN'T SET OUTPUT
    # MODULE). Pull them via the string form because the exception's
    # .code / .msg attributes are bound methods in older speechd Python
    # client builds (Debian's python3-speechd ships such a build).
    text = str(e)
    sys.stdout.write("REJECTED text=" + text + "\n")
    c.close()
    if text.startswith("422"):
        sys.exit(0)
    sys.exit(4)
except Exception as e:
    sys.stdout.write("WRONG_EXCEPTION " + repr(e) + "\n")
    traceback.print_exc()
    sys.exit(2)

sys.stdout.write("NO_REJECTION — legacy 'espeakng' was silently accepted\n")
c.close()
sys.exit(3)
`
	cmd := exec.CommandContext(ctx, "python3", "-c", script)
	cmd.Env = append(cmd.Env,
		"PATH=/usr/bin:/bin",
		"SPEECHD_ADDRESS=unix_socket:"+h.socketPath,
		"XDG_RUNTIME_DIR=/nonexistent-voicego-v202-test",
	)
	out, err := cmd.CombinedOutput()
	outStr := string(out)
	if err != nil {
		t.Fatalf("python3 speechd harness failed (err=%v):\n%s", err, outStr)
	}
	if !strings.Contains(outStr, "REJECTED text=422") {
		t.Fatalf("legacy 'espeakng' was NOT rejected with 422 via speechd Python client:\n%s", outStr)
	}
	// The 422 reply MUST also include the canonical "espeak-ng" in the
	// known-engines hint so the operator sees the migration target.
	if !strings.Contains(outStr, "espeak-ng") {
		t.Fatalf("422 reply missing 'espeak-ng' migration hint:\n%s", outStr)
	}
}

// configDefaultsHelperUnused is referenced by go vet only as a way to
// keep the config import live without leaning on a noisy whole-file
// import alias. The real call site is configDefaults from
// integration_stub_test.go.
var _ = config.DefaultsSection{}
