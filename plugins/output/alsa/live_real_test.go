//go:build alsa_real

package alsa

import (
	"io"
	"log/slog"
	"math"
	"os"
	"testing"
	"time"

	"voicego/internal/engine"
	"voicego/internal/sink"
)

// realDevice returns the device to exercise the live-PCM tests against, or
// skips when unset. CI never sets it; on the owner's box set
// VOICEGO_ALSA_REAL_DEVICE=default (an ordinary Linux app writes to
// "default").
func realDevice(t *testing.T) string {
	t.Helper()
	dev := os.Getenv("VOICEGO_ALSA_REAL_DEVICE")
	if dev == "" {
		t.Skip("VOICEGO_ALSA_REAL_DEVICE not set; skipping live-PCM test")
	}
	return dev
}

func openReal(t *testing.T, dev string) *realBackend {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h, err := defaultOpenBackend(t.Context(), extraConfig{
		Device: dev, PeriodUS: 10000, BufferUS: 30000,
	}, sink.PCMFormat{SampleRate: 22050, Channels: 1, SampleFormat: engine.FormatS16LE}, logger)
	if err != nil {
		t.Fatalf("open %s: %v", dev, err)
	}
	b, ok := h.(*realBackend)
	if !ok {
		t.Fatalf("backend is %T, want *realBackend", h)
	}
	t.Cleanup(func() { _ = b.close() })
	return b
}

// TestGeometryVerifiedWrittenRate confirms the open-time verify step:
// requesting 22050/1 on the configured device yields an achieved geometry of
// 22050/1 (either natively or via the plug fallback), so bytesPerFrame == 2
// and mono chunks align. get_period_size/get_buffer_size return client-rate
// frames, so the writer's drain-deadline math (uttFrames/achRate) needs no
// unit correction.
func TestGeometryVerifiedWrittenRate(t *testing.T) {
	dev := realDevice(t)
	b := openReal(t, dev)
	ach := b.achieved()
	t.Logf("achieved rate=%d ch=%d period=%d (%.2fms) buffer=%d (%.2fms) resample=%v",
		ach.SampleRate, ach.Channels, ach.PeriodFrames,
		float64(ach.PeriodFrames)*1000/float64(ach.SampleRate), ach.BufferFrames,
		float64(ach.BufferFrames)*1000/float64(ach.SampleRate), ach.BackendResample)

	if ach.SampleRate != 22050 {
		t.Fatalf("achieved rate=%d, want 22050 (verified written rate)", ach.SampleRate)
	}
	if ach.Channels != 1 {
		t.Fatalf("achieved channels=%d, want 1 (verified written channels)", ach.Channels)
	}
	if got := bytesPerFrame(ach.Channels); got != 2 {
		t.Fatalf("bytesPerFrame(%d)=%d want 2 (mono S16)", ach.Channels, got)
	}
	periodMS := float64(ach.PeriodFrames) * 1000 / float64(ach.SampleRate)
	if periodMS < 1 || periodMS > 200 {
		t.Fatalf("period=%d frames = %.2f ms at rate %d: out of sane client-rate range",
			ach.PeriodFrames, periodMS, ach.SampleRate)
	}
	if ach.BufferFrames < ach.PeriodFrames {
		t.Fatalf("buffer=%d < period=%d frames", ach.BufferFrames, ach.PeriodFrames)
	}
}

// TestWaitWritableIdlePCM confirms snd_pcm_wait reports an idle (just
// prepared) PCM as writable promptly — well under the 100 ms safety timeout,
// so readiness drives the result, not the timeout. This is the regression
// guard for the old "POLLOUT-not-detected → 4x slow" bug: snd_pcm_wait does
// the plugin revents-decode internally, so the writer is paced by real
// readiness rather than the timeout.
func TestWaitWritableIdlePCM(t *testing.T) {
	dev := realDevice(t)
	b := openReal(t, dev)

	start := time.Now()
	w, err := b.waitWritable()
	if err != nil {
		t.Fatalf("waitWritable: %v", err)
	}
	if !w {
		t.Fatal("waitWritable=false on an idle, un-cancelled PCM")
	}
	if elapsed := time.Since(start); elapsed >= waitTimeoutMS*time.Millisecond {
		t.Fatalf("waitWritable took %s (>= safety timeout %dms): paced by the timeout, "+
			"not by snd_pcm_wait readiness", elapsed, waitTimeoutMS)
	}
}

// TestWaitWritableCancelPrompt confirms a cancel signal makes waitWritable
// return (false, nil) within ~one wait timeout, keeping Close/ctx-cancel
// responsive without an eventfd in any poll set.
func TestWaitWritableCancelPrompt(t *testing.T) {
	dev := realDevice(t)
	b := openReal(t, dev)

	b.signalCancel()
	start := time.Now()
	w, err := b.waitWritable()
	if err != nil {
		t.Fatalf("waitWritable: %v", err)
	}
	if w {
		t.Fatal("waitWritable=true after signalCancel; want false")
	}
	if elapsed := time.Since(start); elapsed > 2*waitTimeoutMS*time.Millisecond {
		t.Fatalf("waitWritable cancel propagation too slow: %s", elapsed)
	}
}

// TestRealtimePacing writes ~3 s of audio at the engine-native rate and
// confirms the WRITE phase tracks realtime (~3 s) rather than slow. This is
// the end-to-end regression guard that snd_pcm_wait paces the writer by real
// readiness on the plug chain.
func TestRealtimePacing(t *testing.T) {
	dev := realDevice(t)
	const rate = 22050
	const seconds = 3

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	p := NewPlugin(logger)
	cfg := sink.OutputConfig{Name: "alsa", Extra: map[string]any{
		"device":    dev,
		"period_us": 10000,
		"buffer_us": 30000,
	}}
	s, ach, err := p.Open(t.Context(), cfg, sink.PCMFormat{
		SampleRate:   rate,
		Channels:     1,
		SampleFormat: engine.FormatS16LE,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	nFrames := rate * seconds
	pcm := make([]byte, nFrames*2)
	for i := range nFrames {
		v := int16(800 * math.Sin(2*math.Pi*220*float64(i)/float64(rate)))
		pcm[2*i] = byte(v)
		pcm[2*i+1] = byte(v >> 8)
	}

	chunk := ach.PeriodFrames * 2
	start := time.Now()
	for off := 0; off < len(pcm); off += chunk {
		end := min(off+chunk, len(pcm))
		if err := s.Write(t.Context(), engine.AudioChunk{PCM: pcm[off:end]}); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}
	writeElapsed := time.Since(start)
	if err := s.Drain(t.Context()); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	total := time.Since(start)
	t.Logf("audio=%ds write_phase=%.2fs total(incl drain)=%.2fs", seconds,
		writeElapsed.Seconds(), total.Seconds())

	if total > time.Duration(seconds+3)*time.Second {
		t.Fatalf("playback too slow: total=%.2fs for %ds audio", total.Seconds(), seconds)
	}
}
