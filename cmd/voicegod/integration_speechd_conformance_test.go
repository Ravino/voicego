package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	enginehost "voicego/internal/plugin"
)

// Real-client conformance matrix driven through the installed Python speechd
// 0.12.0 client (speechd.SSIPClient) and raw SSIP over the test daemon harness
// (stub engines, null sink, temp UNIX socket). The tests SKIP when python3 or
// python3-speechd is absent so the gate stays portable. No production path,
// live daemon or audio device is touched: SPEECHD_ADDRESS is set explicitly to
// the harness socket and XDG_RUNTIME_DIR points at a nonexistent directory.

const pyConformancePreamble = `
import os, sys, time, socket
import speechd

def check(cond, msg):
    if not cond:
        print("FAIL: " + str(msg), flush=True)
        sys.exit(1)

def new_client(name):
    return speechd.SSIPClient(name, component="pytest", user="unknown", autospawn=False)

def wait_for(pred, timeout=4.0):
    end = time.monotonic() + timeout
    while time.monotonic() < end:
        if pred():
            return True
        time.sleep(0.01)
    return pred()

def speak_with_events(c, text):
    ev = []
    def cb(t, **kwargs):
        ev.append((t, kwargs.get("index_mark")))
    res = c.speak(text, callback=cb)
    check(res[0] == 225, "speak reply = %r (want 225)" % (res,))
    return int(res[2][0]), ev

def types_(ev):
    return [t for t, _ in ev]

def set_notif(c, event, state):
    res = c._conn.send_command("SET", "self", "NOTIFICATION", event, state)
    check(res[0] == 220, "SET NOTIFICATION %s %s -> %r" % (event, state, res))

def reset_slow_marker():
    try:
        os.unlink(os.environ["VGO_SLOW_MARKER"])
    except FileNotFoundError:
        pass

def wait_slow_started(timeout=4.0):
    check(wait_for(lambda: os.path.exists(os.environ["VGO_SLOW_MARKER"]), timeout=timeout),
          "slow engine start marker never appeared")

class RawSSIP:
    def __init__(self):
        path = os.environ["SPEECHD_ADDRESS"].split(":", 1)[1]
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.sock.settimeout(5.0)
        self.sock.connect(path)
        self.buf = b""

    def send(self, line):
        self.sock.sendall(line.encode("utf-8") + b"\r\n")

    def read(self):
        lines = []
        while True:
            while b"\r\n" not in self.buf:
                d = self.sock.recv(4096)
                if not d:
                    raise EOFError("connection closed mid-frame")
                self.buf += d
            line, self.buf = self.buf.split(b"\r\n", 1)
            text = line.decode("utf-8")
            check(len(text) >= 4, "malformed frame %r" % text)
            code = int(text[:3])
            sep = text[3]
            data = text[4:]
            lines.append((code, sep, data))
            if sep == " ":
                return code, data, [d for c, s, d in lines[:-1]]

    def cmd(self, line):
        self.send(line)
        return self.read()

    def close(self):
        try:
            self.sock.close()
        except Exception:
            pass

def raw_handshake(r, output_module=None, notify="all on"):
    code, msg, data = r.cmd('SET self CLIENT_NAME "vgo-raw:main:pytest"')
    check(code // 100 == 2, "raw SET CLIENT_NAME -> %d %s" % (code, msg))
    code, msg, data = r.cmd("HISTORY GET CLIENT_ID")
    check(code == 245 and len(data) == 1 and int(data[0]) > 0, "raw HISTORY GET CLIENT_ID -> %r" % ((code, msg, data),))
    if notify:
        code, msg, data = r.cmd("SET self NOTIFICATION " + notify)
        check(code == 220, "raw SET NOTIFICATION -> %d %s" % (code, msg))
    if output_module:
        code, msg, data = r.cmd("SET self OUTPUT_MODULE " + output_module)
        check(code // 100 == 2, "raw SET OUTPUT_MODULE %s -> %d %s" % (output_module, code, msg))
`

func runPythonConformance(t *testing.T, h *integrationHarness, script string, timeout time.Duration) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "python3", "-c", script)
	cmd.Env = append(cmd.Env,
		"PATH=/usr/bin:/bin",
		"LC_ALL=C.UTF-8",
		"PYTHONIOENCODING=utf-8",
		"PYTHONDONTWRITEBYTECODE=1",
		"HOME="+os.TempDir(),
		"SPEECHD_ADDRESS=unix_socket:"+h.socketPath,
		"VGO_SLOW_MARKER="+h.slowMarker,
		"XDG_RUNTIME_DIR=/nonexistent-voicego-conformance-test",
	)
	// Preserve PYTHONPATH when the probe found python3-speechd via it.
	if pp, ok := os.LookupEnv("PYTHONPATH"); ok {
		cmd.Env = append(cmd.Env, "PYTHONPATH="+pp)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("python speechd conformance failed (err=%v):\n%s", err, out)
	}
	return string(out)
}

// waitForPath blocks until path exists or the deadline expires. Used to
// synchronise on the slow stub engine's Synthesize-entry marker file.
func waitForPath(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", timeout, path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func speechdConformanceHarness(t *testing.T, withDead bool) *integrationHarness {
	t.Helper()
	// The slow engine writes this marker at Synthesize entry. Tests wait for
	// it before issuing STOP/CANCEL instead of sleeping a fixed margin, and the
	// 2s first-chunk delay gives the control command a generous window even on
	// a loaded/race host.
	slowMarker := filepath.Join(t.TempDir(), "slow.marker")
	specs := []stubEngineSpec{
		{name: "silence", load: enginehost.LoadEager, tomlBody: "mode=\"silence\"\nduration_per_char=\"0s\"\nmin_duration=\"10ms\""},
		{name: "slow", load: enginehost.LoadEager, tomlBody: fmt.Sprintf("mode=\"slow_synth\"\nfirst_chunk_delay=\"2s\"\nstart_marker=%q\nduration_per_char=\"0s\"\nmin_duration=\"10ms\"", slowMarker)},
		{name: "very-slow", load: enginehost.LoadEager, tomlBody: "mode=\"slow_synth\"\nfirst_chunk_delay=\"3s\"\nduration_per_char=\"0s\"\nmin_duration=\"10ms\""},
		{name: "error", load: enginehost.LoadEager, tomlBody: "mode=\"error_synth\"\nerror_code=\"INVALID_ARGUMENT\"\nduration_per_char=\"0s\"\nmin_duration=\"10ms\""},
	}
	if withDead {
		marker := filepath.Join(t.TempDir(), "dead.marker")
		specs = append(specs, stubEngineSpec{
			name: "dead", load: enginehost.LoadEager,
			tomlBody: fmt.Sprintf("mode=\"silence\"\ncrash_marker=%q\ncrash_after=\"1s\"\nduration_per_char=\"0s\"\nmin_duration=\"10ms\"\n", marker),
		})
	}
	h := startStubHarness(t, "silence", specs...)
	h.slowMarker = slowMarker
	if withDead {
		// 1s crash_after + fast restart failures; generous slack under load.
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if st, ok := h.supervisor.State("dead"); ok && st == enginehost.StateDead {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if st, _ := h.supervisor.State("dead"); st != enginehost.StateDead {
			t.Fatalf("dead engine never reached DEAD (state=%s)", st)
		}
	}
	return h
}

func TestSpeechdPython_ConformanceNotificationsAndOrdering(t *testing.T) {
	if !pythonSpeechdAvailable(t) {
		t.Skip("python3 or python3-speechd not available")
	}
	h := speechdConformanceHarness(t, false)
	script := pyConformancePreamble + `
c = new_client("vgo-py-notifications")
try:
    c.set_output_module("slow")
    # 1) all notifications on (enabled by the SSIPClient init handshake).
    id1, ev1 = speak_with_events(c, "notification on probe")
    check(ev1 == [], "events delivered before speak() returned 225: %r" % (ev1,))
    check(wait_for(lambda: "begin" in types_(ev1) and "end" in types_(ev1)),
          "on: missing begin/end: %r" % (ev1,))
    check(types_(ev1).count("begin") == 1 and types_(ev1).count("end") == 1,
          "on: event counts: %r" % (ev1,))
    print("NOTIFY_ON_OK id=%d" % id1, flush=True)

    # 2) all off: a completed message emits no events. The mask is snapshotted
    # per admitted message, so we turn notifications back on immediately and
    # queue a barrier on the same (client, engine, voice) triple: the
    # dispatcher serialises it behind id2, so its begin/end prove id2 has fully
    # completed (and would catch a daemon that masks at emission time).
    set_notif(c, "all", "off")
    id2, ev2 = speak_with_events(c, "notification off probe")
    set_notif(c, "all", "on")
    idb, evb = speak_with_events(c, "notification off barrier")
    check(wait_for(lambda: "begin" in types_(evb) and "end" in types_(evb), timeout=12.0),
          "off: barrier did not complete: %r" % (evb,))
    check(types_(ev2) == [], "off: events delivered: %r" % (ev2,))
    check(types_(evb) == ["begin", "end"], "off: barrier events: %r" % (evb,))
    print("NOTIFY_OFF_OK id=%d" % id2, flush=True)

    # 3) begin only: begin arrives, end is masked. Queue the barrier under an
    # all-on mask after begin; id3's per-message mask snapshot stays begin-only.
    set_notif(c, "all", "off")
    set_notif(c, "begin", "on")
    id3, ev3 = speak_with_events(c, "begin only probe")
    check(wait_for(lambda: "begin" in types_(ev3), timeout=12.0),
          "begin-only: no begin: %r" % (ev3,))
    set_notif(c, "all", "on")
    idb, evb = speak_with_events(c, "begin only barrier")
    check(wait_for(lambda: "begin" in types_(evb) and "end" in types_(evb), timeout=12.0),
          "begin-only: barrier did not complete: %r" % (evb,))
    check(types_(ev3) == ["begin"], "begin-only: want [begin], got %r" % (ev3,))
    print("NOTIFY_BEGIN_ONLY_OK id=%d" % id3, flush=True)

    # 4) cancel only + STOP self: active message produces CANCEL only. The
    # barrier queued after the cancel drains the triple, proving no late
    # lifecycle event for id4 arrives after the remaining synth delay.
    set_notif(c, "all", "off")
    set_notif(c, "cancel", "on")
    reset_slow_marker()
    id4, ev4 = speak_with_events(c, "cancel only probe")
    wait_slow_started()
    c.stop(speechd.Scope.SELF)
    check(wait_for(lambda: "cancel" in types_(ev4)), "cancel-only: no cancel: %r" % (ev4,))
    set_notif(c, "all", "on")
    idb, evb = speak_with_events(c, "cancel only barrier")
    check(wait_for(lambda: "begin" in types_(evb) and "end" in types_(evb), timeout=12.0),
          "cancel-only: barrier did not complete: %r" % (evb,))
    check(types_(ev4) == ["cancel"], "cancel-only: want [cancel], got %r" % (ev4,))
    print("NOTIFY_CANCEL_ONLY_OK id=%d" % id4, flush=True)

    # 5) failure injection (error_synth): the reply stream must stay synced
    # for the next command even though the SPEAK fails asynchronously.
    set_notif(c, "all", "off")
    c.set_output_module("error")
    res = c.speak("failing synth")
    check(res[0] == 225, "error engine SPEAK reply = %r" % (res,))
    rate = c.get_rate()
    vol = c.get_volume()
    pitch = c.get_pitch()
    check(rate is not None and vol is not None and pitch is not None,
          "post-failure GET desync rate=%r vol=%r pitch=%r" % (rate, vol, pitch))
    # A clean message after the failure still works with notifications on.
    c.set_output_module("slow")
    set_notif(c, "all", "on")
    id7, ev7 = speak_with_events(c, "clean after failure")
    check(wait_for(lambda: "begin" in types_(ev7) and "end" in types_(ev7)),
          "clean after failure missing events: %r" % (ev7,))
    print("ERROR_SYNC_OK rate=%r vol=%r pitch=%r id=%d" % (rate, vol, pitch, id7), flush=True)
finally:
    try:
        c.close()
    except Exception:
        pass

# 6) Raw-wire 225 ordering: 230 -> 225 -> 701 -> 702 with no interleaving.
r = RawSSIP()
try:
    raw_handshake(r, output_module="slow", notify="all on")
    r.send("SPEAK")
    r.send("hello ordering")
    r.send(".")
    got = []
    for _ in range(4):
        code, msg, data = r.read()
        got.append(code)
    check(got == [230, 225, 701, 702], "225 ordering frames = %r (want [230 225 701 702])" % (got,))
    code, msg, data = r.cmd("QUIT")
    check(code == 231, "raw QUIT -> %d" % code)
    print("RAW_225_ORDER_OK", flush=True)
finally:
    r.close()

# 7) Raw-wire safety exception: terminal failure 703 bypasses notification
# mask 0 and never desyncs the following command.
r = RawSSIP()
try:
    raw_handshake(r, output_module="error", notify="all off")
    r.send("SPEAK")
    r.send("fail with mask zero")
    r.send(".")
    got = []
    for _ in range(3):
        code, msg, data = r.read()
        got.append(code)
    check(got == [230, 225, 703], "mask0 failure frames = %r (want [230 225 703])" % (got,))
    code, msg, data = r.cmd("GET RATE")
    check(code == 251, "GET RATE after mask0 failure -> %d (stream desynced?)" % code)
    code, msg, data = r.cmd("QUIT")
    check(code == 231, "raw QUIT -> %d" % code)
    print("RAW_FAILURE_MASK0_OK", flush=True)
finally:
    r.close()
sys.exit(0)
`
	out := runPythonConformance(t, h, script, 45*time.Second)
	for _, want := range []string{
		"NOTIFY_ON_OK", "NOTIFY_OFF_OK", "NOTIFY_BEGIN_ONLY_OK",
		"NOTIFY_CANCEL_ONLY_OK", "ERROR_SYNC_OK", "RAW_225_ORDER_OK",
		"RAW_FAILURE_MASK0_OK",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("python conformance output missing %s:\n%s", want, out)
		}
	}
}

func TestSpeechdPython_ConformanceStopCancelScopes(t *testing.T) {
	if !pythonSpeechdAvailable(t) {
		t.Skip("python3 or python3-speechd not available")
	}
	h := speechdConformanceHarness(t, false)
	script := pyConformancePreamble + `
def stop_keeps_queue(scope, use_second):
    c1 = new_client("vgo-py-stop")
    c2 = new_client("vgo-py-stop-ctl") if use_second else None
    try:
        c1.set_output_module("slow")
        reset_slow_marker()
        id1, ev1 = speak_with_events(c1, "active one")
        wait_slow_started()
        id2, ev2 = speak_with_events(c1, "queued two")
        if use_second:
            target = int(c1._client_id) if scope == "uid" else speechd.Scope.ALL
            c2.stop(target)
        else:
            c1.stop(speechd.Scope.SELF)
        check(wait_for(lambda: "cancel" in types_(ev1)), "stop(%s): active not cancelled: %r" % (scope, ev1))
        check(wait_for(lambda: "begin" in types_(ev2) and "end" in types_(ev2), timeout=4.0),
              "stop(%s): queued did not complete: %r" % (scope, ev2))
        check("begin" not in types_(ev1) and "end" not in types_(ev1),
              "stop(%s): active lifecycle: %r" % (scope, ev1))
        check(types_(ev1).count("cancel") == 1, "stop(%s): active cancel count: %r" % (scope, ev1))
        check(types_(ev2).count("begin") == 1 and types_(ev2).count("end") == 1 and "cancel" not in types_(ev2),
              "stop(%s): queued lifecycle: %r" % (scope, ev2))
        print("STOP_%s_OK" % scope.upper(), flush=True)
    finally:
        try: c1.close()
        except Exception: pass
        if c2 is not None:
            try: c2.close()
            except Exception: pass

def cancel_clears_queue(scope, use_second):
    c1 = new_client("vgo-py-cancel")
    c2 = new_client("vgo-py-cancel-ctl") if use_second else None
    try:
        c1.set_output_module("slow")
        reset_slow_marker()
        id1, ev1 = speak_with_events(c1, "active one")
        wait_slow_started()
        id2, ev2 = speak_with_events(c1, "queued two")
        if use_second:
            target = int(c1._client_id) if scope == "uid" else speechd.Scope.ALL
            c2.cancel(target)
        else:
            c1.cancel(speechd.Scope.SELF)
        check(wait_for(lambda: "cancel" in types_(ev1) and "cancel" in types_(ev2)),
              "cancel(%s): events active=%r queued=%r" % (scope, ev1, ev2))
        check("begin" not in types_(ev1) and "end" not in types_(ev1),
              "cancel(%s): active lifecycle: %r" % (scope, ev1))
        check("begin" not in types_(ev2) and "end" not in types_(ev2),
              "cancel(%s): queued lifecycle: %r" % (scope, ev2))
        check(types_(ev1).count("cancel") == 1 and types_(ev2).count("cancel") == 1,
              "cancel(%s): cancel counts active=%r queued=%r" % (scope, ev1, ev2))
        print("CANCEL_%s_OK" % scope.upper(), flush=True)
    finally:
        try: c1.close()
        except Exception: pass
        if c2 is not None:
            try: c2.close()
            except Exception: pass

stop_keeps_queue("self", False)
stop_keeps_queue("all", True)
stop_keeps_queue("uid", True)
cancel_clears_queue("self", False)
cancel_clears_queue("all", True)
cancel_clears_queue("uid", True)
sys.exit(0)
`
	out := runPythonConformance(t, h, script, 45*time.Second)
	for _, want := range []string{
		"STOP_SELF_OK", "STOP_ALL_OK", "STOP_UID_OK",
		"CANCEL_SELF_OK", "CANCEL_ALL_OK", "CANCEL_UID_OK",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("python stop/cancel conformance output missing %s:\n%s", want, out)
		}
	}
}

func TestSpeechdPython_ConformanceQueueDeadUnicodeClose(t *testing.T) {
	if !pythonSpeechdAvailable(t) {
		t.Skip("python3 or python3-speechd not available")
	}
	h := speechdConformanceHarness(t, true)
	script := pyConformancePreamble + `
# 1) Queue full: synchronous 502 ERR QUEUE FULL from SPEAK data reply and
# from CHAR; the reply stream stays synced for later commands.
c = new_client("vgo-py-queue")
try:
    c.set_output_module("very-slow")
    accepted = 0
    refused = 0
    for i in range(12):
        try:
            res = c.speak("queue probe %d" % i)
            check(res[0] == 225, "queue speak reply = %r" % (res,))
            accepted += 1
        except speechd.SSIPDataError as e:
            text = str(e)
            check(text.startswith("502") and "QUEUE FULL" in text, "queue error = %r" % text)
            refused += 1
    check(accepted >= 1 and refused >= 1, "queue accepted=%d refused=%d" % (accepted, refused))
    try:
        c.char("x")
        check(False, "CHAR accepted while queue full")
    except speechd.SSIPCommandError as e:
        text = str(e)
        check(text.startswith("502") and "QUEUE FULL" in text, "CHAR queue error = %r" % text)
    rate = c.get_rate()
    check(rate is not None, "GET RATE after queue-full 502 failed")
    c.cancel(speechd.Scope.ALL)
    print("QUEUE_FULL_OK accepted=%d refused=%d" % (accepted, refused), flush=True)
finally:
    try: c.close()
    except Exception: pass

# 2) Dead engine: raw wire shows 230 -> 225 -> 703 terminal failure and a
# synced following GET RATE; SSIPClient then observes a working command path.
r = RawSSIP()
try:
    raw_handshake(r, output_module="dead", notify="all on")
    r.send("SPEAK")
    r.send("to dead engine")
    r.send(".")
    got = []
    for _ in range(3):
        code, msg, data = r.read()
        got.append(code)
    check(got == [230, 225, 703], "dead engine frames = %r (want [230 225 703])" % (got,))
    code, msg, data = r.cmd("GET RATE")
    check(code == 251, "GET RATE after dead engine -> %d" % code)
    code, msg, data = r.cmd("QUIT")
    check(code == 231, "raw QUIT -> %d" % code)
    print("DEAD_ENGINE_RAW_OK", flush=True)
finally:
    r.close()

c = new_client("vgo-py-dead")
try:
    c.set_output_module("dead")
    res = c.speak("to dead engine via client")
    check(res[0] == 225, "dead engine client SPEAK reply = %r" % (res,))
    rate = c.get_rate()
    check(rate is not None, "GET RATE after dead engine failure failed")
    print("DEAD_ENGINE_CLIENT_OK", flush=True)
finally:
    try: c.close()
    except Exception: pass

# 3) Unicode + long line (with dot-stuffed lines and a 70 KB data line).
c = new_client("vgo-py-unicode-long")
try:
    c.set_output_module("slow")
    # speechd 0.12.0 only dot-stuffs lines after CRLF, so use CRLF before a
    # lone "." line; a bare LF is also included to cover non-CRLF data lines.
    text = "Lead . dot line\r\n.\r\n..double\nПривет, мир! 日本語のテスト。😀\r\n" + ("x" * 70000)
    id1, ev1 = speak_with_events(c, text)
    check(ev1 == [], "long message events before 225 returned: %r" % (ev1,))
    check(wait_for(lambda: "begin" in types_(ev1) and "end" in types_(ev1), timeout=6.0),
          "unicode/long message missing begin/end: %r" % (ev1,))
    check(types_(ev1).index("begin") < types_(ev1).index("end"), "event order: %r" % (ev1,))
    check(c.get_rate() is not None, "GET RATE after unicode/long message failed")
    print("UNICODE_LONG_OK len=%d" % len(text), flush=True)
finally:
    try: c.close()
    except Exception: pass

# 4) EOF / close behavior: close while a message is active, and EOF in the
# middle of a SPEAK data block; a fresh client must still work.
c = new_client("vgo-py-eof-active")
c.set_output_module("slow")
res = c.speak("abandoned active utterance")
check(res[0] == 225, "eof-active SPEAK reply = %r" % (res,))
c.close()

path = os.environ["SPEECHD_ADDRESS"].split(":", 1)[1]
s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
s.connect(path)
s.sendall(b"SPEAK\r\npartial data with no terminator")
s.close()
time.sleep(0.2)

c2 = new_client("vgo-py-after-eof")
try:
    c2.set_output_module("slow")
    id2, ev2 = speak_with_events(c2, "after eof")
    check(wait_for(lambda: "begin" in types_(ev2) and "end" in types_(ev2), timeout=6.0),
          "post-EOF SPEAK missing begin/end: %r" % (ev2,))
    check(c2.get_rate() is not None, "GET RATE after EOF cleanup failed")
    print("EOF_CLOSE_OK", flush=True)
finally:
    try: c2.close()
    except Exception: pass
sys.exit(0)
`
	out := runPythonConformance(t, h, script, 35*time.Second)
	for _, want := range []string{
		"QUEUE_FULL_OK", "DEAD_ENGINE_RAW_OK", "DEAD_ENGINE_CLIENT_OK",
		"UNICODE_LONG_OK", "EOF_CLOSE_OK",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("python queue/dead/unicode/close output missing %s:\n%s", want, out)
		}
	}
}
