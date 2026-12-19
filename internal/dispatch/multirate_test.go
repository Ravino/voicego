package dispatch

import (
	"errors"
	"testing"
	"time"

	"voicego/internal/dispatch/dispatchtest"
	"voicego/internal/types"
	apisink "voicego/pkg/api/sink"
)

// TestMultiRateReuseStreamConfigurableSink is the load-bearing regression for
// Variant C (Phase 4.5): heterogeneous-rate engines routed through ONE cached,
// reused sink that reports SupportsStreamConfigurable()=true.
//
// Before Variant C the dispatcher's sink cache pinned a single PCM format
// (including the sample rate) per output module on first open and rejected any
// subsequent different-rate engine with ErrFormatMismatch — so once the sink
// was opened at engine A's rate, switching to a different-rate engine B failed
// and the SPEAK errored. Variant C: a StreamConfigurable sink resamples per
// stream, so the cache pins only the channel count + sample encoding and the
// sink reads the per-utterance input rate off each chunk's Format. ONE open
// handle serves all three rates — no reopen.
//
// We drive three engines at espeak-ng (22050), rhvoice (24000), and piper
// (16000) native rates through the SAME output module, in that order, and
// assert: (1) no format mismatch — every utterance completes begin→end;
// (2) the sink was opened exactly once (reuse, not re-open per rate); (3) the
// sink saw each input rate off the chunk Format in order; (4) each rate
// produced output. RateRecordingPlugin models reuse + the per-stream rate
// change exactly (one instance, opened once, Write per utterance).
func TestMultiRateReuseStreamConfigurableSink(t *testing.T) {
	const outMod = "multirate"

	type phrase struct {
		engineName string
		rate       int
	}
	// Order matters: open at 22050, then switch to 24000, then 16000 — the
	// exact "open at default engine's rate, switch to different-rate engine"
	// path that errored before Variant C.
	phrases := []phrase{
		{"espeak", 22050},
		{"rhvoice", 24000},
		{"piper", 16000},
	}

	router := NewFakeRouter()
	for _, p := range phrases {
		// Each engine streams one PCM chunk tagged with its native rate
		// (Variant C: the per-stream rate rides the chunk Format).
		router.AddEngine(p.engineName, &FakeSynthClient{Chunks: dispatchtest.RateChunks(1, 4, p.rate)})
	}

	plugin := &dispatchtest.RateRecordingPlugin{NameVal: outMod}
	d, err := New(
		router,
		map[string]apisink.Plugin{outMod: plugin},
		map[string]apisink.Config{outMod: {Name: outMod}},
		Defaults{},
		Config{IdleTTL: time.Second},
		dispatchtest.DiscardLogger(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := contextWithTimeout(t, 5*time.Second)
		defer cancel()
		_ = shutdownDispatcher(d, ctx)
	})

	events := dispatchtest.NewRecordingEvents(64)

	for i, p := range phrases {
		if err := d.Enqueue(t.Context(), Request{
			ClientID:  types.ClientID(i + 1),
			Priority:  types.PriorityText,
			Engine:    p.engineName,
			Voice:     "v",
			OutputMod: outMod,
			Text:      "hi",
			Events:    events,
			MessageID: types.MessageID(i + 1),
		}); err != nil {
			t.Fatalf("Enqueue %s @ %d: %v", p.engineName, p.rate, err)
		}
		// Each utterance must complete cleanly: begin then end. An
		// ErrFormatMismatch (the pre-Variant-C bug) would surface as an error
		// event here.
		ev := mustEvent(t, events, 2*time.Second)
		if ev.Kind == "error" {
			t.Fatalf("phrase %d (%s @ %d): got error event %v — Variant C should accept a different-rate engine on a reused StreamConfigurable sink, not mismatch",
				i, p.engineName, p.rate, ev.Err)
		}
		if ev.Kind != "begin" {
			t.Fatalf("phrase %d (%s @ %d): want begin got %+v", i, p.engineName, p.rate, ev)
		}
		if ev := mustEvent(t, events, 2*time.Second); ev.Kind != "end" {
			t.Fatalf("phrase %d (%s @ %d): want end got %+v", i, p.engineName, p.rate, ev)
		}
	}

	// (2) The sink was opened exactly once — the cache reused it across all
	// three rates rather than opening a fresh handle per rate.
	if got := plugin.Opens(); got != 1 {
		t.Fatalf("plugin.Opens=%d want 1 (one open handle per module; reuse across rates)", got)
	}

	// (3) The sink saw each input rate off the chunk Format, in submission order.
	wantRates := []int{22050, 24000, 16000}
	gotRates := plugin.Rates()
	if len(gotRates) != len(wantRates) {
		t.Fatalf("per-utterance rates=%v want %v", gotRates, wantRates)
	}
	for i := range wantRates {
		if gotRates[i] != wantRates[i] {
			t.Fatalf("rate[%d]=%d want %d (full sequence %v)", i, gotRates[i], wantRates[i], gotRates)
		}
	}

	// (4) Each rate produced output — a Write attributed to that stream.
	for _, p := range phrases {
		if n := plugin.WritesForRate(p.rate); n < 1 {
			t.Fatalf("rate %d produced %d writes, want >= 1 (no audio reached the sink for this engine)", p.rate, n)
		}
	}
	if got := plugin.WriteCount(); got != len(phrases) {
		t.Fatalf("total writes=%d want %d (one chunk per phrase)", got, len(phrases))
	}
}

// TestMultiRateReuseNonConfigurableStillMismatches asserts the Phase 2
// behaviour is PRESERVED for sinks that do NOT report
// SupportsStreamConfigurable: a different-rate engine on a reused sink still
// reports ErrFormatMismatch. This is the contract that keeps any backend whose
// single handle cannot retune its input rate correct — the rate relaxation
// applies ONLY to sinks that opt in.
func TestMultiRateReuseNonConfigurableStillMismatches(t *testing.T) {
	const outMod = "rec"
	router := NewFakeRouter().
		AddEngine("a", &FakeSynthClient{Chunks: dispatchtest.RateChunks(1, 4, 22050)}).
		AddEngine("b", &FakeSynthClient{Chunks: dispatchtest.RateChunks(1, 4, 24000)})

	// CountingPlugin is NOT StreamConfigurable.
	plugin := &dispatchtest.CountingPlugin{NameVal: outMod}
	d, err := New(
		router,
		map[string]apisink.Plugin{outMod: plugin},
		map[string]apisink.Config{outMod: {Name: outMod}},
		Defaults{},
		Config{IdleTTL: time.Second},
		dispatchtest.DiscardLogger(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := contextWithTimeout(t, 5*time.Second)
		defer cancel()
		_ = shutdownDispatcher(d, ctx)
	})

	events := dispatchtest.NewRecordingEvents(64)

	// Open at 22050.
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: "a", Voice: "v",
		OutputMod: outMod, Text: "hi", Events: events, MessageID: 1,
	}); err != nil {
		t.Fatalf("Enqueue A: %v", err)
	}
	expectEventKinds(t, events, "begin", "end")

	// Switch to 24000 on the same non-configurable module → mismatch.
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 2, Priority: types.PriorityText, Engine: "b", Voice: "v",
		OutputMod: outMod, Text: "hi", Events: events, MessageID: 2,
	}); err != nil {
		t.Fatalf("Enqueue B: %v", err)
	}
	// begin fires (host-synthesised on first chunk), then the format-mismatch
	// surfaces as an error when the cache rejects the different rate.
	ev := mustEvent(t, events, time.Second)
	if ev.Kind == "begin" {
		ev = mustEvent(t, events, time.Second)
	}
	if ev.Kind != "error" || !errors.Is(ev.Err, ErrFormatMismatch) {
		t.Fatalf("got %+v want error wrapping ErrFormatMismatch (non-configurable sink must still pin rate)", ev)
	}
}
