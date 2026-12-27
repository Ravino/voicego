package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"voicego/internal/dispatch"
	enginehost "voicego/internal/plugin"
	apisink "voicego/pkg/api/sink"
)

// longPauseText builds a text whose stub audio duration (with
// duration_per_char=10ms) keeps the utterance in audio long enough for an
// in-audio PAUSE to land deterministically.
func longPauseText(n int) string { return strings.Repeat("a", n) }

const pauseSlowStub = `mode = "slow_synth"
first_chunk_delay = "150ms"
duration_per_char = "10ms"
min_duration = "10ms"
`

// pauseFastStub is the no-first-chunk-delay sibling of pauseSlowStub. It still
// sizes audio by text length (duration_per_char=10ms) so longPauseText keeps an
// utterance in audio across many chunks after the first sink Write; a zero
// duration collapses it to a single 10ms chunk whose EOF races the test's
// PAUSE/Poll round-trip under -race (observed as a 4s timeout in CI).
const pauseFastStub = `mode = "silence"
duration_per_char = "10ms"
min_duration = "10ms"
`

// eventsForID returns the lifecycle event codes (7xx) observed for msgID.
func eventsForID(frames []ssipFrame, id string) []int {
	var out []int
	for _, fr := range frames {
		if fr.code >= 700 && fr.code < 800 && pauseFrameMatchesID(fr, id) {
			out = append(out, fr.code)
		}
	}
	return out
}

func eqCodes(got, want []int) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func pauseExpectNoFrame(t *testing.T, c *ssipClient, d time.Duration) {
	t.Helper()
	select {
	case fr := <-c.frames:
		t.Fatalf("unexpected frame while quiet: %d body=%v", fr.code, fr.body)
	case <-time.After(d):
	}
}

// pauseClientID issues HISTORY GET CLIENT_ID and returns the client id string.
func pauseClientID(t *testing.T, c *ssipClient) string {
	t.Helper()
	c.send(t, "HISTORY GET CLIENT_ID")
	frames := pauseReadCode(t, c, 245, 2*time.Second)
	fr, ok := pauseHasCode(frames, 245)
	if !ok || len(fr.body) == 0 || fr.body[0] == "" {
		t.Fatalf("HISTORY GET CLIENT_ID reply body=%v, want non-empty id", fr.body)
	}
	return fr.body[0]
}

// TestIntegrationPause_InAudioOrderingAndSinkOps drives a full in-audio
// PAUSE/RESUME sequence through the real stub plugin over gRPC and a fake
// PauseController sink: 704/705 per episode, sink Pause/Resume exactly once
// per episode, no sink Writes while paused, ordered events and clean END.
func TestIntegrationPause_InAudioOrderingAndSinkOps(t *testing.T) {
	sink := newPauseIntegrationSink("fake")
	sink.writeDelay = 15 * time.Millisecond
	h := startPauseHarness(t, pauseHarnessOptions{
		defaultEngine: "stub",
		specs:         []pauseEngineSpec{{name: "stub", load: enginehost.LoadEager, tomlBody: pauseSlowStub}},
		outputs:       map[string]apisink.Plugin{"fake": sink},
		defaultOutput: "fake",
	})
	c := h.dialClient(t)

	id := pauseSpeak(t, c, longPauseText(160))
	all := pauseReadCode(t, c, 701, 4*time.Second)
	pauseWaitFor(t, "first sink write", 3*time.Second, func() bool { return sink.writeCount() >= 1 })

	// Episode 1.
	c.send(t, "PAUSE self")
	all = append(all, pauseReadUntil(t, c, 3*time.Second, func(got []ssipFrame) bool {
		_, r := pauseHasCode(got, 211)
		_, p := pauseHasCode(got, 704)
		return r && p
	})...)
	sn := sink.snapshot()
	if sn.pauseCalls != 1 || !sn.paused {
		t.Fatalf("after 704 sink pauseCalls=%d paused=%t, want 1/true", sn.pauseCalls, sn.paused)
	}
	writesAtPause := sn.writes
	pauseExpectNoFrame(t, c, 120*time.Millisecond)
	if got := sink.writeCount(); got != writesAtPause {
		t.Fatalf("sink writes advanced during pause: %d -> %d", writesAtPause, got)
	}
	c.send(t, "RESUME self")
	all = append(all, pauseReadUntil(t, c, 3*time.Second, func(got []ssipFrame) bool {
		_, r := pauseHasCode(got, 212)
		_, p := pauseHasCode(got, 705)
		return r && p
	})...)
	if sn := sink.snapshot(); sn.resumeCalls != 1 || sn.paused {
		t.Fatalf("after 705 sink resumeCalls=%d paused=%t, want 1/false", sn.resumeCalls, sn.paused)
	}

	// Episode 2 on the same in-flight utterance: another 704/705 pair, still
	// a single final 702.
	c.send(t, "PAUSE self")
	all = append(all, pauseReadUntil(t, c, 3*time.Second, func(got []ssipFrame) bool {
		_, r := pauseHasCode(got, 211)
		_, p := pauseHasCode(got, 704)
		return r && p
	})...)
	pauseWaitFor(t, "second sink Pause", 3*time.Second, func() bool {
		return sink.snapshot().pauseCalls == 2
	})
	pauseExpectNoFrame(t, c, 80*time.Millisecond)
	c.send(t, "RESUME self")
	all = append(all, pauseReadUntil(t, c, 4*time.Second, func(got []ssipFrame) bool {
		_, r := pauseHasCode(got, 212)
		_, e := pauseHasCode(got, 702)
		return r && e
	})...)

	if got, want := eventsForID(all, id), []int{701, 704, 705, 704, 705, 702}; !eqCodes(got, want) {
		t.Fatalf("events for id %s = %v, want %v (all frames: %v)", id, got, want, frameCodes(all))
	}
	sn = sink.snapshot()
	if sn.pauseCalls != 2 || sn.resumeCalls != 2 || sn.paused {
		t.Fatalf("final sink pause/resume/paused = %d/%d/%t, want 2/2/false", sn.pauseCalls, sn.resumeCalls, sn.paused)
	}
	idx := pauseSinkOpIndexes(sn.ops, "pause", "resume")
	if idx["pause"] < 0 || idx["resume"] < idx["pause"] {
		t.Fatalf("sink ops pause/resume order wrong: %v", sn.ops)
	}
	// No 703, exactly one 702 for the message.
	if _, ok := pauseHasCode(all, 703); ok {
		t.Fatalf("unexpected 703 in frames: %v", frameCodes(all))
	}
	c.send(t, "QUIT")
}

// TestIntegrationPause_NotificationMasks verifies each admission-time mask
// combination end-to-end: pause-only sees 704 but not 705/702, resume-only
// sees 705 but not 704/701/702, all-off sees no 7xx events, and a failure
// terminal safety path is unaffected (covered separately in server tests).
func TestIntegrationPause_NotificationMasks(t *testing.T) {
	cases := []struct {
		name        string
		eventsOn    []string
		wantPresent []int
		wantAbsent  []int
	}{
		{"pause only", []string{"pause"}, []int{704}, []int{701, 702, 703, 705}},
		{"resume only", []string{"resume"}, []int{705}, []int{701, 702, 703, 704}},
		{"all off", nil, nil, []int{701, 702, 703, 704, 705}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sink := newPauseIntegrationSink("fake")
			sink.writeDelay = 10 * time.Millisecond
			h := startPauseHarness(t, pauseHarnessOptions{
				defaultEngine: "stub",
				specs:         []pauseEngineSpec{{name: "stub", load: enginehost.LoadEager, tomlBody: pauseSlowStub}},
				outputs:       map[string]apisink.Plugin{"fake": sink},
				defaultOutput: "fake",
			})
			c := h.dialClient(t)
			pauseSetNotification(t, c, "all", "off")
			for _, ev := range tc.eventsOn {
				pauseSetNotification(t, c, ev, "on")
			}
			id := pauseSpeak(t, c, longPauseText(80))
			pauseWaitFor(t, "first sink write", 4*time.Second, func() bool { return sink.writeCount() >= 1 })

			var frames []ssipFrame
			c.send(t, "PAUSE self")
			frames = append(frames, pauseReadUntil(t, c, 3*time.Second, func(got []ssipFrame) bool {
				_, ok := pauseHasCode(got, 211)
				return ok
			})...)
			pauseWaitFor(t, "sink Pause call", 3*time.Second, func() bool {
				return sink.snapshot().pauseCalls == 1
			})
			frames = append(frames, pauseCollectFor(t, c, 120*time.Millisecond)...)

			c.send(t, "RESUME self")
			frames = append(frames, pauseReadUntil(t, c, 3*time.Second, func(got []ssipFrame) bool {
				_, ok := pauseHasCode(got, 212)
				return ok
			})...)
			pauseWaitFor(t, "sink Resume call", 3*time.Second, func() bool {
				return sink.snapshot().resumeCalls == 1
			})
			// Wait for the utterance to fully drain, then use a command reply
			// as a FIFO barrier for any late events.
			pauseWaitFor(t, "utterance drain", 5*time.Second, func() bool {
				return sink.snapshot().drainCalls >= 1
			})
			c.send(t, "HELLO")
			frames = append(frames, pauseReadUntil(t, c, 2*time.Second, func(got []ssipFrame) bool {
				_, ok := pauseHasCode(got, 200)
				return ok
			})...)

			allEvents := pauseEventsFilter(frames, 701, 702, 703, 704, 705)
			for _, code := range tc.wantPresent {
				if _, ok := pauseHasCode(frames, code); !ok {
					t.Errorf("expected event %d in frames %v", code, frameCodes(frames))
				}
			}
			for _, code := range tc.wantAbsent {
				for _, fr := range frames {
					if fr.code == code {
						t.Errorf("unexpected event %d (events=%v frames=%v)", code, allEvents, frameCodes(frames))
					}
				}
			}
			// Any 704/705 present must carry the message id.
			for _, fr := range frames {
				if (fr.code == 704 || fr.code == 705) && !pauseFrameMatchesID(fr, id) {
					t.Errorf("event %d body=%v, want id %s", fr.code, fr.body, id)
				}
			}
			c.send(t, "QUIT")
		})
	}
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// TestIntegrationPause_Scopes drives raw SSIP PAUSE/RESUME scope grammar over
// a real socket: self, all, UID, unknown UID, <=0, invalid token, missing
// scope, duplicate pause/resume and queued-message ordering.
func TestIntegrationPause_Scopes(t *testing.T) {
	h := startPauseHarness(t, pauseHarnessOptions{
		defaultEngine: "stub",
		specs:         []pauseEngineSpec{{name: "stub", load: enginehost.LoadEager, tomlBody: pauseFastStub}},
	})
	c1 := h.dialClient(t)
	c2 := h.dialClient(t)

	// Baseline: c2 speaks normally.
	id0 := pauseSpeak(t, c2, "baseline")
	if got := eventsForID(pauseReadCode(t, c2, 702, 3*time.Second), id0); !eqCodes(got, []int{701, 702}) {
		t.Fatalf("baseline events = %v, want [701 702]", got)
	}

	// self pauses only the caller.
	c1.send(t, "PAUSE self")
	if fr := pauseNextFrame(t, c1, 2*time.Second); fr.code != 211 {
		t.Fatalf("PAUSE self reply = %d body=%v, want 211", fr.code, fr.body)
	}
	id1 := pauseSpeak(t, c1, "paused")
	pauseExpectNoFrame(t, c1, 80*time.Millisecond)
	id2 := pauseSpeak(t, c2, "unaffected")
	if got := eventsForID(pauseReadCode(t, c2, 702, 3*time.Second), id2); !eqCodes(got, []int{701, 702}) {
		t.Fatalf("c2 unaffected events = %v, want [701 702]", got)
	}
	c1.send(t, "RESUME self")
	rest := pauseReadUntil(t, c1, 3*time.Second, func(got []ssipFrame) bool {
		_, r := pauseHasCode(got, 212)
		return r && frameIDHasEvent(got, id1, 702)
	})
	if got := eventsForID(rest, id1); !eqCodes(got, []int{701, 702}) {
		t.Fatalf("c1 resumed events = %v, want [701 702]", got)
	}

	// Duplicate PAUSE is idempotent; queued messages wait silently, preserve
	// order and complete after RESUME.
	c1.send(t, "PAUSE self")
	if fr := pauseNextFrame(t, c1, 2*time.Second); fr.code != 211 {
		t.Fatalf("PAUSE self reply = %d, want 211", fr.code)
	}
	c1.send(t, "PAUSE self")
	if fr := pauseNextFrame(t, c1, 2*time.Second); fr.code != 211 {
		t.Fatalf("duplicate PAUSE self reply = %d, want 211", fr.code)
	}
	var queued []string
	for i := 0; i < 3; i++ {
		queued = append(queued, pauseSpeak(t, c1, fmt.Sprintf("queued-%d", i)))
	}
	pauseExpectNoFrame(t, c1, 100*time.Millisecond)
	c1.send(t, "RESUME self")
	all := pauseReadUntil(t, c1, 4*time.Second, func(got []ssipFrame) bool {
		n := 0
		for _, fr := range got {
			if fr.code == 702 {
				n++
			}
		}
		return n >= len(queued)
	})
	wantIdx := 0
	for _, fr := range all {
		if fr.code != 701 && fr.code != 702 {
			continue
		}
		if !pauseFrameMatchesID(fr, queued[wantIdx]) {
			t.Fatalf("queued event %d body=%v, want id %s (events order wrong)", fr.code, fr.body, queued[wantIdx])
		}
		if fr.code == 702 {
			wantIdx++
		}
	}
	if wantIdx != len(queued) {
		t.Fatalf("only %d/%d queued messages completed: %v", wantIdx, len(queued), frameCodes(all))
	}

	// UID scope targets exactly the named client; unknown UID is a success
	// no-op; numeric <= 0 is 406 and non-numeric is 514 (canonical profile).
	c1uid := pauseClientID(t, c1)
	c2.send(t, "PAUSE "+c1uid)
	if fr := pauseNextFrame(t, c2, 2*time.Second); fr.code != 211 {
		t.Fatalf("PAUSE uid reply = %d body=%v, want 211", fr.code, fr.body)
	}
	id3 := pauseSpeak(t, c1, "uid paused")
	pauseExpectNoFrame(t, c1, 80*time.Millisecond)
	id4 := pauseSpeak(t, c2, "c2 still runs")
	if got := eventsForID(pauseReadCode(t, c2, 702, 3*time.Second), id4); !eqCodes(got, []int{701, 702}) {
		t.Fatalf("c2 during uid pause events = %v, want [701 702]", got)
	}
	c2.send(t, "RESUME "+c1uid)
	if fr := pauseNextFrame(t, c2, 2*time.Second); fr.code != 212 {
		t.Fatalf("RESUME uid reply = %d body=%v, want 212", fr.code, fr.body)
	}
	rest = pauseReadUntil(t, c1, 3*time.Second, func(got []ssipFrame) bool {
		_, ok := pauseHasCode(got, 702)
		return ok
	})
	if got := eventsForID(rest, id3); !eqCodes(got, []int{701, 702}) {
		t.Fatalf("c1 uid-resumed events = %v, want [701 702]", got)
	}

	c2.send(t, "PAUSE 999999")
	if fr := pauseNextFrame(t, c2, 2*time.Second); fr.code != 211 {
		t.Fatalf("PAUSE unknown uid reply = %d, want 211", fr.code)
	}
	c2.send(t, "RESUME 999999")
	if fr := pauseNextFrame(t, c2, 2*time.Second); fr.code != 212 {
		t.Fatalf("RESUME unknown uid reply = %d, want 212", fr.code)
	}
	id5 := pauseSpeak(t, c2, "still unpaused")
	if got := eventsForID(pauseReadCode(t, c2, 702, 3*time.Second), id5); !eqCodes(got, []int{701, 702}) {
		t.Fatalf("post-unknown-uid events = %v, want [701 702]", got)
	}

	for _, tc := range []struct {
		line string
		code int
	}{
		{"PAUSE 0", 406},
		{"PAUSE -1", 406},
		{"RESUME 0", 406},
		{"RESUME -7", 406},
		{"PAUSE bogus", 514},
		{"RESUME bogus", 514},
	} {
		c1.send(t, tc.line)
		if fr := pauseNextFrame(t, c1, 2*time.Second); fr.code != tc.code {
			t.Fatalf("%q reply = %d body=%v, want %d", tc.line, fr.code, fr.body, tc.code)
		}
	}

	// Missing scope defaults to self and is a real pause/resume.
	c1.send(t, "PAUSE")
	if fr := pauseNextFrame(t, c1, 2*time.Second); fr.code != 211 {
		t.Fatalf("PAUSE (missing scope) reply = %d, want 211", fr.code)
	}
	id6 := pauseSpeak(t, c1, "missing scope paused")
	pauseExpectNoFrame(t, c1, 80*time.Millisecond)
	c1.send(t, "RESUME")
	rest = pauseReadUntil(t, c1, 3*time.Second, func(got []ssipFrame) bool {
		_, r := pauseHasCode(got, 212)
		return r && frameIDHasEvent(got, id6, 702)
	})
	if got := eventsForID(rest, id6); !eqCodes(got, []int{701, 702}) {
		t.Fatalf("missing-scope resumed events = %v, want [701 702]", got)
	}
	c1.send(t, "QUIT")
	c2.send(t, "QUIT")
}

// TestIntegrationPause_AllScopeAndNewSession: PAUSE all snapshots live sessions
// (including the caller), new sessions start unpaused, and STOP/CANCEL clear
// the pause gate.
func TestIntegrationPause_AllScopeAndNewSession(t *testing.T) {
	h := startPauseHarness(t, pauseHarnessOptions{
		defaultEngine: "stub",
		specs:         []pauseEngineSpec{{name: "stub", load: enginehost.LoadEager, tomlBody: pauseFastStub}},
	})
	c1 := h.dialClient(t)
	c2 := h.dialClient(t)
	c1.send(t, "PAUSE all")
	if fr := pauseNextFrame(t, c1, 2*time.Second); fr.code != 211 {
		t.Fatalf("PAUSE all reply = %d, want 211", fr.code)
	}
	id1 := pauseSpeak(t, c1, "one")
	id2 := pauseSpeak(t, c2, "two")
	pauseExpectNoFrame(t, c1, 80*time.Millisecond)
	pauseExpectNoFrame(t, c2, 10*time.Millisecond)

	// A session created after PAUSE all is not affected.
	c3 := h.dialClient(t)
	id3 := pauseSpeak(t, c3, "three")
	if got := eventsForID(pauseReadCode(t, c3, 702, 3*time.Second), id3); !eqCodes(got, []int{701, 702}) {
		t.Fatalf("new session events = %v, want [701 702]", got)
	}
	c1.send(t, "RESUME all")
	restAll := pauseReadUntil(t, c1, 4*time.Second, func(got []ssipFrame) bool {
		_, r := pauseHasCode(got, 212)
		return r && frameIDHasEvent(got, id1, 702)
	})
	if fr, ok := pauseHasCode(restAll, 212); !ok || fr.code != 212 {
		t.Fatalf("RESUME all reply missing: %v", frameCodes(restAll))
	}
	if got := eventsForID(restAll, id1); !eqCodes(got, []int{701, 702}) {
		t.Fatalf("c1 resumed events = %v, want [701 702]", got)
	}
	if got := eventsForID(pauseReadCode(t, c2, 702, 3*time.Second), id2); !eqCodes(got, []int{701, 702}) {
		t.Fatalf("c2 resumed events = %v, want [701 702]", got)
	}

	// STOP clears the pause gate and queued messages survive.
	c1.send(t, "PAUSE self")
	if fr := pauseNextFrame(t, c1, 2*time.Second); fr.code != 211 {
		t.Fatalf("PAUSE self reply = %d, want 211", fr.code)
	}
	id4 := pauseSpeak(t, c1, "stop-cleared")
	pauseExpectNoFrame(t, c1, 80*time.Millisecond)
	c1.send(t, "STOP self")
	restStop := pauseReadUntil(t, c1, 3*time.Second, func(got []ssipFrame) bool {
		_, r := pauseHasCode(got, 210)
		return r && frameIDHasEvent(got, id4, 702)
	})
	if got := eventsForID(restStop, id4); !eqCodes(got, []int{701, 702}) {
		t.Fatalf("after STOP pause-clear events = %v, want [701 702]", got)
	}

	// CANCEL clears the pause gate and cancels queued messages.
	c1.send(t, "PAUSE self")
	if fr := pauseNextFrame(t, c1, 2*time.Second); fr.code != 211 {
		t.Fatalf("PAUSE self reply = %d, want 211", fr.code)
	}
	id5 := pauseSpeak(t, c1, "cancel-cleared")
	pauseExpectNoFrame(t, c1, 80*time.Millisecond)
	c1.send(t, "CANCEL self")
	term := pauseReadUntil(t, c1, 3*time.Second, func(got []ssipFrame) bool {
		_, a := pauseHasCode(got, 213)
		_, b := pauseHasCode(got, 703)
		return a && b
	})
	if got := eventsForID(term, id5); !eqCodes(got, []int{703}) {
		t.Fatalf("cancel-cleared events = %v, want [703]", got)
	}
	id6 := pauseSpeak(t, c1, "after cancel")
	if got := eventsForID(pauseReadCode(t, c1, 702, 3*time.Second), id6); !eqCodes(got, []int{701, 702}) {
		t.Fatalf("after CANCEL events = %v, want [701 702]", got)
	}
	c1.send(t, "QUIT")
	c2.send(t, "QUIT")
	c3.send(t, "QUIT")
}

// TestIntegrationPause_BeforeFirstChunk pauses while the engine is still
// working on the first chunk: the attempt is aborted without BEGIN/704/705,
// the old utterance is cancelled, the retry carries a fresh attempt-unique id,
// and audio is written only after RESUME.
func TestIntegrationPause_BeforeFirstChunk(t *testing.T) {
	marker := t.TempDir() + "/slow.marker"
	sink := newPauseIntegrationSink("fake")
	h := startPauseHarness(t, pauseHarnessOptions{
		defaultEngine: "stub",
		specs: []pauseEngineSpec{{name: "stub", load: enginehost.LoadEager,
			tomlBody: fmt.Sprintf("mode = \"slow_synth\"\nfirst_chunk_delay = \"1000ms\"\nstart_marker = %q\nduration_per_char = \"10ms\"\nmin_duration = \"10ms\"\n", marker)}},
		outputs:       map[string]apisink.Plugin{"fake": sink},
		defaultOutput: "fake",
	})
	c := h.dialClient(t)
	id := pauseSpeak(t, c, "pre-begin")
	// The supervisor may have written a boot warmup id ("warmup-...") to the
	// marker; wait until our utterance's attempt id appears.
	var firstID []byte
	pauseWaitFor(t, "start_marker with utterance attempt id", 3*time.Second, func() bool {
		b, rerr := os.ReadFile(marker)
		if rerr == nil && strings.HasPrefix(string(b), "u-") {
			firstID = b
			return true
		}
		return false
	})
	if !strings.HasSuffix(string(firstID), "-1") {
		t.Fatalf("first attempt utterance id = %q, want u-...-1", firstID)
	}

	c.send(t, "PAUSE self")
	if fr := pauseNextFrame(t, c, 2*time.Second); fr.code != 211 {
		t.Fatalf("PAUSE self reply = %d, want 211", fr.code)
	}
	pauseExpectNoFrame(t, c, 150*time.Millisecond)
	if sn := sink.snapshot(); sn.writes != 0 {
		t.Fatalf("sink writes before resume = %d, want 0", sn.writes)
	}

	c.send(t, "RESUME self")
	all := pauseReadUntil(t, c, 5*time.Second, func(got []ssipFrame) bool {
		_, r := pauseHasCode(got, 212)
		return r && frameIDHasEvent(got, id, 702)
	})
	// The retry must use a fresh attempt-unique utterance id.
	pauseWaitFor(t, "retry start marker with new attempt id", 4*time.Second, func() bool {
		b, rerr := os.ReadFile(marker)
		return rerr == nil && len(b) > 0 && string(b) != string(firstID)
	})
	secondID, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("read retry start_marker: %v", err)
	}
	if string(secondID) == string(firstID) {
		t.Fatalf("retry reused utterance id %q", firstID)
	}
	if !strings.HasPrefix(string(secondID), "u-") || !strings.HasSuffix(string(secondID), "-2") {
		t.Fatalf("retry utterance id = %q, want attempt suffix -2", secondID)
	}
	if got, want := eventsForID(all, id), []int{701, 702}; !eqCodes(got, want) {
		t.Fatalf("pre-begin pause events = %v, want %v (no 704/705 before BEGIN)", got, want)
	}
	sn := sink.snapshot()
	if sn.writes == 0 {
		t.Fatal("resumed utterance never wrote audio to the sink")
	}
	if sn.pauseCalls != 0 || sn.resumeCalls != 0 {
		t.Fatalf("pre-begin abort called sink Pause/Resume %d/%d, want 0/0", sn.pauseCalls, sn.resumeCalls)
	}
	c.send(t, "QUIT")
}

// TestIntegrationPause_After701BeforeFirstWrite pauses after BEGIN was emitted
// but while the sink Open is still blocked: one 704/705 episode, no duplicate
// 701, no audio written before resume, and a single opened handle.
func TestIntegrationPause_After701BeforeFirstWrite(t *testing.T) {
	sink := newPauseIntegrationSink("fake")
	sink.openGate = make(chan struct{})
	h := startPauseHarness(t, pauseHarnessOptions{
		defaultEngine: "stub",
		specs:         []pauseEngineSpec{{name: "stub", load: enginehost.LoadEager, tomlBody: pauseFastStub}},
		outputs:       map[string]apisink.Plugin{"fake": sink},
		defaultOutput: "fake",
	})
	c := h.dialClient(t)
	id := pauseSpeak(t, c, "after begin")
	begin := pauseReadCode(t, c, 701, 3*time.Second)
	if fr, ok := pauseHasCode(begin, 701); !ok || !pauseFrameMatchesID(fr, id) {
		t.Fatalf("BEGIN frame = %v, want 701 id %s", begin, id)
	}
	if sn := sink.snapshot(); sn.writes != 0 {
		t.Fatalf("writes before Open release = %d, want 0", sn.writes)
	}

	c.send(t, "PAUSE self")
	all := append(begin, pauseReadUntil(t, c, 3*time.Second, func(got []ssipFrame) bool {
		_, r := pauseHasCode(got, 211)
		_, p := pauseHasCode(got, 704)
		return r && p
	})...)
	if sn := sink.snapshot(); sn.writes != 0 {
		t.Fatalf("writes after 704 but before resume = %d, want 0", sn.writes)
	}

	close(sink.openGate)
	c.send(t, "RESUME self")
	all = append(all, pauseReadUntil(t, c, 4*time.Second, func(got []ssipFrame) bool {
		_, r := pauseHasCode(got, 212)
		_, e := pauseHasCode(got, 702)
		return r && e
	})...)

	if got, want := eventsForID(all, id), []int{701, 704, 705, 702}; !eqCodes(got, want) {
		t.Fatalf("after-701-before-write events = %v, want %v (frames=%v)", got, want, frameCodes(all))
	}
	sn := sink.snapshot()
	if sn.openCalls != 1 {
		t.Fatalf("sink open calls = %d, want 1", sn.openCalls)
	}
	if sn.writes == 0 {
		t.Fatal("resumed utterance wrote no audio")
	}
	if sn.pauseCalls != 0 || sn.resumeCalls != 0 {
		t.Fatalf("pre-lease abort called sink Pause/Resume %d/%d, want 0/0", sn.pauseCalls, sn.resumeCalls)
	}
	c.send(t, "QUIT")
}

// TestIntegrationPause_WatchdogSuspension pauses for >5x the inter-chunk
// deadline: no wedge/error is emitted while parked, and the utterance completes
// normally after RESUME.
func TestIntegrationPause_WatchdogSuspension(t *testing.T) {
	sink := newPauseIntegrationSink("fake")
	sink.writeDelay = 8 * time.Millisecond
	h := startPauseHarness(t, pauseHarnessOptions{
		defaultEngine: "stub",
		specs:         []pauseEngineSpec{{name: "stub", load: enginehost.LoadEager, tomlBody: pauseFastStub}},
		outputs:       map[string]apisink.Plugin{"fake": sink},
		defaultOutput: "fake",
		dispatchCfg: dispatch.Config{
			FirstChunkDeadline: 3 * time.Second,
			InterChunkDeadline: 80 * time.Millisecond,
		},
	})
	c := h.dialClient(t)
	id := pauseSpeak(t, c, longPauseText(150))
	all := pauseReadCode(t, c, 701, 3*time.Second)
	pauseWaitFor(t, "first sink write", 3*time.Second, func() bool { return sink.writeCount() >= 1 })
	c.send(t, "PAUSE self")
	all = append(all, pauseReadUntil(t, c, 3*time.Second, func(got []ssipFrame) bool {
		_, r := pauseHasCode(got, 211)
		_, p := pauseHasCode(got, 704)
		return r && p
	})...)
	// Park >5x InterChunkDeadline (80ms): no wedge/error event may arrive.
	time.Sleep(500 * time.Millisecond)
	select {
	case fr := <-c.frames:
		t.Fatalf("unexpected frame during long pause (wedge?): %d body=%v", fr.code, fr.body)
	default:
	}
	c.send(t, "RESUME self")
	all = append(all, pauseReadUntil(t, c, 5*time.Second, func(got []ssipFrame) bool {
		_, r := pauseHasCode(got, 212)
		_, e := pauseHasCode(got, 702)
		return r && e
	})...)
	if got, want := eventsForID(all, id), []int{701, 704, 705, 702}; !eqCodes(got, want) {
		t.Fatalf("watchdog-pause events = %v, want %v", got, want)
	}
	c.send(t, "QUIT")
}

// TestIntegrationPause_CoalescedPauseResume sends RESUME while the sink Pause
// call is in flight: no 704/705 events, Pause and Resume each called once, and
// the utterance completes normally.
func TestIntegrationPause_CoalescedPauseResume(t *testing.T) {
	sink := newPauseIntegrationSink("fake")
	sink.writeDelay = 10 * time.Millisecond
	sink.pauseGate = make(chan struct{})
	sink.pauseEntered = make(chan struct{})
	h := startPauseHarness(t, pauseHarnessOptions{
		defaultEngine: "stub",
		specs:         []pauseEngineSpec{{name: "stub", load: enginehost.LoadEager, tomlBody: pauseFastStub}},
		outputs:       map[string]apisink.Plugin{"fake": sink},
		defaultOutput: "fake",
	})
	c := h.dialClient(t)
	id := pauseSpeak(t, c, longPauseText(100))
	all := pauseReadCode(t, c, 701, 3*time.Second)
	pauseWaitFor(t, "first sink write", 3*time.Second, func() bool { return sink.writeCount() >= 1 })

	c.send(t, "PAUSE self")
	all = append(all, pauseReadUntil(t, c, 3*time.Second, func(got []ssipFrame) bool {
		_, r := pauseHasCode(got, 211)
		return r
	})...)
	select {
	case <-sink.pauseEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("sink Pause was never called")
	}
	// RESUME arrives while the sink Pause is still in flight.
	c.send(t, "RESUME self")
	all = append(all, pauseReadUntil(t, c, 3*time.Second, func(got []ssipFrame) bool {
		_, ok := pauseHasCode(got, 212)
		return ok
	})...)
	close(sink.pauseGate)
	all = append(all, pauseReadUntil(t, c, 5*time.Second, func(got []ssipFrame) bool {
		_, ok := pauseHasCode(got, 702)
		return ok
	})...)
	if got, want := eventsForID(all, id), []int{701, 702}; !eqCodes(got, want) {
		t.Fatalf("coalesced pause/resume events = %v, want %v (frames=%v)", got, want, frameCodes(all))
	}
	sn := sink.snapshot()
	if sn.pauseCalls != 1 || sn.resumeCalls != 1 || sn.paused {
		t.Fatalf("coalesced sink pause/resume/paused = %d/%d/%t, want 1/1/false",
			sn.pauseCalls, sn.resumeCalls, sn.paused)
	}
	idx := pauseSinkOpIndexes(sn.ops, "pause", "resume")
	if idx["pause"] < 0 || idx["resume"] < idx["pause"] {
		t.Fatalf("sink ops pause/resume order wrong: %v", sn.ops)
	}
	c.send(t, "QUIT")
}

// TestIntegrationPause_StopAndCancelWhilePaused covers STOP (active 703 after
// 704, queued survives and starts after gate clear) and CANCEL (active+queued
// 703, gate cleared, new SPEAK runs unpaused), all with no 705.
func TestIntegrationPause_StopAndCancelWhilePaused(t *testing.T) {
	t.Run("stop self", func(t *testing.T) {
		sink := newPauseIntegrationSink("fake")
		sink.writeDelay = 8 * time.Millisecond
		h := startPauseHarness(t, pauseHarnessOptions{
			defaultEngine: "stub",
			specs:         []pauseEngineSpec{{name: "stub", load: enginehost.LoadEager, tomlBody: pauseFastStub}},
			outputs:       map[string]apisink.Plugin{"fake": sink},
			defaultOutput: "fake",
		})
		c := h.dialClient(t)
		id1 := pauseSpeak(t, c, longPauseText(150))
		all := pauseReadCode(t, c, 701, 3*time.Second)
		pauseWaitFor(t, "first sink write", 3*time.Second, func() bool { return sink.writeCount() >= 1 })
		c.send(t, "PAUSE self")
		all = append(all, pauseReadUntil(t, c, 3*time.Second, func(got []ssipFrame) bool {
			_, r := pauseHasCode(got, 211)
			_, p := pauseHasCode(got, 704)
			return r && p
		})...)
		id2 := pauseSpeak(t, c, "queued-after-pause")
		pauseExpectNoFrame(t, c, 80*time.Millisecond)

		c.send(t, "STOP self")
		rest := pauseReadUntil(t, c, 5*time.Second, func(got []ssipFrame) bool {
			_, a := pauseHasCode(got, 210)
			_, b := pauseHasCode(got, 703)
			_, d := pauseHasCode(got, 702)
			return a && b && d && frameIDHasEvent(got, id2, 702)
		})
		all = append(all, rest...)
		if got, want := eventsForID(all, id1), []int{701, 704, 703}; !eqCodes(got, want) {
			t.Fatalf("STOP active events = %v, want %v (frames=%v)", got, want, frameCodes(all))
		}
		if got, want := eventsForID(all, id2), []int{701, 702}; !eqCodes(got, want) {
			t.Fatalf("STOP queued events = %v, want %v (frames=%v)", got, want, frameCodes(all))
		}
		for _, fr := range all {
			if fr.code == 705 || (fr.code == 702 && pauseFrameMatchesID(fr, id1)) {
				t.Fatalf("unexpected event after STOP while paused: %d body=%v", fr.code, fr.body)
			}
		}
		if sn := sink.snapshot(); sn.paused {
			t.Fatal("sink still paused after STOP while paused")
		}
		c.send(t, "QUIT")
	})

	t.Run("cancel self", func(t *testing.T) {
		sink := newPauseIntegrationSink("fake")
		sink.writeDelay = 8 * time.Millisecond
		h := startPauseHarness(t, pauseHarnessOptions{
			defaultEngine: "stub",
			specs:         []pauseEngineSpec{{name: "stub", load: enginehost.LoadEager, tomlBody: pauseFastStub}},
			outputs:       map[string]apisink.Plugin{"fake": sink},
			defaultOutput: "fake",
		})
		c := h.dialClient(t)
		id1 := pauseSpeak(t, c, longPauseText(150))
		all := pauseReadCode(t, c, 701, 3*time.Second)
		pauseWaitFor(t, "first sink write", 3*time.Second, func() bool { return sink.writeCount() >= 1 })
		c.send(t, "PAUSE self")
		all = append(all, pauseReadUntil(t, c, 3*time.Second, func(got []ssipFrame) bool {
			_, r := pauseHasCode(got, 211)
			_, p := pauseHasCode(got, 704)
			return r && p
		})...)
		id2 := pauseSpeak(t, c, "queued-to-cancel")
		pauseExpectNoFrame(t, c, 80*time.Millisecond)

		c.send(t, "CANCEL self")
		rest := pauseReadUntil(t, c, 5*time.Second, func(got []ssipFrame) bool {
			_, a := pauseHasCode(got, 213)
			_, b := pauseHasCode(got, 703)
			return a && b && frameIDHasEvent(got, id1, 703) && frameIDHasEvent(got, id2, 703)
		})
		all = append(all, rest...)
		if got, want := eventsForID(all, id1), []int{701, 704, 703}; !eqCodes(got, want) {
			t.Fatalf("CANCEL active events = %v, want %v (frames=%v)", got, want, frameCodes(all))
		}
		if got, want := eventsForID(all, id2), []int{703}; !eqCodes(got, want) {
			t.Fatalf("CANCEL queued events = %v, want %v (frames=%v)", got, want, frameCodes(all))
		}
		for _, fr := range all {
			if fr.code == 705 {
				t.Fatalf("unexpected 705 after CANCEL while paused: %v", frameCodes(all))
			}
		}
		// CANCEL cleared the pause gate: a new SPEAK runs without RESUME.
		id3 := pauseSpeak(t, c, "after cancel")
		if got := eventsForID(pauseReadCode(t, c, 702, 3*time.Second), id3); !eqCodes(got, []int{701, 702}) {
			t.Fatalf("post-cancel events = %v, want [701 702]", got)
		}
		c.send(t, "QUIT")
	})
}

// wedgedCancelIntegrationSink blocks in Cancel ignoring its context so the
// arbiter's wedge timer must bound the teardown. It counts Cancel invocations
// on entry so a duplicate sink call is visible while the first is still stuck.
type wedgedCancelIntegrationSink struct {
	*pauseIntegrationSink
	cancelEntered chan struct{}
	cancelGate    chan struct{}
}

func newWedgedCancelIntegrationSink(name string) *wedgedCancelIntegrationSink {
	return &wedgedCancelIntegrationSink{
		pauseIntegrationSink: newPauseIntegrationSink(name),
		cancelEntered:        make(chan struct{}, 1),
		cancelGate:           make(chan struct{}),
	}
}

func (s *wedgedCancelIntegrationSink) Cancel(context.Context) error {
	s.mu.Lock()
	s.cancelCalls++
	s.ops = append(s.ops, "cancel-enter")
	s.mu.Unlock()
	select {
	case s.cancelEntered <- struct{}{}:
	default:
	}
	<-s.cancelGate
	s.mu.Lock()
	s.paused = false
	s.ops = append(s.ops, "cancel-return")
	s.mu.Unlock()
	return nil
}

// TestIntegrationPause_WedgedCancelWhilePausedSingleBounded: CANCEL while
// paused must clear the sink pause before the 703 terminal. When the sink
// Cancel wedges, the terminal is bounded by one teardown budget, the worker's
// cleanup must not issue a second sink Cancel, and releasing the wedge recovers.
func TestIntegrationPause_WedgedCancelWhilePausedSingleBounded(t *testing.T) {
	sink := newWedgedCancelIntegrationSink("fake")
	sink.writeDelay = 8 * time.Millisecond
	h := startPauseHarness(t, pauseHarnessOptions{
		defaultEngine: "stub",
		specs:         []pauseEngineSpec{{name: "stub", load: enginehost.LoadEager, tomlBody: pauseFastStub}},
		outputs:       map[string]apisink.Plugin{"fake": sink},
		defaultOutput: "fake",
	})
	c := h.dialClient(t)
	id1 := pauseSpeak(t, c, longPauseText(150))
	all := pauseReadCode(t, c, 701, 3*time.Second)
	pauseWaitFor(t, "first sink write", 3*time.Second, func() bool { return sink.writeCount() >= 1 })
	c.send(t, "PAUSE self")
	all = append(all, pauseReadUntil(t, c, 3*time.Second, func(got []ssipFrame) bool {
		_, r := pauseHasCode(got, 211)
		_, p := pauseHasCode(got, 704)
		return r && p
	})...)
	id2 := pauseSpeak(t, c, "queued-to-cancel")
	pauseExpectNoFrame(t, c, 80*time.Millisecond)
	if sn := sink.snapshot(); !sn.paused {
		t.Fatal("sink not paused before CANCEL")
	}

	start := time.Now()
	c.send(t, "CANCEL self")
	rest := pauseReadUntil(t, c, 4*time.Second, func(got []ssipFrame) bool {
		_, a := pauseHasCode(got, 213)
		return a && frameIDHasEvent(got, id1, 703) && frameIDHasEvent(got, id2, 703)
	})
	elapsed := time.Since(start)
	all = append(all, rest...)
	select {
	case <-sink.cancelEntered:
	default:
		t.Fatal("sink Cancel was never invoked")
	}
	if got, want := eventsForID(all, id1), []int{701, 704, 703}; !eqCodes(got, want) {
		t.Fatalf("wedged-cancel active events = %v, want %v", got, want)
	}
	if got, want := eventsForID(all, id2), []int{703}; !eqCodes(got, want) {
		t.Fatalf("wedged-cancel queued events = %v, want %v", got, want)
	}
	for _, fr := range all {
		if fr.code == 705 {
			t.Fatalf("unexpected 705 after CANCEL while paused: %v", frameCodes(all))
		}
	}
	if elapsed > 3500*time.Millisecond {
		t.Fatalf("wedged-cancel terminal took %s, want bounded (< 3.5s)", elapsed)
	}
	if sn := sink.snapshot(); sn.cancelCalls != 1 {
		t.Fatalf("sink cancel calls at wedged-cancel terminal = %d, want 1", sn.cancelCalls)
	}

	// Release the wedge: the sink pause clears and no duplicate Cancel arrives.
	close(sink.cancelGate)
	pauseWaitFor(t, "sink pause cleared after wedge release", 2*time.Second, func() bool {
		return !sink.snapshot().paused
	})
	if sn := sink.snapshot(); sn.cancelCalls != 1 {
		t.Fatalf("sink cancel calls after wedge release = %d, want 1", sn.cancelCalls)
	}
	c.send(t, "QUIT")
}

func frameIDHasEvent(frames []ssipFrame, id string, code int) bool {
	for _, fr := range frames {
		if fr.code == code && pauseFrameMatchesID(fr, id) {
			return true
		}
	}
	return false
}

// TestIntegrationPause_DeviceLossWhilePaused: device loss while paused yields
// 704 then 703 (no 705), closes the broken handle, leaves the client's pause
// gate set, and a later RESUME + SPEAK reopens the sink and completes.
func TestIntegrationPause_DeviceLossWhilePaused(t *testing.T) {
	sink := newPauseIntegrationSink("fake")
	sink.writeDelay = 8 * time.Millisecond
	h := startPauseHarness(t, pauseHarnessOptions{
		defaultEngine: "stub",
		specs:         []pauseEngineSpec{{name: "stub", load: enginehost.LoadEager, tomlBody: pauseFastStub}},
		outputs:       map[string]apisink.Plugin{"fake": sink},
		defaultOutput: "fake",
	})
	c := h.dialClient(t)
	id1 := pauseSpeak(t, c, longPauseText(150))
	all := pauseReadCode(t, c, 701, 3*time.Second)
	pauseWaitFor(t, "first sink write", 3*time.Second, func() bool { return sink.writeCount() >= 1 })
	c.send(t, "PAUSE self")
	all = append(all, pauseReadUntil(t, c, 3*time.Second, func(got []ssipFrame) bool {
		_, r := pauseHasCode(got, 211)
		_, p := pauseHasCode(got, 704)
		return r && p
	})...)
	if !sink.emit(apisink.Event{Kind: apisink.EventDeviceLost, Reason: "integration test loss"}) {
		t.Fatal("could not emit device loss event")
	}
	all = append(all, pauseReadUntil(t, c, 5*time.Second, func(got []ssipFrame) bool {
		_, ok := pauseHasCode(got, 703)
		return ok
	})...)
	if got, want := eventsForID(all, id1), []int{701, 704, 703}; !eqCodes(got, want) {
		t.Fatalf("device-loss events = %v, want %v", got, want)
	}
	if _, ok := pauseHasCode(all, 705); ok {
		t.Fatalf("unexpected 705 after device loss while paused: %v", frameCodes(all))
	}
	pauseWaitFor(t, "broken handle close", 3*time.Second, func() bool {
		sn := sink.snapshot()
		return sn.closeCalls >= 1 && !sn.paused
	})

	// The pause gate survives preemption/device loss; release it explicitly.
	idBlocked := pauseSpeak(t, c, "still paused after loss")
	pauseExpectNoFrame(t, c, 80*time.Millisecond)
	c.send(t, "RESUME self")
	rest := pauseReadUntil(t, c, 4*time.Second, func(got []ssipFrame) bool {
		_, r := pauseHasCode(got, 212)
		return r && frameIDHasEvent(got, idBlocked, 702)
	})
	if got := eventsForID(rest, idBlocked); !eqCodes(got, []int{701, 702}) {
		t.Fatalf("post-loss resumed events = %v, want [701 702]", got)
	}
	// A subsequent SPEAK reopens the sink and completes.
	id2 := pauseSpeak(t, c, "fresh utterance")
	if got := eventsForID(pauseReadCode(t, c, 702, 4*time.Second), id2); !eqCodes(got, []int{701, 702}) {
		t.Fatalf("post-reopen events = %v, want [701 702]", got)
	}
	sn := sink.snapshot()
	if sn.openCalls < 2 {
		t.Fatalf("sink opens = %d, want >= 2 after device loss reopen", sn.openCalls)
	}
	c.send(t, "QUIT")
}

// TestIntegrationPause_ShutdownWhilePaused shuts the server/dispatcher down
// while an utterance is paused: shutdown is bounded and never hangs on the
// frozen/paused lease.
func TestIntegrationPause_ShutdownWhilePaused(t *testing.T) {
	sink := newPauseIntegrationSink("fake")
	sink.writeDelay = 10 * time.Millisecond
	h := startPauseHarness(t, pauseHarnessOptions{
		defaultEngine: "stub",
		specs:         []pauseEngineSpec{{name: "stub", load: enginehost.LoadEager, tomlBody: pauseFastStub}},
		outputs:       map[string]apisink.Plugin{"fake": sink},
		defaultOutput: "fake",
	})
	c := h.dialClient(t)
	_ = pauseSpeak(t, c, longPauseText(150))
	pauseReadCode(t, c, 701, 3*time.Second)
	pauseWaitFor(t, "first sink write", 3*time.Second, func() bool { return sink.writeCount() >= 1 })
	c.send(t, "PAUSE self")
	pauseReadUntil(t, c, 3*time.Second, func(got []ssipFrame) bool {
		_, ok := pauseHasCode(got, 704)
		return ok
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	if err := h.server.Shutdown(ctx); err != nil {
		t.Fatalf("server.Shutdown while paused: %v", err)
	}
	if err := h.dispatcher.Shutdown(ctx); err != nil {
		t.Fatalf("dispatcher.Shutdown while paused: %v", err)
	}
	if err := h.dispatcher.CloseSinks(ctx); err != nil {
		t.Fatalf("dispatcher.CloseSinks while paused: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("shutdown while paused took %s, want <= 2s", elapsed)
	}
	pauseWaitFor(t, "sink close after shutdown", 2*time.Second, func() bool {
		sn := sink.snapshot()
		return sn.closeCalls >= 1 && !sn.paused
	})
}

// TestIntegrationPause_HostFallback runs the in-audio pause with a sink that
// does NOT implement PauseController: 704/705 still fire, the host stops
// writing while paused, and audio resumes after RESUME.
func TestIntegrationPause_HostFallback(t *testing.T) {
	sink := newPlainIntegrationSink("plain")
	sink.writeDelay = 10 * time.Millisecond
	h := startPauseHarness(t, pauseHarnessOptions{
		defaultEngine: "stub",
		specs:         []pauseEngineSpec{{name: "stub", load: enginehost.LoadEager, tomlBody: pauseSlowStub}},
		outputs:       map[string]apisink.Plugin{"plain": sink},
		defaultOutput: "plain",
	})
	c := h.dialClient(t)
	id := pauseSpeak(t, c, longPauseText(120))
	all := pauseReadCode(t, c, 701, 4*time.Second)
	pauseWaitFor(t, "first sink write", 3*time.Second, func() bool { return sink.writeCount() >= 1 })
	c.send(t, "PAUSE self")
	all = append(all, pauseReadUntil(t, c, 3*time.Second, func(got []ssipFrame) bool {
		_, r := pauseHasCode(got, 211)
		_, p := pauseHasCode(got, 704)
		return r && p
	})...)
	_, _, writesAtPause, _ := sink.snapshot()
	pauseExpectNoFrame(t, c, 100*time.Millisecond)
	if got := sink.writeCount(); got != writesAtPause {
		t.Fatalf("host fallback wrote %d chunks while paused (at pause %d)", got-writesAtPause, writesAtPause)
	}
	c.send(t, "RESUME self")
	all = append(all, pauseReadUntil(t, c, 4*time.Second, func(got []ssipFrame) bool {
		_, ok := pauseHasCode(got, 702)
		return ok
	})...)
	if got, want := eventsForID(all, id), []int{701, 704, 705, 702}; !eqCodes(got, want) {
		t.Fatalf("host fallback events = %v, want %v", got, want)
	}
	if sink.writeCount() <= writesAtPause {
		t.Fatal("host fallback did not resume writing after RESUME")
	}
	c.send(t, "QUIT")
}

// TestIntegrationPause_MultiEngineLeaseWait: two clients on two different
// engines share one output module. Client 2 gets its first chunk (701) but
// waits for the lease held by client 1; PAUSE while waiting aborts the attempt
// with one 704, and RESUME retries without a duplicate 701.
func TestIntegrationPause_MultiEngineLeaseWait(t *testing.T) {
	sink := newPauseIntegrationSink("fake")
	sink.writeDelay = 8 * time.Millisecond
	// Hold client 1's first sink Write open until after client 2's PAUSE has
	// been processed. Client 1's short fast-stub utterance would otherwise
	// finish and release the lease concurrently with client 2's PAUSE, making
	// the outcome depend on scheduling instead of exercising the lease wait.
	sink.mu.Lock()
	sink.writeGate = make(chan struct{})
	gate := sink.writeGate
	sink.mu.Unlock()
	var releaseOnce sync.Once
	releaseGate := func() { releaseOnce.Do(func() { close(gate) }) }
	defer releaseGate()
	h := startPauseHarness(t, pauseHarnessOptions{
		defaultEngine: "enginea",
		specs: []pauseEngineSpec{
			{name: "enginea", load: enginehost.LoadEager, tomlBody: pauseFastStub},
			{name: "engineb", load: enginehost.LoadEager, tomlBody: pauseFastStub},
		},
		outputs:       map[string]apisink.Plugin{"fake": sink},
		defaultOutput: "fake",
	})
	c1 := h.dialClient(t)
	c2 := h.dialClient(t)

	id1 := pauseSpeak(t, c1, longPauseText(400))
	all1 := pauseReadCode(t, c1, 701, 4*time.Second)
	// Client 1 has entered its first Write (blocked on writeGate) while still
	// holding the lease.
	pauseWaitFor(t, "client 1 holds sink lease", 3*time.Second, func() bool {
		return sink.snapshot().writeCalls >= 1
	})

	c2.send(t, "SET self OUTPUT_MODULE engineb")
	if fr := pauseNextFrame(t, c2, 2*time.Second); fr.code != 216 {
		t.Fatalf("SET OUTPUT_MODULE engineb reply = %d body=%v, want 216", fr.code, fr.body)
	}
	id2 := pauseSpeak(t, c2, "waiting for lease")
	begin2 := pauseReadCode(t, c2, 701, 4*time.Second)
	if fr, ok := pauseHasCode(begin2, 701); !ok || !pauseFrameMatchesID(fr, id2) {
		t.Fatalf("client 2 BEGIN = %v, want 701 id %s", frameCodes(begin2), id2)
	}
	c2.send(t, "PAUSE self")
	all2 := append(begin2, pauseReadUntil(t, c2, 3*time.Second, func(got []ssipFrame) bool {
		_, r := pauseHasCode(got, 211)
		_, p := pauseHasCode(got, 704)
		return r && p
	})...)
	if sn := sink.snapshot(); sn.pauseCalls != 0 {
		t.Fatalf("sink Pause called %d times while client 2 only waited for lease, want 0", sn.pauseCalls)
	}

	// Let client 1 finish (releasing the lease); client 2 stays parked.
	releaseGate()
	all1 = append(all1, pauseReadCode(t, c1, 702, 8*time.Second)...)
	if got := eventsForID(all1, id1); !eqCodes(got, []int{701, 702}) {
		t.Fatalf("client 1 events = %v, want [701 702]", got)
	}
	pauseExpectNoFrame(t, c2, 80*time.Millisecond)

	c2.send(t, "RESUME self")
	all2 = append(all2, pauseReadUntil(t, c2, 6*time.Second, func(got []ssipFrame) bool {
		_, ok := pauseHasCode(got, 702)
		return ok
	})...)
	if got, want := eventsForID(all2, id2), []int{701, 704, 705, 702}; !eqCodes(got, want) {
		t.Fatalf("client 2 events = %v, want %v (frames=%v)", got, want, frameCodes(all2))
	}
	c1.send(t, "QUIT")
	c2.send(t, "QUIT")
}

// TestIntegrationPause_ImportantPreemptsPausedLease: an IMPORTANT request on
// another engine preempts a paused lease: the paused message ends 703 after
// 704 with no 705, the residual sink Cancel runs before the new lease writes,
// the preempting message completes, and the paused client's gate stays set.
func TestIntegrationPause_ImportantPreemptsPausedLease(t *testing.T) {
	sink := newPauseIntegrationSink("fake")
	sink.writeDelay = 8 * time.Millisecond
	h := startPauseHarness(t, pauseHarnessOptions{
		defaultEngine: "enginea",
		specs: []pauseEngineSpec{
			{name: "enginea", load: enginehost.LoadEager, tomlBody: pauseFastStub},
			{name: "engineb", load: enginehost.LoadEager, tomlBody: pauseFastStub},
		},
		outputs:       map[string]apisink.Plugin{"fake": sink},
		defaultOutput: "fake",
	})
	c1 := h.dialClient(t)
	c2 := h.dialClient(t)

	id1 := pauseSpeak(t, c1, longPauseText(400))
	all1 := pauseReadCode(t, c1, 701, 4*time.Second)
	pauseWaitFor(t, "client 1 holds lease", 3*time.Second, func() bool { return sink.writeCount() >= 1 })
	c1.send(t, "PAUSE self")
	all1 = append(all1, pauseReadUntil(t, c1, 3*time.Second, func(got []ssipFrame) bool {
		_, r := pauseHasCode(got, 211)
		_, p := pauseHasCode(got, 704)
		return r && p
	})...)

	c2.send(t, "SET self PRIORITY important")
	if fr := pauseNextFrame(t, c2, 2*time.Second); fr.code != 202 {
		t.Fatalf("SET PRIORITY important reply = %d body=%v, want 202", fr.code, fr.body)
	}
	c2.send(t, "SET self OUTPUT_MODULE engineb")
	if fr := pauseNextFrame(t, c2, 2*time.Second); fr.code != 216 {
		t.Fatalf("SET OUTPUT_MODULE engineb reply = %d body=%v, want 216", fr.code, fr.body)
	}
	id2 := pauseSpeak(t, c2, "urgent")
	all2 := pauseReadCode(t, c2, 702, 8*time.Second)

	// Client 1 is preempted: 703 after 704, no 705.
	all1 = append(all1, pauseReadUntil(t, c1, 5*time.Second, func(got []ssipFrame) bool {
		_, ok := pauseHasCode(got, 703)
		return ok
	})...)
	if got, want := eventsForID(all1, id1), []int{701, 704, 703}; !eqCodes(got, want) {
		t.Fatalf("preempted paused events = %v, want %v (frames=%v)", got, want, frameCodes(all1))
	}
	if got, want := eventsForID(all2, id2), []int{701, 702}; !eqCodes(got, want) {
		t.Fatalf("preempting events = %v, want %v", got, want)
	}
	sn := sink.snapshot()
	idx := pauseSinkOpIndexes(sn.ops, "pause", "cancel")
	if idx["pause"] < 0 || idx["cancel"] <= idx["pause"] {
		t.Fatalf("sink pause/cancel order wrong: %v", sn.ops)
	}
	// A write from the new lease must occur after the residual Cancel.
	foundAfter := false
	for _, op := range sn.ops[idx["cancel"]+1:] {
		if strings.HasPrefix(op, "write") {
			foundAfter = true
			break
		}
	}
	if !foundAfter {
		t.Fatalf("no sink writes after residual Cancel: %v", sn.ops)
	}

	// Preemption does not clear client 1's pause gate.
	idBlocked := pauseSpeak(t, c1, "still gated")
	pauseExpectNoFrame(t, c1, 80*time.Millisecond)
	c1.send(t, "RESUME self")
	resumed := pauseReadUntil(t, c1, 4*time.Second, func(got []ssipFrame) bool {
		_, r := pauseHasCode(got, 212)
		return r && frameIDHasEvent(got, idBlocked, 702)
	})
	if got := eventsForID(resumed, idBlocked); !eqCodes(got, []int{701, 702}) {
		t.Fatalf("post-preemption resumed events = %v, want [701 702]", got)
	}
	c1.send(t, "QUIT")
	c2.send(t, "QUIT")
}

// TestIntegrationPause_BinaryFraming drives PAUSE/RESUME over the binary SSIP
// framing and verifies 704/705 ordering between BEGIN and END.
func TestIntegrationPause_BinaryFraming(t *testing.T) {
	sink := newPauseIntegrationSink("fake")
	sink.writeDelay = 10 * time.Millisecond
	h := startPauseHarness(t, pauseHarnessOptions{
		defaultEngine: "stub",
		specs:         []pauseEngineSpec{{name: "stub", load: enginehost.LoadEager, tomlBody: pauseSlowStub}},
		outputs:       map[string]apisink.Plugin{"fake": sink},
		defaultOutput: "fake",
	})
	b := h.dialBinClient(t)

	binNextCode := func(deadline time.Duration, stop func(string, int) bool) []int {
		t.Helper()
		var codes []int
		end := time.Now().Add(deadline)
		for {
			if time.Now().After(end) {
				t.Fatalf("binary: timeout waiting; codes=%v", codes)
			}
			frame := b.readFrame(t, time.Until(end))
			code := frameTerminatorCode(frame)
			codes = append(codes, code)
			if stop(string(frame), code) {
				return codes
			}
		}
	}

	body := longPauseText(140)
	b.speak(t, body)
	codes := binNextCode(4*time.Second, func(_ string, code int) bool { return code == 701 })
	if len(codes) < 3 || codes[len(codes)-3] != 230 || codes[len(codes)-2] != 225 || codes[len(codes)-1] != 701 {
		t.Fatalf("binary admission/begin codes = %v, want ... 230 225 701", codes)
	}
	pauseWaitFor(t, "first sink write", 3*time.Second, func() bool { return sink.writeCount() >= 1 })
	b.command(t, "PAUSE self")
	codes = append(codes, binNextCode(3*time.Second, func(_ string, code int) bool { return code == 704 })...)
	if codes[len(codes)-1] != 704 {
		t.Fatalf("binary pause codes = %v, want 704", codes)
	}
	b.command(t, "RESUME self")
	codes = append(codes, binNextCode(5*time.Second, func(_ string, code int) bool { return code == 702 })...)
	if got, want := pauseEventsFilter(codesToFrames(codes), 701, 704, 705, 702), []int{701, 704, 705, 702}; !eqCodes(got, want) {
		t.Fatalf("binary pause event order = %v, want %v (all=%v)", got, want, codes)
	}
	sn := sink.snapshot()
	if sn.pauseCalls != 1 || sn.resumeCalls != 1 {
		t.Fatalf("binary sink pause/resume = %d/%d, want 1/1", sn.pauseCalls, sn.resumeCalls)
	}
	b.command(t, "QUIT")
	b.expectCode(t, 2*time.Second, 231)
}

// TestIntegrationPause_MultiTripleSameClient: one client speaks on two
// different engines (two triples) sharing one sink. Both messages are active
// under PAUSE self (the lease holder in-audio and the other waiting for the
// lease after BEGIN), each gets exactly one 704/705 episode, the sink pauses
// once, and both finish after RESUME with no duplicate 701.
func TestIntegrationPause_MultiTripleSameClient(t *testing.T) {
	sink := newPauseIntegrationSink("fake")
	sink.writeDelay = 8 * time.Millisecond
	h := startPauseHarness(t, pauseHarnessOptions{
		defaultEngine: "enginea",
		specs: []pauseEngineSpec{
			{name: "enginea", load: enginehost.LoadEager, tomlBody: pauseFastStub},
			{name: "engineb", load: enginehost.LoadEager, tomlBody: pauseFastStub},
		},
		outputs:       map[string]apisink.Plugin{"fake": sink},
		defaultOutput: "fake",
	})
	c := h.dialClient(t)

	idA := pauseSpeak(t, c, longPauseText(400))
	all := pauseReadCode(t, c, 701, 4*time.Second)
	if !frameIDHasEvent(all, idA, 701) {
		t.Fatalf("client A BEGIN missing: %v", frameCodes(all))
	}
	pauseWaitFor(t, "client holds sink lease", 3*time.Second, func() bool { return sink.writeCount() >= 1 })

	c.send(t, "SET self OUTPUT_MODULE engineb")
	if fr := pauseNextFrame(t, c, 2*time.Second); fr.code != 216 {
		t.Fatalf("SET OUTPUT_MODULE engineb reply = %d body=%v, want 216", fr.code, fr.body)
	}
	idB := pauseSpeak(t, c, "second triple waiting for lease")
	// Wait until the second triple has crossed BEGIN (it then blocks on the
	// shared sink lease held by idA).
	all = append(all, pauseReadUntil(t, c, 4*time.Second, func(got []ssipFrame) bool {
		return frameIDHasEvent(got, idB, 701)
	})...)
	if got := eventsForID(all, idB); !eqCodes(got, []int{701}) {
		t.Fatalf("idB pre-pause events = %v, want [701]", got)
	}

	c.send(t, "PAUSE self")
	all = append(all, pauseReadUntil(t, c, 4*time.Second, func(got []ssipFrame) bool {
		_, r := pauseHasCode(got, 211)
		return r && frameIDHasEvent(got, idA, 704) && frameIDHasEvent(got, idB, 704)
	})...)
	for _, id := range []string{idA, idB} {
		got := eventsForID(all, id)
		if len(got) != 2 || !eqCodes(got, []int{701, 704}) {
			t.Fatalf("id %s paused events = %v, want [701 704] (all=%v)", id, got, frameCodes(all))
		}
	}
	if sn := sink.snapshot(); sn.pauseCalls != 1 {
		t.Fatalf("sink Pause calls while both triples paused = %d, want 1 (lease holder only)", sn.pauseCalls)
	}

	c.send(t, "RESUME self")
	all = append(all, pauseReadUntil(t, c, 8*time.Second, func(got []ssipFrame) bool {
		return frameIDHasEvent(got, idA, 702) && frameIDHasEvent(got, idB, 702)
	})...)
	for _, id := range []string{idA, idB} {
		got := eventsForID(all, id)
		if !eqCodes(got, []int{701, 704, 705, 702}) {
			t.Fatalf("id %s final events = %v, want [701 704 705 702] (all=%v)", id, got, frameCodes(all))
		}
	}
	sn := sink.snapshot()
	if sn.pauseCalls != 1 || sn.resumeCalls != 1 || sn.paused {
		t.Fatalf("sink pause/resume/paused = %d/%d/%t, want 1/1/false", sn.pauseCalls, sn.resumeCalls, sn.paused)
	}
	c.send(t, "QUIT")
	_ = pauseReadCode(t, c, 231, 2*time.Second)
}

// TestIntegrationPause_SinkPauseResumeErrors: a non-context PauseController
// error terminates the utterance as a failure terminal without 704 (Pause) or
// without 705 (Resume, after the earlier 704), marks the handle broken, and a
// following SPEAK reopens the sink and finishes cleanly.
func TestIntegrationPause_SinkPauseResumeErrors(t *testing.T) {
	t.Run("pause error", func(t *testing.T) {
		sink := newPauseIntegrationSink("fake")
		sink.writeDelay = 8 * time.Millisecond
		sink.pauseErr = errors.New("device pause failed")
		h := startPauseHarness(t, pauseHarnessOptions{
			defaultEngine: "stub",
			specs:         []pauseEngineSpec{{name: "stub", load: enginehost.LoadEager, tomlBody: pauseFastStub}},
			outputs:       map[string]apisink.Plugin{"fake": sink},
			defaultOutput: "fake",
		})
		c := h.dialClient(t)
		id := pauseSpeak(t, c, longPauseText(200))
		all := pauseReadCode(t, c, 701, 4*time.Second)
		pauseWaitFor(t, "first sink write", 3*time.Second, func() bool { return sink.writeCount() >= 1 })
		c.send(t, "PAUSE self")
		all = append(all, pauseReadUntil(t, c, 4*time.Second, func(got []ssipFrame) bool {
			_, r := pauseHasCode(got, 211)
			return r && frameIDHasEvent(got, id, 703)
		})...)
		if got := eventsForID(all, id); !eqCodes(got, []int{701, 703}) {
			t.Fatalf("pause-error events = %v, want [701 703] without 704/705", got)
		}
		sn := sink.snapshot()
		if sn.pauseCalls != 0 || sn.resumeCalls != 0 {
			t.Fatalf("sink calls after failed Pause = pause %d resume %d, want 0/0", sn.pauseCalls, sn.resumeCalls)
		}
		// Clear the host pause gate and clear the injected error; a fresh SPEAK
		// reopens the broken handle and completes.
		sink.mu.Lock()
		sink.pauseErr = nil
		sink.mu.Unlock()
		c.send(t, "RESUME self")
		if fr := pauseReadCode(t, c, 212, 2*time.Second); len(fr) == 0 {
			t.Fatal("RESUME self after pause error did not reply 212")
		}
		opensBefore := sink.snapshot().openCalls
		id2 := pauseSpeak(t, c, "after pause error")
		rec := pauseReadCode(t, c, 702, 5*time.Second)
		if got := eventsForID(rec, id2); !eqCodes(got, []int{701, 702}) {
			t.Fatalf("recovery events = %v, want [701 702]", got)
		}
		if got := sink.snapshot().openCalls; got <= opensBefore {
			t.Fatalf("sink opens after pause error = %d, want > %d (broken handle reopen)", got, opensBefore)
		}
		c.send(t, "QUIT")
		_ = pauseReadCode(t, c, 231, 2*time.Second)
	})

	t.Run("resume error", func(t *testing.T) {
		sink := newPauseIntegrationSink("fake")
		sink.writeDelay = 8 * time.Millisecond
		sink.resumeErr = errors.New("device resume failed")
		h := startPauseHarness(t, pauseHarnessOptions{
			defaultEngine: "stub",
			specs:         []pauseEngineSpec{{name: "stub", load: enginehost.LoadEager, tomlBody: pauseFastStub}},
			outputs:       map[string]apisink.Plugin{"fake": sink},
			defaultOutput: "fake",
		})
		c := h.dialClient(t)
		id := pauseSpeak(t, c, longPauseText(200))
		all := pauseReadCode(t, c, 701, 4*time.Second)
		pauseWaitFor(t, "first sink write", 3*time.Second, func() bool { return sink.writeCount() >= 1 })
		c.send(t, "PAUSE self")
		all = append(all, pauseReadUntil(t, c, 4*time.Second, func(got []ssipFrame) bool {
			_, r := pauseHasCode(got, 211)
			return r && frameIDHasEvent(got, id, 704)
		})...)
		c.send(t, "RESUME self")
		all = append(all, pauseReadUntil(t, c, 4*time.Second, func(got []ssipFrame) bool {
			_, r := pauseHasCode(got, 212)
			return r && frameIDHasEvent(got, id, 703)
		})...)
		if got := eventsForID(all, id); !eqCodes(got, []int{701, 704, 703}) {
			t.Fatalf("resume-error events = %v, want [701 704 703] (no 705)", got)
		}
		if sn := sink.snapshot(); sn.resumeCalls != 0 {
			t.Fatalf("sink resume calls after failed Resume = %d, want 0", sn.resumeCalls)
		}
		sink.mu.Lock()
		sink.resumeErr = nil
		sink.mu.Unlock()
		opensBefore := sink.snapshot().openCalls
		id2 := pauseSpeak(t, c, "after resume error")
		rec := pauseReadCode(t, c, 702, 5*time.Second)
		if got := eventsForID(rec, id2); !eqCodes(got, []int{701, 702}) {
			t.Fatalf("recovery events = %v, want [701 702]", got)
		}
		if got := sink.snapshot().openCalls; got <= opensBefore {
			t.Fatalf("sink opens after resume error = %d, want > %d (broken handle reopen)", got, opensBefore)
		}
		c.send(t, "QUIT")
		_ = pauseReadCode(t, c, 231, 2*time.Second)
	})
}

// TestIntegrationPause_EngineCrashWhilePaused exercises ADR-0008 engine crash
// while paused: the paused stream is not read, so no watchdog fires; after the
// engine dies, RESUME ends the utterance with a failure terminal (no 705 per
// the crash-while-paused row).
func TestIntegrationPause_EngineCrashWhilePaused(t *testing.T) {
	sink := newPauseIntegrationSink("fake")
	sink.writeDelay = 8 * time.Millisecond
	marker := t.TempDir() + "/crashed"
	stubCfg := fmt.Sprintf(`mode = "silence"
duration_per_char = "10ms"
min_duration = "60ms"
crash_marker = %q
crash_after = "600ms"
`, marker)
	h := startPauseHarness(t, pauseHarnessOptions{
		defaultEngine: "stub",
		specs:         []pauseEngineSpec{{name: "stub", load: enginehost.LoadEager, tomlBody: stubCfg}},
		outputs:       map[string]apisink.Plugin{"fake": sink},
		defaultOutput: "fake",
	})
	c := h.dialClient(t)
	id := pauseSpeak(t, c, longPauseText(400))
	all := pauseReadCode(t, c, 701, 4*time.Second)
	pauseWaitFor(t, "first sink write", 3*time.Second, func() bool { return sink.writeCount() >= 1 })
	c.send(t, "PAUSE self")
	all = append(all, pauseReadUntil(t, c, 4*time.Second, func(got []ssipFrame) bool {
		_, r := pauseHasCode(got, 211)
		return r && frameIDHasEvent(got, id, 704)
	})...)
	// Wait for the engine subprocess to crash and the supervisor to mark it
	// non-ready/dead while the client stays paused. No watchdog may fire.
	pauseWaitFor(t, "engine marked dead after crash", 10*time.Second, func() bool {
		st, _ := h.supervisor.State("stub")
		return st == enginehost.StateDead || st == enginehost.StateExcluded
	})
	if sn := sink.snapshot(); sn.pauseCalls != 1 {
		t.Fatalf("sink pause calls = %d, want 1", sn.pauseCalls)
	}
	if got := eventsForID(all, id); !eqCodes(got, []int{701, 704}) {
		t.Fatalf("pre-resume crash events = %v, want [701 704]", got)
	}
	writesAtPause := sink.writeCount()
	c.send(t, "RESUME self")
	all = append(all, pauseReadUntil(t, c, 5*time.Second, func(got []ssipFrame) bool {
		_, r := pauseHasCode(got, 212)
		if !r {
			return false
		}
		// Wait for terminal failure 703 (ADR crash-while-paused row).
		_, f := pauseHasCode(got, 703)
		return f
	})...)
	got := eventsForID(all, id)
	t.Logf("engine crash while paused events = %v (all=%v)", got, frameCodes(all))
	if !eqCodes(got, []int{701, 704, 703}) {
		t.Fatalf("engine crash while paused events = %v, want [701 704 703] (no 705)", got)
	}
	// Deterministic ordering: the sink pause must already be cleared (by the
	// failure-path lease Cancel) when the failure terminal becomes visible,
	// and no further chunks may be written after RESUME.
	sn := sink.snapshot()
	if sn.paused {
		t.Fatal("sink still paused after crash-while-paused terminal failure")
	}
	if sn.cancelCalls != 1 {
		t.Fatalf("sink cancel calls at crash-while-paused terminal = %d, want 1", sn.cancelCalls)
	}
	if sn.resumeCalls != 0 {
		t.Fatalf("sink resume calls at crash-while-paused terminal = %d, want 0 (no 705 path)", sn.resumeCalls)
	}
	if got := sink.writeCount(); got != writesAtPause {
		t.Fatalf("sink writes after crash-while-paused terminal = %d, want %d (no audio after RESUME)", got, writesAtPause)
	}
	c.send(t, "QUIT")
	_ = pauseReadCode(t, c, 231, 2*time.Second)
}

func codesToFrames(codes []int) []ssipFrame {
	out := make([]ssipFrame, 0, len(codes))
	for _, code := range codes {
		out = append(out, ssipFrame{code: code})
	}
	return out
}
