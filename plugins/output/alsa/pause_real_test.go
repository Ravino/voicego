//go:build alsa_real

package alsa

import (
	"context"
	"encoding/binary"
	"math"
	"testing"
	"time"

	apisink "voicego/pkg/api/sink"
	"voicego/pkg/api/types"
)

// TestRealAPIPluginPauseResumeNull exercises Pause/Resume through the real
// libasound backend against the software "null" PCM (no hardware, no running
// audio stack). Depending on libasound's null driver either snd_pcm_pause
// succeeds (hardware-pause path) or fails and the writer uses its bounded
// drop/re-arm fallback; both paths must succeed and leave the sink reusable.
func TestRealAPIPluginPauseResumeNull(t *testing.T) {
	p := NewAPIPlugin(realTestLogger())
	cfg := realAPICfg("null", 48000, 1)
	if err := p.Open(t.Context(), cfg); err != nil {
		t.Fatalf("Open(null): %v", err)
	}
	defer p.Close()

	if !p.Info().Caps.Pausable {
		t.Fatal("Info().Caps.Pausable=false, want true")
	}
	if err := p.Pause(t.Context()); err != nil {
		t.Fatalf("idle Pause: %v", err)
	}
	if err := p.Resume(t.Context()); err != nil {
		t.Fatalf("idle Resume: %v", err)
	}

	if err := p.Write(t.Context(), realAPIChunk(2400, 48000)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := p.Pause(t.Context()); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	s := p.sink
	if s == nil || s.w == nil {
		t.Fatal("sink/writer nil after Open")
	}
	t.Logf("pause path: hw_paused=%v paused=%v", s.w.hwPaused, s.w.paused)
	if !s.w.paused {
		t.Fatal("writer not paused after Pause")
	}
	// Pause twice is idempotent; no underrun is fabricated while paused.
	if err := p.Pause(t.Context()); err != nil {
		t.Fatalf("Pause twice: %v", err)
	}
	time.Sleep(30 * time.Millisecond)
	if got := p.Underruns(); got != 0 {
		t.Fatalf("Underruns while paused = %d, want 0", got)
	}
	if err := p.Resume(t.Context()); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if s.w.paused {
		t.Fatal("writer still paused after Resume")
	}
	if err := p.Write(t.Context(), realAPIChunk(1200, 48000)); err != nil {
		t.Fatalf("Write after Resume: %v", err)
	}

	// Drain while paused must resume first and complete without hanging.
	if err := p.Pause(t.Context()); err != nil {
		t.Fatalf("Pause before Drain: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := p.Drain(ctx); err != nil {
		t.Fatalf("Drain while paused: %v", err)
	}
	if got := p.Underruns(); got != 0 {
		t.Fatalf("Underruns after clean pause/drain = %d, want 0", got)
	}

	// Cancel while paused is accepted and clears paused state.
	if err := p.Write(t.Context(), realAPIChunk(1200, 48000)); err != nil {
		t.Fatalf("Write before Cancel: %v", err)
	}
	if err := p.Pause(t.Context()); err != nil {
		t.Fatalf("Pause before Cancel: %v", err)
	}
	if err := p.Cancel(t.Context()); err != nil {
		t.Fatalf("Cancel while paused: %v", err)
	}
	if s.w.paused {
		t.Fatal("writer still paused after Cancel")
	}
	if err := p.Resume(t.Context()); err != nil {
		t.Fatalf("Resume after Cancel: %v", err)
	}
}

// TestRealAPIPluginF32LENull verifies the real adapter accepts mono F32LE at
// Open/Write, normalizes before the resampler/headroom pipeline, and plays
// cleanly against the software null PCM.
func TestRealAPIPluginF32LENull(t *testing.T) {
	p := NewAPIPlugin(realTestLogger())
	cfg := realAPICfg("null", 48000, 1)
	cfg.Format.SampleFormat = types.FormatF32LE
	if err := p.Open(t.Context(), cfg); err != nil {
		t.Fatalf("Open F32LE null: %v", err)
	}
	defer p.Close()

	const frames = 4800
	pcm := make([]byte, frames*4)
	for i := 0; i < frames; i++ {
		v := float32(math.Sin(float64(i)*0.05) * 0.5)
		binary.LittleEndian.PutUint32(pcm[i*4:], math.Float32bits(v))
	}
	chunk := apisink.AudioChunk{
		PCM:    pcm,
		Format: types.PCMFormat{SampleRate: 48000, Channels: 1, SampleFormat: types.FormatF32LE},
	}
	if err := p.Write(t.Context(), chunk); err != nil {
		t.Fatalf("Write F32LE: %v", err)
	}
	if err := p.Drain(t.Context()); err != nil {
		t.Fatalf("Drain F32LE: %v", err)
	}
	if got := p.Underruns(); got != 0 {
		t.Fatalf("Underruns after F32LE playback = %d, want 0", got)
	}
	// Invalid chunks are rejected before the backend.
	if err := p.Write(t.Context(), apisink.AudioChunk{
		PCM:    make([]byte, 5),
		Format: types.PCMFormat{SampleRate: 48000, Channels: 1, SampleFormat: types.FormatF32LE},
	}); err == nil {
		t.Fatal("misaligned F32LE Write accepted")
	}
}
