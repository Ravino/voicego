package server

import (
	"testing"
	"time"

	"voicego/internal/config"
)

// ---- helpers ----

func expectExact(t *testing.T, frames <-chan ssipFrame, code int, body string) ssipFrame {
	t.Helper()
	fr := nextFrame(t, frames)
	if fr.code != code {
		t.Fatalf("frame code=%d body=%v want code=%d body=%q", fr.code, fr.body, code, body)
	}
	if len(fr.body) == 0 || fr.body[0] != body {
		t.Fatalf("frame %d body=%v want body[0]=%q", code, fr.body, body)
	}
	return fr
}

func expectNoFrame(t *testing.T, frames <-chan ssipFrame, d time.Duration) {
	t.Helper()
	select {
	case fr := <-frames:
		t.Fatalf("unexpected frame code=%d body=%v", fr.code, fr.body)
	case <-time.After(d):
	}
}

// queueSpeak sends a SPEAK data block, consumes 230 and 225, and returns the
// allocated message id string.
func queueSpeak(t *testing.T, send func(string), frames <-chan ssipFrame, text string) string {
	t.Helper()
	send(text)
	if fr := nextFrame(t, frames); fr.code != 230 {
		t.Fatalf("SPEAK reply code=%d body=%v want 230", fr.code, fr.body)
	}
	fr := nextFrame(t, frames)
	if fr.code != 225 || len(fr.body) < 2 || fr.body[1] != "OK MESSAGE QUEUED" {
		t.Fatalf("SPEAK queued reply=%+v want 225 OK MESSAGE QUEUED", fr)
	}
	return fr.body[0]
}

func collectEventIDs(t *testing.T, frames <-chan ssipFrame, wantCode int, n int) map[string]int {
	t.Helper()
	out := make(map[string]int, n)
	for i := 0; i < n; i++ {
		fr := nextFrame(t, frames)
		if fr.code != wantCode {
			t.Fatalf("event frame code=%d body=%v want %d", fr.code, fr.body, wantCode)
		}
		id, ok := frameID(fr)
		if !ok {
			t.Fatalf("event %d without numeric id: %+v", wantCode, fr)
		}
		out[id]++
	}
	return out
}

func waitSynthCount(t *testing.T, f *sessionFixture, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for f.router.client.synthCount() < want && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if got := f.router.client.synthCount(); got < want {
		t.Fatalf("synthCount=%d want >= %d", got, want)
	}
}

func waitWireSynthCount(t *testing.T, f *sharedWireFixture, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for f.router.client.synthCount() < want && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if got := f.router.client.synthCount(); got < want {
		t.Fatalf("synthCount=%d want >= %d", got, want)
	}
}

// ---- state/reply tests ----

func TestSession_BlockStateMachine(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine("BLOCK END")
	expectExact(t, frames, 331, "ERR ALREADY OUTSIDE BLOCK")

	f.sendLine("BLOCK BEGIN")
	expectExact(t, frames, 260, "OK INSIDE BLOCK")
	gid1 := f.sess.blockGID
	if gid1 == 0 {
		t.Fatal("BLOCK BEGIN assigned zero gid")
	}

	// Nested BEGIN -> 330; state and gid preserved.
	f.sendLine("BLOCK BEGIN")
	expectExact(t, frames, 330, "ERR ALREADY INSIDE BLOCK")
	if got := f.sess.blockGID; got != gid1 {
		t.Fatalf("nested BEGIN changed gid %d -> %d", gid1, got)
	}

	f.sendLine("BLOCK END")
	expectExact(t, frames, 261, "OK OUTSIDE BLOCK")
	if got := f.sess.blockGID; got != 0 {
		t.Fatalf("BLOCK END left gid=%d want 0", got)
	}
	f.sendLine("BLOCK END")
	expectExact(t, frames, 331, "ERR ALREADY OUTSIDE BLOCK")

	// A new BEGIN/END cycle allocates a fresh nonzero gid.
	f.sendLine("BLOCK BEGIN")
	expectExact(t, frames, 260, "OK INSIDE BLOCK")
	gid2 := f.sess.blockGID
	if gid2 == 0 || gid2 == gid1 {
		t.Fatalf("second BEGIN gid=%d, first=%d; want distinct nonzero", gid2, gid1)
	}
	f.sendLine("BLOCK END")
	expectExact(t, frames, 261, "OK OUTSIDE BLOCK")

	// Missing/invalid subcommand preserve existing 510/514 behavior.
	f.sendLine("BLOCK")
	expectExact(t, frames, 510, "ERR MISSING PARAMETER")
	f.sendLine("BLOCK whatever")
	expectExact(t, frames, 514, "ERR PARAMETER INVALID")

	f.sendLine("QUIT")
	expectExact(t, frames, 231, "HAPPY HACKING")
	waitClosed(t, done, time.Second)
}

func TestSession_BlockLegacyProfileCodes(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.srv.SetReplyCodeProfile(config.ReplyCodeProfileLegacy)
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine("BLOCK")
	expectExact(t, frames, 413, "ERR MISSING PARAMETER")
	f.sendLine("BLOCK whatever")
	expectExact(t, frames, 410, "ERR INVALID PARAM")
	f.sendLine("BLOCK BEGIN")
	expectExact(t, frames, 260, "OK INSIDE BLOCK")
	f.sendLine("BLOCK BEGIN")
	expectExact(t, frames, 330, "ERR ALREADY INSIDE BLOCK")
	// New 332 code is used under both profiles.
	f.sendLine("STOP self")
	expectExact(t, frames, 332, "ERR NOT ALLOWED INSIDE BLOCK")
	f.sendLine("BLOCK END")
	expectExact(t, frames, 261, "OK OUTSIDE BLOCK")
	f.sendLine("BLOCK END")
	expectExact(t, frames, 331, "ERR ALREADY OUTSIDE BLOCK")

	f.sendLine("QUIT")
	expectExact(t, frames, 231, "HAPPY HACKING")
	waitClosed(t, done, time.Second)
}

func TestSession_BlockQuitAndByeInside(t *testing.T) {
	for _, verb := range []string{"QUIT", "BYE"} {
		t.Run(verb, func(t *testing.T) {
			f := newSessionFixture(t, defaultSettings())
			done := f.startSessionLoop()
			frames := f.readFrames(t.Context())
			f.sendLine("BLOCK BEGIN")
			expectExact(t, frames, 260, "OK INSIDE BLOCK")
			f.sendLine(verb)
			expectExact(t, frames, 231, "HAPPY HACKING")
			waitClosed(t, done, time.Second)
		})
	}
}

func TestSession_BlockGIDUniqueAcrossSessions(t *testing.T) {
	f := newSharedWireFixture(t)
	c1 := f.newSession()
	c2 := f.newSession()

	c1.sendLine("BLOCK BEGIN")
	expectExact(t, c1.frames, 260, "OK INSIDE BLOCK")
	c2.sendLine("BLOCK BEGIN")
	expectExact(t, c2.frames, 260, "OK INSIDE BLOCK")
	g1, g2 := c1.sess.blockGID, c2.sess.blockGID
	if g1 == 0 || g2 == 0 || g1 == g2 {
		t.Fatalf("gids c1=%d c2=%d; want distinct nonzero", g1, g2)
	}

	// State/gating is per connection.
	c1.sendLine("BLOCK BEGIN")
	expectExact(t, c1.frames, 330, "ERR ALREADY INSIDE BLOCK")
	c2.sendLine("BLOCK END")
	expectExact(t, c2.frames, 261, "OK OUTSIDE BLOCK")
	c1.sendLine("STOP self")
	expectExact(t, c1.frames, 332, "ERR NOT ALLOWED INSIDE BLOCK")
	c2.sendLine("STOP self")
	expectExact(t, c2.frames, 210, "OK STOPPED")
	c1.sendLine("BLOCK END")
	expectExact(t, c1.frames, 261, "OK OUTSIDE BLOCK")
	c1.sendLine("STOP self")
	expectExact(t, c1.frames, 210, "OK STOPPED")

	c1.quit()
	c2.quit()
}

// ---- in-block gate matrix ----

func TestSession_BlockGateMatrix(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine("BLOCK BEGIN")
	expectExact(t, frames, 260, "OK INSIDE BLOCK")

	disallowed := []string{
		"HISTORY",
		"HISTORY GET CLIENT_ID",
		"STOP",
		"STOP self",
		"STOP nonsense",
		"CANCEL self",
		"CANCEL all",
		"PAUSE self",
		"PAUSE",
		"RESUME self",
		"LIST OUTPUT_MODULES",
		"LIST",
		"GET OUTPUT_MODULE",
		"GET",
		"HELP",
	}
	for _, line := range disallowed {
		t.Run("disallowed/"+line, func(t *testing.T) {
			f.sendLine(line)
			expectExact(t, frames, 332, "ERR NOT ALLOWED INSIDE BLOCK")
		})
	}

	// Allowed top-level verbs.
	f.sendLine("HELLO")
	expectExact(t, frames, 200, "OK HELLO")
	f.sendLine("X-PING")
	expectExact(t, frames, 280, "PONG")
	f.sendLine("BLOCK BEGIN")
	expectExact(t, frames, 330, "ERR ALREADY INSIDE BLOCK")

	// Allowed SET parameters keep their normal codes inside a block.
	allowedSets := []struct {
		line string
		code int
	}{
		{"SET self LANGUAGE de-DE", 201},
		{"SET self VOICE alice", 209},
		{"SET self SYNTHESIS_VOICE bob", 209},
		{"SET self VOICE_TYPE male1", 209},
		{"SET self RATE 10", 203},
		{"SET self PITCH -10", 204},
		{"SET self VOLUME 50", 218},
		{"SET self PITCH_RANGE 10", 263},
		{"SET self PUNCTUATION most", 205},
		{"SET self SSML_MODE on", 219},
		{"SET self NOTIFICATION all on", 220},
		{"SET self NOTIFICATION all off", 220},
		{"SET self PAUSE_CONTEXT 1", 217},
		{"SET self CAP_LET_RECOGN spell", 206},
		{"SET self DEBUG on", 262},
	}
	for _, tc := range allowedSets {
		t.Run("allowed-set/"+tc.line, func(t *testing.T) {
			f.sendLine(tc.line)
			fr := nextFrame(t, frames)
			if fr.code != tc.code {
				t.Fatalf("%s reply=%d body=%v want %d", tc.line, fr.code, fr.body, tc.code)
			}
		})
	}

	// Gated SET parameters answer 332 before scope/arity/value validation.
	gatedSets := []string{
		"SET self PRIORITY",
		"SET self PRIORITY text",
		"SET self PRIORITY bogus",
		"SET all PRIORITY text",
		"SET self CLIENT_NAME",
		"SET self CLIENT_NAME alice",
		"SET self OUTPUT_MODULE fake",
		"SET self OUTPUT_MODULE dummy",
		"SET self SPELLING",
		"SET self SPELLING on",
	}
	for _, line := range gatedSets {
		t.Run("gated-set/"+line, func(t *testing.T) {
			f.sendLine(line)
			expectExact(t, frames, 332, "ERR NOT ALLOWED INSIDE BLOCK")
		})
	}

	// Missing parameter name and unknown parameter precedence is preserved.
	f.sendLine("SET")
	expectExact(t, frames, 510, "ERR MISSING PARAMETER")
	f.sendLine("SET self")
	expectExact(t, frames, 510, "ERR MISSING PARAMETER")
	f.sendLine("SET self NOPE banana")
	expectExact(t, frames, 500, "ERR INVALID COMMAND")

	// Unknown verbs are still 500, not 332.
	f.sendLine("FROBNICATE")
	expectExact(t, frames, 500, "ERR INVALID COMMAND")

	// SPEAK/CHAR/KEY/SOUND_ICON are allowed inside a block.
	f.sendLine("CHAR a")
	fr := nextFrame(t, frames)
	if fr.code != 225 {
		t.Fatalf("CHAR inside block reply=%d body=%v want 225", fr.code, fr.body)
	}
	f.sendLine("KEY Up")
	fr = nextFrame(t, frames)
	if fr.code != 225 {
		t.Fatalf("KEY inside block reply=%d body=%v want 225", fr.code, fr.body)
	}
	f.sendLine("SOUND_ICON click")
	fr = nextFrame(t, frames)
	if fr.code != 225 {
		t.Fatalf("SOUND_ICON inside block reply=%d body=%v want 225", fr.code, fr.body)
	}
	queueSpeak(t, f.sendSpeak, frames, "inside block")

	f.sendLine("BLOCK END")
	expectExact(t, frames, 261, "OK OUTSIDE BLOCK")

	// Allowed SETs took effect; gated SETs did not change PRIORITY.
	f.sendLine("GET RATE")
	expectExact(t, frames, 251, "10")
	f.sendLine("GET PRIORITY")
	expectExact(t, frames, 251, "message")

	f.sendLine("QUIT")
	expectExact(t, frames, 231, "HAPPY HACKING")
	waitClosed(t, done, time.Second)
}

func TestSession_BlockRejectedControlsLeaveMessagesUntouched(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.router.client.gate.gate(true)
	defer f.router.client.gate.releaseAll()
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())
	f.subscribeAll(t, frames)

	f.sendLine("BLOCK BEGIN")
	expectExact(t, frames, 260, "OK INSIDE BLOCK")
	a1 := queueSpeak(t, f.sendSpeak, frames, "one")
	waitSynthCount(t, f, 1)
	a2 := queueSpeak(t, f.sendSpeak, frames, "two")

	f.sendLine("STOP self")
	expectExact(t, frames, 332, "ERR NOT ALLOWED INSIDE BLOCK")
	f.sendLine("CANCEL self")
	expectExact(t, frames, 332, "ERR NOT ALLOWED INSIDE BLOCK")
	f.sendLine("PAUSE self")
	expectExact(t, frames, 332, "ERR NOT ALLOWED INSIDE BLOCK")
	f.sendLine("SET self PRIORITY important")
	expectExact(t, frames, 332, "ERR NOT ALLOWED INSIDE BLOCK")
	expectNoFrame(t, frames, 80*time.Millisecond)

	f.sendLine("BLOCK END")
	expectExact(t, frames, 261, "OK OUTSIDE BLOCK")
	// BLOCK END neither cancels nor flushes queued work.
	expectNoFrame(t, frames, 50*time.Millisecond)

	f.router.client.gate.releaseAll()
	expectExact(t, frames, 701, a1)
	expectExact(t, frames, 702, a1)
	expectExact(t, frames, 701, a2)
	expectExact(t, frames, 702, a2)
	expectNoFrame(t, frames, 50*time.Millisecond)

	f.sendLine("QUIT")
	expectExact(t, frames, 231, "HAPPY HACKING")
	waitClosed(t, done, time.Second)
}

// ---- default priority ----

func TestSession_DefaultPriorityMessage(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.router.client.gate.gate(true)
	defer f.router.client.gate.releaseAll()
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())
	f.subscribeAll(t, frames)

	f.sendLine("GET PRIORITY")
	expectExact(t, frames, 251, "message")

	// Default-priority pipelined SPEAKs queue without mutual cancellation.
	m1 := queueSpeak(t, f.sendSpeak, frames, "one")
	waitSynthCount(t, f, 1)
	m2 := queueSpeak(t, f.sendSpeak, frames, "two")
	expectNoFrame(t, frames, 80*time.Millisecond)

	// Explicit SET PRIORITY text still opts into TEXT self-replacement.
	f.sendLine("SET self PRIORITY text")
	expectExact(t, frames, 202, "OK PRIORITY SET")
	f.sendLine("GET PRIORITY")
	expectExact(t, frames, 251, "text")

	f.router.client.gate.releaseAll()
	expectExact(t, frames, 701, m1)
	expectExact(t, frames, 702, m1)
	expectExact(t, frames, 701, m2)
	expectExact(t, frames, 702, m2)

	f.sendLine("QUIT")
	expectExact(t, frames, 231, "HAPPY HACKING")
	waitClosed(t, done, time.Second)
}

// ---- GroupID snapshot / grouping behavior over the wire ----

func TestSession_BlockGroupMembersCoexistAndStandaloneReplacesAll(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.router.client.gate.gate(true)
	defer f.router.client.gate.releaseAll()
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())
	f.subscribeAll(t, frames)

	f.sendLine("SET self PRIORITY text")
	expectExact(t, frames, 202, "OK PRIORITY SET")
	f.sendLine("BLOCK BEGIN")
	expectExact(t, frames, 260, "OK INSIDE BLOCK")

	a1 := queueSpeak(t, f.sendSpeak, frames, "a1")
	waitSynthCount(t, f, 1)
	a2 := queueSpeak(t, f.sendSpeak, frames, "a2")
	a3 := queueSpeak(t, f.sendSpeak, frames, "a3")
	// Same GroupID members must not evict each other.
	expectNoFrame(t, frames, 80*time.Millisecond)

	f.sendLine("BLOCK END")
	expectExact(t, frames, 261, "OK OUTSIDE BLOCK")
	// Messages admitted inside the block keep their GroupID after END.
	expectNoFrame(t, frames, 30*time.Millisecond)

	// A standalone TEXT after END replaces all pending members and the active
	// member, emitting exactly one 703 per victim.
	s1 := queueSpeak(t, f.sendSpeak, frames, "s1")
	cancelled := collectEventIDs(t, frames, 703, 3)
	for _, id := range []string{a1, a2, a3} {
		if cancelled[id] != 1 {
			t.Fatalf("victim %s 703 count=%d want 1 (all=%v)", id, cancelled[id], cancelled)
		}
	}
	if cancelled[s1] != 0 {
		t.Fatalf("new standalone got a 703: %v", cancelled)
	}

	f.router.client.gate.releaseAll()
	expectExact(t, frames, 701, s1)
	expectExact(t, frames, 702, s1)
	expectNoFrame(t, frames, 50*time.Millisecond)

	f.sendLine("QUIT")
	expectExact(t, frames, 231, "HAPPY HACKING")
	waitClosed(t, done, time.Second)
}

func TestSession_BlockDifferentGroupEvictsActiveAndPending(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.router.client.gate.gate(true)
	defer f.router.client.gate.releaseAll()
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())
	f.subscribeAll(t, frames)

	f.sendLine("SET self PRIORITY text")
	expectExact(t, frames, 202, "OK PRIORITY SET")
	f.sendLine("BLOCK BEGIN")
	expectExact(t, frames, 260, "OK INSIDE BLOCK")
	a1 := queueSpeak(t, f.sendSpeak, frames, "a1")
	waitSynthCount(t, f, 1)
	a2 := queueSpeak(t, f.sendSpeak, frames, "a2")
	expectNoFrame(t, frames, 50*time.Millisecond)

	// END + BEGIN assigns a new gid (cycle).
	f.sendLine("BLOCK END")
	expectExact(t, frames, 261, "OK OUTSIDE BLOCK")
	f.sendLine("BLOCK BEGIN")
	expectExact(t, frames, 260, "OK INSIDE BLOCK")

	b1 := queueSpeak(t, f.sendSpeak, frames, "b1")
	cancelled := collectEventIDs(t, frames, 703, 2)
	for _, id := range []string{a1, a2} {
		if cancelled[id] != 1 {
			t.Fatalf("victim %s 703 count=%d want 1 (all=%v)", id, cancelled[id], cancelled)
		}
	}
	if cancelled[b1] != 0 {
		t.Fatalf("new block member got a 703: %v", cancelled)
	}

	f.router.client.gate.releaseAll()
	expectExact(t, frames, 701, b1)
	expectExact(t, frames, 702, b1)
	f.sendLine("BLOCK END")
	expectExact(t, frames, 261, "OK OUTSIDE BLOCK")
	f.sendLine("QUIT")
	expectExact(t, frames, 231, "HAPPY HACKING")
	waitClosed(t, done, time.Second)
}

func TestSession_BlockEndAllowsControlOnBlockMessages(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.router.client.gate.gate(true)
	defer f.router.client.gate.releaseAll()
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())
	f.subscribeAll(t, frames)

	f.sendLine("BLOCK BEGIN")
	expectExact(t, frames, 260, "OK INSIDE BLOCK")
	a1 := queueSpeak(t, f.sendSpeak, frames, "a1")
	waitSynthCount(t, f, 1)
	f.sendLine("BLOCK END")
	expectExact(t, frames, 261, "OK OUTSIDE BLOCK")

	// STOP now addresses the admitted block message normally.
	f.sendLine("STOP self")
	expectExact(t, frames, 210, "OK STOPPED")
	expectExact(t, frames, 703, a1)
	expectNoFrame(t, frames, 50*time.Millisecond)

	f.sendLine("QUIT")
	expectExact(t, frames, 231, "HAPPY HACKING")
	waitClosed(t, done, time.Second)
}

// ---- notification immediate-cancel over the wire ----

func TestSession_NotificationImmediateCancel(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.router.client.gate.gate(true)
	defer f.router.client.gate.releaseAll()
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())
	f.subscribeAll(t, frames)

	m1 := queueSpeak(t, f.sendSpeak, frames, "active message")
	waitSynthCount(t, f, 1)

	f.sendLine("SET self PRIORITY notification")
	expectExact(t, frames, 202, "OK PRIORITY SET")
	n1 := queueSpeak(t, f.sendSpeak, frames, "notify")
	// voicego ordering invariant: 225 precedes the notification's own 703.
	expectExact(t, frames, 703, n1)
	// Active non-NOTIFICATION request is untouched.
	expectNoFrame(t, frames, 60*time.Millisecond)

	f.router.client.gate.releaseAll()
	expectExact(t, frames, 701, m1)
	expectExact(t, frames, 702, m1)

	f.sendLine("QUIT")
	expectExact(t, frames, 231, "HAPPY HACKING")
	waitClosed(t, done, time.Second)
}

func TestSession_NotificationWhileBlockTextActiveSelfCancels(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.router.client.gate.gate(true)
	defer f.router.client.gate.releaseAll()
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())
	f.subscribeAll(t, frames)

	f.sendLine("SET self PRIORITY text")
	expectExact(t, frames, 202, "OK PRIORITY SET")
	f.sendLine("BLOCK BEGIN")
	expectExact(t, frames, 260, "OK INSIDE BLOCK")
	a1 := queueSpeak(t, f.sendSpeak, frames, "block text")
	waitSynthCount(t, f, 1)
	f.sendLine("BLOCK END")
	expectExact(t, frames, 261, "OK OUTSIDE BLOCK")

	f.sendLine("SET self PRIORITY notification")
	expectExact(t, frames, 202, "OK PRIORITY SET")
	n1 := queueSpeak(t, f.sendSpeak, frames, "notify")
	expectExact(t, frames, 703, n1)
	expectNoFrame(t, frames, 60*time.Millisecond)

	f.router.client.gate.releaseAll()
	expectExact(t, frames, 701, a1)
	expectExact(t, frames, 702, a1)

	f.sendLine("QUIT")
	expectExact(t, frames, 231, "HAPPY HACKING")
	waitClosed(t, done, time.Second)
}

// ---- cross-connection STOP / CANCEL on block messages ----

func TestSession_CrossConnectionStopCancelBlockedClient(t *testing.T) {
	f := newSharedWireFixture(t)
	c1 := f.newSession()
	c2 := f.newSession()
	c1.subscribeAll()
	f.router.client.gate.gate(true)
	defer f.router.client.gate.releaseAll()

	c1.sendLine("SET self PRIORITY text")
	expectExact(t, c1.frames, 202, "OK PRIORITY SET")
	c1.sendLine("BLOCK BEGIN")
	expectExact(t, c1.frames, 260, "OK INSIDE BLOCK")
	a1 := queueSpeak(t, c1.sendSpeak, c1.frames, "a1")
	waitWireSynthCount(t, f, 1)
	a2 := queueSpeak(t, c1.sendSpeak, c1.frames, "a2")

	// Inside a block STOP is gated (332) and leaves messages untouched.
	c1.sendLine("STOP self")
	expectExact(t, c1.frames, 332, "ERR NOT ALLOWED INSIDE BLOCK")
	expectNoFrame(t, c1.frames, 50*time.Millisecond)

	// Another connection outside a block can STOP all: active a1 gets 703,
	// pending a2 continues.
	c2.sendLine("STOP all")
	expectExact(t, c2.frames, 210, "OK STOPPED")
	expectExact(t, c1.frames, 703, a1)
	waitWireSynthCount(t, f, 2)
	expectNoFrame(t, c1.frames, 50*time.Millisecond)

	// CANCEL all drains a2 with one 703 and retires the worker.
	c2.sendLine("CANCEL all")
	expectExact(t, c2.frames, 213, "OK CANCELED")
	expectExact(t, c1.frames, 703, a2)
	expectNoFrame(t, c1.frames, 60*time.Millisecond)

	c1.sendLine("BLOCK END")
	expectExact(t, c1.frames, 261, "OK OUTSIDE BLOCK")
	c1.quit()
	c2.quit()
}

func waitActiveCount(t *testing.T, s *session, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.activeMu.Lock()
		n := 0
		if s.activeMsgs != nil {
			n = len(s.activeMsgs)
		}
		s.activeMu.Unlock()
		if n == want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	s.activeMu.Lock()
	n := len(s.activeMsgs)
	s.activeMu.Unlock()
	t.Fatalf("activeMsgs len=%d want %d", n, want)
}

func TestSession_BlockVictim703GatedByNotificationMask(t *testing.T) {
	t.Run("default_off", func(t *testing.T) {
		f := newSessionFixture(t, defaultSettings())
		f.router.client.gate.gate(true)
		defer f.router.client.gate.releaseAll()
		done := f.startSessionLoop()
		frames := f.readFrames(t.Context())

		f.sendLine("SET self PRIORITY text")
		expectExact(t, frames, 202, "OK PRIORITY SET")
		f.sendLine("BLOCK BEGIN")
		expectExact(t, frames, 260, "OK INSIDE BLOCK")
		queueSpeak(t, f.sendSpeak, frames, "a1")
		waitSynthCount(t, f, 1)
		queueSpeak(t, f.sendSpeak, frames, "a2")
		f.sendLine("BLOCK END")
		expectExact(t, frames, 261, "OK OUTSIDE BLOCK")

		// Standalone TEXT evicts a1/a2, but notifications are off by default,
		// so no 703 frames are delivered on the wire.
		queueSpeak(t, f.sendSpeak, frames, "s1")
		expectNoFrame(t, frames, 80*time.Millisecond)
		waitActiveCount(t, f.sess, 1)

		f.router.client.gate.releaseAll()
		waitActiveCount(t, f.sess, 0)
		expectNoFrame(t, frames, 60*time.Millisecond)

		f.sendLine("QUIT")
		expectExact(t, frames, 231, "HAPPY HACKING")
		waitClosed(t, done, time.Second)
	})

	t.Run("cancel_only", func(t *testing.T) {
		f := newSessionFixture(t, defaultSettings())
		f.router.client.gate.gate(true)
		defer f.router.client.gate.releaseAll()
		done := f.startSessionLoop()
		frames := f.readFrames(t.Context())

		f.sendLine("SET self NOTIFICATION cancel on")
		expectExact(t, frames, 220, "OK NOTIFICATION SET")
		f.sendLine("SET self PRIORITY text")
		expectExact(t, frames, 202, "OK PRIORITY SET")
		f.sendLine("BLOCK BEGIN")
		expectExact(t, frames, 260, "OK INSIDE BLOCK")
		a1 := queueSpeak(t, f.sendSpeak, frames, "a1")
		waitSynthCount(t, f, 1)
		a2 := queueSpeak(t, f.sendSpeak, frames, "a2")
		f.sendLine("BLOCK END")
		expectExact(t, frames, 261, "OK OUTSIDE BLOCK")

		s1 := queueSpeak(t, f.sendSpeak, frames, "s1")
		cancelled := collectEventIDs(t, frames, 703, 2)
		for _, id := range []string{a1, a2} {
			if cancelled[id] != 1 {
				t.Fatalf("victim %s 703 count=%d want 1 (all=%v)", id, cancelled[id], cancelled)
			}
		}
		if cancelled[s1] != 0 {
			t.Fatalf("replacement got a 703: %v", cancelled)
		}
		waitActiveCount(t, f.sess, 1)

		// BEGIN/END are not subscribed, so s1 completes without 701/702.
		f.router.client.gate.releaseAll()
		waitActiveCount(t, f.sess, 0)
		expectNoFrame(t, frames, 60*time.Millisecond)

		f.sendLine("QUIT")
		expectExact(t, frames, 231, "HAPPY HACKING")
		waitClosed(t, done, time.Second)
	})
}
