package main

import (
	"strings"
	"testing"
	"time"

	enginehost "voicego/internal/plugin"
	apisink "voicego/pkg/api/sink"
)

// TestSpeechdPython_PauseResumeInAudio drives the real speechd.SSIPClient
// pause()/resume() methods against an isolated voicegod harness with a custom
// PauseController sink: the Python callback receives begin → pause → resume →
// end for the message, and the sink's Pause/Resume are each called once.
func TestSpeechdPython_PauseResumeInAudio(t *testing.T) {
	if !pythonSpeechdAvailable(t) {
		t.Skip("python3 or python3-speechd not available")
	}
	sink := newPauseIntegrationSink("fake")
	sink.writeDelay = 10 * time.Millisecond
	h := startPauseHarness(t, pauseHarnessOptions{
		// 300ms first-chunk delay ensures speak() returns (and the Python
		// client registers its callback) before BEGIN is emitted.
		defaultEngine: "stub",
		specs: []pauseEngineSpec{{name: "stub", load: enginehost.LoadEager,
			tomlBody: "mode = \"slow_synth\"\nfirst_chunk_delay = \"300ms\"\nduration_per_char = \"10ms\"\nmin_duration = \"10ms\"\n"}},
		outputs:       map[string]apisink.Plugin{"fake": sink},
		defaultOutput: "fake",
	})

	script := `
import sys, time
import speechd

def wait_for(pred, timeout=6.0):
    end = time.monotonic() + timeout
    while time.monotonic() < end:
        if pred():
            return True
        time.sleep(0.01)
    return pred()

c = speechd.SSIPClient("vgo-py-pause-in-audio", component="pytest", user="unknown", autospawn=False)
try:
    c.set_output_module("stub")
    ev = []
    def cb(t, **kw):
        ev.append(t)
    res = c.speak("a" * 160, callback=cb)
    assert res[0] == 225, "speak reply=%r" % (res,)
    mid = int(res[2][0])
    assert wait_for(lambda: "begin" in ev), "no begin callback: %r" % (ev,)
    c.pause(speechd.Scope.SELF)
    assert wait_for(lambda: "pause" in ev), "no pause callback: %r" % (ev,)
    before = list(ev)
    time.sleep(0.15)
    assert ev == before, "events while paused: before=%r after=%r" % (before, ev)
    assert "resume" not in ev and "end" not in ev, "unexpected resume/end while paused: %r" % (ev,)
    c.resume(speechd.Scope.SELF)
    assert wait_for(lambda: "resume" in ev and "end" in ev), "missing resume/end: %r" % (ev,)
    assert ev.count("begin") == 1 and ev.count("pause") == 1 and ev.count("resume") == 1 and ev.count("end") == 1, "event counts: %r" % (ev,)
    assert "cancel" not in ev, "unexpected cancel: %r" % (ev,)
    print("PY_PAUSE_IN_AUDIO_OK id=%d ev=%s" % (mid, ",".join(ev)), flush=True)
finally:
    try:
        c.close()
    except Exception:
        pass
sys.exit(0)
`
	out := runPythonConformance(t, h, script, 30*time.Second)
	if !strings.Contains(out, "PY_PAUSE_IN_AUDIO_OK") {
		t.Fatalf("python pause/resume in-audio output missing OK marker:\n%s", out)
	}
	sn := sink.snapshot()
	if sn.pauseCalls != 1 || sn.resumeCalls != 1 || sn.paused {
		t.Fatalf("sink pause/resume/paused = %d/%d/%t, want 1/1/false",
			sn.pauseCalls, sn.resumeCalls, sn.paused)
	}
	idx := pauseSinkOpIndexes(sn.ops, "pause", "resume")
	if idx["pause"] < 0 || idx["resume"] < idx["pause"] {
		t.Fatalf("sink ops pause/resume order wrong: %v", sn.ops)
	}
}

// TestSpeechdPython_PauseResumeScopes covers Python-client scope control:
// pause/resume by numeric UID and Scope.ALL, verifying blocked messages emit
// no BEGIN until the target is resumed and unaffected clients keep speaking.
func TestSpeechdPython_PauseResumeScopes(t *testing.T) {
	if !pythonSpeechdAvailable(t) {
		t.Skip("python3 or python3-speechd not available")
	}
	// A short first-chunk delay avoids the Python speak() callback-registration
	// race (the callback is added after send_data returns).
	const slowFastStub = `mode = "slow_synth"
first_chunk_delay = "150ms"
duration_per_char = "0s"
min_duration = "10ms"
`
	h := startPauseHarness(t, pauseHarnessOptions{
		defaultEngine: "stub",
		specs:         []pauseEngineSpec{{name: "stub", load: enginehost.LoadEager, tomlBody: slowFastStub}},
	})

	script := `
import sys, time
import speechd

def wait_for(pred, timeout=6.0):
    end = time.monotonic() + timeout
    while time.monotonic() < end:
        if pred():
            return True
        time.sleep(0.01)
    return pred()

def speak_with_events(c, text):
    ev = []
    def cb(t, **kw):
        ev.append(t)
    res = c.speak(text, callback=cb)
    assert res[0] == 225, "speak reply=%r" % (res,)
    return int(res[2][0]), ev

c1 = speechd.SSIPClient("vgo-py-pause-scope-1", component="pytest", user="unknown", autospawn=False)
c2 = speechd.SSIPClient("vgo-py-pause-scope-2", component="pytest", user="unknown", autospawn=False)
try:
    uid1 = int(c1._client_id)
    # Numeric UID scope targets only c1.
    c2.pause(uid1)
    id1, ev1 = speak_with_events(c1, "uid paused")
    time.sleep(0.20)
    assert "begin" not in ev1, "c1 began while paused by uid: %r" % (ev1,)
    id2, ev2 = speak_with_events(c2, "c2 unaffected")
    assert wait_for(lambda: "begin" in ev2 and "end" in ev2), "c2 did not complete: %r" % (ev2,)
    c2.resume(uid1)
    assert wait_for(lambda: "begin" in ev1 and "end" in ev1), "c1 did not resume via uid: %r" % (ev1,)
    print("PY_PAUSE_UID_OK id1=%d id2=%d" % (id1, id2), flush=True)

    # Scope.ALL pauses both live sessions; RESUME ALL releases both.
    c1.pause(speechd.Scope.ALL)
    id3, ev3 = speak_with_events(c1, "all paused one")
    id4, ev4 = speak_with_events(c2, "all paused two")
    time.sleep(0.25)
    assert "begin" not in ev3 and "begin" not in ev4, "ALL paused messages began: %r %r" % (ev3, ev4)
    c1.resume(speechd.Scope.ALL)
    assert wait_for(lambda: "begin" in ev3 and "end" in ev3), "c1 not resumed by ALL: %r" % (ev3,)
    assert wait_for(lambda: "begin" in ev4 and "end" in ev4), "c2 not resumed by ALL: %r" % (ev4,)
    print("PY_PAUSE_ALL_OK id3=%d id4=%d" % (id3, id4), flush=True)
finally:
    for c in (c1, c2):
        try:
            c.close()
        except Exception:
            pass
sys.exit(0)
`
	out := runPythonConformance(t, h, script, 30*time.Second)
	for _, want := range []string{"PY_PAUSE_UID_OK", "PY_PAUSE_ALL_OK"} {
		if !strings.Contains(out, want) {
			t.Fatalf("python pause scope output missing %s:\n%s", want, out)
		}
	}
}
