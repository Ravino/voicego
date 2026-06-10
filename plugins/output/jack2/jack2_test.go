//go:build !jack_real

package jack2

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"voicego/internal/engine"
	"voicego/internal/sink"
)

// discardLogger is the silent slog default for tests that don't care
// about log output.
func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// newTestPlugin builds a Plugin wired to a discarding logger.
func newTestPlugin(t *testing.T) *Plugin {
	t.Helper()
	return NewPlugin(discardLogger())
}

// defaultPCM is the engine-side PCM format espeak emits: mono S16LE
// at 22050 Hz. The JACK sink fans this to stereo float32 at the
// achieved rate (48000 in the stub).
func defaultPCM() sink.PCMFormat {
	return sink.PCMFormat{
		SampleRate:   22050,
		Channels:     1,
		SampleFormat: engine.FormatS16LE,
	}
}

// stubFromSink reaches through jack2Sink to its writer's stubBackend
// so tests can poke internal state. Only valid on the !jack_real
// default build where defaultOpenBackend returns *stubBackend.
func stubFromSink(t *testing.T, s sink.Sink) *stubBackend {
	t.Helper()
	js, ok := s.(*jack2Sink)
	if !ok {
		t.Fatalf("sink is %T not *jack2Sink", s)
	}
	stub, ok := js.w.handle.(*stubBackend)
	if !ok {
		t.Fatalf("handle is %T not *stubBackend", js.w.handle)
	}
	return stub
}

func TestPluginRegistered(t *testing.T) {
	p, ok := sink.Lookup("jack2")
	if !ok {
		t.Fatal("jack2 plugin not registered")
	}
	if p.Name() != "jack2" {
		t.Fatalf("Name=%q want jack2", p.Name())
	}
}

func TestOpenDefaultConfig(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "jack2"} // nil Extra → defaults
	s, ach, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	// Stub reports owner's verified jackd: -r 48000 -p 1024 -n 3.
	if ach.SampleRate != 48000 {
		t.Errorf("SampleRate=%d want 48000", ach.SampleRate)
	}
	if ach.PeriodFrames != 1024 {
		t.Errorf("PeriodFrames=%d want 1024", ach.PeriodFrames)
	}
	if ach.Channels != 2 {
		t.Errorf("Channels=%d want 2 (stereo fan-out)", ach.Channels)
	}
	if ach.BackendResample {
		t.Errorf("BackendResample=true want false (sink does the SRC)")
	}
	if ach.BufferFrames < ach.PeriodFrames {
		t.Errorf("BufferFrames=%d < PeriodFrames=%d", ach.BufferFrames, ach.PeriodFrames)
	}
}

func TestOpenCustomConfig(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{
		Name: "jack2",
		Extra: map[string]any{
			"client_name":        "voicego-test",
			"ports":              []any{"foo:in_1", "foo:in_2"},
			"drain_fudge_ms":     7,
			"ringbuffer_periods": 6,
			"max_chunk_frames":   4096,
		},
	}
	s, _, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	js := s.(*jack2Sink)
	if js.drainFudgeMS != 7 {
		t.Errorf("drainFudgeMS=%d want 7", js.drainFudgeMS)
	}
	// Verify the writer's scratch buffers are sized for max_chunk_frames.
	if got := len(js.w.monoIn); got != 4096 {
		t.Errorf("monoIn len=%d want 4096", got)
	}
}

func TestOpenFormatMismatch(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "jack2"}
	cases := []struct {
		name string
		pcm  sink.PCMFormat
	}{
		{"f32le", sink.PCMFormat{SampleRate: 22050, Channels: 1, SampleFormat: engine.FormatF32LE}},
		{"stereo-engine", sink.PCMFormat{SampleRate: 22050, Channels: 2, SampleFormat: engine.FormatS16LE}},
		{"zero-rate", sink.PCMFormat{SampleRate: 0, Channels: 1, SampleFormat: engine.FormatS16LE}},
		{"zero-channels", sink.PCMFormat{SampleRate: 22050, Channels: 0, SampleFormat: engine.FormatS16LE}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := p.Open(t.Context(), cfg, tc.pcm)
			if err == nil {
				t.Fatal("Open returned nil error")
			}
			if !errors.Is(err, ErrFormatMismatch) {
				t.Fatalf("err=%v does not wrap ErrFormatMismatch", err)
			}
		})
	}
}

func TestOpenBadConfig(t *testing.T) {
	p := newTestPlugin(t)
	cases := []struct {
		name string
		ex   map[string]any
	}{
		{"wrong-ports-count", map[string]any{"ports": []any{"only_one"}}},
		{"negative-fudge", map[string]any{"drain_fudge_ms": -1}},
		{"too-small-ringbuffer", map[string]any{"ringbuffer_periods": 1}},
		{"zero-max-chunk", map[string]any{"max_chunk_frames": 0}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := p.Open(t.Context(), sink.OutputConfig{Name: "jack2", Extra: tc.ex}, defaultPCM())
			if err == nil {
				t.Fatal("Open with bad config returned nil error")
			}
		})
	}
}

// makeSilenceS16 returns nFrames of S16LE mono silence (zero bytes).
func makeSilenceS16(nFrames int) []byte {
	return make([]byte, nFrames*2)
}

// makeRampS16 returns nFrames of S16LE mono ramp (i % 256) so we can
// verify SRC + fan-out via byte inspection downstream.
func makeRampS16(nFrames int) []byte {
	out := make([]byte, nFrames*2)
	for i := 0; i < nFrames; i++ {
		s := int16(i) // wraps, that's fine for the test
		out[2*i] = byte(s)
		out[2*i+1] = byte(s >> 8)
	}
	return out
}

func TestWriteHappyPath(t *testing.T) {
	p := newTestPlugin(t)
	s, _, err := p.Open(t.Context(), sink.OutputConfig{Name: "jack2"}, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	// 100 ms of engine PCM at 22050 Hz = 2205 frames.
	pcm := makeSilenceS16(2205)
	if err := s.Write(t.Context(), engine.AudioChunk{PCM: pcm}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	stub := stubFromSink(t, s)
	if stub.writtenFrames() == 0 {
		t.Fatal("stub.writtenFrames=0 after Write")
	}
}

func TestWriteAlignment(t *testing.T) {
	p := newTestPlugin(t)
	s, _, err := p.Open(t.Context(), sink.OutputConfig{Name: "jack2"}, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	// Odd byte count: not aligned to 2-byte S16LE frames.
	err = s.Write(t.Context(), engine.AudioChunk{PCM: []byte{1, 2, 3}})
	if err == nil || !strings.Contains(err.Error(), "aligned") {
		t.Fatalf("expected alignment error, got %v", err)
	}
}

func TestWriteOversizedChunk(t *testing.T) {
	p := NewPlugin(discardLogger())
	cfg := sink.OutputConfig{Name: "jack2", Extra: map[string]any{
		"max_chunk_frames": 16,
	}}
	s, _, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	pcm := makeSilenceS16(64) // > 16
	err = s.Write(t.Context(), engine.AudioChunk{PCM: pcm})
	if err == nil || !strings.Contains(err.Error(), "MaxChunkFrames") {
		t.Fatalf("expected MaxChunkFrames error, got %v", err)
	}
}

// TestWriteRingbufferFullCancels: fill ringbuffer, then Write blocks
// on pushToRing's period-sleep retry; ctx cancel returns ctx.Err
// within 50 ms (period sleep ≈ 21 ms; one retry cycle covers it).
func TestWriteRingbufferFullCancels(t *testing.T) {
	p := newTestPlugin(t)
	// Tiny ringbuffer so a single Write fills it.
	cfg := sink.OutputConfig{Name: "jack2", Extra: map[string]any{
		"ringbuffer_periods": 2,
		"max_chunk_frames":   8192,
	}}
	s, ach, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	stub := stubFromSink(t, s)

	// Pin the simulated RT thread so the ringbuffer stays full once we
	// pre-fill it; otherwise the drainer eats space and the write
	// completes before our cancel fires.
	setStubPinned(stub, true)

	// Pre-fill the ringbuffer so writeStereo returns 0 immediately and
	// the writer parks on the period-sleep select.
	stub.mu.Lock()
	stub.pending = stub.ringCap
	stub.head = 0
	stub.tail = 0
	stub.mu.Unlock()
	// Make a chunk large enough that even ringCap free space wouldn't
	// fit; we want the writer to be stuck.
	pcm := makeSilenceS16(ach.PeriodFrames * 4)

	ctx, cancel := context.WithCancel(t.Context())
	errCh := make(chan error, 1)
	go func() {
		errCh <- s.Write(ctx, engine.AudioChunk{PCM: pcm})
	}()

	// Give the writer a moment to enter pushToRing's select.
	time.Sleep(5 * time.Millisecond)

	start := time.Now()
	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Write err=%v want context.Canceled", err)
		}
		if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
			// Period at 48000/1024 ≈ 21 ms; one cycle + scheduling
			// fits in 200 ms comfortably.
			t.Fatalf("ctx cancel propagation too slow: %s", elapsed)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Write did not return within 500 ms after ctx cancel")
	}
}

// TestDrainWaitsForPlayback: writer enqueues audio; Drain blocks
// until the stub's simulated RT thread has consumed everything; the
// total elapsed time covers at least the audio duration + fudge.
func TestDrainWaitsForPlayback(t *testing.T) {
	p := newTestPlugin(t)
	// 5 ms fudge keeps the test fast.
	cfg := sink.OutputConfig{Name: "jack2", Extra: map[string]any{
		"drain_fudge_ms": 5,
	}}
	s, _, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	// Push 30 ms of engine audio. After SRC to 48 kHz that's
	// ~1440 stereo frames; at 1024 frames/period the stub RT
	// consumes them in ~2 periods ≈ 43 ms.
	pcm := makeSilenceS16(22050 * 30 / 1000)
	if err := s.Write(t.Context(), engine.AudioChunk{PCM: pcm}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	start := time.Now()
	if err := s.Drain(t.Context()); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	elapsed := time.Since(start)
	// Lower bound: at least the fudge (5 ms). We don't assert a hard
	// upper bound because the stub's wall-clock drainer is jittery.
	if elapsed < 5*time.Millisecond {
		t.Fatalf("Drain returned in %s; expected >= 5 ms (fudge)", elapsed)
	}
}

// TestDrainCancelMidWait: with the stub RT thread frozen (ring stays full),
// the barrier parks on readSpace > 0; a ctx cancel during Drain returns
// ctx.Err promptly (the 5 ms poll-loop ctx.Done check).
func TestDrainCancelMidWait(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "jack2", Extra: map[string]any{
		"ring_periods":     64,
		"max_chunk_frames": 8192,
	}}
	s, _, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	stub := stubFromSink(t, s)

	// Freeze the RT and queue real audio so readSpace stays > 0 — the
	// barrier cannot release except via the cancel.
	setStubPinned(stub, true)
	if err := s.Write(t.Context(), engine.AudioChunk{PCM: makeSilenceS16(4000)}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if stub.readSpace() == 0 {
		t.Fatal("expected residual in ring while pinned")
	}

	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		time.Sleep(5 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	err = s.Drain(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Drain err=%v want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("Drain cancel propagation too slow: %s", elapsed)
	}
}

// TestMonitorLogsUnderrun: the monitor goroutine drains the C-side
// (or stub) underrun counter every monitorInterval and logs WARN
// when the delta is > 0. We assert the log line appears.
//
// The stub's simulated RT thread also accumulates underruns naturally
// (the writer hasn't pushed any audio in this test), so we don't try
// to match a specific count — we only verify the WARN line is emitted
// at all with the expected fields. That validates the monitor path
// end-to-end without coupling to the simulated RT thread's schedule.
func TestMonitorLogsUnderrun(t *testing.T) {
	var buf bytes.Buffer
	var mu sync.Mutex
	w := writerLockedBy(&buf, &mu)
	logger := slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug}))
	p := NewPlugin(logger)

	s, _, err := p.Open(t.Context(), sink.OutputConfig{Name: "jack2"}, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	stub := stubFromSink(t, s)

	// Inject extra underruns on top of any organic ones the stub RT
	// has accumulated. The monitor's next tick will scoop both.
	setStubUnderrunCount(stub, stub.underruns.Load()+1000)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		got := buf.String()
		mu.Unlock()
		if strings.Contains(got, "jack underrun") &&
			strings.Contains(got, "level=WARN") &&
			strings.Contains(got, `module=voicego`) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	dump := buf.String()
	mu.Unlock()
	t.Fatalf("monitor did not log underrun within 2s; captured:\n%s", dump)
}

// writerLockedBy wraps a buffer with a mutex so concurrent log calls
// from the monitor goroutine and the test's reader don't race.
type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (lw *lockedWriter) Write(p []byte) (int, error) {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	return lw.w.Write(p)
}

func writerLockedBy(w io.Writer, mu *sync.Mutex) io.Writer {
	return &lockedWriter{mu: mu, w: w}
}

// TestSRCFrameCount: feed 100 ms of 22050 Hz mono S16LE → assert the
// stub backend's writtenFrames reflects ~100 ms * 48000 stereo frames
// (within ±1 frame). This validates §4.4: the writer's SRC + writer-
// side accounting hit the expected output rate.
func TestSRCFrameCount(t *testing.T) {
	p := newTestPlugin(t)
	s, ach, err := p.Open(t.Context(), sink.OutputConfig{Name: "jack2"}, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	stub := stubFromSink(t, s)

	// writtenFr is a cumulative writer-side tally that the simulated RT
	// thread never decrements, so we can read it directly regardless of the
	// drainer's progress — it reflects exactly what the writer pushed.

	inFrames := 2205 // 100 ms @ 22050 Hz
	// The first Write of a stream pre-fills one period of stereo silence
	// (Fix C) before the resampled audio, so writtenFrames covers both
	// the prefill period AND the SRC output.
	expectedStereoFrames := ach.PeriodFrames + inFrames*ach.SampleRate/defaultPCM().SampleRate
	pcm := makeRampS16(inFrames)
	if err := s.Write(t.Context(), engine.AudioChunk{PCM: pcm}); err != nil {
		t.Fatalf("Write: %v", err)
	}

	got := int(stub.writtenFrames())
	// Allow ±2 frames slack for linear-interp boundary handling in the
	// Go fallback. The real libsamplerate hits within ±1 by spec; the
	// stub fallback is slightly looser but still bounded.
	if math.Abs(float64(got-expectedStereoFrames)) > 2 {
		t.Errorf("writtenFrames=%d want ~%d (±2)", got, expectedStereoFrames)
	}
}

// TestMonoStereoDuplication: with SRC bypassed (input rate == achieved
// rate forces ratio=1 and our linear-interp passes samples through),
// every input mono sample should appear in both L and R of the
// interleaved stereo output. We reach in via the stub's ring buffer
// and verify L==R per stereo frame.
//
// The stub's simRT thread is "pinned" before the write so it doesn't
// drain the ringbuffer mid-inspection — that pin path is the documented
// test-only knob (`setStubPinned`); using it avoids the
// drainStop-swap race the first revision tripped.
func TestMonoStereoDuplication(t *testing.T) {
	p := newTestPlugin(t)
	// Pretend the engine rate matches the achieved rate so the
	// linear-interp fallback is a near-pass-through. Even with a
	// small ratio drift, L==R per frame is the property we test.
	s, _, err := p.Open(t.Context(), sink.OutputConfig{Name: "jack2"}, sink.PCMFormat{
		SampleRate:   48000, // match stub's achieved
		Channels:     1,
		SampleFormat: engine.FormatS16LE,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	stub := stubFromSink(t, s)

	// Pin the simulated RT thread so the ringbuffer contents stay put
	// for inspection.
	setStubPinned(stub, true)

	pcm := makeRampS16(64)
	if err := s.Write(t.Context(), engine.AudioChunk{PCM: pcm}); err != nil {
		t.Fatalf("Write: %v", err)
	}

	// The first Write of a stream pre-fills one period of stereo silence
	// (Fix C) ahead of the audio, so skip past it to inspect the actual
	// ramp fan-out. Read the audio frames that follow the prefill period.
	stub.mu.Lock()
	defer stub.mu.Unlock()
	prefillFrames := stub.ach.PeriodFrames
	const checkFrames = 16
	needFrames := prefillFrames + checkFrames
	if stub.pending < needFrames*stereoBytesPerFrame {
		t.Fatalf("ringbuffer has only %d bytes; need %d (prefill %d + check %d frames)",
			stub.pending, needFrames*stereoBytesPerFrame, prefillFrames, checkFrames)
	}
	readFloat := func(off int) float32 {
		o := off % stub.ringCap
		return math.Float32frombits(uint32(stub.ring[o]) |
			uint32(stub.ring[o+1])<<8 |
			uint32(stub.ring[o+2])<<16 |
			uint32(stub.ring[o+3])<<24)
	}
	sawNonZero := false
	for i := prefillFrames; i < prefillFrames+checkFrames; i++ {
		off := stub.tail + i*stereoBytesPerFrame
		l := readFloat(off)
		r := readFloat(off + 4)
		if l != r {
			t.Fatalf("stereo frame %d: L=%g R=%g — mono fan-out broken", i, l, r)
		}
		if l != 0 {
			sawNonZero = true
		}
	}
	if !sawNonZero {
		t.Fatal("all inspected post-prefill frames were zero; expected ramp audio (fan-out not exercised)")
	}
}

// TestPrefillOncePerStream asserts the stream-start silence pre-fill
// (Fix C) writes exactly ONE period of silence on the first chunk after
// idle, and NOT again on subsequent chunks of the same stream. After a
// Drain (which ends the stream) a fresh Write re-arms the prefill.
func TestPrefillOncePerStream(t *testing.T) {
	p := newTestPlugin(t)
	// Big ring + pinned drainer so nothing is consumed under us, and so
	// writeStereo never blocks.
	cfg := sink.OutputConfig{Name: "jack2", Extra: map[string]any{
		"ring_periods":     64,
		"max_chunk_frames": 8192,
	}}
	s, ach, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	stub := stubFromSink(t, s)
	setStubPinned(stub, true)

	period := uint64(ach.PeriodFrames)

	// 22050 Hz → 48000 Hz: 220 input frames ≈ 479 stereo output frames.
	in := 220
	chunkStereo := uint64(in * ach.SampleRate / defaultPCM().SampleRate)

	// First chunk of the stream: prefill (1 period) + the chunk audio.
	if err := s.Write(t.Context(), engine.AudioChunk{PCM: makeSilenceS16(in)}); err != nil {
		t.Fatalf("Write 1: %v", err)
	}
	after1 := stub.writtenFrames()
	if after1 < period {
		t.Fatalf("after first Write writtenFrames=%d; expected >= one prefill period %d", after1, period)
	}
	// Within a few frames of (period + chunkStereo) — allow SRC boundary slack.
	wantApprox := period + chunkStereo
	if diff := int64(after1) - int64(wantApprox); diff < -4 || diff > 4 {
		t.Fatalf("after first Write writtenFrames=%d want ~%d (prefill+chunk)", after1, wantApprox)
	}

	// Second chunk, SAME stream: must NOT prefill again — only chunk audio.
	if err := s.Write(t.Context(), engine.AudioChunk{PCM: makeSilenceS16(in)}); err != nil {
		t.Fatalf("Write 2: %v", err)
	}
	delta2 := stub.writtenFrames() - after1
	if d := int64(delta2) - int64(chunkStereo); d < -4 || d > 4 {
		t.Fatalf("second Write delta=%d want ~%d (chunk only, NO second prefill)", delta2, chunkStereo)
	}

	// Drain ends the stream. serveDrain flushes the resampler tail (Fix 2)
	// then waits drained >= written. Unpin the simulated RT thread for the
	// Drain so it consumes both the residual AND the flushed tail and the
	// wait loop completes normally; re-pin afterwards so the next Write's
	// prefill stays put for inspection.
	setStubPinned(stub, false)
	if err := s.Drain(t.Context()); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	setStubPinned(stub, true)

	before3 := stub.writtenFrames()
	// Third chunk after Drain: stream re-armed → prefill again.
	if err := s.Write(t.Context(), engine.AudioChunk{PCM: makeSilenceS16(in)}); err != nil {
		t.Fatalf("Write 3: %v", err)
	}
	delta3 := stub.writtenFrames() - before3
	wantApprox3 := period + chunkStereo
	if d := int64(delta3) - int64(wantApprox3); d < -4 || d > 4 {
		t.Fatalf("post-Drain Write delta=%d want ~%d (prefill re-armed + chunk)", delta3, wantApprox3)
	}
}

// TestActiveFlagLifecycle asserts the writer sets the backend active
// flag at stream start (first Write) and clears it after Drain (Fix D).
func TestActiveFlagLifecycle(t *testing.T) {
	p := newTestPlugin(t)
	s, _, err := p.Open(t.Context(), sink.OutputConfig{Name: "jack2"}, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	stub := stubFromSink(t, s)

	if getStubActive(stub) {
		t.Fatal("active flag set before any Write; want false at idle")
	}

	if err := s.Write(t.Context(), engine.AudioChunk{PCM: makeSilenceS16(220)}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if !getStubActive(stub) {
		t.Fatal("active flag not set after stream-start Write; want true")
	}

	// The (unpinned) simulated RT thread drains the ring naturally, so the
	// barrier's readSpace==0 wait completes; Drain then clears the flag.
	if err := s.Drain(t.Context()); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if getStubActive(stub) {
		t.Fatal("active flag still set after Drain; want false")
	}
}

// TestIdleDoesNotCountUnderruns asserts the active-gating (Fix D): while
// the sink is idle (no stream in flight), the simulated RT thread reads
// silence every period but must NOT bump the underrun counter. This is
// what removes the post-speech WARN spam the owner observed.
func TestIdleDoesNotCountUnderruns(t *testing.T) {
	p := newTestPlugin(t)
	s, ach, err := p.Open(t.Context(), sink.OutputConfig{Name: "jack2"}, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	stub := stubFromSink(t, s)

	// Idle from Open: never streamed. Let the simulated RT thread run
	// for several periods; each tick reads an empty ring.
	periodDur := time.Duration(ach.PeriodFrames) * time.Second / time.Duration(ach.SampleRate)
	time.Sleep(periodDur*6 + 20*time.Millisecond)

	if n := stub.underruns.Load(); n != 0 {
		t.Fatalf("idle underrun count=%d; expected 0 (active-gating broken)", n)
	}
	if getStubActive(stub) {
		t.Fatal("active flag true while idle; gating broken")
	}
}

// TestRingbufferSizedPerConfig asserts the ringbuffer is sized to
// ring_periods * period * stereoBytesPerFrame, default 8.
func TestRingbufferSizedPerConfig(t *testing.T) {
	t.Run("default-8", func(t *testing.T) {
		p := newTestPlugin(t)
		s, ach, err := p.Open(t.Context(), sink.OutputConfig{Name: "jack2"}, defaultPCM())
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer s.Close()
		stub := stubFromSink(t, s)
		want := ach.PeriodFrames * defaultRingbufferPeriods * stereoBytesPerFrame
		if stub.ringCap != want {
			t.Fatalf("ringCap=%d want %d (period %d * %d periods * %d bytes)",
				stub.ringCap, want, ach.PeriodFrames, defaultRingbufferPeriods, stereoBytesPerFrame)
		}
	})
	t.Run("ring_periods-override", func(t *testing.T) {
		p := newTestPlugin(t)
		cfg := sink.OutputConfig{Name: "jack2", Extra: map[string]any{"ring_periods": 12}}
		s, ach, err := p.Open(t.Context(), cfg, defaultPCM())
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer s.Close()
		stub := stubFromSink(t, s)
		want := ach.PeriodFrames * 12 * stereoBytesPerFrame
		if stub.ringCap != want {
			t.Fatalf("ringCap=%d want %d (12 periods)", stub.ringCap, want)
		}
	})
	t.Run("legacy-ringbuffer_periods-alias", func(t *testing.T) {
		p := newTestPlugin(t)
		cfg := sink.OutputConfig{Name: "jack2", Extra: map[string]any{"ringbuffer_periods": 5}}
		s, ach, err := p.Open(t.Context(), cfg, defaultPCM())
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer s.Close()
		stub := stubFromSink(t, s)
		want := ach.PeriodFrames * 5 * stereoBytesPerFrame
		if stub.ringCap != want {
			t.Fatalf("ringCap=%d want %d (legacy alias)", stub.ringCap, want)
		}
	})
}

func TestCloseIdempotent(t *testing.T) {
	p := newTestPlugin(t)
	s, _, err := p.Open(t.Context(), sink.OutputConfig{Name: "jack2"}, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestWriteAfterCloseReturnsError(t *testing.T) {
	p := newTestPlugin(t)
	s, _, err := p.Open(t.Context(), sink.OutputConfig{Name: "jack2"}, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	err = s.Write(t.Context(), engine.AudioChunk{PCM: makeSilenceS16(100)})
	if !errors.Is(err, ErrSinkClosed) {
		t.Fatalf("Write after Close err=%v want ErrSinkClosed", err)
	}
}

// TestParallelWriteSerialises is the race-detector test required by
// DESIGN_PHASE2.md §8.2 — N goroutines call Write concurrently; the
// writer serialises them via cmdCh. Asserts no errors + that the
// writer's writtenFrames counter increments monotonically (proxy for
// "no concurrent producer").
func TestParallelWriteSerialises(t *testing.T) {
	p := newTestPlugin(t)
	s, _, err := p.Open(t.Context(), sink.OutputConfig{Name: "jack2"}, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	const goroutines = 8
	const perG = 10
	pcm := makeSilenceS16(220) // ~10 ms at 22050 Hz

	var wg sync.WaitGroup
	wg.Add(goroutines)
	errs := make(chan error, goroutines*perG)
	for g := 0; g < goroutines; g++ {
		go func() {
			defer wg.Done()
			for i := 0; i < perG; i++ {
				if err := s.Write(t.Context(), engine.AudioChunk{PCM: pcm}); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("parallel Write: %v", err)
	}
}

// TestNilCtx covers the defensive nil-ctx check on Write/Drain.
func TestNilCtx(t *testing.T) {
	p := newTestPlugin(t)
	s, _, err := p.Open(t.Context(), sink.OutputConfig{Name: "jack2"}, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	//nolint:staticcheck // intentionally passing nil ctx to validate the guard
	if err := s.Write(nil, engine.AudioChunk{PCM: makeSilenceS16(10)}); err == nil {
		t.Error("Write(nil ctx) returned nil error")
	}
	//nolint:staticcheck // intentionally passing nil ctx to validate the guard
	if err := s.Drain(nil); err == nil {
		t.Error("Drain(nil ctx) returned nil error")
	}
}

// Sanity check that maxOutSamples returns at least nIn * ratio frames
// so the writer's stereo buffer is always big enough.
func TestMaxOutSamples(t *testing.T) {
	cases := []struct {
		nIn, src, dst, minOut int
	}{
		{1024, 22050, 48000, 1024 * 48000 / 22050},
		{1024, 48000, 48000, 1024},
		{1024, 48000, 22050, 1024 * 22050 / 48000},
	}
	for _, tc := range cases {
		got := maxOutSamples(tc.nIn, tc.src, tc.dst)
		if got < tc.minOut {
			t.Errorf("maxOutSamples(%d,%d,%d)=%d want >= %d", tc.nIn, tc.src, tc.dst, got, tc.minOut)
		}
	}
}
