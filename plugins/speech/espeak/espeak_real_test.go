//go:build espeak_real

package espeak

import (
	"io"
	"log/slog"
	"os"
	"testing"

	"voicego/internal/engine"
)

// TestRealBackendOpensOwnerBox is an opt-in smoke test for the real
// libespeak-backed backend. It only runs when both:
//
//   - The binary is built with `-tags espeak_real` (this file is tagged).
//   - The env var VOICEGO_ESPEAK_REAL=1 is set on the host.
//
// On the owner's box (vanilla espeak 1.48.15+dfsg-3+b2 per SPEC §8.1)
// this validates espeak_Initialize negotiation end-to-end.
func TestRealBackendOpensOwnerBox(t *testing.T) {
	if os.Getenv("VOICEGO_ESPEAK_REAL") != "1" {
		t.Skip("VOICEGO_ESPEAK_REAL!=1; skipping real-hw espeak test")
	}
	processEngineGuard.Store(false)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	eng, err := New(engine.EngineConfig{Name: engineName}, logger)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := eng.Init(t.Context()); err != nil {
		t.Fatalf("Init: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	langs, err := eng.Languages(t.Context())
	if err != nil {
		t.Fatalf("Languages: %v", err)
	}
	if len(langs) == 0 {
		t.Fatal("real espeak returned 0 languages — voice data path likely wrong")
	}
	t.Logf("real espeak: %d languages discovered", len(langs))

	// One short synth + drain.
	ch, err := eng.Synthesize(t.Context(), engine.SynthRequest{
		Text:  "hello",
		Voice: "en",
		Rate:  175, Pitch: 50, Volume: 100,
	})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	var total int
	for chunk := range ch {
		total += len(chunk.PCM)
	}
	if total == 0 {
		t.Fatal("real espeak emitted 0 bytes")
	}
	t.Logf("real espeak emitted %d bytes", total)
}
