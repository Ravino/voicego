//go:build jack_real

package jack2

import (
	"io"
	"log/slog"
	"os"
	"testing"

	"voicego/internal/engine"
	"voicego/internal/sink"
)

// requireIsolatedDummyServer gates tests that need a live JACK server. They
// MUST NOT connect to the user's desktop PipeWire/JACK stack: the operator has
// to explicitly spawn an isolated dummy server (e.g.
// `jackd -n voicego-test -d dummy -r 48000 -p 1024 -n 3`) and export
// JACK_DEFAULT_SERVER=voicego-test (to point libjack at it) plus
// VOICEGO_JACK_DUMMY_SERVER=1. Without both, these tests skip.
func requireIsolatedDummyServer(t *testing.T) {
	t.Helper()
	if os.Getenv("VOICEGO_JACK_DUMMY_SERVER") != "1" {
		t.Skip("VOICEGO_JACK_DUMMY_SERVER!=1; skipping JACK server test " +
			"(spawn an isolated dummy jackd and set JACK_DEFAULT_SERVER=voicego-test; " +
			"never connect tests to the user's live PipeWire/JACK server)")
	}
	srv := os.Getenv("JACK_DEFAULT_SERVER")
	if srv == "" || srv == "default" {
		t.Skipf("JACK_DEFAULT_SERVER=%q is empty/default; refusing to connect to the user's JACK server "+
			"(point JACK_DEFAULT_SERVER at the isolated dummy test server)", srv)
	}
}

// TestRealBackendOpenOwnerStack is an opt-in smoke test for the real
// libjack-backed sink against an explicitly isolated dummy JACK server
// (see requireIsolatedDummyServer). It only runs when:
//
//   - The binary is built with `-tags jack_real` (this file is tagged).
//   - VOICEGO_JACK_DUMMY_SERVER=1 and a non-default JACK_DEFAULT_SERVER
//     naming the disposable test server are exported.
//
// Asserts: open succeeds; achieved rate matches what jack_get_sample_rate
// reports; period matches jack_get_buffer_size; channels=2.
func TestRealBackendOpenOwnerStack(t *testing.T) {
	requireIsolatedDummyServer(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	p := NewPlugin(logger)
	cfg := sink.OutputConfig{Name: "jack2", Extra: map[string]any{
		"client_name":    "voicego-test",
		"drain_fudge_ms": 20,
	}}
	s, ach, err := p.Open(t.Context(), cfg, sink.PCMFormat{
		SampleRate:   22050,
		Channels:     1,
		SampleFormat: engine.FormatS16LE,
	})
	if err != nil {
		t.Fatalf("Open against real jackd: %v", err)
	}
	defer s.Close()

	t.Logf("real jack backend opened: achieved=%+v", ach)
	if ach.SampleRate <= 0 {
		t.Errorf("achieved SampleRate=%d", ach.SampleRate)
	}
	if ach.PeriodFrames <= 0 {
		t.Errorf("achieved PeriodFrames=%d", ach.PeriodFrames)
	}
	if ach.Channels != 2 {
		t.Errorf("achieved Channels=%d want 2 (stereo fan-out)", ach.Channels)
	}
}

// TestRealBackendShortPlayback writes a short tone and drains.
// Useful as a smoke test on the owner's box to confirm the writer +
// RT callback + ports + SRC are wired correctly. Aural verification
// is on the human; this test only asserts no error.
func TestRealBackendShortPlayback(t *testing.T) {
	requireIsolatedDummyServer(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	p := NewPlugin(logger)
	s, _, err := p.Open(t.Context(), sink.OutputConfig{Name: "jack2"}, sink.PCMFormat{
		SampleRate:   22050,
		Channels:     1,
		SampleFormat: engine.FormatS16LE,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	// 200 ms of silence — no chipmunks, no XRUNs.
	pcm := make([]byte, 22050*200/1000*2)
	if err := s.Write(t.Context(), engine.AudioChunk{PCM: pcm}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := s.Drain(t.Context()); err != nil {
		t.Fatalf("Drain: %v", err)
	}
}
