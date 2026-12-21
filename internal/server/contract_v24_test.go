package server

import (
	"io"
	"strings"
	"testing"
	"time"

	"voicego/internal/config"
	enginev1 "voicego/pkg/api/engine/v1"
)

// TestContractV24_GetPunctuationPluginDefault covers ADR-0014 §2.5 on the
// server path: before an explicit SET, GET PUNCTUATION reports the effective
// engine's plugin default; GET does not arm punctSet so SPEAK still forwards
// an empty string; an explicit SET (including "none") always wins and is
// forwarded.
func TestContractV24_GetPunctuationPluginDefault(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	cat := f.dir.cats["fake"]
	cat.DefaultPunctuation = "some"
	f.dir.cats["fake"] = cat

	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine("GET PUNCTUATION")
	fr := expectCode(t, frames, time.Second, 251)
	if len(fr.body) == 0 || fr.body[0] != "some" {
		t.Fatalf("GET PUNCTUATION = %v, want plugin default [some]", fr.body)
	}

	// GET must never set punctSet: SPEAK keeps forwarding "" so the plugin's
	// configured TOML default is applied once by the plugin itself.
	f.sendSpeak("first")
	expectCode(t, frames, time.Second, 230)
	expectCode(t, frames, time.Second, 225)
	req := f.waitSynthSeen(t, 1, 2*time.Second)
	if got := req.GetPunctuation(); got != "" {
		t.Fatalf("SPEAK after GET forwarded punctuation %q, want empty", got)
	}

	// Explicit SET none overrides the plugin default and wins over "some".
	f.sendLine("SET self PUNCTUATION none")
	expectCode(t, frames, time.Second, 205)
	f.sendLine("GET PUNCTUATION")
	fr = expectCode(t, frames, time.Second, 251)
	if len(fr.body) == 0 || fr.body[0] != "none" {
		t.Fatalf("GET PUNCTUATION after explicit none = %v, want [none]", fr.body)
	}
	f.sendSpeak("second")
	expectCode(t, frames, time.Second, 230)
	expectCode(t, frames, time.Second, 225)
	req = f.waitSynthSeen(t, 2, 2*time.Second)
	if got := req.GetPunctuation(); got != "none" {
		t.Fatalf("SPEAK after explicit none forwarded punctuation %q, want %q", got, "none")
	}

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestContractV24_GetPunctuationEngineSwitch covers plugin default lookup
// across SET OUTPUT_MODULE, including explicit-none precedence, lazy/empty
// fallback and invalid-token fallback (ADR-0014 §2.5).
func TestContractV24_GetPunctuationEngineSwitch(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.dir.names = []string{"fake", "all-engine", "lazy", "bad-engine"}

	fakeCat := f.dir.cats["fake"]
	fakeCat.DefaultPunctuation = "some"
	f.dir.cats["fake"] = fakeCat

	allCat := fakeCat
	allCat.DefaultPunctuation = "all"
	f.dir.cats["all-engine"] = allCat

	// Never-spawned lazy engine: zero snapshot (empty default).
	f.dir.cats["lazy"] = EngineCatalogSnapshot{}

	badCat := fakeCat
	badCat.DefaultPunctuation = "loud"
	f.dir.cats["bad-engine"] = badCat

	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	getPunctuation := func() string {
		t.Helper()
		f.sendLine("GET PUNCTUATION")
		fr := expectCode(t, frames, time.Second, 251)
		if len(fr.body) == 0 {
			t.Fatalf("GET PUNCTUATION returned empty frame body")
		}
		return fr.body[0]
	}

	if got := getPunctuation(); got != "some" {
		t.Fatalf("default engine GET PUNCTUATION = %q, want some", got)
	}
	f.sendLine("SET self OUTPUT_MODULE all-engine")
	expectCode(t, frames, time.Second, 216)
	if got := getPunctuation(); got != "all" {
		t.Fatalf("GET PUNCTUATION after switch to all-engine = %q, want all", got)
	}
	f.sendLine("SET self OUTPUT_MODULE lazy")
	expectCode(t, frames, time.Second, 216)
	if got := getPunctuation(); got != "none" {
		t.Fatalf("GET PUNCTUATION on lazy uncached engine = %q, want none", got)
	}
	f.sendLine("SET self OUTPUT_MODULE bad-engine")
	expectCode(t, frames, time.Second, 216)
	if got := getPunctuation(); got != "none" {
		t.Fatalf("GET PUNCTUATION with invalid plugin token = %q, want none", got)
	}
	f.sendLine(`SET self OUTPUT_MODULE ""`)
	expectCode(t, frames, time.Second, 216)
	if got := getPunctuation(); got != "some" {
		t.Fatalf("GET PUNCTUATION after clearing engine pin = %q, want default some", got)
	}

	// An explicit SET (including none) follows the session across engine
	// switches and keeps winning over every plugin default.
	f.sendLine("SET self PUNCTUATION none")
	expectCode(t, frames, time.Second, 205)
	f.sendLine("SET self OUTPUT_MODULE all-engine")
	expectCode(t, frames, time.Second, 216)
	if got := getPunctuation(); got != "none" {
		t.Fatalf("GET PUNCTUATION after switch with explicit none = %q, want none", got)
	}
	f.sendLine("SET self OUTPUT_MODULE fake")
	expectCode(t, frames, time.Second, 216)
	if got := getPunctuation(); got != "none" {
		t.Fatalf("GET PUNCTUATION after switch back with explicit none = %q, want none", got)
	}

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestContractV24_SpeakInvalidUTF8Canonical covers ADR-0014 §2.6 in text mode
// with the default canonical reply profile: the error is synchronous 501, no
// message ID/225/events/enqueue occur, the session stays synchronized and a
// later valid SPEAK receives the first message ID.
func TestContractV24_SpeakInvalidUTF8Canonical(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())
	f.subscribeAll(t, frames)

	if _, err := io.WriteString(f.client, "SPEAK\r\nbad\xffutf8\r\n.\r\n"); err != nil {
		t.Fatalf("write invalid SPEAK: %v", err)
	}
	if fr := nextFrame(t, frames); fr.code != 230 {
		t.Fatalf("first frame after invalid SPEAK = %d body=%v, want 230", fr.code, fr.body)
	}
	fr := nextFrame(t, frames)
	if fr.code != 501 || len(fr.body) == 0 || fr.body[0] != "ERR INVALID ENCODING" {
		t.Fatalf("invalid UTF-8 reply = %d body=%v, want 501 ERR INVALID ENCODING", fr.code, fr.body)
	}

	// No 225 or 7xx event may follow the error; HELLO must be answered
	// synchronously and the session must still be in sync.
	f.sendLine("HELLO")
	if fr := nextFrame(t, frames); fr.code != 200 {
		t.Fatalf("frame after invalid UTF-8 reply = %d body=%v, want 200 HELLO", fr.code, fr.body)
	}
	if got := f.router.client.synthCount(); got != 0 {
		t.Fatalf("invalid UTF-8 was enqueued: synthCount=%d, want 0", got)
	}

	f.sendSpeak("ok")
	expectCode(t, frames, time.Second, 230)
	queued := expectCode(t, frames, time.Second, 225)
	if len(queued.body) == 0 || queued.body[0] != "1" {
		t.Fatalf("first valid SPEAK message id = %v, want 1 (invalid SPEAK must not allocate an id)", queued.body)
	}
	req := f.waitSynthSeen(t, 1, 2*time.Second)
	if req.GetText() != "ok" {
		t.Fatalf("valid SPEAK text = %q, want ok", req.GetText())
	}
	expectCode(t, frames, time.Second, 701)
	expectCode(t, frames, time.Second, 702)

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestContractV24_SpeakInvalidUTF8Legacy covers the legacy reply-code profile:
// synchronous SPEAK invalid UTF-8 replies 412 ERR INVALID ENCODING with the
// same no-side-effect and session-survival guarantees as canonical 501.
func TestContractV24_SpeakInvalidUTF8Legacy(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.srv.SetReplyCodeProfile(config.ReplyCodeProfileLegacy)
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())
	f.subscribeAll(t, frames)

	if _, err := io.WriteString(f.client, "SPEAK\r\nbad\xffutf8\r\n.\r\n"); err != nil {
		t.Fatalf("write invalid SPEAK: %v", err)
	}
	if fr := nextFrame(t, frames); fr.code != 230 {
		t.Fatalf("first frame after invalid SPEAK = %d body=%v, want 230", fr.code, fr.body)
	}
	fr := nextFrame(t, frames)
	if fr.code != 412 || len(fr.body) == 0 || fr.body[0] != "ERR INVALID ENCODING" {
		t.Fatalf("legacy invalid UTF-8 reply = %d body=%v, want 412 ERR INVALID ENCODING", fr.code, fr.body)
	}

	f.sendLine("HELLO")
	if fr := nextFrame(t, frames); fr.code != 200 {
		t.Fatalf("frame after legacy invalid UTF-8 reply = %d body=%v, want 200 HELLO", fr.code, fr.body)
	}
	if got := f.router.client.synthCount(); got != 0 {
		t.Fatalf("legacy invalid UTF-8 was enqueued: synthCount=%d, want 0", got)
	}

	f.sendSpeak("ok")
	expectCode(t, frames, time.Second, 230)
	queued := expectCode(t, frames, time.Second, 225)
	if len(queued.body) == 0 || queued.body[0] != "1" {
		t.Fatalf("legacy first valid SPEAK message id = %v, want 1", queued.body)
	}
	f.waitSynthSeen(t, 1, 2*time.Second)
	expectCode(t, frames, time.Second, 701)
	expectCode(t, frames, time.Second, 702)

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestContractV24_SpeakInvalidUTF8Binary covers binary SSIP framing: a
// valid-length data frame containing invalid UTF-8 receives synchronous 501,
// leaves the parser aligned, allocates no message ID and enqueues nothing.
func TestContractV24_SpeakInvalidUTF8Binary(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	if _, err := f.client.Write([]byte{0xAA, 'V', 'G', 0x01}); err != nil {
		t.Fatalf("write binary magic: %v", err)
	}

	writeFrame(t, f.client, "SET self NOTIFICATION all on")
	if got := readFrame(t, f.client); !strings.HasPrefix(got, "220") {
		t.Fatalf("SET NOTIFICATION binary reply = %q, want 220", got)
	}

	writeFrame(t, f.client, "SPEAK 4")
	writeFrame(t, f.client, string([]byte{0xff, 'b', 'a', 'd'}))
	if got := readFrame(t, f.client); !strings.HasPrefix(got, "230") {
		t.Fatalf("invalid binary SPEAK first reply = %q, want 230", got)
	}
	if got := readFrame(t, f.client); got != "501 ERR INVALID ENCODING\r\n" {
		t.Fatalf("invalid binary SPEAK reply = %q, want 501 ERR INVALID ENCODING", got)
	}

	// No 225/7xx event for the rejected block; framer remains synchronized.
	writeFrame(t, f.client, "HELLO")
	if got := readFrame(t, f.client); !strings.HasPrefix(got, "200") {
		t.Fatalf("binary HELLO after invalid SPEAK = %q, want 200", got)
	}
	if got := f.router.client.synthCount(); got != 0 {
		t.Fatalf("invalid binary UTF-8 was enqueued: synthCount=%d, want 0", got)
	}

	writeFrame(t, f.client, "SPEAK 2")
	writeFrame(t, f.client, "ok")
	if got := readFrame(t, f.client); !strings.HasPrefix(got, "230") {
		t.Fatalf("binary valid SPEAK first reply = %q, want 230", got)
	}
	queued := readFrame(t, f.client)
	if !strings.HasPrefix(queued, "225-1\r\n") {
		t.Fatalf("binary first valid SPEAK id frame = %q, want 225-1", queued)
	}
	f.waitSynthSeen(t, 1, 2*time.Second)

	// Read every frame for the valid SPEAK (701 BEGIN, 702 END) before QUIT.
	// Quitting while the dispatcher is still emitting events leaves them
	// queued for the writer after the client stops reading, which blocks the
	// writer on the unbuffered net.Pipe during cleanup.
	sawBegin, sawEnd := false, false
	for !sawBegin || !sawEnd {
		switch fr := readFrame(t, f.client); {
		case strings.HasPrefix(fr, "701"):
			sawBegin = true
		case strings.HasPrefix(fr, "702"):
			sawEnd = true
		default:
			t.Fatalf("unexpected binary frame after valid SPEAK: %q", fr)
		}
	}

	writeFrame(t, f.client, "QUIT")
	if got := readFrame(t, f.client); !strings.HasPrefix(got, "231") {
		t.Fatalf("binary QUIT reply = %q, want 231", got)
	}
	waitClosed(t, done, time.Second)
}

// TestContractV24_SpeakInvalidUTF8BinaryLegacy covers the legacy reply-code
// profile in binary framing: invalid UTF-8 data still replies 412 ERR INVALID
// ENCODING without desynchronising the frame parser or enqueuing anything.
func TestContractV24_SpeakInvalidUTF8BinaryLegacy(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.srv.SetReplyCodeProfile(config.ReplyCodeProfileLegacy)
	done := f.startSessionLoop()
	if _, err := f.client.Write([]byte{0xAA, 'V', 'G', 0x01}); err != nil {
		t.Fatalf("write binary magic: %v", err)
	}

	writeFrame(t, f.client, "SPEAK 4")
	writeFrame(t, f.client, string([]byte{0xff, 'b', 'a', 'd'}))
	if got := readFrame(t, f.client); !strings.HasPrefix(got, "230") {
		t.Fatalf("invalid binary legacy SPEAK first reply = %q, want 230", got)
	}
	if got := readFrame(t, f.client); got != "412 ERR INVALID ENCODING\r\n" {
		t.Fatalf("invalid binary legacy SPEAK reply = %q, want 412 ERR INVALID ENCODING", got)
	}

	writeFrame(t, f.client, "HELLO")
	if got := readFrame(t, f.client); !strings.HasPrefix(got, "200") {
		t.Fatalf("binary legacy HELLO after invalid SPEAK = %q, want 200", got)
	}
	if got := f.router.client.synthCount(); got != 0 {
		t.Fatalf("invalid binary legacy UTF-8 was enqueued: synthCount=%d, want 0", got)
	}

	writeFrame(t, f.client, "QUIT")
	if got := readFrame(t, f.client); !strings.HasPrefix(got, "231") {
		t.Fatalf("binary legacy QUIT reply = %q, want 231", got)
	}
	waitClosed(t, done, time.Second)
}

// TestContractV24_GetPunctuationOldMinor verifies the MINOR 3 gate on the
// server side: a snapshot from a protocol-minor < 3 plugin (or any snapshot
// carrying a stale token below MINOR 3) falls back to "none" for GET
// PUNCTUATION, GET still leaves punctSet unset, and an explicit SET still
// wins and is forwarded to the engine.
func TestContractV24_GetPunctuationOldMinor(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	old := f.dir.cats["fake"]
	old.ProtocolMinor = 2
	old.DefaultPunctuation = "some"
	f.dir.cats["fake"] = old

	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine("GET PUNCTUATION")
	fr := expectCode(t, frames, time.Second, 251)
	if len(fr.body) == 0 || fr.body[0] != "none" {
		t.Fatalf("old-minor GET PUNCTUATION = %v, want [none]", fr.body)
	}
	f.sendSpeak("first")
	expectCode(t, frames, time.Second, 230)
	expectCode(t, frames, time.Second, 225)
	req := f.waitSynthSeen(t, 1, 2*time.Second)
	if got := req.GetPunctuation(); got != "" {
		t.Fatalf("SPEAK after old-minor GET forwarded punctuation %q, want empty", got)
	}

	f.sendLine("SET self PUNCTUATION all")
	expectCode(t, frames, time.Second, 205)
	f.sendLine("GET PUNCTUATION")
	fr = expectCode(t, frames, time.Second, 251)
	if len(fr.body) == 0 || fr.body[0] != "all" {
		t.Fatalf("GET PUNCTUATION after explicit all = %v, want [all]", fr.body)
	}
	f.sendSpeak("second")
	expectCode(t, frames, time.Second, 230)
	expectCode(t, frames, time.Second, 225)
	req = f.waitSynthSeen(t, 2, 2*time.Second)
	if got := req.GetPunctuation(); got != "all" {
		t.Fatalf("SPEAK after explicit all forwarded punctuation %q, want all", got)
	}

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestContractV24_SpeakInvalidUTF8CapabilityPrecedence proves validation runs
// before any capability-dependent transformation/enqueue: with an all-false
// engine catalog and SSML_MODE on, invalid UTF-8 is still rejected
// synchronously with no id/225/enqueue, while a subsequent valid SSML SPEAK
// survives and is degraded to plain text according to supports_ssml=false.
func TestContractV24_SpeakInvalidUTF8CapabilityPrecedence(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.router.setCatalogInfo(&enginev1.EngineInfo{
		Name:            "fake",
		ProtocolVersion: enginev1.ProtocolVersion,
		ProtocolMinor:   1,
		DefaultFormat:   enginev1.PCMFormat_PCM_S16LE,
		Caps:            &enginev1.Capabilities{},
	})
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())
	f.subscribeAll(t, frames)

	f.sendLine("SET self SSML_MODE on")
	expectCode(t, frames, time.Second, 219)

	if _, err := io.WriteString(f.client, "SPEAK\r\n<speak>bad\xff</speak>\r\n.\r\n"); err != nil {
		t.Fatalf("write invalid SSML SPEAK: %v", err)
	}
	if fr := nextFrame(t, frames); fr.code != 230 {
		t.Fatalf("first frame after invalid SSML SPEAK = %d body=%v, want 230", fr.code, fr.body)
	}
	fr := nextFrame(t, frames)
	if fr.code != 501 || len(fr.body) == 0 || fr.body[0] != "ERR INVALID ENCODING" {
		t.Fatalf("invalid SSML UTF-8 reply = %d body=%v, want 501 ERR INVALID ENCODING", fr.code, fr.body)
	}
	f.sendLine("HELLO")
	if fr := nextFrame(t, frames); fr.code != 200 {
		t.Fatalf("frame after invalid SSML reply = %d body=%v, want 200 HELLO", fr.code, fr.body)
	}
	if got := f.router.client.synthCount(); got != 0 {
		t.Fatalf("invalid SSML UTF-8 was enqueued: synthCount=%d, want 0", got)
	}

	f.sendSpeak("<speak>hello</speak>")
	expectCode(t, frames, time.Second, 230)
	queued := expectCode(t, frames, time.Second, 225)
	if len(queued.body) == 0 || queued.body[0] != "1" {
		t.Fatalf("first valid SSML SPEAK message id = %v, want 1", queued.body)
	}
	req := f.waitSynthSeen(t, 1, 2*time.Second)
	if req.GetSsml() {
		t.Fatalf("all-false caps: SynthRequest.Ssml = true, want false")
	}
	if got := req.GetText(); got != "hello" {
		t.Fatalf("all-false caps: SynthRequest.Text = %q, want stripped hello", got)
	}
	expectCode(t, frames, time.Second, 701)
	expectCode(t, frames, time.Second, 702)

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}
