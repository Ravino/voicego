package server

import (
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"voicego/internal/config"
	"voicego/internal/types"
	enginev1 "voicego/pkg/api/engine/v1"
)

// ---- G1: SET NOTIFICATION mask, snapshot, gating, safety exception ----

// TestSession_NotificationDefaultOff: notifications default OFF (upstream
// GlobalFDSet.notification = 0). A SPEAK without SET NOTIFICATION produces
// only 230 + 225 and no 701/700/702; the session remains fully usable.
func TestSession_NotificationDefaultOff(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendSpeak("hello")
	if fr := nextFrame(t, frames); fr.code != 230 {
		t.Fatalf("first frame=%d want 230", fr.code)
	}
	if fr := nextFrame(t, frames); fr.code != 225 {
		t.Fatalf("second frame=%d want 225", fr.code)
	}
	f.sendLine("HELLO")
	if fr := nextFrame(t, frames); fr.code != 200 {
		t.Fatalf("frame after 225=%d body=%v want 200 (no unsubscribed events)", fr.code, fr.body)
	}
	f.sendLine("QUIT")
	if fr := nextFrame(t, frames); fr.code != 231 {
		t.Fatalf("QUIT reply=%d want 231", fr.code)
	}
	waitClosed(t, done, time.Second)
}

// TestSession_NotificationSetValidation covers the G1 parser table: events
// (case-insensitive), on/off, all, non-self scope, unknown event, bad state,
// missing and extra args.
func TestSession_NotificationSetValidation(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	cases := []struct {
		line string
		code int
	}{
		{"SET self NOTIFICATION begin on", 220},
		{"SET self NOTIFICATION BEGIN OFF", 220},
		{"SET self NOTIFICATION end on", 220},
		{"SET self NOTIFICATION Index_Marks on", 220},
		{"SET self NOTIFICATION pause ON", 220},
		{"SET self NOTIFICATION resume on", 220},
		{"SET self NOTIFICATION cancel on", 220},
		{"SET self NOTIFICATION all on", 220},
		{"SET self NOTIFICATION all off", 220},
		{"SET all NOTIFICATION begin on", 514},
		{"SET 1 NOTIFICATION begin on", 514},
		{"SET self NOTIFICATION bogus on", 316},
		{"SET self NOTIFICATION begin maybe", 514},
		{"SET self NOTIFICATION begin", 510},
		{"SET self NOTIFICATION", 510},
		{"SET self NOTIFICATION begin on extra", 514},
	}
	for _, tc := range cases {
		f.sendLine(tc.line)
		if fr := nextFrame(t, frames); fr.code != tc.code {
			t.Fatalf("%q -> code %d body=%v, want %d", tc.line, fr.code, fr.body, tc.code)
		}
	}
	f.sendLine("QUIT")
	if fr := nextFrame(t, frames); fr.code != 231 {
		t.Fatalf("QUIT reply=%d want 231", fr.code)
	}
	waitClosed(t, done, time.Second)
}

// TestSession_NotificationSnapshotAndBits: the mask is snapshotted per SPEAK
// at admission. Disabling notifications after SPEAK does not suppress that
// message's events; a subsequent SPEAK (mask off) emits none. Per-bit gating:
// "end on" emits 702 without 701/700.
func TestSession_NotificationSnapshotAndBits(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.router.client.setMark("snap-mark")
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	// Enable all notifications, then block the engine before its first chunk
	// so the SET off below is processed while the message is active.
	f.sendLine("SET self NOTIFICATION all on")
	if fr := nextFrame(t, frames); fr.code != 220 {
		t.Fatalf("subscribe reply=%d want 220", fr.code)
	}
	f.router.client.gate.gate(true)
	f.sendSpeak("snapshot message")
	if fr := nextFrame(t, frames); fr.code != 230 {
		t.Fatalf("SPEAK frame=%d want 230", fr.code)
	}
	q := nextFrame(t, frames)
	if q.code != 225 || len(q.body) == 0 {
		t.Fatalf("SPEAK reply=%d body=%v want 225 with id", q.code, q.body)
	}
	id := q.body[0]

	f.sendLine("SET self NOTIFICATION all off")
	if fr := nextFrame(t, frames); fr.code != 220 {
		t.Fatalf("off reply=%d want 220", fr.code)
	}
	f.router.client.gate.releaseAll()

	// The snapshotted message still emits BEGIN, INDEX_MARK and END.
	b := nextFrame(t, frames)
	if b.code != 701 || len(b.body) == 0 || b.body[0] != id {
		t.Fatalf("BEGIN frame=%d body=%v want 701 id %s", b.code, b.body, id)
	}
	m := nextFrame(t, frames)
	if m.code != 700 || len(m.body) < 3 || m.body[0] != id || m.body[2] != "snap-mark" {
		t.Fatalf("INDEX_MARK frame=%d body=%v want 700 id %s mark snap-mark", m.code, m.body, id)
	}
	e := nextFrame(t, frames)
	if e.code != 702 || len(e.body) == 0 || e.body[0] != id {
		t.Fatalf("END frame=%d body=%v want 702 id %s", e.code, e.body, id)
	}

	// Next message was admitted with mask 0: no lifecycle events.
	f.sendSpeak("silent message")
	if fr := nextFrame(t, frames); fr.code != 230 {
		t.Fatalf("second SPEAK frame=%d want 230", fr.code)
	}
	if fr := nextFrame(t, frames); fr.code != 225 {
		t.Fatalf("second SPEAK reply=%d want 225", fr.code)
	}
	f.sendLine("HELLO")
	if fr := nextFrame(t, frames); fr.code != 200 {
		t.Fatalf("frame after unsubscribed SPEAK=%d body=%v want 200", fr.code, fr.body)
	}

	// Per-bit: only END enabled -> 702 emitted, no 701/700.
	f.sendLine("SET self NOTIFICATION end on")
	if fr := nextFrame(t, frames); fr.code != 220 {
		t.Fatalf("end-on reply=%d want 220", fr.code)
	}
	f.sendSpeak("end only")
	if fr := nextFrame(t, frames); fr.code != 230 {
		t.Fatalf("third SPEAK frame=%d want 230", fr.code)
	}
	if fr := nextFrame(t, frames); fr.code != 225 {
		t.Fatalf("third SPEAK reply=%d want 225", fr.code)
	}
	onlyEnd := nextFrame(t, frames)
	if onlyEnd.code != 702 {
		t.Fatalf("end-only next frame=%d body=%v want 702 (no 701/700)", onlyEnd.code, onlyEnd.body)
	}
	f.sendLine("QUIT")
	if fr := nextFrame(t, frames); fr.code != 231 {
		t.Fatalf("QUIT reply=%d want 231", fr.code)
	}
	waitClosed(t, done, time.Second)
}

// TestSession_NotificationSnapshotStress interleaves SET NOTIFICATION on/off
// with 20 pipelined SPEAKs on one triple. Every message admitted while the
// mask was on must emit exactly one 701, one 700 mark and one 702; every
// message admitted while it was off must emit no lifecycle events at all,
// even though commands and events overlap. Ordering (225 before events, 701
// before 700 before 702, one terminal) is checked frame by frame.
func TestSession_NotificationSnapshotStress(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.router.client.setMark("snap-stress")
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	const pairs = 10
	sendErr := make(chan error, 1)
	go func() {
		for i := 0; i < pairs; i++ {
			if _, err := io.WriteString(f.client, "SET self NOTIFICATION all on\r\n"); err != nil {
				sendErr <- err
				return
			}
			if _, err := io.WriteString(f.client, "SPEAK\r\non-"+strconv.Itoa(i)+"\r\n.\r\n"); err != nil {
				sendErr <- err
				return
			}
			// Pace just enough that the bounded queue never fills while
			// keeping several messages and events in flight.
			time.Sleep(5 * time.Millisecond)
			if _, err := io.WriteString(f.client, "SET self NOTIFICATION all off\r\n"); err != nil {
				sendErr <- err
				return
			}
			if _, err := io.WriteString(f.client, "SPEAK\r\noff-"+strconv.Itoa(i)+"\r\n.\r\n"); err != nil {
				sendErr <- err
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		sendErr <- nil
	}()

	type msgState struct {
		subscribed bool
		begin      bool
		marks      int
		terminal   int
	}
	states := make(map[string]*msgState)
	order := make([]string, 0, 2*pairs)
	ack220 := 0
	subTerminals := 0
	deadline := time.After(10 * time.Second)

	readOne := func() ssipFrame {
		t.Helper()
		select {
		case fr, ok := <-frames:
			if !ok {
				t.Fatal("frames channel closed")
			}
			return fr
		case <-deadline:
			t.Fatal("timeout waiting for frames")
			return ssipFrame{}
		}
	}
	for subTerminals < pairs || len(order) < 2*pairs {
		fr := readOne()
		switch fr.code {
		case 220:
			ack220++
		case 230:
			// 230 precedes the matching 225; no id on this frame.
		case 225:
			id, ok := frameID(fr)
			if !ok {
				t.Fatalf("225 without numeric id: %+v", fr)
			}
			if states[id] != nil {
				t.Fatalf("duplicate 225 for msg %s", id)
			}
			sub := len(order)%2 == 0 // on-SPEAKs are admitted first in each pair
			order = append(order, id)
			states[id] = &msgState{subscribed: sub}
		case 700, 701, 702, 703:
			id, ok := frameID(fr)
			if !ok {
				t.Fatalf("event %d without numeric id: %+v", fr.code, fr)
			}
			st := states[id]
			if st == nil {
				t.Fatalf("event %d for msg %s before 225", fr.code, id)
			}
			if !st.subscribed {
				t.Fatalf("event %d for unsubscribed msg %s (mask snapshot violated)", fr.code, id)
			}
			if st.terminal > 0 {
				t.Fatalf("event %d for msg %s after terminal", fr.code, id)
			}
			switch fr.code {
			case 701:
				if st.begin {
					t.Fatalf("duplicate 701 for msg %s", id)
				}
				st.begin = true
			case 700:
				if !st.begin {
					t.Fatalf("700 for msg %s before 701", id)
				}
				st.marks++
			case 702:
				if !st.begin {
					t.Fatalf("702 for msg %s before 701", id)
				}
				st.terminal = 702
				subTerminals++
			case 703:
				t.Fatalf("unexpected 703 for normal msg %s", id)
			}
		default:
			t.Fatalf("unexpected frame code=%d body=%v", fr.code, fr.body)
		}
	}
	if ack220 != 2*pairs {
		t.Fatalf("220 acks=%d want %d", ack220, 2*pairs)
	}
	for _, id := range order {
		st := states[id]
		if st.subscribed {
			if !st.begin || st.marks != 1 || st.terminal != 702 {
				t.Fatalf("subscribed msg %s state=%+v want begin+1 mark+702", id, st)
			}
		} else if st.begin || st.marks != 0 || st.terminal != 0 {
			t.Fatalf("unsubscribed msg %s emitted events: %+v", id, st)
		}
	}
	if err := <-sendErr; err != nil {
		t.Fatalf("sender: %v", err)
	}
	// QUIT must be the next reply: no late events for the unsubscribed
	// messages may appear before or after it.
	f.sendLine("QUIT")
	if fr := readOne(); fr.code != 231 {
		t.Fatalf("frame after stress=%d body=%v want 231", fr.code, fr.body)
	}
	select {
	case fr, ok := <-frames:
		if ok {
			t.Fatalf("unexpected late frame code=%d body=%v", fr.code, fr.body)
		}
	case <-time.After(100 * time.Millisecond):
	}
	waitClosed(t, done, time.Second)
}

// TestSession_NotificationFailureBypassesMask: terminal failure OnError is the
// C-6 safety exception — it emits even when the message's mask is 0.
func TestSession_NotificationFailureBypassesMask(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.router.err = errors.New("engine refused")
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendSpeak("will fail")
	if fr := nextFrame(t, frames); fr.code != 230 {
		t.Fatalf("frame=%d want 230", fr.code)
	}
	if fr := nextFrame(t, frames); fr.code != 225 {
		t.Fatalf("frame=%d want 225", fr.code)
	}
	if fr := nextFrame(t, frames); fr.code != 703 {
		t.Fatalf("terminal frame=%d body=%v want 703 (failure bypasses mask 0)", fr.code, fr.body)
	}
	f.sendLine("QUIT")
	if fr := nextFrame(t, frames); fr.code != 231 {
		t.Fatalf("QUIT reply=%d want 231", fr.code)
	}
	waitClosed(t, done, time.Second)
}

// TestSession_PythonHandshakeNotificationSequence simulates the stock Python
// speechd SSIPClient handshake (SET CLIENT_NAME -> HISTORY GET CLIENT_ID ->
// 6x SET NOTIFICATION on) and verifies the reply stream stays aligned through
// SPEAK 230/225/701/702.
func TestSession_PythonHandshakeNotificationSequence(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine(`SET self CLIENT_NAME "pytest"`)
	if fr := nextFrame(t, frames); fr.code != 208 {
		t.Fatalf("CLIENT_NAME reply=%d want 208", fr.code)
	}
	f.sendLine("HISTORY GET CLIENT_ID")
	cid := nextFrame(t, frames)
	if cid.code != 245 || len(cid.body) != 2 {
		t.Fatalf("HISTORY GET CLIENT_ID code=%d body=%v want 245 with 2 lines", cid.code, cid.body)
	}
	for _, ev := range []string{"begin", "end", "index_marks", "pause", "resume", "cancel"} {
		f.sendLine("SET self NOTIFICATION " + ev + " on")
		if fr := nextFrame(t, frames); fr.code != 220 {
			t.Fatalf("NOTIFICATION %s reply=%d body=%v want 220", ev, fr.code, fr.body)
		}
	}
	f.sendSpeak("hello python")
	if fr := nextFrame(t, frames); fr.code != 230 {
		t.Fatalf("SPEAK frame=%d want 230", fr.code)
	}
	if fr := nextFrame(t, frames); fr.code != 225 {
		t.Fatalf("SPEAK frame=%d want 225", fr.code)
	}
	if fr := nextFrame(t, frames); fr.code != 701 {
		t.Fatalf("event=%d want 701", fr.code)
	}
	if fr := nextFrame(t, frames); fr.code != 702 {
		t.Fatalf("event=%d want 702", fr.code)
	}
	f.sendLine("QUIT")
	if fr := nextFrame(t, frames); fr.code != 231 {
		t.Fatalf("QUIT reply=%d want 231", fr.code)
	}
	waitClosed(t, done, time.Second)
}

// TestSession_IndexMarkSanitizedAndCapped: CR/LF/controls are replaced with
// spaces and the mark is capped so a misbehaving engine cannot break SSIP line
// framing or inject a forged event line.
func TestSession_IndexMarkSanitizedAndCapped(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	evil := "\r\n700-1 inject\t" + strings.Repeat("x", 300)
	f.router.client.setMark(evil)
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())
	f.subscribeAll(t, frames)

	f.sendSpeak("mark")
	if fr := nextFrame(t, frames); fr.code != 230 {
		t.Fatalf("frame=%d want 230", fr.code)
	}
	if fr := nextFrame(t, frames); fr.code != 225 {
		t.Fatalf("frame=%d want 225", fr.code)
	}
	if fr := nextFrame(t, frames); fr.code != 701 {
		t.Fatalf("frame=%d want 701", fr.code)
	}
	markFrame := nextFrame(t, frames)
	if markFrame.code != 700 {
		t.Fatalf("frame=%d want 700", markFrame.code)
	}
	if len(markFrame.body) != 4 {
		t.Fatalf("700 body=%v want [msg client mark terminator]", markFrame.body)
	}
	mark := markFrame.body[2]
	if strings.ContainsAny(mark, "\r\n\t") {
		t.Fatalf("sanitized mark still contains control characters: %q", mark)
	}
	if !strings.HasPrefix(mark, "  700-1 inject ") {
		t.Fatalf("sanitized mark=%q want CR/LF/TAB replaced with spaces", mark)
	}
	if got := utf8.RuneCountInString(mark); got != maxIndexMarkRunes {
		t.Fatalf("mark rune length=%d want cap %d", got, maxIndexMarkRunes)
	}
	if fr := nextFrame(t, frames); fr.code != 702 {
		t.Fatalf("frame after 700=%d want 702", fr.code)
	}
	f.sendLine("QUIT")
	if fr := nextFrame(t, frames); fr.code != 231 {
		t.Fatalf("QUIT reply=%d want 231", fr.code)
	}
	waitClosed(t, done, time.Second)
}

// ---- G14: empty SPEAK, GET defaults, effective OUTPUT_MODULE ----

func TestSession_EmptySpeakDataBlockReturns227(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	if _, err := io.WriteString(f.client, "SPEAK\r\n.\r\n"); err != nil {
		t.Fatalf("write empty SPEAK: %v", err)
	}
	if fr := nextFrame(t, frames); fr.code != 230 {
		t.Fatalf("first frame=%d want 230", fr.code)
	}
	if fr := nextFrame(t, frames); fr.code != 227 {
		t.Fatalf("empty SPEAK reply=%d body=%v want 227", fr.code, fr.body)
	}
	// No 225 / no lifecycle events follow.
	f.sendLine("HELLO")
	if fr := nextFrame(t, frames); fr.code != 200 {
		t.Fatalf("frame after 227=%d body=%v want 200", fr.code, fr.body)
	}
	f.sendLine("QUIT")
	if fr := nextFrame(t, frames); fr.code != 231 {
		t.Fatalf("QUIT reply=%d want 231", fr.code)
	}
	waitClosed(t, done, time.Second)
}

func TestSession_GetDefaultsAndEffectiveOutputModule(t *testing.T) {
	// Defaults with no engine selected still report the first enabled engine
	// (never an empty continuation).
	d := defaultSettings()
	d.Engine = ""
	f := newSessionFixture(t, d)
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	checkGet := func(name, want string) {
		t.Helper()
		f.sendLine("GET " + name)
		fr := nextFrame(t, frames)
		if fr.code != 251 || len(fr.body) < 1 || fr.body[0] != want {
			t.Fatalf("GET %s code=%d body=%v want %q", name, fr.code, fr.body, want)
		}
	}
	checkGet("VOICE_TYPE", "NO_VOICE")
	checkGet("OUTPUT_MODULE", "fake")

	f.sendLine("SET self VOICE_TYPE female2")
	if fr := nextFrame(t, frames); fr.code != 209 {
		t.Fatalf("SET VOICE_TYPE reply=%d want 209", fr.code)
	}
	checkGet("VOICE_TYPE", "FEMALE2")
	// SET VOICE clears VoiceType.
	f.sendLine("SET self VOICE somebody")
	if fr := nextFrame(t, frames); fr.code != 209 {
		t.Fatalf("SET VOICE reply=%d want 209", fr.code)
	}
	checkGet("VOICE_TYPE", "NO_VOICE")

	f.sendLine(`SET self OUTPUT_MODULE ""`)
	if fr := nextFrame(t, frames); fr.code != 216 {
		t.Fatalf("SET empty OUTPUT_MODULE reply=%d want 216", fr.code)
	}
	checkGet("OUTPUT_MODULE", "fake")

	f.sendLine("QUIT")
	if fr := nextFrame(t, frames); fr.code != 231 {
		t.Fatalf("QUIT reply=%d want 231", fr.code)
	}
	waitClosed(t, done, time.Second)
}

// ---- G10: SET scope/validation and C-1 profile ----

func TestSession_SetValidationCanonical(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	cases := []struct {
		line string
		code int
	}{
		{"SET self VOICE_TYPE robot", 309},
		{"SET self CAP_LET_RECOGN loud", 514},
		{"SET self SPELLING maybe", 513},
		{"SET self SSML_MODE yes", 513},
		{"SET self DEBUG maybe", 513},
		{"SET self PAUSE_CONTEXT abc", 511},
		{"SET self RATE abc", 511},
		{"SET self PITCH 1.5", 511},
		{"SET self PUNCTUATION bogus", 514},
		{"SET self OUTPUT_MODULE bogus", 312},
		{"SET self PRIORITY garbage", 408},
		{"SET self CLIENT_NAME \"\"", 311},
		{"SET self LANGUAGE \xff", 501},
		{"SET self RATE", 510},
		{"SET", 510},
		{"SET self", 510},
		{"SET bogus RATE 1", 514},
		{"SET 0 RATE 1", 406},
		{"SET -1 RATE 1", 406},
		{"SET self NOPE banana", 500},
		{"SET all PRIORITY text", 301},
		{"SET all CLIENT_NAME x", 514},
		{"SET all NOTIFICATION all on", 514},
		{"SET all HISTORY on", 514},
	}
	for _, tc := range cases {
		f.sendLine(tc.line)
		fr := nextFrame(t, frames)
		if fr.code != tc.code {
			t.Fatalf("%q -> code=%d body=%v want %d", tc.line, fr.code, fr.body, tc.code)
		}
	}
	f.sendLine("QUIT")
	if fr := nextFrame(t, frames); fr.code != 231 {
		t.Fatalf("QUIT reply=%d want 231", fr.code)
	}
	waitClosed(t, done, time.Second)
}

func TestSession_SetLegacyProfileCodes(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.srv.SetReplyCodeProfile(config.ReplyCodeProfileLegacy)
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	cases := []struct {
		line string
		code int
	}{
		{"SET self NOPE banana", 410},
		{"SET self RATE abc", 428},
		{"SET self PITCH abc", 429},
		{"SET self VOLUME abc", 430},
		{"SET self PITCH_RANGE abc", 437},
		{"SET self PRIORITY garbage", 418},
		{"SET self PUNCTUATION bad", 424},
		{"SET self OUTPUT_MODULE nope", 422},
		{"SET self VOICE_TYPE robot", 427},
		{"SET self CAP_LET_RECOGN bad", 426},
		{"SET self SPELLING maybe", 425},
		{"SET self SSML_MODE maybe", 434},
		{"SET self DEBUG maybe", 436},
		{"SET self PAUSE_CONTEXT abc", 432},
		{"SET self NOTIFICATION bogus on", 435},
		{"SET self NOTIFICATION begin maybe", 410},
		{"SET all NOTIFICATION begin on", 410},
		{"GET NOPE", 410},
		{"FROBNICATE", 420},
		{"HISTORY GET LAST", 299},
		{"HISTORY", 413},
		{"CANCEL whatever", 410},
		{"SET", 411},
		{"SET self", 411},
		{"SET self RATE", 413},
		{"SET self NOTIFICATION begin", 413},
		{"SET 9999 RATE 1", 428},
	}
	for _, tc := range cases {
		f.sendLine(tc.line)
		fr := nextFrame(t, frames)
		if fr.code != tc.code {
			t.Fatalf("legacy %q -> code=%d body=%v want %d", tc.line, fr.code, fr.body, tc.code)
		}
	}
	f.sendLine("QUIT")
	if fr := nextFrame(t, frames); fr.code != 231 {
		t.Fatalf("QUIT reply=%d want 231", fr.code)
	}
	waitClosed(t, done, time.Second)
}

func getValue(t *testing.T, ws *wireSession, name string) string {
	t.Helper()
	ws.sendLine("GET " + name)
	fr := nextFrame(ws.t, ws.frames)
	if fr.code != 251 {
		t.Fatalf("GET %s code=%d body=%v want 251", name, fr.code, fr.body)
	}
	if len(fr.body) < 1 {
		t.Fatalf("GET %s empty body", name)
	}
	return fr.body[0]
}

func TestServer_SetScopeBroadcastAllAndUID(t *testing.T) {
	f := newSharedWireFixture(t)
	c1 := f.newSession()
	c2 := f.newSession()
	c3 := f.newSession()
	c1.subscribeAll()
	c2.subscribeAll()
	c3.subscribeAll()

	// all broadcast hits every live session, including the caller.
	c1.sendLine("SET all RATE 50")
	if fr := nextFrame(t, c1.frames); fr.code != 203 {
		t.Fatalf("SET all RATE reply=%d want 203", fr.code)
	}
	for _, ws := range []*wireSession{c1, c2, c3} {
		if got := getValue(t, ws, "RATE"); got != "50" {
			t.Fatalf("client %d RATE=%q want 50", ws.sess.id, got)
		}
	}

	// Numeric UID targets only that live session.
	c1.sendLine("SET 2 VOLUME -20")
	if fr := nextFrame(t, c1.frames); fr.code != 218 {
		t.Fatalf("SET 2 VOLUME reply=%d want 218", fr.code)
	}
	if got := getValue(t, c2, "VOLUME"); got != "-20" {
		t.Fatalf("c2 VOLUME=%q want -20", got)
	}
	if got := getValue(t, c1, "VOLUME"); got != "0" {
		t.Fatalf("c1 VOLUME=%q want 0 (UID scope must not touch caller)", got)
	}

	// Broadcast enum/string params and canonical language storage.
	c1.sendLine("SET all VOICE_TYPE female2")
	if fr := nextFrame(t, c1.frames); fr.code != 209 {
		t.Fatalf("SET all VOICE_TYPE reply=%d want 209", fr.code)
	}
	c1.sendLine("SET all LANGUAGE ru_ru")
	if fr := nextFrame(t, c1.frames); fr.code != 201 {
		t.Fatalf("SET all LANGUAGE reply=%d want 201", fr.code)
	}
	c1.sendLine("SET all PUNCTUATION most")
	if fr := nextFrame(t, c1.frames); fr.code != 205 {
		t.Fatalf("SET all PUNCTUATION reply=%d want 205", fr.code)
	}
	for _, ws := range []*wireSession{c1, c2, c3} {
		if got := getValue(t, ws, "VOICE_TYPE"); got != "FEMALE2" {
			t.Fatalf("client %d VOICE_TYPE=%q want FEMALE2", ws.sess.id, got)
		}
		if got := getValue(t, ws, "LANGUAGE"); got != "ru-RU" {
			t.Fatalf("client %d LANGUAGE=%q want ru-RU", ws.sess.id, got)
		}
		if got := getValue(t, ws, "PUNCTUATION"); got != "most" {
			t.Fatalf("client %d PUNCTUATION=%q want most", ws.sess.id, got)
		}
	}

	// A session created after SET all starts from defaults.
	c4 := f.newSession()
	c4.subscribeAll()
	if got := getValue(t, c4, "RATE"); got != "0" {
		t.Fatalf("new session RATE=%q want default 0", got)
	}
	if got := getValue(t, c4, "LANGUAGE"); got != "en" {
		t.Fatalf("new session LANGUAGE=%q want default en", got)
	}

	// Unknown UID maps to the parameter's COULDNT_SET code.
	unknown := []struct {
		line string
		code int
	}{
		{"SET 9999 RATE 1", 303},
		{"SET 9999 PITCH 1", 304},
		{"SET 9999 VOLUME 1", 314},
		{"SET 9999 PITCH_RANGE 1", 340},
		{"SET 9999 LANGUAGE ru", 302},
		{"SET 9999 VOICE v", 309},
		{"SET 9999 VOICE_TYPE male1", 309},
		{"SET 9999 PUNCTUATION none", 305},
		{"SET 9999 SPELLING on", 308},
		{"SET 9999 CAP_LET_RECOGN none", 306},
		{"SET 9999 SSML_MODE on", 315},
		{"SET 9999 OUTPUT_MODULE fake", 312},
		{"SET 9999 PAUSE_CONTEXT 1", 313},
		{"SET 9999 DEBUG on", 317},
		{"SET 9999 PRIORITY text", 301},
		{"SET 9999 CLIENT_NAME x", 514},
		{"SET 9999 NOTIFICATION all on", 514},
	}
	for _, tc := range unknown {
		c1.sendLine(tc.line)
		fr := nextFrame(t, c1.frames)
		if fr.code != tc.code {
			t.Fatalf("%q -> code=%d body=%v want %d", tc.line, fr.code, fr.body, tc.code)
		}
	}
	// Self-only params reject all/uid scopes from the caller too.
	c1.sendLine("SET 2 PRIORITY text")
	if fr := nextFrame(t, c1.frames); fr.code != 301 {
		t.Fatalf("SET 2 PRIORITY reply=%d want 301", fr.code)
	}
	c1.sendLine("SET 2 NOTIFICATION all on")
	if fr := nextFrame(t, c1.frames); fr.code != 514 {
		t.Fatalf("SET 2 NOTIFICATION reply=%d want 514", fr.code)
	}

	c1.quit()
	c2.quit()
	c3.quit()
	c4.quit()
}

// ---- G11: language normalization and matching ----

func TestSession_LanguageTagCanonicalRoundTrip(t *testing.T) {
	cases := []struct{ in, want string }{
		{"en-us", "en-US"},
		{"en_US", "en-US"},
		{"ru_RU", "ru-RU"},
		{"zh-hans-cn", "zh-Hans-CN"},
		{"FR", "fr"},
	}
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())
	for _, tc := range cases {
		f.sendLine("SET self LANGUAGE " + tc.in)
		if fr := nextFrame(t, frames); fr.code != 201 {
			t.Fatalf("SET LANGUAGE %q reply=%d want 201", tc.in, fr.code)
		}
		f.sendLine("GET LANGUAGE")
		fr := nextFrame(t, frames)
		if fr.code != 251 || len(fr.body) < 1 || fr.body[0] != tc.want {
			t.Fatalf("GET LANGUAGE after %q = code %d body %v, want %q", tc.in, fr.code, fr.body, tc.want)
		}
	}
	f.sendLine("QUIT")
	if fr := nextFrame(t, frames); fr.code != 231 {
		t.Fatalf("QUIT reply=%d want 231", fr.code)
	}
	waitClosed(t, done, time.Second)
}

func TestSession_LanguagePrimaryTagMatchesCatalog(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.installEspeakNgShapedCatalog()
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	// Catalog only has "ru" / "en-us" / "en-gb"; "ru-RU" must match "ru"
	// (not get rewritten to DefaultLanguage "ru" via the unknown-tag path).
	f.sendLine("SET self LANGUAGE ru-RU")
	if fr := nextFrame(t, frames); fr.code != 201 {
		t.Fatalf("SET LANGUAGE reply=%d want 201", fr.code)
	}
	f.sendSpeak("привет")
	if fr := nextFrame(t, frames); fr.code != 230 {
		t.Fatalf("SPEAK frame=%d want 230", fr.code)
	}
	if fr := nextFrame(t, frames); fr.code != 225 {
		t.Fatalf("SPEAK reply=%d want 225", fr.code)
	}
	req := f.waitSynthSeen(t, 1, 2*time.Second)
	if got := req.GetVoice(); got != "Russian" {
		t.Errorf("SynthRequest.Voice=%q want Russian", got)
	}
	if got := req.GetLanguage(); got != "ru" {
		t.Errorf("SynthRequest.Language=%q want ru (matched catalog ru)", got)
	}
	f.sendLine("QUIT")
	if fr := nextFrame(t, frames); fr.code != 231 {
		t.Fatalf("QUIT reply=%d want 231", fr.code)
	}
	waitClosed(t, done, time.Second)
}

func TestEngineCatalogLanguageMatching(t *testing.T) {
	cat := EngineCatalogSnapshot{
		Languages: []*enginev1.Language{
			{Code: "en-us", Name: "English (US)"},
			{Code: "ru", Name: "Russian"},
		},
		Voices: []*enginev1.Voice{
			{Name: "amy", Language: "en-us", Variant: "low"},
			{Name: "denis", Language: "ru-RU"},
		},
	}
	if !cat.hasLanguage("en_US") {
		t.Error("hasLanguage(en_US) = false, want true")
	}
	if !cat.hasLanguage("ru-RU") {
		t.Error("hasLanguage(ru-RU) = false, want true (primary fallback)")
	}
	if cat.hasLanguage("en-GB") {
		t.Error("hasLanguage(en-GB) = true, want false (region mismatch)")
	}
	if !cat.hasVoice("amy", "en-US") {
		t.Error("hasVoice(amy, en-US) = false, want true")
	}
	if cat.hasVoice("amy", "ru") {
		t.Error("hasVoice(amy, ru) = true, want false")
	}
	if got := cat.defaultVoiceForLanguage("ru-RU"); got != "denis" {
		t.Errorf("defaultVoiceForLanguage(ru-RU) = %q, want denis", got)
	}
	if got := cat.defaultVoiceForLanguage("EN-us"); got != "amy" {
		t.Errorf("defaultVoiceForLanguage(EN-us) = %q, want amy", got)
	}
	voices := cat.voicesForLanguage("EN")
	if len(voices) != 1 || voices[0].GetName() != "amy" {
		t.Errorf("voicesForLanguage(EN) = %v, want [amy]", voices)
	}
	if got := cat.voiceLanguage("amy"); got != "en-US" {
		t.Errorf("voiceLanguage(amy) = %q, want canonical en-US", got)
	}
}

// ---- G12: LIST SYNTHESIS_VOICES filter, LIST LANGUAGES, X-LANGUAGES/VOICES ----

func installConformanceCatalog(f *sessionFixture) {
	f.dir.names = []string{"fake", "lazy"}
	f.dir.cats["lazy"] = EngineCatalogSnapshot{}
	f.dir.cats["fake"] = EngineCatalogSnapshot{
		Languages: []*enginev1.Language{
			{Code: "en-us", Name: "English (US)"},
			{Code: "ru", Name: "Russian"},
			{Code: "en-GB", Name: "English (GB)"},
		},
		Voices: []*enginev1.Voice{
			{Name: "amy", Language: "en-us", Variant: "low", Gender: "female"},
			{Name: "amy-hi", Language: "en-us", Variant: "high", Gender: "female"},
			{Name: "denis", Language: "ru", Variant: "", Gender: "male"},
			{Name: "", Language: "en-us", Variant: "low", Gender: "male"},
			{Name: "george", Language: "en-GB", Variant: "low", Gender: "male"},
		},
	}
}

func expectContinuations(t *testing.T, fr ssipFrame, code int, wantTerm string, wantLines []string) {
	t.Helper()
	if fr.code != code {
		t.Fatalf("frame code=%d want %d (body=%v)", fr.code, code, fr.body)
	}
	if len(fr.body) != len(wantLines)+1 {
		t.Fatalf("frame body=%v want %d continuation lines + terminator %q", fr.body, len(wantLines), wantTerm)
	}
	for i, want := range wantLines {
		if fr.body[i] != want {
			t.Errorf("line %d = %q want %q", i, fr.body[i], want)
		}
	}
	if fr.body[len(wantLines)] != wantTerm {
		t.Errorf("terminator = %q want %q", fr.body[len(wantLines)], wantTerm)
	}
}

func TestSession_ListSynthesisVoicesFilterAndCanonical(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	installConformanceCatalog(f)
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	cases := []struct {
		line      string
		wantLines []string
	}{
		{
			"LIST SYNTHESIS_VOICES",
			[]string{
				"amy\ten-US\tlow",
				"amy-hi\ten-US\thigh",
				"denis\tru\tnone",
				"george\ten-GB\tlow",
			},
		},
		{
			"LIST SYNTHESIS_VOICES en-US",
			[]string{
				"amy\ten-US\tlow",
				"amy-hi\ten-US\thigh",
			},
		},
		{
			"LIST SYNTHESIS_VOICES en", // primary-tag fallback matches en-US + en-GB
			[]string{
				"amy\ten-US\tlow",
				"amy-hi\ten-US\thigh",
				"george\ten-GB\tlow",
			},
		},
		{
			"LIST SYNTHESIS_VOICES en-US LOW",
			[]string{"amy\ten-US\tlow"},
		},
		{
			"LIST SYNTHESIS_VOICES en-US high",
			[]string{"amy-hi\ten-US\thigh"},
		},
		{
			"LIST SYNTHESIS_VOICES ru none",
			[]string{"denis\tru\tnone"},
		},
		{
			"LIST SYNTHESIS_VOICES en-US none", // no empty-variant en-US voice
			nil,
		},
		{
			"LIST SYNTHESIS_VOICES xx-XX", // unknown language -> empty list, 249
			nil,
		},
	}
	for _, tc := range cases {
		f.sendLine(tc.line)
		fr := nextFrame(t, frames)
		expectContinuations(t, fr, 249, "OK VOICE LIST SENT", tc.wantLines)
	}
	// LIST LANGUAGES terminates with the 247 code, not 249.
	f.sendLine("LIST LANGUAGES")
	expectContinuations(t, nextFrame(t, frames), 247, "OK LANGUAGE LIST SENT", []string{
		"en-US English (US)",
		"ru Russian",
		"en-GB English (GB)",
	})
	// Too many filter args is a parameter error.
	f.sendLine("LIST SYNTHESIS_VOICES en-US low extra")
	if fr := nextFrame(t, frames); fr.code != 514 {
		t.Fatalf("extra LIST SYNTHESIS_VOICES arg code=%d want 514", fr.code)
	}

	f.sendLine("QUIT")
	if fr := nextFrame(t, frames); fr.code != 231 {
		t.Fatalf("QUIT reply=%d want 231", fr.code)
	}
	waitClosed(t, done, time.Second)
}

func TestSession_XLanguagesDefaultsAndErrors(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	installConformanceCatalog(f)
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	// No argument -> current engine ("fake"), canonical codes + names.
	f.sendLine("X-LANGUAGES")
	fr := nextFrame(t, frames)
	expectContinuations(t, fr, 283, "OK LANGUAGE LIST SENT", []string{
		"en-US English (US)",
		"ru Russian",
		"en-GB English (GB)",
	})

	// Explicit engine.
	f.sendLine("X-LANGUAGES fake")
	fr = nextFrame(t, frames)
	expectContinuations(t, fr, 283, "OK LANGUAGE LIST SENT", []string{
		"en-US English (US)",
		"ru Russian",
		"en-GB English (GB)",
	})

	// Lazy engine (catalog present but empty) -> 283 with zero lines.
	f.sendLine("X-LANGUAGES lazy")
	fr = nextFrame(t, frames)
	expectContinuations(t, fr, 283, "OK LANGUAGE LIST SENT", nil)

	// Unknown engine -> 514 with known-engines hint.
	f.sendLine("X-LANGUAGES nosuch")
	fr = nextFrame(t, frames)
	if fr.code != 514 || !strings.Contains(strings.Join(fr.body, " "), "fake") {
		t.Fatalf("X-LANGUAGES unknown code=%d body=%v want 514 with hint", fr.code, fr.body)
	}
	// Excluded engine behaves as unknown.
	f.dir.excluded["fake"] = true
	f.sendLine("X-LANGUAGES fake")
	if fr := nextFrame(t, frames); fr.code != 514 {
		t.Fatalf("X-LANGUAGES excluded code=%d want 514", fr.code)
	}
	delete(f.dir.excluded, "fake")
	// Extra argument.
	f.sendLine("X-LANGUAGES fake extra")
	if fr := nextFrame(t, frames); fr.code != 514 {
		t.Fatalf("X-LANGUAGES extra arg code=%d want 514", fr.code)
	}
	f.sendLine("QUIT")
	if fr := nextFrame(t, frames); fr.code != 231 {
		t.Fatalf("QUIT reply=%d want 231", fr.code)
	}
	waitClosed(t, done, time.Second)
}

func TestSession_XVoicesDefaultsAndFilters(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	installConformanceCatalog(f)
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	allLines := []string{
		"amy female lazy",
		"amy-hi female lazy",
		"denis male lazy",
		"george male lazy",
	}
	cases := []struct {
		line      string
		code      int
		wantLines []string
	}{
		{"X-VOICES", 284, allLines},
		{"X-VOICES fake", 284, allLines},
		{"X-VOICES fake en-US", 284, []string{"amy female lazy", "amy-hi female lazy"}},
		{"X-VOICES fake en_us", 284, []string{"amy female lazy", "amy-hi female lazy"}},
		{"X-VOICES en-US", 284, []string{"amy female lazy", "amy-hi female lazy"}},
		{"X-VOICES en_us", 284, []string{"amy female lazy", "amy-hi female lazy"}},
		{"X-VOICES fake ru-RU", 284, []string{"denis male lazy"}},
		{"X-VOICES fake en", 284, []string{"amy female lazy", "amy-hi female lazy", "george male lazy"}},
		{"X-VOICES lazy", 284, nil},
	}
	for _, tc := range cases {
		f.sendLine(tc.line)
		fr := nextFrame(t, frames)
		expectContinuations(t, fr, tc.code, "OK VOICE LIST SENT", tc.wantLines)
	}

	// Unknown language keeps explicit 514 error with available-languages hint.
	f.sendLine("X-VOICES fake xx-XX")
	fr := nextFrame(t, frames)
	if fr.code != 514 {
		t.Fatalf("X-VOICES unknown lang code=%d want 514", fr.code)
	}
	hint := strings.Join(fr.body, " ")
	if !strings.Contains(hint, "en-US") || !strings.Contains(hint, "ru") {
		t.Fatalf("X-VOICES unknown lang body=%v want available languages hint", fr.body)
	}
	// Unknown engine.
	f.sendLine("X-VOICES nosuch")
	if fr := nextFrame(t, frames); fr.code != 514 {
		t.Fatalf("X-VOICES unknown engine code=%d want 514", fr.code)
	}
	// Too many args.
	f.sendLine("X-VOICES fake en-US extra")
	if fr := nextFrame(t, frames); fr.code != 514 {
		t.Fatalf("X-VOICES extra arg code=%d want 514", fr.code)
	}
	f.sendLine("QUIT")
	if fr := nextFrame(t, frames); fr.code != 231 {
		t.Fatalf("QUIT reply=%d want 231", fr.code)
	}
	waitClosed(t, done, time.Second)
}

// compile-time check that types package symbols used by conformance tests exist.
var _ = types.NotifyAll
