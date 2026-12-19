// Package dispatchtest provides test doubles used by the
// internal/dispatch test suite. The package lives outside dispatch
// so tests can compose engines/sinks/event-sinks without polluting
// the production import graph.
package dispatchtest

import (
	"context"
	"errors"
	"log/slog"
	"sync"

	"voicego/internal/engine"
	"voicego/internal/types"
	enginev1 "voicego/pkg/api/engine/v1"
	apisink "voicego/pkg/api/sink"
	apitypes "voicego/pkg/api/types"
)

// FakeEngine is a configurable engine.Engine for tests. It produces
// the configured chunks (one at a time) with an optional per-chunk
// gate to deterministically pace synthesis. Each per-request goroutine
// it spawns exits when the caller drains ch or cancels ctx, in line
// with the engine.Engine contract.
type FakeEngine struct {
	NameVal  string
	Caps     engine.EngineCaps
	Chunks   []engine.AudioChunk
	OnSynth  func(req engine.SynthRequest) // called inside Synthesize
	GateChan chan struct{}                 // if non-nil, worker blocks on a recv before each chunk

	mu        sync.Mutex
	synthSeen []engine.SynthRequest
	active    sync.WaitGroup
}

// NewFakeEngine returns a FakeEngine with the given name and PCM
// characteristics, no chunks, and no gating.
func NewFakeEngine(name string, caps engine.EngineCaps) *FakeEngine {
	if caps.SampleRate == 0 {
		caps.SampleRate = 22050
		caps.Channels = 1
		caps.SampleFormat = engine.FormatS16LE
		caps.Reentrant = true
	}
	return &FakeEngine{NameVal: name, Caps: caps}
}

// Name implements engine.Engine.
func (e *FakeEngine) Name() string { return e.NameVal }

// Init implements engine.Engine.
func (e *FakeEngine) Init(context.Context) error { return nil }

// Close waits for any active Synthesize goroutines to exit then
// returns nil. Tests call Close before assertions to avoid goleak
// false positives.
func (e *FakeEngine) Close() error {
	e.active.Wait()
	return nil
}

// Languages implements engine.Engine.
func (e *FakeEngine) Languages(context.Context) ([]string, error) {
	return []string{"und"}, nil
}

// Voices implements engine.Engine.
func (e *FakeEngine) Voices(context.Context, string) ([]engine.Voice, error) {
	return []engine.Voice{{Name: "fake"}}, nil
}

// ParamBounds implements engine.Engine.
func (e *FakeEngine) ParamBounds() engine.ParamBounds {
	return engine.ParamBounds{
		Rate:   engine.Range{Min: 0, Max: 100},
		Pitch:  engine.Range{Min: 0, Max: 100},
		Volume: engine.Range{Min: 0, Max: 100},
	}
}

// Normalize implements engine.Engine; returns the request unchanged.
func (e *FakeEngine) Normalize(req engine.SynthRequest) engine.SynthRequest {
	return req
}

// Capabilities implements engine.Engine.
func (e *FakeEngine) Capabilities() engine.EngineCaps { return e.Caps }

// Synthesize spawns one goroutine that writes the configured chunks
// to a synchronous chan and closes it on completion. Owner: caller of
// Synthesize. Stop: ctx cancellation OR all chunks delivered.
// Observation point: the for loop inside the goroutine.
func (e *FakeEngine) Synthesize(ctx context.Context, req engine.SynthRequest) (<-chan engine.AudioChunk, error) {
	e.mu.Lock()
	e.synthSeen = append(e.synthSeen, req)
	if e.OnSynth != nil {
		e.OnSynth(req)
	}
	chunks := make([]engine.AudioChunk, len(e.Chunks))
	copy(chunks, e.Chunks)
	gate := e.GateChan
	e.mu.Unlock()

	out := make(chan engine.AudioChunk)
	e.active.Add(1)
	go func() {
		defer e.active.Done()
		defer close(out)
		for _, c := range chunks {
			if gate != nil {
				select {
				case <-gate:
				case <-ctx.Done():
					return
				}
			}
			select {
			case out <- c:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}

// SynthCount returns how many times Synthesize has been called.
func (e *FakeEngine) SynthCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.synthSeen)
}

// BlockingEngine is an engine.Engine whose Synthesize blocks until
// the test releases it via Release. Useful for filling the triple's
// bounded buffer while exactly one request is in flight.
type BlockingEngine struct {
	FakeEngine
	release chan struct{}
}

// NewBlockingEngine returns a BlockingEngine whose Synthesize blocks
// on the first chunk until Release is called.
func NewBlockingEngine(name string) *BlockingEngine {
	be := &BlockingEngine{
		FakeEngine: *NewFakeEngine(name, engine.EngineCaps{
			SampleRate: 22050, Channels: 1, SampleFormat: engine.FormatS16LE, Reentrant: true,
		}),
		release: make(chan struct{}),
	}
	be.FakeEngine.Chunks = []engine.AudioChunk{{PCM: []byte{0, 0}}}
	be.FakeEngine.GateChan = be.release
	return be
}

// Release allows exactly one queued Synthesize chunk to proceed.
func (b *BlockingEngine) Release() { b.release <- struct{}{} }

// ReleaseAll closes the release chan so all pending and future
// Synthesize calls proceed without further blocking. Idempotent.
func (b *BlockingEngine) ReleaseAll() {
	defer func() { _ = recover() }()
	close(b.release)
}

// RecordingSink records every Write/Drain/Close for assertions. In v2 the
// pkg/api/sink.Plugin is both the factory and the stateful sink, so
// RecordingSink is embedded in CountingPlugin (the plugin records into it).
// Concurrent callers serialise on its mutex; per-triple workers already
// serialise per-sink so this matches production semantics.
type RecordingSink struct {
	mu        sync.Mutex
	Writes    [][]byte
	Drained   int
	Cancelled int
	Closed    int
	// writeCount counts Write calls even when DiscardWrites is set.
	writeCount int
	// DiscardWrites skips copying/retaining PCM payloads (still counts Write
	// calls). Used by steady-state benchmarks so the test sink does not grow
	// unboundedly and dominate GC/alloc measurements.
	DiscardWrites bool
}

func (r *RecordingSink) record(ctx context.Context, pcm []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	r.writeCount++
	if r.DiscardWrites {
		return nil
	}
	cp := make([]byte, len(pcm))
	copy(cp, pcm)
	r.Writes = append(r.Writes, cp)
	return nil
}

func (r *RecordingSink) drain() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Drained++
	return nil
}

func (r *RecordingSink) cancel() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Cancelled++
	return nil
}

// CancelCount returns the number of recorded Cancel calls. Used by tests
// asserting the dispatcher's streamCancelled path tore down the sink
// (BUG 1 fix, 2026-06-04).
func (r *RecordingSink) CancelCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.Cancelled
}

func (r *RecordingSink) close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Closed++
	return nil
}

// WriteCount returns the number of recorded Write calls.
func (r *RecordingSink) WriteCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.writeCount != 0 || r.DiscardWrites {
		return r.writeCount
	}
	return len(r.Writes)
}

// CountingPlugin is a pkg/api/sink.Plugin that counts Open calls and records
// Write/Drain/Close into its embedded RecordingSink. It is NOT
// StreamConfigurable, so it preserves the Phase 2 rate-pinning behaviour (a
// different-rate engine on a reused sink still mismatches). Used to assert
// sink-reuse behaviour.
type CountingPlugin struct {
	NameVal string
	Sink    *RecordingSink
	WantFmt *apitypes.PCMFormat // if non-nil, Open errors on mismatch

	mu       sync.Mutex
	opens    int
	achieved apisink.AchievedParams
}

// Info implements pkg/api/sink.Plugin.
func (p *CountingPlugin) Info() apisink.Info {
	p.mu.Lock()
	defer p.mu.Unlock()
	return apisink.Info{Name: p.NameVal, Achieved: p.achieved}
}

// SupportsStreamConfigurable implements pkg/api/sink.Plugin. CountingPlugin
// pins its open-time rate (Phase 2 behaviour), so it is NOT configurable.
func (p *CountingPlugin) SupportsStreamConfigurable() bool { return false }

// Open implements pkg/api/sink.Plugin. Increments the open counter and records
// the achieved geometry (mirrors the request, the null sink's honest "no
// backend" answer). Errors if WantFmt is set and the request doesn't match.
func (p *CountingPlugin) Open(_ context.Context, cfg apisink.Config) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.WantFmt != nil && *p.WantFmt != cfg.Format {
		return errors.New("dispatchtest: unexpected PCM format")
	}
	p.opens++
	if p.Sink == nil {
		p.Sink = &RecordingSink{}
	}
	p.achieved = apisink.AchievedParams{SampleRate: cfg.Format.SampleRate, Channels: cfg.Format.Channels}
	return nil
}

// Write implements pkg/api/sink.Plugin.
func (p *CountingPlugin) Write(ctx context.Context, chunk apisink.AudioChunk) error {
	return p.Sink.record(ctx, chunk.PCM)
}

// Drain implements pkg/api/sink.Plugin.
func (p *CountingPlugin) Drain(context.Context) error { return p.Sink.drain() }

// Cancel implements pkg/api/sink.Plugin. Records the call so tests can
// assert the dispatcher's streamCancelled path tore down the sink (BUG 1
// fix, 2026-06-04).
func (p *CountingPlugin) Cancel(context.Context) error { return p.Sink.cancel() }

// Close implements pkg/api/sink.Plugin.
func (p *CountingPlugin) Close() error {
	if p.Sink == nil {
		return nil
	}
	return p.Sink.close()
}

// Opens returns the recorded Open call count.
func (p *CountingPlugin) Opens() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.opens
}

// RecordedSink returns the embedded RecordingSink.
func (p *CountingPlugin) RecordedSink() *RecordingSink {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.Sink
}

var _ apisink.Plugin = (*CountingPlugin)(nil)

// RateRecordingPlugin is a StreamConfigurable pkg/api/sink.Plugin that records
// the per-utterance INPUT rate seen on each new stream (off the chunk Format)
// plus the writes attributed to each rate. It models the Variant C reuse +
// per-stream rate change exactly: ONE instance, opened once, reused across
// heterogeneous-rate utterances. Used by the multi-rate regression test.
type RateRecordingPlugin struct {
	NameVal string

	mu        sync.Mutex
	opens     int
	achieved  apisink.AchievedParams
	rates     []int       // input rate seen at the start of each utterance
	writes    map[int]int // writes per input rate
	curRate   int         // rate of the in-flight utterance
	streaming bool        // a stream is in flight (between first Write and Drain)
	totalW    int
}

// Info implements pkg/api/sink.Plugin.
func (p *RateRecordingPlugin) Info() apisink.Info {
	p.mu.Lock()
	defer p.mu.Unlock()
	return apisink.Info{
		Name:     p.NameVal,
		Caps:     apisink.Caps{StreamConfigurable: true},
		Achieved: p.achieved,
	}
}

// SupportsStreamConfigurable implements pkg/api/sink.Plugin.
func (p *RateRecordingPlugin) SupportsStreamConfigurable() bool { return true }

// Open implements pkg/api/sink.Plugin (one open handle reused across rates).
func (p *RateRecordingPlugin) Open(_ context.Context, cfg apisink.Config) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.opens++
	if p.writes == nil {
		p.writes = map[int]int{}
	}
	// The device is opened at the device rate (cfg.Format); the achieved rate
	// mirrors it. Per-utterance input rates arrive via the chunk Format.
	p.achieved = apisink.AchievedParams{SampleRate: cfg.Format.SampleRate, Channels: cfg.Format.Channels}
	return nil
}

// Write implements pkg/api/sink.Plugin. On the first chunk of a new utterance
// it records the chunk's input rate (the per-stream rate the sink resamples
// from), then attributes the write to that rate.
func (p *RateRecordingPlugin) Write(_ context.Context, chunk apisink.AudioChunk) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.streaming {
		p.curRate = chunk.Format.SampleRate
		p.rates = append(p.rates, p.curRate)
		p.streaming = true
	}
	p.writes[p.curRate]++
	p.totalW++
	return nil
}

// Drain implements pkg/api/sink.Plugin (ends the utterance).
func (p *RateRecordingPlugin) Drain(context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.streaming = false
	return nil
}

// Cancel implements pkg/api/sink.Plugin. Mirrors Drain for state purposes:
// the next Write is treated as a fresh stream so the rate-recording stays
// faithful to the production sink semantics under cancel (BUG 1 fix,
// 2026-06-04).
func (p *RateRecordingPlugin) Cancel(context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.streaming = false
	return nil
}

// Close implements pkg/api/sink.Plugin.
func (p *RateRecordingPlugin) Close() error { return nil }

// Opens returns the recorded Open count.
func (p *RateRecordingPlugin) Opens() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.opens
}

// Rates returns the per-utterance input rates seen, in submission order.
func (p *RateRecordingPlugin) Rates() []int {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]int, len(p.rates))
	copy(out, p.rates)
	return out
}

// WritesForRate returns how many writes were attributed to the given input rate.
func (p *RateRecordingPlugin) WritesForRate(rate int) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.writes[rate]
}

// WriteCount returns the total writes across all rates.
func (p *RateRecordingPlugin) WriteCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.totalW
}

var _ apisink.Plugin = (*RateRecordingPlugin)(nil)

// Event is a normalised representation of one EventSink callback.
type Event struct {
	Kind      string
	MessageID types.MessageID
	Mark      string
	Err       error
}

// RecordingEvents is an EventSink that records every callback into a
// buffered channel. Reads via NextEvent are deterministic test waits;
// the chan capacity is large enough that handlers never block.
type RecordingEvents struct {
	Ch chan Event
}

// NewRecordingEvents returns an empty event recorder with capacity cap.
func NewRecordingEvents(cap int) *RecordingEvents {
	return &RecordingEvents{Ch: make(chan Event, cap)}
}

// OnBegin implements EventSink.
func (r *RecordingEvents) OnBegin(id types.MessageID) {
	r.Ch <- Event{Kind: "begin", MessageID: id}
}

// OnEnd implements EventSink.
func (r *RecordingEvents) OnEnd(id types.MessageID) {
	r.Ch <- Event{Kind: "end", MessageID: id}
}

// OnCancel implements EventSink.
func (r *RecordingEvents) OnCancel(id types.MessageID) {
	r.Ch <- Event{Kind: "cancel", MessageID: id}
}

// OnIndexMark implements EventSink.
func (r *RecordingEvents) OnIndexMark(id types.MessageID, name string) {
	r.Ch <- Event{Kind: "mark", MessageID: id, Mark: name}
}

// OnError implements EventSink.
func (r *RecordingEvents) OnError(id types.MessageID, err error) {
	r.Ch <- Event{Kind: "error", MessageID: id, Err: err}
}

// DiscardLogger returns a slog logger that drops every record.
func DiscardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

// ---- Phase 4.4 plugin-routing chunk constructors (engine proto only) ----
// The dispatch.Router / SynthClient / SynthStream FAKES live in the white-box
// dispatch test package (routerfakes_test.go) to avoid an import cycle; these
// proto-chunk builders carry no dispatch dependency and are shared by tests.

// SilenceChunks returns n S16LE/22050 silence PCM chunks of size bytes.
func SilenceChunks(n, size int) []*enginev1.AudioChunk {
	out := make([]*enginev1.AudioChunk, n)
	for i := range out {
		out[i] = &enginev1.AudioChunk{
			Pcm:        make([]byte, size),
			SampleRate: 22050,
			Channels:   1,
			Format:     enginev1.PCMFormat_PCM_S16LE,
		}
	}
	return out
}

// RateChunks returns n S16LE PCM chunks of size bytes, each tagged with the
// given sample rate (Variant C: the per-stream input rate rides each chunk).
// Used by the multi-rate reuse regression to drive heterogeneous-rate
// utterances through one cached StreamConfigurable sink.
func RateChunks(n, size, rate int) []*enginev1.AudioChunk {
	out := make([]*enginev1.AudioChunk, n)
	for i := range out {
		out[i] = &enginev1.AudioChunk{
			Pcm:        make([]byte, size),
			SampleRate: uint32(rate),
			Channels:   1,
			Format:     enginev1.PCMFormat_PCM_S16LE,
		}
	}
	return out
}

// MarkChunk returns an event-only AudioChunk carrying an IndexMark.
func MarkChunk(name string) *enginev1.AudioChunk {
	return &enginev1.AudioChunk{Event: &enginev1.AudioChunk_Mark{Mark: &enginev1.IndexMark{Name: name}}}
}

// PCMWithMark returns one AudioChunk carrying both PCM and an IndexMark, as a
// real engine emits a mark co-located with the PCM it follows (§2.4).
func PCMWithMark(size int, mark string) *enginev1.AudioChunk {
	return &enginev1.AudioChunk{
		Pcm:        make([]byte, size),
		SampleRate: 22050,
		Channels:   1,
		Format:     enginev1.PCMFormat_PCM_S16LE,
		Event:      &enginev1.AudioChunk_Mark{Mark: &enginev1.IndexMark{Name: mark}},
	}
}

// Chunks is a small variadic constructor for a chunk slice.
func Chunks(cs ...*enginev1.AudioChunk) []*enginev1.AudioChunk { return cs }
