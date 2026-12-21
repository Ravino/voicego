//go:build pipewire_real

package pipewire

import (
	"fmt"
	"os"
	"testing"
	"time"

	apisink "voicego/pkg/api/sink"
	"voicego/pkg/api/types"
)

// TestRealLivePipeWire is opt-in only and MUST NEVER connect to the owner's
// desktop PipeWire session. It runs only when:
//   - VOICEGO_PIPEWIRE_REAL_LIVE=1, AND
//   - XDG_RUNTIME_DIR is set to a non-default, non-empty directory (for
//     example an isolated scratch dir with a private pipewire + null sink).
//
// Without an explicitly isolated environment it skips, keeping the default
// real-tag test run free of live audio/daemon contact.
func TestRealLivePipeWire(t *testing.T) {
	if os.Getenv("VOICEGO_PIPEWIRE_REAL_LIVE") != "1" {
		t.Skip("VOICEGO_PIPEWIRE_REAL_LIVE!=1; skipping live PipeWire test")
	}
	xdg := os.Getenv("XDG_RUNTIME_DIR")
	if xdg == "" || xdg == "/run/user/1000" || xdg == fmt.Sprintf("/run/user/%d", os.Getuid()) {
		t.Skipf("XDG_RUNTIME_DIR=%q is empty or the desktop session dir; refusing to touch the owner's PipeWire", xdg)
	}

	cfg := apisink.Config{
		Name: "pipewire",
		Format: types.PCMFormat{
			SampleRate:   22050,
			Channels:     1,
			SampleFormat: types.FormatS16LE,
		},
		Extra: map[string]any{
			"client_name":    "voicego-pipewire-live-test",
			"latency_ms":     20,
			"ring_periods":   8,
			"drain_fudge_ms": 0,
		},
	}

	p := NewAPIPlugin(headlessLogger())
	if err := p.Probe(t.Context()); err != nil {
		t.Fatalf("Probe against isolated PipeWire: %v", err)
	}
	if err := p.Open(t.Context(), cfg); err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer p.Close()

	// 200 ms of mono S16LE silence at 22.05 kHz.
	pcm := make([]byte, 22050*200/1000*2)
	for i := 0; i < 4; i++ {
		if err := p.Write(t.Context(), apisink.AudioChunk{PCM: pcm, Format: cfg.Format}); err != nil {
			t.Fatalf("Write %d: %v", i, err)
		}
	}
	if err := p.Pause(t.Context()); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if err := p.Resume(t.Context()); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if err := p.Drain(t.Context()); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	// A healthy stream must not emit a device-lost/reset event, even when the
	// private daemon runs a graph quantum larger than the writer's period
	// (normal backpressure must not be mistaken for device loss).
	select {
	case ev, ok := <-p.Events():
		if ok {
			t.Fatalf("unexpected sink event during healthy run: %+v", ev)
		}
	default:
	}
	if u := p.Underruns(); u != 0 {
		t.Errorf("Underruns=%d want 0", u)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
