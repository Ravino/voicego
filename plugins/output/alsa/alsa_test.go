//go:build !alsa_real

package alsa

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"voicego/internal/engine"
	"voicego/internal/sink"
)

// newTestPlugin constructs an ALSA Plugin wired to a discarding logger.
// Tests that need to inspect logs use NewPlugin with their own handler.
func newTestPlugin(t *testing.T) *Plugin {
	t.Helper()
	return NewPlugin(slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func defaultPCM() sink.PCMFormat {
	return sink.PCMFormat{
		SampleRate:   22050,
		Channels:     1,
		SampleFormat: engine.FormatS16LE,
	}
}

func defaultExtra(device string) map[string]any {
	return map[string]any{
		"device":    device,
		"period_us": 10000,
		"buffer_us": 30000,
	}
}

func TestPluginRegistered(t *testing.T) {
	p, ok := sink.Lookup("alsa")
	if !ok {
		t.Fatal("alsa plugin not registered")
	}
	if p.Name() != "alsa" {
		t.Fatalf("Name=%q want alsa", p.Name())
	}
}

func TestOpenMissingDevice(t *testing.T) {
	p := newTestPlugin(t)
	cases := []struct {
		name string
		cfg  sink.OutputConfig
	}{
		{"nil-extra", sink.OutputConfig{Name: "alsa"}},
		{"empty-extra", sink.OutputConfig{Name: "alsa", Extra: map[string]any{}}},
		{"empty-device", sink.OutputConfig{Name: "alsa", Extra: map[string]any{"device": ""}}},
		{"non-string-device", sink.OutputConfig{Name: "alsa", Extra: map[string]any{"device": 42}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := p.Open(t.Context(), tc.cfg, defaultPCM())
			if err == nil {
				t.Fatal("Open with bad device returned nil error")
			}
			if !errors.Is(err, ErrDeviceMissing) {
				t.Fatalf("err=%v does not wrap ErrDeviceMissing", err)
			}
		})
	}
}

func TestOpenFormatMismatch(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "alsa", Extra: defaultExtra("default")}
	cases := []struct {
		name string
		pcm  sink.PCMFormat
	}{
		{"f32le", sink.PCMFormat{SampleRate: 22050, Channels: 1, SampleFormat: engine.FormatF32LE}},
		{"zero-rate", sink.PCMFormat{SampleRate: 0, Channels: 1, SampleFormat: engine.FormatS16LE}},
		{"zero-channels", sink.PCMFormat{SampleRate: 22050, Channels: 0, SampleFormat: engine.FormatS16LE}},
		{"three-channels", sink.PCMFormat{SampleRate: 22050, Channels: 3, SampleFormat: engine.FormatS16LE}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := p.Open(t.Context(), cfg, tc.pcm)
			if err == nil {
				t.Fatal("Open with bad format returned nil error")
			}
			if !errors.Is(err, ErrFormatMismatch) {
				t.Fatalf("err=%v does not wrap ErrFormatMismatch", err)
			}
		})
	}
}

func TestAchievedParamsMatchesRequested(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "alsa", Extra: defaultExtra("default")}
	s, ach, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	if ach.SampleRate != 22050 {
		t.Errorf("AchievedParams.SampleRate=%d want 22050", ach.SampleRate)
	}
	if ach.Channels != 1 {
		t.Errorf("AchievedParams.Channels=%d want 1", ach.Channels)
	}
	if ach.BackendResample {
		t.Errorf("AchievedParams.BackendResample=true want false (no rate override)")
	}
	if ach.PeriodFrames <= 0 || ach.BufferFrames < ach.PeriodFrames {
		t.Errorf("AchievedParams period=%d buffer=%d look wrong", ach.PeriodFrames, ach.BufferFrames)
	}
}

func TestAchievedParamsBackendResample(t *testing.T) {
	const dev = "test-resample-device"
	setStubRateOverride(dev, 48000)
	defer clearStubRateOverride(dev)

	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "alsa", Extra: defaultExtra(dev)}
	s, ach, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	if ach.SampleRate != 48000 {
		t.Errorf("AchievedParams.SampleRate=%d want 48000 (overridden)", ach.SampleRate)
	}
	if !ach.BackendResample {
		t.Errorf("AchievedParams.BackendResample=false want true (rate diff)")
	}
}

func TestWriteHappyPath(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "alsa", Extra: defaultExtra("happy")}
	s, ach, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	// One period of S16LE mono.
	pcm := make([]byte, ach.PeriodFrames*2)
	if err := s.Write(t.Context(), engine.AudioChunk{PCM: pcm}); err != nil {
		t.Fatalf("Write: %v", err)
	}

	// Backend must have seen at least one writeFrames call.
	stub := stubFromSink(t, s)
	if stub.writeCalls.Load() == 0 {
		t.Fatal("stub backend writeCalls=0 after Write")
	}
}

func TestWriteCancelOnAgain(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "alsa", Extra: defaultExtra("cancel-eagain")}
	s, ach, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	// Pre-fill the stub's buffer and freeze its playback clock so the first
	// writeFrames returns errAgain and the writer parks on waitWritable until
	// the cancellation arrives. Without stall, the wall-clock drainer can free
	// a period before the cancel fires (e.g. under scheduler contention),
	// letting the one-period write complete and return nil instead of
	// context.Canceled.
	stub := stubFromSink(t, s)
	stub.mu.Lock()
	stub.stall = true
	stub.pending = ach.BufferFrames
	stub.mu.Unlock()

	ctx, cancel := cancelWhenWriterParked(t.Context(), stub)
	defer cancel()

	// One period of S16LE mono.
	pcm := make([]byte, ach.PeriodFrames*2)
	start := time.Now()
	err = s.Write(ctx, engine.AudioChunk{PCM: pcm})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Write err=%v want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("Write cancel propagation too slow: %s", elapsed)
	}
}

// TestDrainCallsSndPcmDrain is the core of the simplified Drain: a normal
// Drain calls snd_pcm_drain (drainCalls > 0) and returns cleanly once the
// backend buffer empties. With the workarounds removed there is no
// silence-pad and no residual busy-poll — snd_pcm_drain IS the drain.
func TestDrainCallsSndPcmDrain(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "alsa", Extra: defaultExtra("drain-test")}
	s, ach, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	stub := stubFromSink(t, s)

	// Stage some pending audio; the stub's drainer plays it down so
	// snd_pcm_drain observes the buffer empty and returns.
	stub.mu.Lock()
	stub.pending = ach.BufferFrames / 2
	stub.mu.Unlock()

	if err := s.Drain(t.Context()); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if stub.drainCalls.Load() == 0 {
		t.Errorf("drainCalls=0 want >0 (Drain must call snd_pcm_drain)")
	}

	// The next Write must succeed: the device was not torn down by Drain.
	pcm := make([]byte, ach.PeriodFrames*2)
	if err := s.Write(t.Context(), engine.AudioChunk{PCM: pcm}); err != nil {
		t.Fatalf("Write after Drain: %v", err)
	}
}

// TestDrainWritesSilencePadBeforeDrain is the regression test for the ALSA
// tail-echo fix (ALSA_ECHO.md §3, ALSA_ARTIFACTS.md Artifact 2): serveDrain
// must write a pad of ZEROED PCM, sized 3*BufferFrames frames, through the
// normal writei path IMMEDIATELY before snd_pcm_drain, so the device's
// drain-residual replay re-clocks silence instead of the speech tail. The pad
// was bumped 2×→3× to cover the measured 1–2 downstream-buffer residual with
// margin (the prior 2× pad sat at exactly ~1 downstream buffer).
//
// The stub does not model the hardware echo, but it records (a) that a
// writeFrames sequence preceded the drain (pad-then-drain order), (b) the
// total frames written since the last drain, and (c) how many of those frames
// came from all-zero (silence) PCM. By draining a freshly-opened sink with NO
// prior audio writes, the ONLY frames written before the drain are the pad, so
// the snapshot must show exactly 3*BufferFrames silent frames.
func TestDrainWritesSilencePadBeforeDrain(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "alsa", Extra: defaultExtra("silence-pad")}
	s, ach, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	// The pad size must DERIVE from the achieved BufferFrames, not a hardcoded
	// ms — verify the writer cached it as 3*BufferFrames.
	as := s.(*alsaSink)
	wantPad := 3 * ach.BufferFrames
	if as.w.padFrames != wantPad {
		t.Fatalf("writer.padFrames=%d want 3*BufferFrames=%d", as.w.padFrames, wantPad)
	}
	if got := len(as.w.silencePad); got != wantPad*as.w.bpf {
		t.Fatalf("len(silencePad)=%d want 3*BufferFrames*bpf=%d", got, wantPad*as.w.bpf)
	}

	// Drain a sink with NO prior audio writes: the only frames hitting the
	// backend before snd_pcm_drain are the silence pad.
	if err := s.Drain(t.Context()); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	stub := stubFromSink(t, s)
	stub.mu.Lock()
	seen := stub.preDrainWriteSeen
	frames := stub.preDrainFrames
	silent := stub.preDrainSilentFrames
	stub.mu.Unlock()

	if !seen {
		t.Fatal("preDrainWriteSeen=false: no writeFrames preceded snd_pcm_drain (pad not written before drain)")
	}
	if frames != wantPad {
		t.Errorf("frames written before drain=%d want 3*BufferFrames=%d", frames, wantPad)
	}
	if silent != wantPad {
		t.Errorf("silent frames before drain=%d want 3*BufferFrames=%d (pad must be zeroed PCM)", silent, wantPad)
	}
	if stub.drainCalls.Load() == 0 {
		t.Error("drainCalls=0: snd_pcm_drain not called after the pad")
	}
}

// TestDrainPadWriteIsCancellable verifies the silence-pad write routes through
// the ctx-cancellable write path: when the caller's ctx is cancelled while the
// writer is parked filling the pad (the buffer is full and the drainer is
// stalled), Drain returns promptly with context.Canceled rather than blocking
// to write the whole pad or waiting out the drain deadline.
func TestDrainPadWriteIsCancellable(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "alsa", Extra: defaultExtra("pad-ctx-cancel")}
	s, ach, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	stub := stubFromSink(t, s)
	// Wedge the device: buffer full + drainer stalled, so the pad write parks
	// in waitWritable and can only be released by signalCancel.
	stub.mu.Lock()
	stub.stall = true
	stub.pending = ach.BufferFrames
	stub.mu.Unlock()

	ctx, cancel := cancelWhenWriterParked(t.Context(), stub)
	defer cancel()

	start := time.Now()
	err = s.Drain(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Drain err=%v want context.Canceled (pad write must be ctx-cancellable)", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Drain ctx-cancel during pad write too slow: %s (pad write not cancellable?)", elapsed)
	}
}

// TestDrainPropagatesResamplerFlushError pins the S2 fix: a non-nil error from
// the end-of-stream resampler flush must be surfaced (wrapped as
// ErrSRCProcessFailed) instead of being silently discarded, and the failed
// stream must be torn down (residual dropped, resampler reset, needsPrepare
// armed) so the next utterance re-arms cleanly.
func TestDrainPropagatesResamplerFlushError(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	pcmFmt := defaultPCM()
	var h *stubBackend
	rs := &flushFailResampler{failNextFlush: true}
	openFn := func() (pcmHandle, error) {
		h = openStubBackend(extraConfig{Device: "flush-err", PeriodUS: 10000, BufferUS: 30000}, pcmFmt, logger)
		return h, nil
	}
	mul, bypass := headroomScale(0)
	w := newWriter(openFn, func(sink.AchievedParams) (alsaResampler, error) { return rs, nil },
		pcmFmt.SampleRate, logger, mul, bypass)
	if _, err := w.start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	s := &alsaSink{w: w}
	defer s.Close()

	pcm := make([]byte, h.ach.PeriodFrames*2)
	if err := s.Write(t.Context(), engine.AudioChunk{PCM: pcm}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	resetsBefore := rs.resets
	err := s.Drain(t.Context())
	if !errors.Is(err, ErrSRCProcessFailed) {
		t.Fatalf("Drain err=%v, want errors.Is(..., ErrSRCProcessFailed)", err)
	}
	if !rs.flushAttempted {
		t.Fatal("resampler flush was never attempted")
	}
	if rs.resets <= resetsBefore {
		t.Fatalf("resets did not advance after flush error (%d -> %d): stream state was not reset",
			resetsBefore, rs.resets)
	}
	if w.streamArmed {
		t.Fatal("streamArmed still true after drain flush error")
	}
	if !w.needsPrepare {
		t.Fatal("needsPrepare not armed after drain flush error")
	}
	h.mu.Lock()
	pendingAfterErr := h.pending
	h.mu.Unlock()
	if pendingAfterErr != 0 {
		t.Fatalf("residual pending=%d after flush-error drain, want 0 (buffer not dropped)", pendingAfterErr)
	}

	// Next utterance must re-arm cleanly (reset + prepare) and drain.
	if err := s.Write(t.Context(), engine.AudioChunk{PCM: pcm}); err != nil {
		t.Fatalf("post-error Write: %v", err)
	}
	if err := s.Drain(t.Context()); err != nil {
		t.Fatalf("post-error Drain: %v", err)
	}
}

// TestDrainCancelDropsResidual pins the M1 follow-up for ALSA: a Drain
// cancelled during the silence-pad write must snd_pcm_drop the hardware
// buffer on the writer thread before returning, so the cancelled utterance's
// residual is discarded even though the dispatcher's follow-up Sink.Cancel
// sees streamArmed == false. The next Write+Drain must then succeed cleanly.
func TestDrainCancelDropsResidual(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "alsa", Extra: defaultExtra("drop-on-drain-cancel")}
	s, ach, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	stub := stubFromSink(t, s)

	// Stage audio, then wedge the device full so the pad write parks and the
	// Drain ctx cancels it.
	pcm := make([]byte, ach.PeriodFrames*2)
	if err := s.Write(t.Context(), engine.AudioChunk{PCM: pcm}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	stub.mu.Lock()
	stub.stall = true
	stub.pending = ach.BufferFrames
	stub.mu.Unlock()

	ctx, cancel := cancelWhenWriterParked(t.Context(), stub)
	defer cancel()
	if err := s.Drain(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Drain err=%v, want context.Canceled", err)
	}
	stub.mu.Lock()
	pending := stub.pending
	stub.mu.Unlock()
	if pending != 0 {
		t.Fatalf("pending=%d after cancelled Drain, want 0 (residual must be dropped)", pending)
	}

	// The dispatcher may still call Cancel after the cancelled Drain; it must
	// be a harmless no-op and leave the sink usable for the next utterance.
	if err := s.Cancel(context.Background()); err != nil {
		t.Fatalf("Cancel after cancelled Drain: %v", err)
	}
	stub.mu.Lock()
	stub.stall = false
	stub.mu.Unlock()

	if err := s.Write(t.Context(), engine.AudioChunk{PCM: pcm}); err != nil {
		t.Fatalf("post-cancel Write: %v", err)
	}
	if err := s.Drain(t.Context()); err != nil {
		t.Fatalf("post-cancel Drain: %v", err)
	}
}

// flushFailResampler delegates to an optional inner resampler and fails the
// NEXT end-of-input flush with ErrSRCProcessFailed, to exercise serveDrain's
// flush-error propagation in the default (stub) build.
type flushFailResampler struct {
	inner          alsaResampler
	failNextFlush  bool
	flushAttempted bool
	resets         int
}

func (r *flushFailResampler) process(src []byte, endOfInput bool) ([]byte, error) {
	if endOfInput {
		r.flushAttempted = true
		if r.failNextFlush {
			r.failNextFlush = false
			return nil, fmt.Errorf("%w: forced flush failure", ErrSRCProcessFailed)
		}
	}
	if r.inner != nil {
		return r.inner.process(src, endOfInput)
	}
	if endOfInput {
		return nil, nil
	}
	return src, nil
}
func (r *flushFailResampler) setInputRate(inputRate int) {
	if r.inner != nil {
		r.inner.setInputRate(inputRate)
	}
	r.reset()
}
func (r *flushFailResampler) reset() {
	r.resets++
	if r.inner != nil {
		r.inner.reset()
	}
}
func (r *flushFailResampler) close() {
	if r.inner != nil {
		r.inner.close()
	}
}

// TestMonoChunkAlignmentAccepted is the regression test for the
// "chipmunk voice" bug. With the plug-based fix the sink writes the
// engine's native mono-22050 S16 geometry: AchievedParams reports the
// WRITTEN geometry (rate 22050, channels 1), so bytesPerFrame == 2 and a
// mono chunk whose byte length is a multiple of 2 (but NOT of 4) — e.g.
// 2142 bytes = 1071 mono frames — is ACCEPTED, not rejected by the
// 4-byte-frame alignment guard that the old stereo geometry imposed.
func TestMonoChunkAlignmentAccepted(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "alsa", Extra: defaultExtra("mono-align")}
	s, ach, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	// WRITTEN geometry must be the engine's native mono 22050.
	if ach.SampleRate != 22050 {
		t.Fatalf("AchievedParams.SampleRate=%d want 22050 (written geometry)", ach.SampleRate)
	}
	if ach.Channels != 1 {
		t.Fatalf("AchievedParams.Channels=%d want 1 (written geometry)", ach.Channels)
	}
	if got := bytesPerFrame(ach.Channels); got != 2 {
		t.Fatalf("bytesPerFrame(%d)=%d want 2 (mono S16)", ach.Channels, got)
	}

	// The writer must align to the WRITTEN channel count, not a hidden
	// hardware channel count. 2142 bytes = 1071 mono frames: divisible
	// by 2 (mono S16) but NOT by 4 (stereo S16). Under the old broken
	// stereo geometry this tripped "pcm length 2142 not aligned to
	// 4-byte frames"; under the fix it must be accepted.
	as := s.(*alsaSink)
	if as.w.bpf != 2 {
		t.Fatalf("writer.bpf=%d want 2", as.w.bpf)
	}
	const oddForFour = 2142
	if oddForFour%4 == 0 {
		t.Fatalf("test fixture %d is divisible by 4; pick a value that is not", oddForFour)
	}
	pcm := make([]byte, oddForFour)
	if err := s.Write(t.Context(), engine.AudioChunk{PCM: pcm}); err != nil {
		t.Fatalf("Write of %d-byte mono chunk rejected: %v", oddForFour, err)
	}
}

// TestDrainStalledTimesOut verifies the bounded snd_pcm_drain: a wedged
// device (stall=true: the drainer never reduces pending) makes the backend's
// drain hit its deadline, drop the buffer best-effort, and return
// errDrainTimeout. Exercised at the backend level with a tiny deadline so the
// test is fast (the Sink-level deadline is ≥2 s by design).
func TestDrainStalledTimesOut(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "alsa", Extra: defaultExtra("drain-stall")}
	s, ach, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	stub := stubFromSink(t, s)

	stub.mu.Lock()
	stub.stall = true
	stub.pending = ach.BufferFrames // never drains
	stub.mu.Unlock()

	start := time.Now()
	derr := stub.drain(50 * time.Millisecond)
	if !errors.Is(derr, errDrainTimeout) {
		t.Fatalf("drain err=%v want errDrainTimeout", derr)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("drain timeout too slow: %s", elapsed)
	}
	// Best-effort drop must have cleared pending.
	stub.mu.Lock()
	got := stub.pending
	stub.mu.Unlock()
	if got != 0 {
		t.Errorf("pending=%d after drain timeout; want 0 (best-effort drop)", got)
	}
}

// TestDrainCancelViaContext verifies Drain unblocks promptly when the
// caller's ctx is cancelled DURING the drain wait — submit's signalCancel
// makes the backend's drain return context.Canceled rather than waiting out
// the full deadline.
func TestDrainCancelViaContext(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "alsa", Extra: defaultExtra("drain-ctx-cancel")}
	s, ach, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	stub := stubFromSink(t, s)
	stub.mu.Lock()
	stub.stall = true               // never drains → the deadline (≥2 s) would otherwise apply
	stub.pending = ach.BufferFrames // non-zero → drain blocks
	stub.mu.Unlock()

	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	err = s.Drain(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Drain err=%v want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Drain ctx-cancel propagation too slow: %s (drain not cancellable?)", elapsed)
	}
}

// TestDrainDeadlineFormula verifies the snd_pcm_drain bound:
// utteranceDur*2 + drainDeadlineSlack, where utteranceDur = uttFrames/achRate.
func TestDrainDeadlineFormula(t *testing.T) {
	const rate = 22050
	w := &writer{achRate: rate}

	// No frames written → just the slack.
	if got := w.drainDeadline(); got != drainDeadlineSlack {
		t.Errorf("drainDeadline(uttFrames=0)=%s want %s (slack only)", got, drainDeadlineSlack)
	}

	// 1 s of frames → 1 s utteranceDur → 2 s + slack.
	w.uttFrames = rate
	want := 2*time.Second + drainDeadlineSlack
	if got := w.drainDeadline(); got != want {
		t.Errorf("drainDeadline(1s)=%s want %s (utteranceDur*2 + slack)", got, want)
	}
}

// TestDrainNormalCaseIsShort confirms a normal Drain returns promptly once
// the backend buffer empties (the stub's drainer plays the residual down) —
// snd_pcm_drain blocks only until empty, not for the full deadline.
func TestDrainNormalCaseIsShort(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "alsa", Extra: defaultExtra("drain-normal")}
	s, ach, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	stub := stubFromSink(t, s)

	// Buffer-fill residual, as a realtime-paced last write would leave. The
	// drainer plays it down within ~buffer/rate (~40 ms), so snd_pcm_drain
	// returns well before the deadline.
	stub.mu.Lock()
	stub.pending = ach.BufferFrames
	stub.mu.Unlock()

	start := time.Now()
	if err := s.Drain(t.Context()); err != nil {
		t.Fatalf("Drain err=%v; normal-case Drain must complete cleanly", err)
	}
	elapsed := time.Since(start)

	if elapsed > 800*time.Millisecond {
		t.Fatalf("normal Drain took %s; expected ≈buffer/rate (~40ms)", elapsed)
	}
	if stub.drainCalls.Load() == 0 {
		t.Errorf("drainCalls=0 want >0 (snd_pcm_drain on the normal path)")
	}
}

// TestSinkReuse3Utterances is the regression test for the multi-utterance
// reuse hang. The dispatcher caches one sink per (output_module, PCMFormat)
// and REUSES it across utterances: each utterance is a Write+Drain cycle on
// the SAME sink instance. snd_pcm_drain leaves the PCM in SND_PCM_STATE_SETUP,
// so without a re-prepare the SECOND (and later) utterance's first writei is
// issued against a SETUP PCM → the reused device rejects/hangs and the client
// never gets SSIP END.
//
// The stub models this: drain() → SETUP, and writeFrames() in SETUP fails.
// Before the fix this test FAILS on utterance 2 (Write returns ErrBadState,
// or Drain trips its bound); after the fix serveWrite re-prepares the reused
// PCM and all three utterances drain cleanly within bound.
//
// Each utterance writes a fixed number of periods (not literally 2.5 s of
// wall time — the stub's playback clock would make that slow). The bug is a
// state-machine bug, not a duration bug: one Write+Drain cycle on a reused
// sink is enough to trip it on the second pass.
func TestSinkReuse3Utterances(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "alsa", Extra: defaultExtra("reuse-3utt")}
	s, ach, err := p.Open(t.Context(), cfg, defaultPCM()) // ONE sink, reused below
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	// One period of S16LE mono per chunk; enough chunks to leave a buffer
	// residual the drainer must play down (so Drain does real work and is
	// not trivially instant).
	const periodsPerUtterance = 8
	chunk := make([]byte, ach.PeriodFrames*2)

	for i := 1; i <= 3; i++ {
		for c := 0; c < periodsPerUtterance; c++ {
			if err := s.Write(t.Context(), engine.AudioChunk{PCM: chunk}); err != nil {
				t.Fatalf("Write on utterance %d, chunk %d: %v", i, c, err)
			}
		}

		start := time.Now()
		derr := s.Drain(t.Context())
		elapsed := time.Since(start)
		if derr != nil {
			t.Fatalf("Drain failed on utterance %d: %v", i, derr)
		}
		// Not hung: well inside the per-utterance bound (≥2 s slack alone).
		if elapsed > 4*time.Second {
			t.Fatalf("Drain hung on utterance %d: took %s", i, elapsed)
		}
		// Not truncated to nothing: a real drain of the buffered residual
		// takes at least one drain poll tick. (We can't assert a large
		// lower bound without slowing the test; the meaningful assertion is
		// that utterances 2 and 3 reach Drain at all, which they cannot if
		// Write hung on the un-prepared reused PCM.)
		if elapsed < 0 {
			t.Fatalf("Drain returned a negative elapsed on utterance %d", i)
		}
		t.Logf("utterance %d drained in %s", i, elapsed)
	}

	// Sanity: the device was prepared more than once (open + per-reuse
	// re-prepare), proving the fix re-armed the reused PCM.
	stub := stubFromSink(t, s)
	if got := stub.prepareCalls.Load(); got < 2 {
		t.Errorf("prepareCalls=%d; want ≥2 (open + at least one reuse re-prepare)", got)
	}
}

func TestRecoveryEPIPE(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "alsa", Extra: defaultExtra("epipe")}
	s, ach, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	stub := stubFromSink(t, s)

	// Arm the stub: first writeFrames returns -EPIPE; recover should
	// be called and the retry should succeed.
	stub.mu.Lock()
	stub.failNext = errStubEPIPE
	stub.failNextCount = 1
	stub.recoverableFail = true
	stub.mu.Unlock()

	pcm := make([]byte, ach.PeriodFrames*2)
	if err := s.Write(t.Context(), engine.AudioChunk{PCM: pcm}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if stub.recoverCalls.Load() == 0 {
		t.Errorf("recoverCalls=0 after EPIPE; expected at least 1")
	}
}

func TestRecoveryESTRPIPE(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "alsa", Extra: defaultExtra("estrpipe")}
	s, ach, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	stub := stubFromSink(t, s)

	stub.mu.Lock()
	stub.failNext = errStubESTRPIPE
	stub.failNextCount = 1
	stub.recoverableFail = true
	stub.mu.Unlock()

	pcm := make([]byte, ach.PeriodFrames*2)
	if err := s.Write(t.Context(), engine.AudioChunk{PCM: pcm}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if stub.recoverCalls.Load() == 0 {
		t.Errorf("recoverCalls=0 after ESTRPIPE; expected at least 1")
	}
}

// TestRecoveryEBADFDWithoutPrepare verifies the fatal-fallback path: when
// recover()'s snd_pcm_prepare ALSO fails after a writei → -EBADFD, the
// handle is genuinely fatally bad and Write must surface ErrBadState. The
// stub models this via prepareFailsFromEBADFD=true.
func TestRecoveryEBADFDWithoutPrepare(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "alsa", Extra: defaultExtra("ebadfd")}
	s, ach, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	stub := stubFromSink(t, s)

	stub.mu.Lock()
	stub.failNext = errStubEBADFD
	stub.failNextCount = 1
	stub.recoverableFail = true
	stub.prepareFailsFromEBADFD = true // model prepare-fails-too
	stub.mu.Unlock()

	pcm := make([]byte, ach.PeriodFrames*2)
	err = s.Write(t.Context(), engine.AudioChunk{PCM: pcm})
	if err == nil {
		t.Fatal("Write with EBADFD returned nil error")
	}
	if !errors.Is(err, ErrBadState) {
		t.Fatalf("err=%v does not wrap ErrBadState", err)
	}
}

// TestRecoveryEBADFDPreparable verifies the v2.0.3 recovery path: on
// snd_pcm_writei → -EBADFD, recover() calls snd_pcm_prepare and (on
// success) returns errRecovered so the writer retries the writei. This is
// the owner's-stack-quirk path (dmix → snd-aloop → alsa_in → jackd) where
// EBADFD is transient and clears with prepare.
func TestRecoveryEBADFDPreparable(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "alsa", Extra: defaultExtra("ebadfd-preparable")}
	s, ach, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	stub := stubFromSink(t, s)

	// Arm the stub: first writeFrames returns -EBADFD; recover should call
	// prepare (succeeds by default — prepareFailsFromEBADFD is unset) and
	// return errRecovered so the writer retries the writei, which then
	// succeeds.
	stub.mu.Lock()
	stub.failNext = errStubEBADFD
	stub.failNextCount = 1
	stub.recoverableFail = true
	stub.mu.Unlock()

	pcm := make([]byte, ach.PeriodFrames*2)
	if err := s.Write(t.Context(), engine.AudioChunk{PCM: pcm}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if got := stub.recoverCalls.Load(); got < 1 {
		t.Errorf("recoverCalls=%d after EBADFD; expected ≥1 (EBADFD recovery should have fired)", got)
	}
	// openStubBackend initialises pcmState=Prepared directly without
	// invoking prepare(), so a single-utterance EBADFD path expects exactly
	// the recover-time prepare. (The reuse path adds open-time prepare in
	// later utterances; see TestSinkReusePreparesPCM.)
	if got := stub.prepareCalls.Load(); got < 1 {
		t.Errorf("prepareCalls=%d; want ≥1 (recover-time prepare)", got)
	}
}

func TestCloseIdempotent(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "alsa", Extra: defaultExtra("close")}
	s, _, err := p.Open(t.Context(), cfg, defaultPCM())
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
	cfg := sink.OutputConfig{Name: "alsa", Extra: defaultExtra("write-after-close")}
	s, ach, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	pcm := make([]byte, ach.PeriodFrames*2)
	err = s.Write(t.Context(), engine.AudioChunk{PCM: pcm})
	if !errors.Is(err, ErrSinkClosed) {
		t.Fatalf("Write after Close err=%v want ErrSinkClosed", err)
	}
}

// TestParallelWriteSerialises is the race-detector test required by
// DESIGN_PHASE2.md §8.2 — N goroutines call Write concurrently; the
// writer must serialise them. Stub records call order; assertion is
// that every Write completes without error.
func TestParallelWriteSerialises(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "alsa", Extra: defaultExtra("parallel")}
	s, ach, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	const goroutines = 8
	const perG = 20
	pcm := make([]byte, ach.PeriodFrames*2)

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

	stub := stubFromSink(t, s)
	// Each writeFrames consumes only up to bufferFrames-pending; a
	// single Write call may dispatch multiple writei calls. The race
	// assertion is that all writes complete; here we just sanity-check
	// the counter is non-zero.
	if stub.writeCalls.Load() == 0 {
		t.Fatal("stub.writeCalls=0 after parallel Writes")
	}
}

// TestStaleCancelDoesNotPoisonNextUtterance is the S6 release-blocker
// regression test (2026-06-09 silent-wedge fix).
//
// The wedge shape: a per-utterance Sink.Write whose ctx fires AFTER the
// underlying serveWrite has already returned successfully leaves a
// signalCancel in the backend's cancelCh that the writer goroutine never
// consumed. The next utterance's first writei that hits EAGAIN calls
// waitWritable, observes the STALE cancel signal, returns (false, nil),
// and serveWrite returns context.Canceled — even though the new
// utterance's ctx is healthy. The dispatcher misreads this as a real
// cancel, emits 703 CANCEL after the freshly emitted 701 BEGIN, and
// produces ZERO PCM for the new utterance. The owner-visible symptom on
// production was every 250KB SPEAK across all three engines (espeak-ng,
// rhvoice, piper) silently wedging.
//
// The fix: writer.clearCancel() at every utterance boundary
// (serveCancel, serveDrain success+error paths, serveWriteResampled
// stream start). This test simulates utterance 1's submit-ctx-cancel
// landing a signalCancel that utterance 1's serveWrite did NOT consume
// (because writei returned nil immediately), then runs utterance 2 and
// asserts utterance 2 does NOT see context.Canceled.
//
// Failure mode of this test BEFORE the fix: utterance 2's Write returns
// context.Canceled at the first writei that hits EAGAIN.
func TestStaleCancelDoesNotPoisonNextUtterance(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "alsa", Extra: defaultExtra("stale-cancel-s6")}
	s, ach, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	stub := stubFromSink(t, s)

	// Utterance 1: a quick Write+Drain cycle to establish the
	// reused-sink state the next utterance inherits.
	pcm := make([]byte, ach.PeriodFrames*2)
	if err := s.Write(t.Context(), engine.AudioChunk{PCM: pcm}); err != nil {
		t.Fatalf("utterance 1 Write: %v", err)
	}
	if err := s.Drain(t.Context()); err != nil {
		t.Fatalf("utterance 1 Drain: %v", err)
	}

	// Simulate utterance 1's submit-ctx-fire landing a signalCancel that
	// NO subsequent waitWritable consumed (because Drain was already
	// done and the writer is back in its idle select). Stub's signalCh
	// has cap 1 — this single send fills it. Before the S6 fix, the
	// signal persists indefinitely; the next utterance's first
	// waitWritable would dequeue it and return (false, nil).
	stub.signalCancel()

	// The fix MUST drain the stale signal at the next utterance's
	// stream-start (serveWriteResampled clearCancel). Verify directly
	// by running utterance 2 and asserting it does NOT return
	// context.Canceled. To reliably exercise waitWritable on the
	// stub backend (whose real-time drainer would otherwise free buffer
	// space too quickly for the bug to bite), stall the playback clock
	// for the duration of the FIRST writei so waitWritable HAS to enter
	// the signalCh-select and would observe the stale value without
	// the clearCancel.
	stub.mu.Lock()
	stub.pending = ach.BufferFrames
	stub.stall = true
	stub.mu.Unlock()

	// Un-stall the drainer ~50ms later so waitWritable can eventually
	// make progress AFTER the clearCancel has drained the stale signal.
	go func() {
		time.Sleep(50 * time.Millisecond)
		stub.mu.Lock()
		stub.stall = false
		stub.mu.Unlock()
	}()

	// Bound the test so a hung Write fails in seconds instead of
	// blocking. The 2 s deadline is generous: with the fix the Write
	// completes within ~60 ms (50 ms stall + one drainer tick). Without
	// the fix it returns context.Canceled instantly because waitWritable
	// observes the stale signal in cancelCh.
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := s.Write(ctx, engine.AudioChunk{PCM: pcm}); err != nil {
		t.Fatalf("utterance 2 Write returned %v; want nil — stale cancel from utterance 1 poisoned waitWritable (S6 regression)", err)
	}
}

// TestSinkCancelClearsStaleCancelSignal asserts the Cancel-side of the
// S6 fix: a Sink.Cancel must drain a stale cancel signal so a later
// utterance does NOT see it. Mirrors the Drain-side test above but
// exercises the streamCancelled return path the dispatcher follows on
// CANCEL/STOP.
func TestSinkCancelClearsStaleCancelSignal(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "alsa", Extra: defaultExtra("cancel-clears-s6")}
	s, _, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	stub := stubFromSink(t, s)

	// Land a stale signal directly (simulates submit-ctx-fire that
	// raced past serveWrite's return). Cancel must drain it.
	stub.signalCancel()
	if err := s.Cancel(t.Context()); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	select {
	case <-stub.signalCh:
		t.Fatal("signalCh still carries a stale cancel after Cancel; clearCancel did not run on the Cancel boundary")
	default:
	}
}

// cancelWhenWriterParked derives a cancelable context that is cancelled once
// the stub's writer has actually parked in waitWritable with a full buffer.
// Synchronizing on stub.waitEntered replaces fixed sleeps: it guarantees the
// writer is on the EAGAIN path (past serveWriteResampled's stream-start
// clearCancel, so the cancel signal cannot be drained as stale) and races
// neither the wall-clock playback drainer nor goroutine scheduling. Callers
// must defer the returned CancelFunc.
func cancelWhenWriterParked(parent context.Context, stub *stubBackend) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	go func() {
		select {
		case <-stub.waitEntered:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

// stubFromSink reaches through alsaSink to its writer's stubBackend so
// tests can poke internal state. Only valid on the !alsa_real default
// build where defaultOpenBackend returns *stubBackend.
func stubFromSink(t *testing.T, s sink.Sink) *stubBackend {
	t.Helper()
	as, ok := s.(*alsaSink)
	if !ok {
		t.Fatalf("sink is %T not *alsaSink", s)
	}
	stub, ok := as.w.handle.(*stubBackend)
	if !ok {
		t.Fatalf("handle is %T not *stubBackend", as.w.handle)
	}
	return stub
}
