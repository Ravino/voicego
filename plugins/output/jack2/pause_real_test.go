//go:build jack_real

package jack2

import (
	"context"
	"testing"
	"time"

	apisink "voicego/pkg/api/sink"
	"voicego/pkg/api/types"
)

// TestRealAPIConfigValidationF32LE pins the real-tag adapter validation: mono
// F32LE is accepted (normalized internally), unknown/stereo/zero-rate are
// rejected with ErrFormatMismatch without opening a JACK client.
func TestRealAPIConfigValidationF32LE(t *testing.T) {
	if err := validateAPIConfig(types.PCMFormat{SampleRate: 22050, Channels: 1, SampleFormat: types.FormatF32LE}); err != nil {
		t.Fatalf("mono F32LE rejected: %v", err)
	}
	if err := validateAPIConfig(types.PCMFormat{SampleRate: 22050, Channels: 1, SampleFormat: types.FormatS16LE}); err != nil {
		t.Fatalf("mono S16LE rejected: %v", err)
	}
	bad := []types.PCMFormat{
		{SampleRate: 22050, Channels: 2, SampleFormat: types.FormatF32LE},
		{SampleRate: 22050, Channels: 1, SampleFormat: types.SampleFormat(99)},
		{SampleRate: 0, Channels: 1, SampleFormat: types.FormatF32LE},
	}
	for i, f := range bad {
		if err := validateAPIConfig(f); err == nil {
			t.Fatalf("bad config %d accepted", i)
		}
	}
}

// TestRealWriterPauseResumeFakeHandle exercises the real-tag writer + real
// libsamplerate path against an in-process fake handle (no JACK server): the
// paused gate freezes the ring/no underrun, and Drain/Cancel clear paused.
func TestRealWriterPauseResumeFakeHandle(t *testing.T) {
	t.Run("pause-freeze-resume", func(t *testing.T) {
		h := newSafetyFakeHandle(480, 48000)
		r, err := newSRCResampler(22050, 48000, 1024)
		if err != nil {
			t.Fatalf("newSRCResampler: %v", err)
		}
		w := newWriter(h, r, headlessLogger(), 22050, 1024, 0)
		w.start()
		defer func() { _ = w.stop() }()
		ctx := context.Background()
		if err := submitSafetyCmd(w, ctx, &writeCmd{kind: cmdKindWrite, ctx: ctx, pcm: make([]byte, 512*2)}); err != nil {
			t.Fatalf("Write: %v", err)
		}
		if err := submitSafetyCmd(w, ctx, &writeCmd{kind: cmdKindPause, ctx: ctx}); err != nil {
			t.Fatalf("Pause: %v", err)
		}
		if !h.paused.Load() || !w.paused {
			t.Fatal("pause gate not set")
		}
		rsBefore := h.readSpace()
		uttBefore := w.utterFrames
		time.Sleep(70 * time.Millisecond)
		if got := h.readSpace(); got != rsBefore {
			t.Fatalf("readSpace changed while paused: %d → %d", rsBefore, got)
		}
		if got := h.underruns.Load(); got != 0 {
			t.Fatalf("underruns while paused = %d", got)
		}
		if w.utterFrames != uttBefore {
			t.Fatalf("Pause changed utterFrames: %d → %d", uttBefore, w.utterFrames)
		}
		if err := submitSafetyCmd(w, ctx, &writeCmd{kind: cmdKindResume, ctx: ctx}); err != nil {
			t.Fatalf("Resume: %v", err)
		}
		if h.paused.Load() || w.paused {
			t.Fatal("pause gate still set after Resume")
		}
		if err := submitSafetyCmd(w, ctx, &writeCmd{kind: cmdKindDrain, ctx: ctx}); err != nil {
			t.Fatalf("Drain: %v", err)
		}
	})

	t.Run("drain-clears-paused", func(t *testing.T) {
		h := newSafetyFakeHandle(480, 48000)
		r, err := newSRCResampler(22050, 48000, 1024)
		if err != nil {
			t.Fatalf("newSRCResampler: %v", err)
		}
		w := newWriter(h, r, headlessLogger(), 22050, 1024, 0)
		w.start()
		defer func() { _ = w.stop() }()
		ctx := context.Background()
		if err := submitSafetyCmd(w, ctx, &writeCmd{kind: cmdKindWrite, ctx: ctx, pcm: make([]byte, 1024*2)}); err != nil {
			t.Fatalf("Write: %v", err)
		}
		if err := submitSafetyCmd(w, ctx, &writeCmd{kind: cmdKindPause, ctx: ctx}); err != nil {
			t.Fatalf("Pause: %v", err)
		}
		dctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if err := submitSafetyCmd(w, dctx, &writeCmd{kind: cmdKindDrain, ctx: dctx}); err != nil {
			t.Fatalf("Drain while paused: %v", err)
		}
		if h.paused.Load() || w.paused {
			t.Fatal("Drain did not clear paused gate")
		}
	})

	t.Run("cancel-clears-paused", func(t *testing.T) {
		h := newSafetyFakeHandle(480, 48000)
		r, err := newSRCResampler(22050, 48000, 1024)
		if err != nil {
			t.Fatalf("newSRCResampler: %v", err)
		}
		w := newWriter(h, r, headlessLogger(), 22050, 1024, 0)
		w.start()
		defer func() { _ = w.stop() }()
		ctx := context.Background()
		if err := submitSafetyCmd(w, ctx, &writeCmd{kind: cmdKindWrite, ctx: ctx, pcm: make([]byte, 1024*2)}); err != nil {
			t.Fatalf("Write: %v", err)
		}
		if err := submitSafetyCmd(w, ctx, &writeCmd{kind: cmdKindPause, ctx: ctx}); err != nil {
			t.Fatalf("Pause: %v", err)
		}
		if err := submitSafetyCmd(w, ctx, &writeCmd{kind: cmdKindCancel, ctx: ctx}); err != nil {
			t.Fatalf("Cancel while paused: %v", err)
		}
		if h.paused.Load() || w.paused {
			t.Fatal("Cancel did not clear paused gate")
		}
		if w.streaming.Load() || h.active.Load() {
			t.Fatal("Cancel left stream active/streaming")
		}
	})
}

var _ apisink.PauseController = (*APIPlugin)(nil)
