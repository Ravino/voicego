//go:build alsa_real

package alsa

import (
	"io"
	"log/slog"
	"os"
	"testing"

	"voicego/internal/engine"
	"voicego/internal/sink"
)

// TestRealBackendOpenOwnerDevice is an opt-in smoke test for the real
// libasound-backed sink. It only runs when both:
//
//   - The binary is built with `-tags alsa_real` (this file is tagged).
//   - The env var VOICEGO_ALSA_REAL_DEVICE is set to a valid PCM
//     device on the host (e.g. "default"). CI never sets it, so this
//     test is effectively manual.
//
// On owner's box this validates the §3.4 open sequence end-to-end with
// real backend negotiation.
func TestRealBackendOpenOwnerDevice(t *testing.T) {
	dev := os.Getenv("VOICEGO_ALSA_REAL_DEVICE")
	if dev == "" {
		t.Skip("VOICEGO_ALSA_REAL_DEVICE not set; skipping real-hw open test")
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	p := NewPlugin(logger)
	cfg := sink.OutputConfig{Name: "alsa", Extra: map[string]any{
		"device":    dev,
		"period_us": 10000,
		"buffer_us": 30000,
	}}
	s, ach, err := p.Open(t.Context(), cfg, sink.PCMFormat{
		SampleRate:   22050,
		Channels:     1,
		SampleFormat: engine.FormatS16LE,
	})
	if err != nil {
		t.Fatalf("Open(%s): %v", dev, err)
	}
	defer s.Close()

	t.Logf("real backend opened: device=%s achieved=%+v", dev, ach)
	if ach.SampleRate <= 0 {
		t.Errorf("achieved SampleRate=%d", ach.SampleRate)
	}
	if ach.PeriodFrames <= 0 || ach.BufferFrames < ach.PeriodFrames {
		t.Errorf("achieved period=%d buffer=%d", ach.PeriodFrames, ach.BufferFrames)
	}
}
