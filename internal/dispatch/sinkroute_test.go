package dispatch

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"voicego/internal/dispatch/dispatchtest"
	"voicego/internal/metrics"
	"voicego/internal/types"
	enginev1 "voicego/pkg/api/engine/v1"
	apisink "voicego/pkg/api/sink"
	apitypes "voicego/pkg/api/types"
)

// routeSink is a fake pkg/api/sink.Plugin implementing Prober for route tests.
type routeSink struct {
	name string

	mu      sync.Mutex
	opens   int
	writes  int
	streamC bool
	probeFn func(context.Context) error
	openFn  func(context.Context, apisink.Config) error
	writeFn func(context.Context, apisink.AudioChunk) error
}

func (s *routeSink) Info() apisink.Info {
	return apisink.Info{Name: s.name, Caps: apisink.Caps{StreamConfigurable: s.streamC}}
}
func (s *routeSink) SupportsStreamConfigurable() bool { return s.streamC }
func (s *routeSink) Probe(ctx context.Context) error {
	if s.probeFn != nil {
		return s.probeFn(ctx)
	}
	return nil
}
func (s *routeSink) Open(ctx context.Context, cfg apisink.Config) error {
	s.mu.Lock()
	s.opens++
	fn := s.openFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, cfg)
	}
	return nil
}
func (s *routeSink) Write(ctx context.Context, chunk apisink.AudioChunk) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.writes++
	fn := s.writeFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, chunk)
	}
	return nil
}
func (s *routeSink) Drain(context.Context) error  { return nil }
func (s *routeSink) Cancel(context.Context) error { return nil }
func (s *routeSink) Close() error                 { return nil }

func (s *routeSink) opensCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.opens
}
func (s *routeSink) writesCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writes
}

var _ apisink.Prober = (*routeSink)(nil)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func chunksAt(rate uint32) []*enginev1.AudioChunk {
	return []*enginev1.AudioChunk{{
		Pcm:        []byte{0, 0},
		SampleRate: rate,
		Channels:   1,
		Format:     enginev1.PCMFormat_PCM_S16LE,
	}}
}

type routeFixture struct {
	d      *Dispatcher
	router *FakeRouter
	sinks  map[string]*routeSink
	log    *syncBuffer
	reg    *metrics.Registry
}

func newRouteFixture(t *testing.T, defs Defaults, sinks map[string]*routeSink, engines map[string]*FakeSynthClient) *routeFixture {
	t.Helper()
	if engines == nil {
		engines = map[string]*FakeSynthClient{
			"eng": {Chunks: chunksAt(22050)},
		}
	}
	router := NewFakeRouter()
	for name, client := range engines {
		router.AddEngine(name, client)
	}
	plugins := make(map[string]apisink.Plugin, len(sinks))
	outputs := make(map[string]apisink.Config, len(sinks))
	for name, p := range sinks {
		plugins[name] = p
		outputs[name] = apisink.Config{Name: name}
	}
	buf := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	reg := metrics.New()
	d, err := New(router, plugins, outputs, defs, Config{Metrics: reg}, logger)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = shutdownDispatcher(d, ctx)
	})
	return &routeFixture{d: d, router: router, sinks: sinks, log: buf, reg: reg}
}

func enqueueTerminal(t *testing.T, d *Dispatcher, req Request) dispatchtest.Event {
	t.Helper()
	events := dispatchtest.NewRecordingEvents(16)
	req.Events = events
	if req.Text == "" {
		req.Text = "hello"
	}
	if req.Priority == 0 {
		req.Priority = types.PriorityText
	}
	if err := d.Enqueue(t.Context(), req); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-events.Ch:
			if ev.Kind == "end" || ev.Kind == "error" || ev.Kind == "cancel" {
				return ev
			}
		case <-deadline:
			t.Fatalf("timeout waiting for terminal event")
		}
	}
}

func TestSinkPrecedenceRequestEngineDefault(t *testing.T) {
	sinks := map[string]*routeSink{
		"alsa": {name: "alsa", streamC: true},
		"null": {name: "null", streamC: true},
	}
	f := newRouteFixture(t, Defaults{
		Engine:              "eng",
		OutputModule:        "null",
		EngineOutputModules: map[string]string{"eng": "alsa"},
	}, sinks, map[string]*FakeSynthClient{
		"eng":   {Chunks: chunksAt(22050)},
		"other": {Chunks: chunksAt(22050)},
	})

	// Engine override for effective engine "eng" beats defaults "null".
	ev := enqueueTerminal(t, f.d, Request{
		ClientID: 1, Engine: "eng", Voice: "v", Text: "hi", MessageID: 1,
	})
	if ev.Kind != "end" {
		t.Fatalf("engine override: last event = %+v, want end", ev)
	}
	if sinks["alsa"].opensCount() != 1 || sinks["null"].opensCount() != 0 {
		t.Fatalf("engine override opens: alsa=%d null=%d, want 1/0",
			sinks["alsa"].opensCount(), sinks["null"].opensCount())
	}

	// Explicit internal Request.OutputMod beats the engine override.
	ev = enqueueTerminal(t, f.d, Request{
		ClientID: 2, Engine: "eng", Voice: "v", OutputMod: "null", Text: "hi", MessageID: 2,
	})
	if ev.Kind != "end" {
		t.Fatalf("request override: last event = %+v, want end", ev)
	}
	if sinks["null"].opensCount() != 1 {
		t.Fatalf("request override opens: null=%d, want 1", sinks["null"].opensCount())
	}

	// Engine without an override falls back to [defaults].output_module.
	ev = enqueueTerminal(t, f.d, Request{
		ClientID: 3, Engine: "other", Voice: "v", Text: "hi", MessageID: 3,
	})
	if ev.Kind != "end" {
		t.Fatalf("default fallback: last event = %+v, want end", ev)
	}
	if sinks["null"].opensCount() != 1 {
		t.Fatalf("default fallback opens: null=%d, want 1 (reused)", sinks["null"].opensCount())
	}
}

func TestNewValidationOutputOverridesAndAuto(t *testing.T) {
	router := NewFakeRouter().AddEngine("eng", &FakeSynthClient{Chunks: chunksAt(22050)})
	sinks := map[string]apisink.Plugin{
		"null": &routeSink{name: "null", streamC: true},
		"alsa": &routeSink{name: "alsa", streamC: true},
	}
	outs := map[string]apisink.Config{"null": {Name: "null"}, "alsa": {Name: "alsa"}}
	cases := []struct {
		name    string
		defs    Defaults
		wantErr bool
	}{
		{"unknown engine override", Defaults{OutputModule: "null", EngineOutputModules: map[string]string{"eng": "phantom"}}, true},
		{"known engine override", Defaults{OutputModule: "null", EngineOutputModules: map[string]string{"eng": "alsa"}}, false},
		{"auto engine override", Defaults{OutputModule: "null", EngineOutputModules: map[string]string{"eng": "auto"}}, false},
		{"defaults auto with candidates", Defaults{OutputModule: "auto"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := New(router, sinks, outs, tc.defs, Config{}, dispatchtest.DiscardLogger())
			if tc.wantErr && err == nil {
				t.Fatal("New accepted invalid output override")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("New rejected valid override: %v", err)
			}
		})
	}

	// "auto" with no fixed-order candidate loaded is rejected at construction.
	onlyCustom := map[string]apisink.Plugin{"custom": &routeSink{name: "custom"}}
	if _, err := New(router, onlyCustom, nil, Defaults{OutputModule: "auto"}, Config{}, dispatchtest.DiscardLogger()); err == nil {
		t.Fatal("New accepted auto with no candidate sinks")
	}
}

func TestAutoProbeBootAndLogging(t *testing.T) {
	pwProbes := atomic.Int32{}
	alsaProbes := atomic.Int32{}
	sinks := map[string]*routeSink{
		"pipewire": {
			name: "pipewire", streamC: true,
			probeFn: func(context.Context) error {
				pwProbes.Add(1)
				return apisink.ErrUnavailable
			},
		},
		"alsa": {
			name: "alsa", streamC: true,
			probeFn: func(context.Context) error {
				alsaProbes.Add(1)
				return nil
			},
		},
		"null": {name: "null", streamC: true},
	}
	f := newRouteFixture(t, Defaults{
		Engine:              "eng",
		OutputModule:        AutoOutputModule,
		EngineOutputModules: map[string]string{"eng": AutoOutputModule},
	}, sinks, nil)

	f.d.ProbeAutoSinks(t.Context())

	// Both sources (defaults + engine:eng) resolve to alsa; each candidate is
	// probed at most once across sources.
	if got := pwProbes.Load(); got != 1 {
		t.Errorf("pipewire probes = %d, want 1", got)
	}
	if got := alsaProbes.Load(); got != 1 {
		t.Errorf("alsa probes = %d, want 1", got)
	}

	got, err := f.d.OutputCandidates("eng", "")
	if err != nil {
		t.Fatalf("OutputCandidates: %v", err)
	}
	want := []string{"alsa", "pipewire", "null"}
	if len(got) != len(want) {
		t.Fatalf("OutputCandidates = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("OutputCandidates = %v, want %v", got, want)
		}
	}
	logs := f.log.String()
	for _, needle := range []string{
		"voicegod: output module auto resolved",
		"source=defaults", "source=engine:eng", "selected=alsa", "pipewire", "sink unavailable",
	} {
		if !strings.Contains(logs, needle) {
			t.Errorf("log missing %q:\n%s", needle, logs)
		}
	}
}

func TestAutoProbeAllFailKeepsFirstCandidate(t *testing.T) {
	sinks := map[string]*routeSink{
		"pipewire": {
			name: "pipewire", streamC: true,
			probeFn: func(context.Context) error { return apisink.ErrUnavailable },
		},
		"alsa": {
			name: "alsa", streamC: true,
			probeFn: func(context.Context) error { return errors.New("audio offline") },
		},
	}
	f := newRouteFixture(t, Defaults{Engine: "eng", OutputModule: AutoOutputModule}, sinks, nil)
	f.d.ProbeAutoSinks(t.Context())

	got, err := f.d.OutputCandidates("eng", "")
	if err != nil {
		t.Fatalf("OutputCandidates: %v", err)
	}
	want := []string{"pipewire", "alsa"}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("OutputCandidates = %v, want %v", got, want)
	}
	logs := f.log.String()
	if !strings.Contains(logs, "voicegod: output module auto probe failed; using first candidate") {
		t.Errorf("missing all-fail WARN:\n%s", logs)
	}
	if !strings.Contains(logs, "selected=pipewire") || !strings.Contains(logs, "audio offline") {
		t.Errorf("WARN missing selected/skipped detail:\n%s", logs)
	}
}

func TestAutoProbeTreatsSinkWithoutProberAsAvailable(t *testing.T) {
	// hookSink does NOT implement apisink.Prober.
	router := NewFakeRouter().AddEngine("eng", &FakeSynthClient{Chunks: chunksAt(22050)})
	pw := &hookSink{name: "pipewire", streamCfg: true}
	sinks := map[string]apisink.Plugin{
		"pipewire": pw,
		"alsa":     &hookSink{name: "alsa", streamCfg: true},
	}
	outs := map[string]apisink.Config{"pipewire": {Name: "pipewire"}, "alsa": {Name: "alsa"}}
	d, err := New(router, sinks, outs, Defaults{Engine: "eng", OutputModule: AutoOutputModule}, Config{}, dispatchtest.DiscardLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = shutdownDispatcher(d, ctx)
	})
	d.ProbeAutoSinks(t.Context())
	got, err := d.OutputCandidates("eng", "")
	if err != nil {
		t.Fatalf("OutputCandidates: %v", err)
	}
	if len(got) == 0 || got[0] != "pipewire" {
		t.Fatalf("OutputCandidates = %v, want pipewire first", got)
	}
}

func TestAutoFallbackOnOpenFailureStickyAndMetrics(t *testing.T) {
	pwFail := atomic.Bool{}
	pwFail.Store(true)
	sinks := map[string]*routeSink{
		"pipewire": {
			name: "pipewire", streamC: true,
			openFn: func(context.Context, apisink.Config) error {
				if pwFail.Load() {
					return errors.New("no pipewire daemon")
				}
				return nil
			},
		},
		"alsa": {name: "alsa", streamC: true},
		"null": {name: "null", streamC: true},
	}
	f := newRouteFixture(t, Defaults{Engine: "eng", OutputModule: AutoOutputModule}, sinks, nil)
	f.d.ProbeAutoSinks(t.Context()) // pipes available at probe time

	ev := enqueueTerminal(t, f.d, Request{ClientID: 1, Engine: "eng", Voice: "v", Text: "hi", MessageID: 1})
	if ev.Kind != "end" {
		t.Fatalf("first request event = %+v, want end after fallback", ev)
	}
	if sinks["pipewire"].opensCount() != 1 {
		t.Errorf("pipewire opens = %d, want 1", sinks["pipewire"].opensCount())
	}
	if sinks["alsa"].opensCount() != 1 {
		t.Errorf("alsa opens = %d, want 1", sinks["alsa"].opensCount())
	}
	if sinks["alsa"].writesCount() == 0 {
		t.Error("alsa received no audio after fallback")
	}
	snap := f.reg.Snapshot()
	if len(snap.SinkFallbacks) != 1 || snap.SinkFallbacks[0].From != "pipewire" ||
		snap.SinkFallbacks[0].To != "alsa" || snap.SinkFallbacks[0].Count != 1 {
		t.Errorf("SinkFallbacks = %+v, want pipewire->alsa=1", snap.SinkFallbacks)
	}
	if snap.RequestsFailed.Sink != 0 {
		t.Errorf("failed sink requests = %d, want 0", snap.RequestsFailed.Sink)
	}
	logs := f.log.String()
	if !strings.Contains(logs, "voicegod: output module fallback") ||
		!strings.Contains(logs, "from=pipewire") || !strings.Contains(logs, "to=alsa") ||
		!strings.Contains(logs, "no pipewire daemon") {
		t.Errorf("missing fallback WARN:\n%s", logs)
	}

	// Sticky: even if pipewire recovers, the next request starts at alsa.
	pwFail.Store(false)
	ev = enqueueTerminal(t, f.d, Request{ClientID: 2, Engine: "eng", Voice: "v", Text: "hi", MessageID: 2})
	if ev.Kind != "end" {
		t.Fatalf("second request event = %+v, want end", ev)
	}
	if sinks["pipewire"].opensCount() != 1 {
		t.Errorf("pipewire opens after sticky = %d, want 1 (not retried)", sinks["pipewire"].opensCount())
	}
	if sinks["alsa"].opensCount() != 1 {
		t.Errorf("alsa opens after sticky = %d, want 1 (handle reused)", sinks["alsa"].opensCount())
	}
	chars, err := f.d.OutputCandidates("eng", "")
	if err != nil {
		t.Fatalf("OutputCandidates: %v", err)
	}
	if len(chars) == 0 || chars[0] != "alsa" {
		t.Errorf("candidates after sticky = %v, want alsa first", chars)
	}
}

func TestExplicitSinkNeverFallsBack(t *testing.T) {
	sinks := map[string]*routeSink{
		"pipewire": {
			name: "pipewire", streamC: true,
			openFn: func(context.Context, apisink.Config) error { return errors.New("no pipewire daemon") },
		},
		"alsa": {name: "alsa", streamC: true},
	}
	f := newRouteFixture(t, Defaults{Engine: "eng", OutputModule: "pipewire"}, sinks, nil)

	ev := enqueueTerminal(t, f.d, Request{ClientID: 1, Engine: "eng", Voice: "v", Text: "hi", MessageID: 1})
	if ev.Kind != "error" {
		t.Fatalf("event = %+v, want error for explicit failed sink", ev)
	}
	if ErrorClassOf(ev.Err) != metrics.ErrorSink {
		t.Errorf("error class = %v, want sink", ErrorClassOf(ev.Err))
	}
	if sinks["alsa"].opensCount() != 0 {
		t.Errorf("alsa opens = %d, want 0 (explicit sink must not fall back)", sinks["alsa"].opensCount())
	}
	if snap := f.reg.Snapshot(); len(snap.SinkFallbacks) != 0 {
		t.Errorf("SinkFallbacks = %+v, want none", snap.SinkFallbacks)
	}
	if strings.Contains(f.log.String(), "voicegod: output module fallback") {
		t.Errorf("unexpected fallback log:\n%s", f.log.String())
	}
}

func TestAutoNoFallbackOnCancelDeadlineFormatMismatch(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"canceled", context.Canceled},
		{"deadline", context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sinks := map[string]*routeSink{
				"pipewire": {
					name: "pipewire", streamC: true,
					openFn: func(context.Context, apisink.Config) error { return tc.err },
				},
				"alsa": {name: "alsa", streamC: true},
			}
			f := newRouteFixture(t, Defaults{Engine: "eng", OutputModule: AutoOutputModule}, sinks, nil)
			ev := enqueueTerminal(t, f.d, Request{ClientID: 1, Engine: "eng", Voice: "v", Text: "hi", MessageID: 1})
			if ev.Kind != "error" {
				t.Fatalf("event = %+v, want error", ev)
			}
			if sinks["alsa"].opensCount() != 0 {
				t.Errorf("alsa opens = %d, want 0 (no fallback on %s)", sinks["alsa"].opensCount(), tc.name)
			}
			if snap := f.reg.Snapshot(); len(snap.SinkFallbacks) != 0 {
				t.Errorf("SinkFallbacks = %+v, want none", snap.SinkFallbacks)
			}
		})
	}

	t.Run("format mismatch", func(t *testing.T) {
		sinks := map[string]*routeSink{
			"pipewire": {name: "pipewire", streamC: false},
			"alsa":     {name: "alsa", streamC: true},
		}
		engines := map[string]*FakeSynthClient{
			"eng":  {Chunks: chunksAt(22050)},
			"eng2": {Chunks: chunksAt(16000)},
		}
		f := newRouteFixture(t, Defaults{Engine: "eng", OutputModule: AutoOutputModule}, sinks, engines)

		ev := enqueueTerminal(t, f.d, Request{ClientID: 1, Engine: "eng", Voice: "v", Text: "hi", MessageID: 1})
		if ev.Kind != "end" {
			t.Fatalf("first request event = %+v, want end", ev)
		}
		if sinks["pipewire"].opensCount() != 1 {
			t.Fatalf("pipewire opens = %d, want 1", sinks["pipewire"].opensCount())
		}
		ev = enqueueTerminal(t, f.d, Request{ClientID: 2, Engine: "eng2", Voice: "v", Text: "hi", MessageID: 2})
		if ev.Kind != "error" {
			t.Fatalf("second request event = %+v, want format mismatch error", ev)
		}
		if ErrorClassOf(ev.Err) != metrics.ErrorFormatMismatch {
			t.Errorf("error class = %v, want format mismatch", ErrorClassOf(ev.Err))
		}
		if sinks["alsa"].opensCount() != 0 {
			t.Errorf("alsa opens = %d, want 0 (no fallback on format mismatch)", sinks["alsa"].opensCount())
		}
	})
}

func TestAutoAllCandidatesFailJoinsErrors(t *testing.T) {
	sinks := map[string]*routeSink{
		"pipewire": {
			name: "pipewire", streamC: true,
			openFn: func(context.Context, apisink.Config) error { return errors.New("pw failed") },
		},
		"alsa": {
			name: "alsa", streamC: true,
			openFn: func(context.Context, apisink.Config) error { return errors.New("alsa failed") },
		},
	}
	f := newRouteFixture(t, Defaults{Engine: "eng", OutputModule: AutoOutputModule}, sinks, nil)
	ev := enqueueTerminal(t, f.d, Request{ClientID: 1, Engine: "eng", Voice: "v", Text: "hi", MessageID: 1})
	if ev.Kind != "error" {
		t.Fatalf("event = %+v, want error", ev)
	}
	if ErrorClassOf(ev.Err) != metrics.ErrorSink {
		t.Errorf("error class = %v, want sink", ErrorClassOf(ev.Err))
	}
	msg := ev.Err.Error()
	if !strings.Contains(msg, "pw failed") || !strings.Contains(msg, "alsa failed") {
		t.Errorf("joined error = %q, want both candidate errors", msg)
	}
	if sinks["pipewire"].opensCount() != 1 || sinks["alsa"].opensCount() != 1 {
		t.Errorf("opens pipewire=%d alsa=%d, want 1/1", sinks["pipewire"].opensCount(), sinks["alsa"].opensCount())
	}
	if snap := f.reg.Snapshot(); len(snap.SinkFallbacks) != 1 || snap.SinkFallbacks[0].Count != 1 {
		t.Errorf("SinkFallbacks = %+v, want one transition", snap.SinkFallbacks)
	}
}

func TestEngineOverrideAutoIndependentOfDefaults(t *testing.T) {
	sinks := map[string]*routeSink{
		"pipewire": {
			name: "pipewire", streamC: true,
			probeFn: func(context.Context) error { return apisink.ErrUnavailable },
		},
		"alsa": {name: "alsa", streamC: true},
		"null": {name: "null", streamC: true},
	}
	engines := map[string]*FakeSynthClient{
		"eng":   {Chunks: chunksAt(22050)},
		"other": {Chunks: chunksAt(22050)},
	}
	f := newRouteFixture(t, Defaults{
		Engine:              "eng",
		OutputModule:        "null",
		EngineOutputModules: map[string]string{"eng": AutoOutputModule},
	}, sinks, engines)
	f.d.ProbeAutoSinks(t.Context())

	ev := enqueueTerminal(t, f.d, Request{ClientID: 1, Engine: "eng", Voice: "v", Text: "hi", MessageID: 1})
	if ev.Kind != "end" {
		t.Fatalf("eng event = %+v, want end", ev)
	}
	if sinks["alsa"].opensCount() != 1 || sinks["null"].opensCount() != 0 {
		t.Fatalf("eng override auto opens alsa=%d null=%d, want 1/0",
			sinks["alsa"].opensCount(), sinks["null"].opensCount())
	}
	ev = enqueueTerminal(t, f.d, Request{ClientID: 2, Engine: "other", Voice: "v", Text: "hi", MessageID: 2})
	if ev.Kind != "end" {
		t.Fatalf("other event = %+v, want end", ev)
	}
	if sinks["null"].opensCount() != 1 {
		t.Fatalf("defaults null opens = %d, want 1", sinks["null"].opensCount())
	}
}

func TestRequestAutoOverride(t *testing.T) {
	sinks := map[string]*routeSink{
		"pipewire": {name: "pipewire", streamC: true},
		"alsa":     {name: "alsa", streamC: true},
		"null":     {name: "null", streamC: true},
	}
	f := newRouteFixture(t, Defaults{Engine: "eng", OutputModule: "null"}, sinks, nil)
	ev := enqueueTerminal(t, f.d, Request{
		ClientID: 1, Engine: "eng", Voice: "v", OutputMod: AutoOutputModule, Text: "hi", MessageID: 1,
	})
	if ev.Kind != "end" {
		t.Fatalf("event = %+v, want end", ev)
	}
	if sinks["pipewire"].opensCount() != 1 || sinks["null"].opensCount() != 0 {
		t.Fatalf("request auto opens pipewire=%d null=%d, want 1/0",
			sinks["pipewire"].opensCount(), sinks["null"].opensCount())
	}
}

func TestPrewarmSinkForEngineEffectiveOverride(t *testing.T) {
	sinks := map[string]*routeSink{
		"alsa": {name: "alsa", streamC: true},
		"null": {name: "null", streamC: true},
	}
	f := newRouteFixture(t, Defaults{
		Engine:              "eng",
		OutputModule:        "null",
		EngineOutputModules: map[string]string{"eng": "alsa"},
	}, sinks, nil)
	pcm := pcmFromCaps(prewarmCaps)
	selected, err := f.d.PrewarmSinkForEngine(t.Context(), "eng", "", pcm)
	if err != nil {
		t.Fatalf("PrewarmSinkForEngine: %v", err)
	}
	if selected != "alsa" {
		t.Errorf("selected = %q, want alsa (engine override)", selected)
	}
	if sinks["alsa"].opensCount() != 1 || sinks["null"].opensCount() != 0 {
		t.Errorf("prewarm opens alsa=%d null=%d, want 1/0",
			sinks["alsa"].opensCount(), sinks["null"].opensCount())
	}
}

func TestPrewarmSinkForEngineAutoFallback(t *testing.T) {
	sinks := map[string]*routeSink{
		"pipewire": {
			name: "pipewire", streamC: true,
			openFn: func(context.Context, apisink.Config) error { return errors.New("pw open failed") },
		},
		"alsa": {name: "alsa", streamC: true},
	}
	f := newRouteFixture(t, Defaults{Engine: "eng", OutputModule: AutoOutputModule}, sinks, nil)
	pcm := pcmFromCaps(prewarmCaps)
	selected, err := f.d.PrewarmSinkForEngine(t.Context(), "eng", "", pcm)
	if err != nil {
		t.Fatalf("PrewarmSinkForEngine: %v", err)
	}
	if selected != "alsa" {
		t.Errorf("selected = %q, want alsa", selected)
	}
	if sinks["pipewire"].opensCount() != 1 || sinks["alsa"].opensCount() != 1 {
		t.Errorf("prewarm opens pipewire=%d alsa=%d, want 1/1",
			sinks["pipewire"].opensCount(), sinks["alsa"].opensCount())
	}
	snap := f.reg.Snapshot()
	if snap.SinkOpensFail < 1 || snap.SinkOpensOK < 1 {
		t.Errorf("sink open metrics ok/fail = %d/%d, want >=1 each", snap.SinkOpensOK, snap.SinkOpensFail)
	}
	if len(snap.SinkFallbacks) != 1 || snap.SinkFallbacks[0].From != "pipewire" || snap.SinkFallbacks[0].To != "alsa" {
		t.Errorf("SinkFallbacks = %+v, want pipewire->alsa", snap.SinkFallbacks)
	}
	chars, err := f.d.OutputCandidates("eng", "")
	if err != nil {
		t.Fatalf("OutputCandidates: %v", err)
	}
	if len(chars) == 0 || chars[0] != "alsa" {
		t.Errorf("candidates after prewarm fallback = %v, want alsa first", chars)
	}

	// The next SPEAK reuses the prewarmed alsa handle with no new opens.
	ev := enqueueTerminal(t, f.d, Request{ClientID: 1, Engine: "eng", Voice: "v", Text: "hi", MessageID: 1})
	if ev.Kind != "end" {
		t.Fatalf("event = %+v, want end", ev)
	}
	if sinks["pipewire"].opensCount() != 1 || sinks["alsa"].opensCount() != 1 {
		t.Errorf("after SPEAK opens pipewire=%d alsa=%d, want 1/1",
			sinks["pipewire"].opensCount(), sinks["alsa"].opensCount())
	}
}

func TestPrewarmSinkForEngineAutoAllFail(t *testing.T) {
	sinks := map[string]*routeSink{
		"pipewire": {
			name: "pipewire", streamC: true,
			openFn: func(context.Context, apisink.Config) error { return errors.New("pw fail") },
		},
		"alsa": {
			name: "alsa", streamC: true,
			openFn: func(context.Context, apisink.Config) error { return errors.New("alsa fail") },
		},
	}
	f := newRouteFixture(t, Defaults{Engine: "eng", OutputModule: AutoOutputModule}, sinks, nil)
	selected, err := f.d.PrewarmSinkForEngine(t.Context(), "eng", "", pcmFromCaps(prewarmCaps))
	if err == nil {
		t.Fatal("PrewarmSinkForEngine succeeded with both candidates failing")
	}
	if selected != "" {
		t.Errorf("selected = %q, want empty on failure", selected)
	}
	if !strings.Contains(err.Error(), "pw fail") || !strings.Contains(err.Error(), "alsa fail") {
		t.Errorf("error = %v, want both candidate errors", err)
	}
	if snap := f.reg.Snapshot(); snap.SinkPrewarmsFail < 2 {
		t.Errorf("SinkPrewarmsFail = %d, want >= 2 per-attempt failures", snap.SinkPrewarmsFail)
	}
}

func TestPrewarmSinkForEngineExplicitNoFallback(t *testing.T) {
	sinks := map[string]*routeSink{
		"pipewire": {
			name: "pipewire", streamC: true,
			openFn: func(context.Context, apisink.Config) error { return errors.New("pw fail") },
		},
		"alsa": {name: "alsa", streamC: true},
	}
	f := newRouteFixture(t, Defaults{Engine: "eng", OutputModule: "pipewire"}, sinks, nil)
	if _, err := f.d.PrewarmSinkForEngine(t.Context(), "eng", "", pcmFromCaps(prewarmCaps)); err == nil {
		t.Fatal("explicit prewarm failure returned nil")
	}
	if sinks["alsa"].opensCount() != 0 {
		t.Errorf("alsa opens = %d, want 0 (explicit prewarm must not fall back)", sinks["alsa"].opensCount())
	}
}

func TestPrewarmSinkForEngineAutoNoFallbackOnFormatMismatch(t *testing.T) {
	sinks := map[string]*routeSink{
		"pipewire": {name: "pipewire", streamC: false},
		"alsa":     {name: "alsa", streamC: true},
	}
	f := newRouteFixture(t, Defaults{Engine: "eng", OutputModule: AutoOutputModule}, sinks, nil)
	pcm22 := pcmFromCaps(prewarmCaps)
	selected, err := f.d.PrewarmSinkForEngine(t.Context(), "eng", "", pcm22)
	if err != nil || selected != "pipewire" {
		t.Fatalf("initial prewarm = %q, %v; want pipewire, nil", selected, err)
	}

	pcm44 := pcm22
	pcm44.SampleRate = 44100
	selected, err = f.d.PrewarmSinkForEngine(t.Context(), "eng", "", pcm44)
	if err == nil {
		t.Fatal("format-mismatched prewarm succeeded")
	}
	if !errors.Is(err, errFormatMismatchInternal) {
		t.Errorf("error = %v, want errFormatMismatchInternal", err)
	}
	if selected != "" {
		t.Errorf("selected = %q, want empty on format mismatch", selected)
	}
	if sinks["alsa"].opensCount() != 0 {
		t.Errorf("alsa opens = %d, want 0 (auto prewarm must not fall back on format mismatch)", sinks["alsa"].opensCount())
	}
	if snap := f.reg.Snapshot(); len(snap.SinkFallbacks) != 0 {
		t.Errorf("SinkFallbacks = %+v, want none on format mismatch", snap.SinkFallbacks)
	}
	if strings.Contains(f.log.String(), "output module fallback") {
		t.Errorf("unexpected fallback log on format mismatch: %s", f.log.String())
	}
}

func TestPrewarmSinkForEngineAutoNoFallbackOnStuckSink(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseWrite := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseWrite)

	var wroteOnce atomic.Bool
	sinks := map[string]*routeSink{
		"pipewire": {
			name: "pipewire", streamC: true,
			writeFn: func(ctx context.Context, _ apisink.AudioChunk) error {
				if wroteOnce.CompareAndSwap(false, true) {
					close(entered)
					<-release // deliberately ignores ctx to wedge the executor
				}
				return nil
			},
		},
		"alsa": {name: "alsa", streamC: true},
	}
	f := newRouteFixture(t, Defaults{Engine: "eng", OutputModule: AutoOutputModule}, sinks, nil)
	f.d.arbiters["pipewire"].teardownBudget = 50 * time.Millisecond

	events := dispatchtest.NewRecordingEvents(16)
	if err := f.d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: "eng", Voice: "v",
		Text: "hi", Events: events, MessageID: 1,
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("pipewire Write never entered")
	}
	f.d.CancelClient(1) // Sink ignores ctx; wedge timer marks the module stuck.

	deadline := time.Now().Add(2 * time.Second)
	for f.reg.Snapshot().SinkStuckEvents == 0 {
		if time.Now().After(deadline) {
			t.Fatal("pipewire arbiter was never marked stuck")
		}
		time.Sleep(5 * time.Millisecond)
	}

	selected, err := f.d.PrewarmSinkForEngine(t.Context(), "eng", "", pcmFromCaps(prewarmCaps))
	if err == nil {
		t.Fatal("prewarm of stuck module succeeded")
	}
	if !errors.Is(err, ErrSinkStuck) {
		t.Errorf("error = %v, want ErrSinkStuck", err)
	}
	if selected != "" {
		t.Errorf("selected = %q, want empty on stuck sink", selected)
	}
	if sinks["alsa"].opensCount() != 0 {
		t.Errorf("alsa opens = %d, want 0 (auto prewarm must not fall back on stuck sink)", sinks["alsa"].opensCount())
	}
	if snap := f.reg.Snapshot(); len(snap.SinkFallbacks) != 0 {
		t.Errorf("SinkFallbacks = %+v, want none on stuck sink", snap.SinkFallbacks)
	}
	if strings.Contains(f.log.String(), "output module fallback") {
		t.Errorf("unexpected fallback log on stuck sink: %s", f.log.String())
	}

	// Release the wedged op and wait for recovery so cleanup shuts down cleanly.
	releaseWrite()
	deadline = time.Now().Add(3 * time.Second)
	for {
		_, rerr := f.d.PrewarmSinkForEngine(t.Context(), "eng", "", pcmFromCaps(prewarmCaps))
		if rerr == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pipewire arbiter did not recover after releasing wedged write: %v", rerr)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Ensure pcm format used in prewarm tests matches the chunk format.
var _ = apitypes.FormatS16LE

func TestReprobeAutoSinksIgnoresStickyAndMovesSelection(t *testing.T) {
	pwAvail := atomic.Bool{}
	pwProbes := atomic.Int32{}
	alsaProbes := atomic.Int32{}
	sinks := map[string]*routeSink{
		"pipewire": {
			name: "pipewire", streamC: true,
			probeFn: func(context.Context) error {
				pwProbes.Add(1)
				if pwAvail.Load() {
					return nil
				}
				return apisink.ErrUnavailable
			},
		},
		"alsa": {
			name: "alsa", streamC: true,
			probeFn: func(context.Context) error {
				alsaProbes.Add(1)
				return nil
			},
		},
		"null": {name: "null", streamC: true},
	}
	f := newRouteFixture(t, Defaults{Engine: "eng", OutputModule: AutoOutputModule}, sinks, nil)
	f.d.ProbeAutoSinks(t.Context())
	got, err := f.d.OutputCandidates("eng", "")
	if err != nil || len(got) == 0 || got[0] != "alsa" {
		t.Fatalf("boot candidates = %v, %v; want alsa first", got, err)
	}
	if pwProbes.Load() != 1 || alsaProbes.Load() != 1 {
		t.Fatalf("boot probes pw=%d alsa=%d, want 1/1", pwProbes.Load(), alsaProbes.Load())
	}

	// pipewire recovers: a re-probe must start from autoCandidates, not from
	// the sticky alsa choice, or it would stop at alsa again.
	pwAvail.Store(true)
	f.d.ReprobeAutoSinks(t.Context())
	got, err = f.d.OutputCandidates("eng", "")
	if err != nil || len(got) == 0 || got[0] != "pipewire" {
		t.Fatalf("candidates after reprobe = %v, %v; want pipewire first", got, err)
	}
	if pwProbes.Load() != 2 {
		t.Errorf("pipewire probes after reprobe = %d, want 2", pwProbes.Load())
	}
	if alsaProbes.Load() != 1 {
		t.Errorf("alsa probes after reprobe = %d, want 1 (not needed once pipewire is available)", alsaProbes.Load())
	}

	// pipewire goes away again: the next re-probe moves sticky back to alsa.
	pwAvail.Store(false)
	f.d.ReprobeAutoSinks(t.Context())
	got, err = f.d.OutputCandidates("eng", "")
	if err != nil || len(got) == 0 || got[0] != "alsa" {
		t.Fatalf("candidates after second reprobe = %v, %v; want alsa first", got, err)
	}
	if pwProbes.Load() != 3 || alsaProbes.Load() != 2 {
		t.Errorf("probes after second reprobe pw=%d alsa=%d, want 3/2", pwProbes.Load(), alsaProbes.Load())
	}
}

func TestReprobeAutoSinksPrunesStaleStickyWhenNoAutoSource(t *testing.T) {
	pwAvail := atomic.Bool{}
	sinks := map[string]*routeSink{
		"pipewire": {
			name: "pipewire", streamC: true,
			probeFn: func(context.Context) error {
				if pwAvail.Load() {
					return nil
				}
				return apisink.ErrUnavailable
			},
		},
		"alsa": {name: "alsa", streamC: true},
		"null": {name: "null", streamC: true},
	}
	f := newRouteFixture(t, Defaults{Engine: "eng", OutputModule: AutoOutputModule}, sinks, nil)
	f.d.ProbeAutoSinks(t.Context())
	if got, _ := f.d.OutputCandidates("eng", ""); len(got) == 0 || got[0] != "alsa" {
		t.Fatalf("initial candidates = %v, want alsa first", got)
	}

	// A reload that removes all auto sources must drop the old sticky entry.
	if err := f.d.UpdateDefaults(Defaults{Engine: "eng", OutputModule: "null"}); err != nil {
		t.Fatalf("UpdateDefaults(null): %v", err)
	}
	f.d.ReprobeAutoSinks(t.Context())
	pwAvail.Store(true)
	if err := f.d.UpdateDefaults(Defaults{Engine: "eng", OutputModule: AutoOutputModule}); err != nil {
		t.Fatalf("UpdateDefaults(auto): %v", err)
	}
	if got, err := f.d.OutputCandidates("eng", ""); err != nil || len(got) == 0 || got[0] != "pipewire" {
		t.Fatalf("candidates with cleared sticky = %v, %v; want pipewire first", got, err)
	}
}

func TestReprobeAutoSinksLeavesActiveLeaseAndNextRequestReselects(t *testing.T) {
	pwAvail := atomic.Bool{}
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	sinks := map[string]*routeSink{
		"pipewire": {
			name: "pipewire", streamC: true,
			probeFn: func(context.Context) error {
				if pwAvail.Load() {
					return nil
				}
				return apisink.ErrUnavailable
			},
		},
		"alsa": {
			name: "alsa", streamC: true,
			writeFn: func(ctx context.Context, _ apisink.AudioChunk) error {
				startOnce.Do(func() { close(started) })
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
		},
		"null": {name: "null", streamC: true},
	}
	f := newRouteFixture(t, Defaults{Engine: "eng", OutputModule: AutoOutputModule}, sinks, nil)
	f.d.ProbeAutoSinks(t.Context())
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

	events := dispatchtest.NewRecordingEvents(16)
	enqErr := make(chan error, 1)
	go func() {
		enqErr <- f.d.Enqueue(context.Background(), Request{
			ClientID: 1, Priority: types.PriorityText, Engine: "eng", Voice: "v",
			Text: "in flight", Events: events, MessageID: 1,
		})
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("active request never started writing to alsa")
	}

	// pipewire becomes available while an alsa lease is active.
	pwAvail.Store(true)
	f.d.ReprobeAutoSinks(t.Context())
	if got, err := f.d.OutputCandidates("eng", ""); err != nil || len(got) == 0 || got[0] != "pipewire" {
		t.Fatalf("candidates during active lease = %v, %v; want pipewire first", got, err)
	}
	if sinks["pipewire"].opensCount() != 0 {
		t.Errorf("pipewire opens during active alsa lease = %d, want 0 (no mid-utterance switch)", sinks["pipewire"].opensCount())
	}

	releaseOnce.Do(func() { close(release) })
	if err := <-enqErr; err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	deadline := time.After(5 * time.Second)
waitEnd:
	for {
		select {
		case ev := <-events.Ch:
			if ev.Kind == "end" {
				break waitEnd
			}
			if ev.Kind == "error" || ev.Kind == "cancel" {
				t.Fatalf("in-flight request terminal event = %+v, want end", ev)
			}
		case <-deadline:
			t.Fatal("timeout waiting for in-flight request end")
		}
	}
	if sinks["alsa"].writesCount() == 0 {
		t.Error("alsa received no audio for the in-flight request")
	}
	if sinks["pipewire"].opensCount() != 0 {
		t.Errorf("pipewire opens after in-flight completion = %d, want 0 (lease stayed on alsa)", sinks["pipewire"].opensCount())
	}

	// The next request resolves the reselected sticky pipewire candidate.
	ev := enqueueTerminal(t, f.d, Request{ClientID: 2, Engine: "eng", Voice: "v", Text: "next", MessageID: 2})
	if ev.Kind != "end" {
		t.Fatalf("next request event = %+v, want end", ev)
	}
	if sinks["pipewire"].opensCount() != 1 {
		t.Errorf("pipewire opens for next request = %d, want 1", sinks["pipewire"].opensCount())
	}
}
