package dispatch

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"voicego/internal/dispatch/dispatchtest"
	"voicego/internal/types"
	enginev1 "voicego/pkg/api/engine/v1"
	apisink "voicego/pkg/api/sink"
)

func TestSplitSentences(t *testing.T) {
	word := strings.Repeat("a", 61)
	word2 := strings.Repeat("b", 61)
	cjk1 := strings.Repeat("あ", 21) // 63 bytes
	cjk2 := strings.Repeat("い", 21) // 63 bytes

	cases := []struct {
		name  string
		input string
		want  []string
	}{
		{"empty", "", nil},
		{"whitespace only", " \t\r\n ", nil},
		{"single sentence at end", "Hello world.", []string{"Hello world."}},
		{"no boundary short", "hello there", []string{"hello there"}},
		{"short sentences merge", "Hi. There.", []string{"Hi. There."}},
		{"numeric dot does not split", "3.14 is pi. ok", []string{"3.14 is pi. ok"}},
		{"trailing whitespace trimmed", "End.   ", []string{"End."}},
		{"leading and inner unicode space", " Hello. World.", []string{"Hello. World."}},
		{"boundary run without whitespace", "...", []string{"..."}},
		{"two long sentences", word + ". " + word2 + "!", []string{word + ".", word2 + "!"}},
		{"repeated punctuation collapses", word + "?! " + word2 + ".", []string{word + "?!", word2 + "."}},
		{"cjk sentence boundaries", cjk1 + "。 " + cjk2 + "！", []string{cjk1 + "。", cjk2 + "！"}},
		{"cjk boundary without whitespace does not cut", cjk1 + "。" + cjk2 + "！", []string{cjk1 + "。" + cjk2 + "！"}},
		{"cjk question mark", cjk1 + "？ " + cjk2, []string{cjk1 + "？", cjk2}},
		{"ellipsis boundary", word + "… " + word2, []string{word + "…", word2}},
		{"newline boundary", word + ".\n" + word2 + ".", []string{word + ".", word2 + "."}},
		{"no boundary long cut 500", strings.Repeat("x", 1100), []string{
			strings.Repeat("x", 500),
			strings.Repeat("x", 500),
			strings.Repeat("x", 100),
		}},
		{"no boundary tail merges", strings.Repeat("x", 1030), []string{
			strings.Repeat("x", 500),
			strings.Repeat("x", 500) + " " + strings.Repeat("x", 30),
		}},
		{"tiny tail merges with previous sentence", word + ". " + "ok", []string{word + ". ok"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := splitSentences(tc.input)
			if len(got) != len(tc.want) {
				t.Fatalf("splitSentences(%q) = %q (%d segments), want %q (%d)",
					tc.input, got, len(got), tc.want, len(tc.want))
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("segment[%d] = %q, want %q", i, got[i], tc.want[i])
				}
			}
		})
	}
}

func TestSplitSentencesPreservesNonSpaceRunes(t *testing.T) {
	input := "Привет мир! Это проверка.\n\nSüß — 日本語の文章。… and more " + strings.Repeat("z", 600)
	segs := splitSentences(input)
	if len(segs) < 2 {
		t.Fatalf("expected multiple segments, got %d: %q", len(segs), segs)
	}
	var joined strings.Builder
	for _, s := range segs {
		joined.WriteString(s)
		joined.WriteByte(' ')
	}
	if got, want := stripSpaces(joined.String()), stripSpaces(input); got != want {
		t.Fatalf("non-space runes changed:\n got %q\nwant %q", got, want)
	}
}

func stripSpaces(s string) string {
	var b strings.Builder
	for _, r := range s {
		if !unicode.IsSpace(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func TestByteLenAndBoundaryRunes(t *testing.T) {
	cases := []struct {
		r    rune
		want int
	}{
		{'a', 1},
		{'é', 2},
		{'あ', 3},
		{'😀', 4},
	}
	for _, tc := range cases {
		if got := byteLen([]rune{tc.r}); got != tc.want {
			t.Errorf("byteLen(%q U+%04X) = %d, want %d", tc.r, tc.r, got, tc.want)
		}
	}
	for _, r := range []rune{'.', '!', '?', '…', '。', '！', '？'} {
		if !isBoundaryRune(r) {
			t.Errorf("isBoundaryRune(%q) = false, want true", r)
		}
	}
	for _, r := range []rune{'a', ',', ':', ';', ' ', '\n', '。' + 1} {
		if isBoundaryRune(r) {
			t.Errorf("isBoundaryRune(%q) = true, want false", r)
		}
	}
	if got := strings_trim([]rune(" \t\u00a0hi there\u2003 ")); got != "hi there" {
		t.Errorf("strings_trim = %q, want %q", got, "hi there")
	}
	if got := strings_trim([]rune("   ")); got != "" {
		t.Errorf("strings_trim(blank) = %q, want empty", got)
	}
}

type segmentEventSink struct {
	mu     sync.Mutex
	events []string
}

func (s *segmentEventSink) add(e string) {
	s.mu.Lock()
	s.events = append(s.events, e)
	s.mu.Unlock()
}
func (s *segmentEventSink) OnBegin(id types.MessageID)                  { s.add("begin") }
func (s *segmentEventSink) OnEnd(id types.MessageID)                    { s.add("end") }
func (s *segmentEventSink) OnCancel(id types.MessageID)                 { s.add("cancel") }
func (s *segmentEventSink) OnIndexMark(id types.MessageID, name string) { s.add("mark:" + name) }
func (s *segmentEventSink) OnError(id types.MessageID, err error)       { s.add("error:" + err.Error()) }
func (s *segmentEventSink) snapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.events...)
}

func TestDropBeginAndEndSink(t *testing.T) {
	inner := &segmentEventSink{}
	wrap := &dropBeginAndEndSink{inner: inner}

	wrap.OnBegin(7)
	wrap.OnBegin(7)
	wrap.emitEnd = false
	wrap.OnEnd(7)
	wrap.emitEnd = true
	wrap.OnEnd(7)
	wrap.OnEnd(7)
	wrap.OnCancel(7)
	wrap.OnIndexMark(7, "m1")
	boom := errors.New("boom")
	wrap.OnError(7, boom)

	got := strings.Join(inner.snapshot(), ",")
	want := "begin,end,cancel,mark:m1,error:boom"
	if got != want {
		t.Fatalf("events = %q, want %q", got, want)
	}
}

// scriptedSegmentClient emits one chunk for the first Synthesize call, blocks
// the second until its request context is cancelled (recording the observed
// context error), and blocks any later call the same way so an implementation
// that fails to drop pending segments is caught.
type scriptedSegmentClient struct {
	mu           sync.Mutex
	calls        int
	texts        []string
	started      chan struct{}
	secondCtxErr chan error
}

func newScriptedSegmentClient() *scriptedSegmentClient {
	return &scriptedSegmentClient{
		started:      make(chan struct{}, 1),
		secondCtxErr: make(chan error, 1),
	}
}

func (c *scriptedSegmentClient) Synthesize(ctx context.Context, req *enginev1.SynthRequest) (SynthStream, error) {
	c.mu.Lock()
	c.calls++
	n := c.calls
	c.texts = append(c.texts, req.Text)
	c.mu.Unlock()
	if n == 1 {
		ch := dispatchtest.SilenceChunks(1, 4)[0]
		return &sliceStream{ctx: ctx, chunks: []*enginev1.AudioChunk{ch}}, nil
	}
	if n == 2 {
		select {
		case c.started <- struct{}{}:
		default:
		}
		return &blockingStream{ctx: ctx, onExit: func(err error) {
			select {
			case c.secondCtxErr <- err:
			default:
			}
		}}, nil
	}
	return &blockingStream{ctx: ctx}, nil
}

func (c *scriptedSegmentClient) Cancel(context.Context, string) error { return nil }
func (c *scriptedSegmentClient) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}
func (c *scriptedSegmentClient) textsSnapshot() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.texts...)
}

type sliceStream struct {
	ctx    context.Context
	chunks []*enginev1.AudioChunk
	idx    int
}

func (s *sliceStream) Recv() (*enginev1.AudioChunk, error) {
	if s.idx < len(s.chunks) {
		ch := s.chunks[s.idx]
		s.idx++
		return ch, nil
	}
	return nil, io.EOF
}

type blockingStream struct {
	ctx    context.Context
	onExit func(error)
	once   sync.Once
}

func (s *blockingStream) Recv() (*enginev1.AudioChunk, error) {
	<-s.ctx.Done()
	err := s.ctx.Err()
	if s.onExit != nil {
		s.once.Do(func() { s.onExit(err) })
	}
	return nil, err
}

func newSegmentDispatcher(t *testing.T, router Router) *Dispatcher {
	t.Helper()
	plug := &dispatchtest.CountingPlugin{NameVal: "rec"}
	d, err := New(
		router,
		map[string]apisink.Plugin{"rec": plug},
		map[string]apisink.Config{"rec": {Name: "rec"}},
		Defaults{Engine: "fake", OutputModule: "rec"},
		Config{IdleTTL: 2 * time.Second},
		dispatchtest.DiscardLogger(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = shutdownDispatcher(d, ctx)
	})
	return d
}

func TestSegmentedSpeakSingleBeginEnd(t *testing.T) {
	t.Setenv("VOICEGO_SEGMENT_SPEAK", "1")
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 4)}
	router := NewFakeRouter().AddEngine("fake", client)
	d := newSegmentDispatcher(t, router)

	events := dispatchtest.NewRecordingEvents(32)
	word := strings.Repeat("a", 61)
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: "fake", Voice: "v",
		OutputMod: "rec", MessageID: 1, Events: events,
		Text: word + ". " + strings.Repeat("b", 61) + ".",
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	var got []string
	deadline := time.After(3 * time.Second)
	for len(got) < 2 {
		select {
		case ev := <-events.Ch:
			got = append(got, ev.Kind)
		case <-deadline:
			t.Fatalf("timed out waiting for begin/end; got %v", got)
		}
	}
	if got[0] != "begin" || got[1] != "end" {
		t.Fatalf("events = %v, want [begin end]", got)
	}
	if n := client.SynthCount(); n != 2 {
		t.Fatalf("Synthesize calls = %d, want 2 (one per segment)", n)
	}
}

func TestSegmentedSpeakCancelDropsPendingSegments(t *testing.T) {
	t.Setenv("VOICEGO_SEGMENT_SPEAK", "1")
	client := newScriptedSegmentClient()
	d := newSegmentDispatcher(t, &segmentScriptedRouter{client: client})

	seg1 := strings.Repeat("a", 61) + "."
	seg2 := strings.Repeat("b", 61) + "."
	seg3 := strings.Repeat("c", 61) + "."
	events := dispatchtest.NewRecordingEvents(32)
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: "fake", Voice: "v",
		OutputMod: "rec", MessageID: 1, Events: events,
		Text: seg1 + " " + seg2 + " " + seg3,
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	select {
	case <-client.started:
	case <-time.After(3 * time.Second):
		t.Fatal("second segment never started")
	}
	d.CancelClient(1)

	// Cancel should abort the in-flight second segment and drop the pending
	// third segment. Wait for the second segment's stream to observe the
	// cancelled context.
	select {
	case err := <-client.secondCtxErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("in-flight second segment Recv err=%v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight second segment never observed cancellation")
	}

	var got []string
	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev := <-events.Ch:
			got = append(got, ev.Kind)
			if ev.Kind == "cancel" {
				goto cancelled
			}
		case <-deadline:
			t.Fatalf("timed out waiting for cancel event; got %v", got)
		}
	}
cancelled:
	// Drain briefly to catch any extra event a non-dropping loop would emit
	// for the pending third segment (e.g. a second CANCEL from its guard).
	settle := time.After(200 * time.Millisecond)
drain:
	for {
		select {
		case ev := <-events.Ch:
			got = append(got, ev.Kind)
		case <-settle:
			break drain
		}
	}
	if len(got) == 0 || got[0] != "begin" {
		t.Fatalf("events = %v, want begin before cancel", got)
	}
	cancels := 0
	for _, ev := range got {
		if ev == "end" {
			t.Fatalf("events = %v: END emitted for a cancelled segmented SPEAK", got)
		}
		if ev == "cancel" {
			cancels++
		}
	}
	if cancels != 1 {
		t.Fatalf("events = %v: got %d cancel events, want exactly 1 for the cancelled SPEAK", got, cancels)
	}
	texts := client.textsSnapshot()
	if len(texts) != 2 {
		t.Fatalf("Synthesize calls = %d (%q), want 2 (pending third segment dropped)", len(texts), texts)
	}
	if texts[0] != seg1 || texts[1] != seg2 {
		t.Fatalf("synthesized segments = %q, want [%q %q]", texts, seg1, seg2)
	}
	for _, text := range texts {
		if strings.Contains(text, seg3) {
			t.Fatalf("pending third segment was synthesized: %q", text)
		}
	}
}

type segmentScriptedRouter struct {
	client *scriptedSegmentClient
}

func (r *segmentScriptedRouter) EnsureReady(context.Context, string) (SynthClient, error) {
	return r.client, nil
}
func (r *segmentScriptedRouter) Catalog(string) (RouterCatalog, bool) { return RouterCatalog{}, false }
func (r *segmentScriptedRouter) RestartOnWedge(string)                {}

func FuzzSplitSentences(f *testing.F) {
	seeds := []string{
		"",
		"   \t\n",
		"Hello world.",
		"Hi. There.",
		"3.14 is pi. ok",
		"Wait?! Next.",
		"あいう。えお。",
		"Привет, мир! Это тест?",
		strings.Repeat("x", 1100),
		strings.Repeat("あ", 300),
		"...",
		" Hello. ",
		"\x00.\x00",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, text string) {
		segs := splitSentences(text)
		if stripSpaces(text) == "" {
			if len(segs) != 0 {
				t.Fatalf("whitespace-only input produced segments: %q", segs)
			}
			return
		}
		if len(segs) == 0 {
			t.Fatalf("non-whitespace input %q produced no segments", text)
		}
		var joined strings.Builder
		for i, seg := range segs {
			if strings.TrimSpace(seg) == "" {
				t.Fatalf("segment %d is empty/whitespace: %q", i, seg)
			}
			joined.WriteString(seg)
			joined.WriteByte(' ')
		}
		if got, want := stripSpaces(joined.String()), stripSpaces(text); got != want {
			t.Fatalf("split lost/reordered non-space runes:\n got %q\nwant %q", got, want)
		}
	})
}
