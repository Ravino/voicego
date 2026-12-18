//go:build alsa_real

package alsa

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"voicego/internal/engine"
	"voicego/internal/sink"
)

// TestRealBackendDrainNull exercises the real libasound drain state machine
// against ALSA's software "null" PCM (no hardware, no running audio stack).
// It validates the non-blocking same-thread drain added for CGT-2: a normal
// drain completes and leaves the PCM in SETUP; a pending cancel drops and
// returns context.Canceled; a prepared PCM drains cleanly.
func TestRealBackendDrainNull(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h, err := defaultOpenBackend(t.Context(), extraConfig{
		Device:   "null",
		PeriodUS: 10000,
		BufferUS: 30000,
	}, sink.PCMFormat{
		SampleRate:   22050,
		Channels:     1,
		SampleFormat: engine.FormatS16LE,
	}, logger)
	if err != nil {
		t.Fatalf("defaultOpenBackend(null): %v", err)
	}
	b, ok := h.(*realBackend)
	if !ok {
		t.Fatalf("backend is %T, want *realBackend", h)
	}
	defer b.close()

	ach := b.achieved()
	bpf := bytesPerFrame(ach.Channels)
	frames := ach.PeriodFrames
	if frames <= 0 {
		frames = 1
	}
	data := make([]byte, frames*bpf)

	// Write one period through the normal non-blocking write path.
	off, remaining := 0, frames
	for remaining > 0 {
		n, werr := b.writeFrames(data[off*bpf:], remaining)
		if werr != nil {
			if errors.Is(werr, errAgain) {
				writable, perr := b.waitWritable()
				if perr != nil {
					t.Fatalf("waitWritable: %v", perr)
				}
				if !writable {
					t.Fatal("waitWritable returned false (cancel) on a clean PCM")
				}
				continue
			}
			t.Fatalf("writeFrames: %v", werr)
		}
		if n <= 0 {
			t.Fatalf("writeFrames accepted %d frames with nil error (zero-progress guard missing)", n)
		}
		off += n
		remaining -= n
	}

	if err := b.drain(500 * time.Millisecond); err != nil {
		t.Fatalf("drain: %v", err)
	}
	if got := b.state(); got != pcmStateSetupLike {
		t.Fatalf("state after drain = %v, want setup-like", got)
	}
	if n := b.underruns.Load(); n != 0 {
		t.Fatalf("drain charged %d underruns, want 0 (drain tail must not count)", n)
	}

	// Pending cancel aborts the drain and drops the buffer on the same thread.
	if err := b.prepare(); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	b.signalCancel()
	if err := b.drain(500 * time.Millisecond); !errors.Is(err, context.Canceled) {
		t.Fatalf("drain after signalCancel err=%v, want context.Canceled", err)
	}
	if got := b.state(); got != pcmStateSetupLike {
		t.Fatalf("state after cancelled drain = %v, want setup-like", got)
	}

	// A prepared PCM with nothing queued must drain cleanly.
	if err := b.prepare(); err != nil {
		t.Fatalf("prepare(2): %v", err)
	}
	if err := b.drain(500 * time.Millisecond); err != nil {
		t.Fatalf("drain on prepared PCM: %v", err)
	}
}

// realFlushFailResampler wraps a real resampler and fails the next
// end-of-input flush with ErrSRCProcessFailed, exercising serveDrain's
// flush-error propagation against a real libasound "null" PCM.
type realFlushFailResampler struct {
	inner         alsaResampler
	failNextFlush bool
}

func (r *realFlushFailResampler) process(src []byte, endOfInput bool) ([]byte, error) {
	if endOfInput && r.failNextFlush {
		r.failNextFlush = false
		return nil, fmt.Errorf("%w: forced null flush failure", ErrSRCProcessFailed)
	}
	return r.inner.process(src, endOfInput)
}
func (r *realFlushFailResampler) setInputRate(inputRate int) { r.inner.setInputRate(inputRate) }
func (r *realFlushFailResampler) reset()                     { r.inner.reset() }
func (r *realFlushFailResampler) close()                     { r.inner.close() }

// TestRealBackendDrainFlushErrorNull exercises S2 against the real libasound
// null PCM: a resampler flush error at Drain must be surfaced (wrapping
// ErrSRCProcessFailed), the buffered PCM must be dropped, and the sink must
// re-prepare and drain cleanly on the next utterance.
func TestRealBackendDrainFlushErrorNull(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	pcmFmt := sink.PCMFormat{
		SampleRate:   22050,
		Channels:     1,
		SampleFormat: engine.FormatS16LE,
	}
	rs := &realFlushFailResampler{failNextFlush: true}
	openFn := func() (pcmHandle, error) {
		return defaultOpenBackend(context.Background(), extraConfig{
			Device:   "null",
			PeriodUS: 10000,
			BufferUS: 30000,
		}, pcmFmt, logger)
	}
	factory := func(ach sink.AchievedParams) (alsaResampler, error) {
		inner, err := newResampler(pcmFmt.SampleRate, ach.SampleRate, ach.Channels, 1024)
		if err != nil {
			return nil, err
		}
		rs.inner = inner
		return rs, nil
	}
	mul, bypass := headroomScale(0)
	w := newWriter(openFn, factory, pcmFmt.SampleRate, logger, mul, bypass)
	if _, err := w.start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	s := &alsaSink{w: w}
	defer s.Close()

	pcm := make([]byte, 400) // 200 mono S16LE frames
	if err := s.Write(t.Context(), engine.AudioChunk{PCM: pcm}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := s.Drain(t.Context()); !errors.Is(err, ErrSRCProcessFailed) {
		t.Fatalf("Drain err=%v, want errors.Is(..., ErrSRCProcessFailed)", err)
	}
	if w.streamArmed {
		t.Fatal("streamArmed still true after flush-error drain")
	}
	if !w.needsPrepare {
		t.Fatal("needsPrepare not armed after flush-error drain")
	}

	if err := s.Write(t.Context(), engine.AudioChunk{PCM: pcm}); err != nil {
		t.Fatalf("post-error Write: %v", err)
	}
	if err := s.Drain(t.Context()); err != nil {
		t.Fatalf("post-error Drain: %v", err)
	}
}
