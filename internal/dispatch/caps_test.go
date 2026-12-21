package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"voicego/internal/dispatch/dispatchtest"
	"voicego/internal/types"
	enginev1 "voicego/pkg/api/engine/v1"
	apisink "voicego/pkg/api/sink"
)

// capsAll advertises every boolean capability the dispatch layer inspects.
func capsAll() *enginev1.Capabilities {
	return &enginev1.Capabilities{
		SupportsCancel:     true,
		SupportsIndexMarks: true,
		SupportsSsml:       true,
		SupportsProgress:   true,
		SupportsSpelling:   true,
		ReentrantSynthesis: true,
		SupportsVoiceType:  true,
	}
}

func capsWith(fn func(*enginev1.Capabilities)) *enginev1.Capabilities {
	c := capsAll()
	fn(c)
	return c
}

func newCapsDispatcher(
	t *testing.T,
	client SynthClient,
	caps *enginev1.Capabilities,
	logger *slog.Logger,
	cfg Config,
) (*Dispatcher, *FakeRouter, *dispatchtest.RecordingEvents) {
	t.Helper()
	router := NewFakeRouter().AddClient(testEngineName, client)
	router.SetCaps(testEngineName, caps)
	if logger == nil {
		logger = dispatchtest.DiscardLogger()
	}
	plugin := &dispatchtest.CountingPlugin{NameVal: testSinkName}
	d, err := New(
		router,
		map[string]apisink.Plugin{testSinkName: plugin},
		map[string]apisink.Config{testSinkName: {Name: testSinkName}},
		Defaults{Engine: testEngineName, OutputModule: testSinkName},
		cfg,
		logger,
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		// t.Context() is already cancelled when cleanup runs; use an
		// independent bounded context for the post-test shutdown.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdownDispatcher(d, ctx); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	})
	return d, router, dispatchtest.NewRecordingEvents(256)
}

func newBufferedLogger(buf *bytes.Buffer, level slog.Level) *slog.Logger {
	return slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: level}))
}

type capsLogRecord struct {
	Level   string `json:"level"`
	Msg     string `json:"msg"`
	Engine  string `json:"engine"`
	Feature string `json:"feature"`
}

func parseCapsLogs(t *testing.T, buf *bytes.Buffer) []capsLogRecord {
	t.Helper()
	var out []capsLogRecord
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec capsLogRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("bad log record %q: %v", line, err)
		}
		out = append(out, rec)
	}
	return out
}

// countLogs counts records matching level ("WARN", "INFO", "DEBUG") and a
// message substring (exact match when exact=true).
func countLogs(recs []capsLogRecord, level, msg string, exact bool) int {
	n := 0
	for _, rec := range recs {
		if rec.Level != level {
			continue
		}
		if exact && rec.Msg == msg {
			n++
		} else if !exact && strings.Contains(rec.Msg, msg) {
			n++
		}
	}
	return n
}

// drainUntilTerminal collects events for msgID up to and including its first
// terminal event (end/error/cancel).
func drainUntilTerminal(t *testing.T, ev *dispatchtest.RecordingEvents, msgID types.MessageID) []dispatchtest.Event {
	t.Helper()
	var got []dispatchtest.Event
	deadline := time.After(3 * time.Second)
	for {
		select {
		case e := <-ev.Ch:
			if e.MessageID != msgID {
				continue
			}
			got = append(got, e)
			if e.Kind == "end" || e.Kind == "error" || e.Kind == "cancel" {
				return got
			}
		case <-deadline:
			t.Fatalf("timed out waiting for terminal event for msg %d (got %v)", msgID, got)
		}
	}
}

func waitEventKind(t *testing.T, ev *dispatchtest.RecordingEvents, msgID types.MessageID, kind string) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case e := <-ev.Ch:
			if e.MessageID == msgID && e.Kind == kind {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for event %q for msg %d", kind, msgID)
		}
	}
}

func eventKinds(events []dispatchtest.Event) []string {
	out := make([]string, len(events))
	for i, e := range events {
		out[i] = e.Kind
	}
	return out
}

func eventMarks(events []dispatchtest.Event) []string {
	var out []string
	for _, e := range events {
		if e.Kind == "mark" {
			out = append(out, e.Mark)
		}
	}
	return out
}

func progressChunkWithPCM(percent uint32) *enginev1.AudioChunk {
	return &enginev1.AudioChunk{
		Pcm:        make([]byte, 4),
		SampleRate: 22050,
		Channels:   1,
		Format:     enginev1.PCMFormat_PCM_S16LE,
		Event:      &enginev1.AudioChunk_Progress{Progress: &enginev1.Progress{Percent: percent}},
	}
}

// TestCapsFor_ConservativeNil verifies nil-safe capability resolution: absent
// catalog, nil Info and nil Caps all yield the conservative all-false snapshot
// with Known=false and a single WARN per engine, while an explicit all-false
// Capabilities message is Known=true and silent.
func TestCapsFor_ConservativeNil(t *testing.T) {
	missingMsg := "engine advertises no capabilities; using conservative defaults"

	t.Run("catalog_missing", func(t *testing.T) {
		var buf bytes.Buffer
		d, router, _ := newCapsDispatcher(t, &FakeSynthClient{}, capsAll(), newBufferedLogger(&buf, slog.LevelDebug), Config{})
		router.ClearCatalog(testEngineName)
		for i := 0; i < 2; i++ {
			caps := d.capsFor(testEngineName)
			if caps != (engineCaps{}) {
				t.Fatalf("capsFor = %+v, want zero conservative snapshot", caps)
			}
		}
		recs := parseCapsLogs(t, &buf)
		if got := countLogs(recs, "WARN", missingMsg, true); got != 1 {
			t.Errorf("missing-caps WARN count = %d, want 1; logs=%v", got, recs)
		}
	})

	t.Run("info_nil", func(t *testing.T) {
		var buf bytes.Buffer
		d, router, _ := newCapsDispatcher(t, &FakeSynthClient{}, capsAll(), newBufferedLogger(&buf, slog.LevelDebug), Config{})
		router.SetInfo(testEngineName, nil)
		if caps := d.capsFor(testEngineName); caps != (engineCaps{}) {
			t.Fatalf("capsFor = %+v, want zero", caps)
		}
		if got := countLogs(parseCapsLogs(t, &buf), "WARN", missingMsg, true); got != 1 {
			t.Errorf("missing-caps WARN count = %d, want 1", got)
		}
	})

	t.Run("caps_nil", func(t *testing.T) {
		var buf bytes.Buffer
		d, router, _ := newCapsDispatcher(t, &FakeSynthClient{}, capsAll(), newBufferedLogger(&buf, slog.LevelDebug), Config{})
		router.SetCaps(testEngineName, nil)
		if caps := d.capsFor(testEngineName); caps != (engineCaps{}) {
			t.Fatalf("capsFor = %+v, want zero", caps)
		}
		if got := countLogs(parseCapsLogs(t, &buf), "WARN", missingMsg, true); got != 1 {
			t.Errorf("missing-caps WARN count = %d, want 1", got)
		}
	})

	t.Run("explicit_all_false_is_known", func(t *testing.T) {
		var buf bytes.Buffer
		d, _, _ := newCapsDispatcher(t, &FakeSynthClient{}, &enginev1.Capabilities{}, newBufferedLogger(&buf, slog.LevelDebug), Config{})
		caps := d.capsFor(testEngineName)
		want := engineCaps{Known: true}
		if caps != want {
			t.Fatalf("capsFor = %+v, want %+v", caps, want)
		}
		if got := countLogs(parseCapsLogs(t, &buf), "WARN", missingMsg, true); got != 0 {
			t.Errorf("missing-caps WARN count = %d, want 0 for explicit caps", got)
		}
	})
}

// TestCapability_NilCapsEndToEnd exercises the conservative all-false profile
// on a live request: SSML stripped, spelling cleared, Cancel RPC never sent,
// index marks and progress dropped, and each degradation warned once per engine
// across two requests.
func TestCapability_NilCapsEndToEnd(t *testing.T) {
	var buf bytes.Buffer
	chunks := []*enginev1.AudioChunk{
		dispatchtest.MarkChunk("m1"),
		progressChunkWithPCM(40),
	}
	client := &FakeSynthClient{Chunks: chunks}
	d, router, ev := newCapsDispatcher(t, client, capsAll(), newBufferedLogger(&buf, slog.LevelDebug), Config{})
	router.SetCaps(testEngineName, nil)

	send := func(msgID types.MessageID) []dispatchtest.Event {
		req := makeReq(1, msgID, types.PriorityText, ev)
		req.SSML = true
		req.Text = `<speak>Hello &amp; bye</speak>`
		req.Spelling = true
		if err := d.Enqueue(t.Context(), req); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		return drainUntilTerminal(t, ev, msgID)
	}
	evs1 := send(1)
	evs2 := send(2)
	for i, evs := range [][]dispatchtest.Event{evs1, evs2} {
		if got := eventKinds(evs); len(got) != 2 || got[0] != "begin" || got[1] != "end" {
			t.Errorf("request %d events = %v, want [begin end] (no marks/progress)", i+1, got)
		}
		if marks := eventMarks(evs); len(marks) != 0 {
			t.Errorf("request %d emitted marks %v with nil caps", i+1, marks)
		}
	}
	for i, got := range client.SynthRequests() {
		if got.GetText() != "Hello & bye" || got.GetSsml() || got.GetSpelling() {
			t.Errorf("request %d forwarded text=%q ssml=%v spelling=%v, want stripped plain/no spelling",
				i+1, got.GetText(), got.GetSsml(), got.GetSpelling())
		}
	}
	recs := parseCapsLogs(t, &buf)
	checks := []struct {
		msg   string
		exact bool
	}{
		{"engine advertises no capabilities; using conservative defaults", true},
		{"dispatch: engine does not support SSML; stripping markup host-side", true},
		{"dispatch: engine does not support spelling; clearing spelling flag", true},
		{"dispatch: engine emitted an index mark without advertising support; dropping", true},
		{"dispatch: engine emitted progress without advertising support; dropping", true},
	}
	for _, c := range checks {
		if got := countLogs(recs, "WARN", c.msg, c.exact); got != 1 {
			t.Errorf("WARN %q count = %d, want 1 across two requests; logs=%v", c.msg, got, recs)
		}
	}
}

func TestCapability_SSMLFalseStripsAndWarnsOnce(t *testing.T) {
	var buf bytes.Buffer
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	caps := capsWith(func(c *enginev1.Capabilities) { c.SupportsSsml = false })
	d, router, ev := newCapsDispatcher(t, client, caps, newBufferedLogger(&buf, slog.LevelDebug), Config{})

	req := makeReq(1, 1, types.PriorityText, ev)
	req.SSML = true
	req.Text = `<speak>Hello &amp; goodbye</speak>`
	if err := d.Enqueue(t.Context(), req); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	drainUntilTerminal(t, ev, 1)
	got := client.LastRequest()
	if got.GetText() != "Hello & goodbye" || got.GetSsml() {
		t.Fatalf("forwarded text=%q ssml=%v, want stripped plain", got.GetText(), got.GetSsml())
	}

	// Second SSML-enabled request (plain body, different worker): still stripped
	// flag, no second warning.
	req2 := makeReq(2, 2, types.PriorityText, ev)
	req2.Voice = "other"
	req2.SSML = true
	req2.Text = "plain body"
	if err := d.Enqueue(t.Context(), req2); err != nil {
		t.Fatalf("Enqueue second: %v", err)
	}
	drainUntilTerminal(t, ev, 2)
	reqs := client.SynthRequests()
	if len(reqs) != 2 {
		t.Fatalf("Synthesize calls = %d, want 2", len(reqs))
	}
	if reqs[1].GetText() != "plain body" || reqs[1].GetSsml() {
		t.Errorf("second forwarded text=%q ssml=%v, want plain with ssml=false", reqs[1].GetText(), reqs[1].GetSsml())
	}
	ssmlWarn := "dispatch: engine does not support SSML; stripping markup host-side"
	if n := countLogs(parseCapsLogs(t, &buf), "WARN", ssmlWarn, true); n != 1 {
		t.Errorf("SSML WARN count = %d, want 1; logs=%s", n, buf.String())
	}
	// Speech text must never be logged.
	if strings.Contains(buf.String(), "Hello") || strings.Contains(buf.String(), "plain body") {
		t.Errorf("speech text leaked into logs: %s", buf.String())
	}

	// Snapshot refresh: once the catalog advertises supports_ssml=true, the next
	// segment forwards SSML verbatim.
	router.SetCaps(testEngineName, capsAll())
	req3 := makeReq(3, 3, types.PriorityText, ev)
	req3.Voice = "third"
	req3.SSML = true
	req3.Text = `<speak>raw</speak>`
	if err := d.Enqueue(t.Context(), req3); err != nil {
		t.Fatalf("Enqueue third: %v", err)
	}
	drainUntilTerminal(t, ev, 3)
	got3 := client.LastRequest()
	if got3.GetText() != `<speak>raw</speak>` || !got3.GetSsml() {
		t.Errorf("after caps refresh forwarded text=%q ssml=%v, want verbatim SSML", got3.GetText(), got3.GetSsml())
	}
	if n := countLogs(parseCapsLogs(t, &buf), "WARN", ssmlWarn, true); n != 1 {
		t.Errorf("SSML WARN count after refresh = %d, want 1", n)
	}
}

func TestCapability_SSMLTrueForwardsVerbatim(t *testing.T) {
	var buf bytes.Buffer
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	d, _, ev := newCapsDispatcher(t, client, capsAll(), newBufferedLogger(&buf, slog.LevelDebug), Config{})
	req := makeReq(1, 1, types.PriorityText, ev)
	req.SSML = true
	req.Text = `<speak>Hello &amp; bye</speak>`
	if err := d.Enqueue(t.Context(), req); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	drainUntilTerminal(t, ev, 1)
	got := client.LastRequest()
	if got.GetText() != req.Text || !got.GetSsml() {
		t.Errorf("forwarded text=%q ssml=%v, want verbatim SSML", got.GetText(), got.GetSsml())
	}
	if n := countLogs(parseCapsLogs(t, &buf), "WARN", "SSML", false); n != 0 {
		t.Errorf("unexpected SSML warning with supports_ssml=true: %s", buf.String())
	}
}

func TestCapability_SSMLFalseEmptyStrippedText(t *testing.T) {
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	caps := capsWith(func(c *enginev1.Capabilities) { c.SupportsSsml = false })
	d, _, ev := newCapsDispatcher(t, client, caps, dispatchtest.DiscardLogger(), Config{})
	req := makeReq(1, 1, types.PriorityText, ev)
	req.SSML = true
	req.Text = `<speak><mark name="only"/></speak>`
	if err := d.Enqueue(t.Context(), req); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	evs := drainUntilTerminal(t, ev, 1)
	if kinds := eventKinds(evs); len(kinds) != 2 || kinds[0] != "begin" || kinds[1] != "end" {
		t.Errorf("events = %v, want [begin end] with no special reply", kinds)
	}
	got := client.LastRequest()
	if got.GetText() != "" || got.GetSsml() {
		t.Errorf("forwarded text=%q ssml=%v, want empty plain text", got.GetText(), got.GetSsml())
	}
}

func TestCapability_SSMLFalseSegmentedEachPieceStripped(t *testing.T) {
	t.Setenv("VOICEGO_SEGMENT_SPEAK", "1")
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	caps := capsWith(func(c *enginev1.Capabilities) { c.SupportsSsml = false })
	var buf bytes.Buffer
	d, _, ev := newCapsDispatcher(t, client, caps, newBufferedLogger(&buf, slog.LevelDebug), Config{})
	req := makeReq(1, 1, types.PriorityText, ev)
	req.SSML = true
	req.Text = `<speak>First sentence is long enough to stand alone as one segment. ` +
		`Second sentence is also long enough to stand alone as the second segment.</speak>`
	if err := d.Enqueue(t.Context(), req); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	drainUntilTerminal(t, ev, 1)
	reqs := client.SynthRequests()
	if len(reqs) != 2 {
		t.Fatalf("segmented Synthesize calls = %d, want 2", len(reqs))
	}
	want := []string{
		"First sentence is long enough to stand alone as one segment.",
		"Second sentence is also long enough to stand alone as the second segment.",
	}
	for i, got := range reqs {
		if got.GetText() != want[i] || got.GetSsml() {
			t.Errorf("segment %d forwarded text=%q ssml=%v, want %q plain", i, got.GetText(), got.GetSsml(), want[i])
		}
	}
	ssmlWarn := "dispatch: engine does not support SSML; stripping markup host-side"
	if n := countLogs(parseCapsLogs(t, &buf), "WARN", ssmlWarn, true); n != 1 {
		t.Errorf("SSML WARN count across segments = %d, want 1", n)
	}
}

func TestCapability_SpellingFalseClearsAndWarnsOnce(t *testing.T) {
	var buf bytes.Buffer
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	caps := capsWith(func(c *enginev1.Capabilities) { c.SupportsSpelling = false })
	d, _, ev := newCapsDispatcher(t, client, caps, newBufferedLogger(&buf, slog.LevelDebug), Config{})
	spellWarn := "dispatch: engine does not support spelling; clearing spelling flag"

	// No spelling requested: no warning, flag false.
	req0 := makeReq(1, 1, types.PriorityText, ev)
	if err := d.Enqueue(t.Context(), req0); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	drainUntilTerminal(t, ev, 1)
	if got := client.LastRequest(); got.GetSpelling() {
		t.Fatalf("spelling forwarded true when not requested")
	}
	if n := countLogs(parseCapsLogs(t, &buf), "WARN", spellWarn, true); n != 0 {
		t.Errorf("spelling WARN count = %d, want 0 when not requested", n)
	}

	// Two requests from different clients (different workers) with spelling
	// requested: flag cleared and WARN once per engine.
	for i, clientID := range []types.ClientID{1, 2} {
		req := makeReq(clientID, types.MessageID(10+i), types.PriorityText, ev)
		req.Voice = "voice" + string(rune('a'+i))
		req.Spelling = true
		if err := d.Enqueue(t.Context(), req); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
		drainUntilTerminal(t, ev, req.MessageID)
	}
	for i, got := range client.SynthRequests()[1:] {
		if got.GetSpelling() {
			t.Errorf("request %d forwarded spelling=true to non-spelling engine", i+1)
		}
	}
	if n := countLogs(parseCapsLogs(t, &buf), "WARN", spellWarn, true); n != 1 {
		t.Errorf("spelling WARN count = %d, want 1; logs=%s", n, buf.String())
	}
}

func TestCapability_SpellingTrueForwards(t *testing.T) {
	var buf bytes.Buffer
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	d, _, ev := newCapsDispatcher(t, client, capsAll(), newBufferedLogger(&buf, slog.LevelDebug), Config{})
	req := makeReq(1, 1, types.PriorityText, ev)
	req.Spelling = true
	if err := d.Enqueue(t.Context(), req); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	drainUntilTerminal(t, ev, 1)
	if got := client.LastRequest(); !got.GetSpelling() {
		t.Errorf("spelling not forwarded to supports_spelling=true engine")
	}
	if n := countLogs(parseCapsLogs(t, &buf), "WARN", "spelling", false); n != 0 {
		t.Errorf("unexpected spelling warning with supports_spelling=true: %s", buf.String())
	}
}

func TestCapability_IndexMarksFalseDropsAndWarnsOnce(t *testing.T) {
	var buf bytes.Buffer
	client := &FakeSynthClient{Chunks: []*enginev1.AudioChunk{
		dispatchtest.MarkChunk("m1"),
		dispatchtest.MarkChunk("m2"),
	}}
	caps := capsWith(func(c *enginev1.Capabilities) { c.SupportsIndexMarks = false })
	d, _, ev := newCapsDispatcher(t, client, caps, newBufferedLogger(&buf, slog.LevelDebug), Config{})
	warnMsg := "dispatch: engine emitted an index mark without advertising support; dropping"

	for i, clientID := range []types.ClientID{1, 2} {
		req := makeReq(clientID, types.MessageID(1+i), types.PriorityText, ev)
		req.Voice = "v" + string(rune('a'+i))
		if err := d.Enqueue(t.Context(), req); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
		evs := drainUntilTerminal(t, ev, req.MessageID)
		if kinds := eventKinds(evs); len(kinds) != 2 || kinds[0] != "begin" || kinds[1] != "end" {
			t.Errorf("request %d events = %v, want [begin end] with marks dropped", i+1, kinds)
		}
		if marks := eventMarks(evs); len(marks) != 0 {
			t.Errorf("request %d emitted marks %v, want dropped", i+1, marks)
		}
	}
	if n := countLogs(parseCapsLogs(t, &buf), "WARN", warnMsg, true); n != 1 {
		t.Errorf("index-mark WARN count = %d, want 1 across requests; logs=%s", n, buf.String())
	}
}

func TestCapability_IndexMarksTrueEmits700(t *testing.T) {
	var buf bytes.Buffer
	client := &FakeSynthClient{Chunks: []*enginev1.AudioChunk{
		dispatchtest.MarkChunk("m1"),
		dispatchtest.MarkChunk("m2"),
	}}
	d, _, ev := newCapsDispatcher(t, client, capsAll(), newBufferedLogger(&buf, slog.LevelDebug), Config{})
	req := makeReq(1, 1, types.PriorityText, ev)
	if err := d.Enqueue(t.Context(), req); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	evs := drainUntilTerminal(t, ev, 1)
	if kinds := eventKinds(evs); len(kinds) != 4 || kinds[0] != "begin" || kinds[3] != "end" {
		t.Fatalf("events = %v, want [begin mark mark end]", kinds)
	}
	if marks := eventMarks(evs); len(marks) != 2 || marks[0] != "m1" || marks[1] != "m2" {
		t.Errorf("marks = %v, want [m1 m2]", marks)
	}
	if n := countLogs(parseCapsLogs(t, &buf), "WARN", "index mark", false); n != 0 {
		t.Errorf("unexpected index-mark warning with supports_index_marks=true: %s", buf.String())
	}
}

func TestCapability_ProgressFalseDropsAndWarnsOnce(t *testing.T) {
	var buf bytes.Buffer
	client := &FakeSynthClient{Chunks: []*enginev1.AudioChunk{progressChunkWithPCM(50)}}
	caps := capsWith(func(c *enginev1.Capabilities) { c.SupportsProgress = false })
	d, _, ev := newCapsDispatcher(t, client, caps, newBufferedLogger(&buf, slog.LevelDebug), Config{})
	warnMsg := "dispatch: engine emitted progress without advertising support; dropping"

	for i, clientID := range []types.ClientID{1, 2} {
		req := makeReq(clientID, types.MessageID(1+i), types.PriorityText, ev)
		req.Voice = "v" + string(rune('a'+i))
		if err := d.Enqueue(t.Context(), req); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
		evs := drainUntilTerminal(t, ev, req.MessageID)
		if kinds := eventKinds(evs); len(kinds) != 2 || kinds[0] != "begin" || kinds[1] != "end" {
			t.Errorf("request %d events = %v, want [begin end] (progress dropped, no wire reply)", i+1, kinds)
		}
	}
	recs := parseCapsLogs(t, &buf)
	if n := countLogs(recs, "WARN", warnMsg, true); n != 1 {
		t.Errorf("progress WARN count = %d, want 1; logs=%s", n, buf.String())
	}
}

func TestCapability_ProgressTrueHostSideNoWarning(t *testing.T) {
	var buf bytes.Buffer
	client := &FakeSynthClient{Chunks: []*enginev1.AudioChunk{progressChunkWithPCM(75)}}
	d, _, ev := newCapsDispatcher(t, client, capsAll(), newBufferedLogger(&buf, slog.LevelDebug), Config{})
	req := makeReq(1, 1, types.PriorityText, ev)
	if err := d.Enqueue(t.Context(), req); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	evs := drainUntilTerminal(t, ev, 1)
	if kinds := eventKinds(evs); len(kinds) != 2 || kinds[0] != "begin" || kinds[1] != "end" {
		t.Errorf("events = %v, want [begin end] (no SSIP progress reply)", kinds)
	}
	recs := parseCapsLogs(t, &buf)
	if n := countLogs(recs, "WARN", "progress", false); n != 0 {
		t.Errorf("unexpected progress warning with supports_progress=true: %s", buf.String())
	}
	if n := countLogs(recs, "DEBUG", "dispatch: engine progress", false); n == 0 {
		t.Errorf("expected host-side debug progress log, got none: %s", buf.String())
	}
}

// reentrantProbeClient tracks concurrent Synthesize streams (Synthesize entry
// through stream EOF) and can hold both the Synthesize RPC and the stream until
// the test releases them.
type reentrantProbeClient struct {
	mu             sync.Mutex
	synths         int
	active         int
	maxActive      int
	holdSynthesize chan struct{}
	releaseStream  chan struct{}
}

func newReentrantProbeClient() *reentrantProbeClient {
	return &reentrantProbeClient{
		holdSynthesize: make(chan struct{}),
		releaseStream:  make(chan struct{}),
	}
}

func (c *reentrantProbeClient) Synthesize(ctx context.Context, req *enginev1.SynthRequest) (SynthStream, error) {
	c.mu.Lock()
	c.synths++
	c.active++
	if c.active > c.maxActive {
		c.maxActive = c.active
	}
	c.mu.Unlock()
	select {
	case <-c.holdSynthesize:
	case <-ctx.Done():
		c.leave()
		return nil, ctx.Err()
	}
	return &reentrantProbeStream{ctx: ctx, c: c}, nil
}

func (c *reentrantProbeClient) Cancel(context.Context, string) error { return nil }

func (c *reentrantProbeClient) leave() {
	c.mu.Lock()
	c.active--
	c.mu.Unlock()
}

func (c *reentrantProbeClient) snapshot() (synths, active, maxActive int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.synths, c.active, c.maxActive
}

type reentrantProbeStream struct {
	ctx      context.Context
	c        *reentrantProbeClient
	sent     bool
	leftOnce sync.Once
}

func (s *reentrantProbeStream) leave() { s.leftOnce.Do(s.c.leave) }

func (s *reentrantProbeStream) Recv() (*enginev1.AudioChunk, error) {
	if !s.sent {
		s.sent = true
		return &enginev1.AudioChunk{
			Pcm:        make([]byte, 4),
			SampleRate: 22050,
			Channels:   1,
			Format:     enginev1.PCMFormat_PCM_S16LE,
		}, nil
	}
	select {
	case <-s.c.releaseStream:
		s.leave()
		return nil, io.EOF
	case <-s.ctx.Done():
		s.leave()
		return nil, s.ctx.Err()
	}
}

// TestCapability_ReentrantLoggedOnceAndSerialized verifies the explicit v2.4
// deferral: reentrant_synthesis=true logs INFO once per engine and Synthesize
// remains serialised through engineGate (max concurrent streams == 1).
func TestCapability_ReentrantLoggedOnceAndSerialized(t *testing.T) {
	var buf bytes.Buffer
	client := newReentrantProbeClient()
	caps := capsWith(func(c *enginev1.Capabilities) { c.ReentrantSynthesis = true })
	d, _, ev := newCapsDispatcher(t, client, caps, newBufferedLogger(&buf, slog.LevelInfo), Config{})
	const infoMsg = "engine advertises reentrant synthesis; host serialises Synthesize per engine (concurrency pool deferred)"

	req1 := makeReq(1, 1, types.PriorityText, ev)
	req1.Engine = testEngineName
	req1.Voice = "v"
	req1.Text = "first"
	if err := d.Enqueue(t.Context(), req1); err != nil {
		t.Fatalf("Enqueue first: %v", err)
	}
	waitFor(t, 3*time.Second, func() bool { synths, _, _ := client.snapshot(); return synths == 1 })

	req2 := makeReq(2, 2, types.PriorityText, ev)
	req2.Engine = testEngineName
	req2.Voice = "v"
	req2.Text = "second"
	if err := d.Enqueue(t.Context(), req2); err != nil {
		t.Fatalf("Enqueue second: %v", err)
	}
	// The second worker is a distinct triple; without the engine gate it would
	// enter Synthesize while the first is still inside it.
	time.Sleep(40 * time.Millisecond)
	if synths, active, maxActive := client.snapshot(); synths != 1 || active != 1 || maxActive != 1 {
		t.Fatalf("before release synths/active/max = %d/%d/%d, want 1/1/1", synths, active, maxActive)
	}

	close(client.holdSynthesize)
	waitEventKind(t, ev, 1, "begin")
	// First stream holds the gate awaiting EOF; second must still not start.
	time.Sleep(40 * time.Millisecond)
	if synths, _, _ := client.snapshot(); synths != 1 {
		t.Fatalf("second Synthesize entered while first stream active (synths=%d)", synths)
	}

	close(client.releaseStream)
	waitEventKind(t, ev, 1, "end")
	waitEventKind(t, ev, 2, "begin")
	waitEventKind(t, ev, 2, "end")
	waitFor(t, 3*time.Second, func() bool {
		_, active, _ := client.snapshot()
		return active == 0
	})

	synths, active, maxActive := client.snapshot()
	if synths != 2 || active != 0 {
		t.Fatalf("final synths/active = %d/%d, want 2/0", synths, active)
	}
	if maxActive != 1 {
		t.Fatalf("max concurrent Synthesize streams = %d, want 1 (serialised despite reentrant=true)", maxActive)
	}
	recs := parseCapsLogs(t, &buf)
	if n := countLogs(recs, "INFO", infoMsg, true); n != 1 {
		t.Errorf("reentrant INFO count = %d, want 1; logs=%s", n, buf.String())
	}
	if n := countLogs(recs, "WARN", "reentrant", false); n != 0 {
		t.Errorf("unexpected WARN for reentrant capability: %s", buf.String())
	}
}

func TestCapability_ReentrantFalseDoesNotLog(t *testing.T) {
	var buf bytes.Buffer
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	caps := capsWith(func(c *enginev1.Capabilities) { c.ReentrantSynthesis = false })
	d, _, ev := newCapsDispatcher(t, client, caps, newBufferedLogger(&buf, slog.LevelInfo), Config{})
	if err := d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityText, ev)); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	drainUntilTerminal(t, ev, 1)
	if n := countLogs(parseCapsLogs(t, &buf), "INFO", "reentrant synthesis", false); n != 0 {
		t.Errorf("unexpected reentrant INFO with reentrant_synthesis=false: %s", buf.String())
	}
}

// retrySliceStream yields a fixed chunk list then io.EOF.
type retrySliceStream struct {
	chunks []*enginev1.AudioChunk
	i      int
}

func (s *retrySliceStream) Recv() (*enginev1.AudioChunk, error) {
	if s.i >= len(s.chunks) {
		return nil, io.EOF
	}
	ch := s.chunks[s.i]
	s.i++
	return ch, nil
}

// pauseDuringSynthClient blocks its FIRST Synthesize until ctx is cancelled,
// then returns ctx.Err() — exercising the Synthesize-error pause branch that
// calls cancelPluginUtterance before parking for retry.
type pauseDuringSynthClient struct {
	mu      sync.Mutex
	calls   int
	cancels int
	chunks  []*enginev1.AudioChunk
}

func (c *pauseDuringSynthClient) Synthesize(ctx context.Context, _ *enginev1.SynthRequest) (SynthStream, error) {
	c.mu.Lock()
	c.calls++
	n := c.calls
	c.mu.Unlock()
	if n == 1 {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &retrySliceStream{chunks: c.chunks}, nil
}

func (c *pauseDuringSynthClient) Cancel(context.Context, string) error {
	c.mu.Lock()
	c.cancels++
	c.mu.Unlock()
	return nil
}

func (c *pauseDuringSynthClient) counts() (calls, cancels int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls, c.cancels
}

func cancelCaps(cancel bool) *enginev1.Capabilities {
	return capsWith(func(c *enginev1.Capabilities) { c.SupportsCancel = cancel })
}

// TestCapability_CancelRPCGatedBySupportsCancel covers every cancel-class path
// that used to fire the Cancel RPC: with supports_cancel=false the RPC count is
// 0 and streams still stop via context cancellation (next SPEAK proceeds); with
// true the existing fire-and-forget Cancel RPC still fires.
func TestCapability_CancelRPCGatedBySupportsCancel(t *testing.T) {
	// Helper to assert cancel count after a path reaches its terminal event.
	checkCancel := func(t *testing.T, cancelCap bool, cancelCount func() int) {
		t.Helper()
		if cancelCap {
			waitFor(t, 2*time.Second, func() bool { return cancelCount() >= 1 })
			return
		}
		// Give any (buggy) fire-and-forget goroutine time to record a Cancel.
		time.Sleep(50 * time.Millisecond)
		if got := cancelCount(); got != 0 {
			t.Fatalf("Cancel RPC count = %d, want 0 with supports_cancel=false", got)
		}
	}

	for _, cancelCap := range []bool{false, true} {
		flagName := "cancel_false"
		if cancelCap {
			flagName = "cancel_true"
		}

		t.Run(flagName+"/stream_cancelled_stop", func(t *testing.T) {
			client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 4), HoldText: "hold"}
			d, _, ev := newCapsDispatcher(t, client, cancelCaps(cancelCap), dispatchtest.DiscardLogger(), Config{})
			req := makeReq(1, 1, types.PriorityText, ev)
			req.Text = "hold"
			if err := d.Enqueue(t.Context(), req); err != nil {
				t.Fatalf("Enqueue: %v", err)
			}
			waitEventKind(t, ev, 1, "begin")
			d.StopClient(1)
			evs := drainUntilTerminal(t, ev, 1)
			if kinds := eventKinds(evs); len(kinds) != 1 || kinds[0] != "cancel" {
				t.Fatalf("terminal events = %v, want [cancel]", kinds)
			}
			checkCancel(t, cancelCap, client.CancelCount)
			// The gate was released; a subsequent SPEAK on the same worker
			// proceeds normally.
			req2 := makeReq(1, 2, types.PriorityText, ev)
			req2.Text = "next"
			if err := d.Enqueue(t.Context(), req2); err != nil {
				t.Fatalf("Enqueue next: %v", err)
			}
			evs2 := drainUntilTerminal(t, ev, 2)
			if kinds := eventKinds(evs2); len(kinds) != 2 || kinds[0] != "begin" || kinds[1] != "end" {
				t.Fatalf("next SPEAK events = %v, want [begin end]", kinds)
			}
			if got := client.SynthCount(); got != 2 {
				t.Errorf("Synthesize calls = %d, want 2", got)
			}
			if !cancelCap {
				time.Sleep(50 * time.Millisecond)
				if got := client.CancelCount(); got != 0 {
					t.Errorf("Cancel RPC count after next SPEAK = %d, want 0", got)
				}
			}
		})

		t.Run(flagName+"/stream_failed", func(t *testing.T) {
			client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 4), StreamErr: errors.New("engine failed")}
			d, _, ev := newCapsDispatcher(t, client, cancelCaps(cancelCap), dispatchtest.DiscardLogger(), Config{})
			if err := d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityText, ev)); err != nil {
				t.Fatalf("Enqueue: %v", err)
			}
			evs := drainUntilTerminal(t, ev, 1)
			if kinds := eventKinds(evs); len(kinds) != 2 || kinds[1] != "error" {
				t.Fatalf("events = %v, want [begin error]", kinds)
			}
			checkCancel(t, cancelCap, client.CancelCount)
		})

		t.Run(flagName+"/synth_error_context_canceled", func(t *testing.T) {
			client := &FakeSynthClient{SynthErr: context.Canceled}
			d, _, ev := newCapsDispatcher(t, client, cancelCaps(cancelCap), dispatchtest.DiscardLogger(), Config{})
			if err := d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityText, ev)); err != nil {
				t.Fatalf("Enqueue: %v", err)
			}
			evs := drainUntilTerminal(t, ev, 1)
			if kinds := eventKinds(evs); len(kinds) != 1 || kinds[0] != "cancel" {
				t.Fatalf("events = %v, want [cancel]", kinds)
			}
			checkCancel(t, cancelCap, client.CancelCount)
		})

		t.Run(flagName+"/synth_error_grpc_cancelled", func(t *testing.T) {
			client := &FakeSynthClient{SynthErr: status.Error(codes.Canceled, "cancelled")}
			d, _, ev := newCapsDispatcher(t, client, cancelCaps(cancelCap), dispatchtest.DiscardLogger(), Config{})
			if err := d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityText, ev)); err != nil {
				t.Fatalf("Enqueue: %v", err)
			}
			evs := drainUntilTerminal(t, ev, 1)
			if kinds := eventKinds(evs); len(kinds) != 1 || kinds[0] != "cancel" {
				t.Fatalf("events = %v, want [cancel]", kinds)
			}
			checkCancel(t, cancelCap, client.CancelCount)
		})

		t.Run(flagName+"/pre_write_pause", func(t *testing.T) {
			client, gate := gatedChunks(chunkWithByte(0x11, 4))
			d, _, ev := newCapsDispatcher(t, client, cancelCaps(cancelCap), dispatchtest.DiscardLogger(), Config{FirstChunkDeadline: 2 * time.Second})
			if err := d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityText, ev)); err != nil {
				t.Fatalf("Enqueue: %v", err)
			}
			waitFor(t, 3*time.Second, func() bool { return client.SynthCount() == 1 })
			d.PauseClient(1)
			if cancelCap {
				waitFor(t, 2*time.Second, func() bool { return client.CancelCount() >= 1 })
			} else {
				time.Sleep(100 * time.Millisecond)
			}
			select {
			case e := <-ev.Ch:
				t.Fatalf("unexpected event before resume: %+v", e)
			default:
			}
			d.ResumeClient(1)
			close(gate)
			evs := drainUntilTerminal(t, ev, 1)
			if kinds := eventKinds(evs); len(kinds) != 2 || kinds[0] != "begin" || kinds[1] != "end" {
				t.Fatalf("events = %v, want [begin end]", kinds)
			}
			if !cancelCap {
				time.Sleep(50 * time.Millisecond)
				if got := client.CancelCount(); got != 0 {
					t.Errorf("Cancel RPC count = %d, want 0", got)
				}
			}
		})

		t.Run(flagName+"/pause_during_synthesize_rpc", func(t *testing.T) {
			client := &pauseDuringSynthClient{chunks: dispatchtest.SilenceChunks(1, 4)}
			d, _, ev := newCapsDispatcher(t, client, cancelCaps(cancelCap), dispatchtest.DiscardLogger(), Config{})
			if err := d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityText, ev)); err != nil {
				t.Fatalf("Enqueue: %v", err)
			}
			waitFor(t, 3*time.Second, func() bool { calls, _ := client.counts(); return calls == 1 })
			d.PauseClient(1)
			if cancelCap {
				waitFor(t, 2*time.Second, func() bool { _, cancels := client.counts(); return cancels >= 1 })
			} else {
				time.Sleep(100 * time.Millisecond)
				if calls, cancels := client.counts(); calls != 1 || cancels != 0 {
					t.Fatalf("calls/cancels while paused = %d/%d, want 1/0", calls, cancels)
				}
			}
			d.ResumeClient(1)
			evs := drainUntilTerminal(t, ev, 1)
			if kinds := eventKinds(evs); len(kinds) != 2 || kinds[0] != "begin" || kinds[1] != "end" {
				t.Fatalf("events = %v, want [begin end] after retry", kinds)
			}
			if calls, _ := client.counts(); calls != 2 {
				t.Errorf("Synthesize calls = %d, want 2 (paused attempt + retry)", calls)
			}
			if cancelCap {
				if _, cancels := client.counts(); cancels < 1 {
					t.Errorf("Cancel RPC count = %d, want >= 1", cancels)
				}
			} else {
				time.Sleep(50 * time.Millisecond)
				if calls, cancels := client.counts(); calls != 2 || cancels != 0 {
					t.Errorf("final calls/cancels = %d/%d, want 2/0", calls, cancels)
				}
			}
		})
	}
}
