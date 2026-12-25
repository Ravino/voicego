//go:build jack_real && linux

package jack2

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"voicego/internal/testutil"
	apisink "voicego/pkg/api/sink"
	"voicego/pkg/api/types"
)

// TestRealBackendDummyLiveStopRestartReconnect is the /live-test lifecycle
// validation for ADR-0006: it starts its own disposable `jackd -d dummy` on a
// unique private server name, opens the real libjack sink, plays a short
// utterance, stops only that jackd process group, asserts EventDeviceLost and
// fast ErrDeviceLost on Write/Drain/Cancel + bounded Close, then restarts jackd
// on the same private name and verifies a fresh handle opens, plays and closes.
//
// Opt-in only: VOICEGO_JACK_DUMMY_LIVE=1 (run scripts/test_jack_dummy_live.sh).
// Never connects to the owner's live JACK/PipeWire server: StartJackDummy sets
// JACK_DEFAULT_SERVER to a unique name and signals only its own process group.
func TestRealBackendDummyLiveStopRestartReconnect(t *testing.T) {
	testutil.RequireJackDummyOptIn(t)
	jd := testutil.StartJackDummy(t)

	logger := liveLogger(t)

	// 1. Connect, play, and leave a healthy sink open.
	p := openLiveDummySink(t, logger, jd)
	liveWriteAndDrain(t, p)
	events := p.Events()
	if events == nil {
		t.Fatal("Events() returned nil for real jack2 APIPlugin")
	}

	// 2. Stop ONLY our private dummy jackd process group.
	jd.Stop()

	// 3. The monitor must report DeviceLost (libjack shutdown callback or the
	// 100 ms status poll fallback) within a generous bound.
	select {
	case ev, ok := <-events:
		if !ok {
			t.Fatalf("events channel closed on device loss instead of delivering EventDeviceLost; jackd log:\n%s", jd.LogTail())
		}
		if ev.Kind != EventDeviceLost {
			t.Fatalf("device event kind=%v reason=%q; want EventDeviceLost; jackd log:\n%s",
				ev.Kind, ev.Reason, jd.LogTail())
		}
		t.Logf("device lost event: kind=%v reason=%q", ev.Kind, ev.Reason)
	case <-time.After(6 * time.Second):
		t.Fatalf("timed out waiting for EventDeviceLost after stopping private jackd; jackd log:\n%s", jd.LogTail())
	}
	// The loss flag is sticky and the monitor coalesces; no second event.
	select {
	case ev := <-events:
		t.Fatalf("unexpected duplicate device event after loss: %+v", ev)
	case <-time.After(400 * time.Millisecond):
	}

	// 4. Active-path operations fail fast with ErrDeviceLost and never hang.
	for _, op := range []string{"Write", "Drain", "Cancel"} {
		ctx, cancel := context.WithTimeout(t.Context(), 1200*time.Millisecond)
		var err error
		switch op {
		case "Write":
			err = p.Write(ctx, liveChunk(1024, 22050))
		case "Drain":
			err = p.Drain(ctx)
		case "Cancel":
			err = p.Cancel(ctx)
		}
		cancel()
		if !errors.Is(err, ErrDeviceLost) {
			t.Fatalf("%s after dummy-jackd loss err=%v (ctx=%v); want ErrDeviceLost", op, err, ctx.Err())
		}
	}

	// 5. Close must return promptly and close the event channel exactly once.
	closeDone := make(chan error, 1)
	go func() { closeDone <- p.Close() }()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close after device loss err=%v; want nil", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("Close hung after device loss")
	}
	if _, ok := <-events; ok {
		t.Fatal("events channel still open after Close")
	}

	// 6. Restart the private dummy jackd and verify a fresh handle reconnects.
	jd.Restart()
	p2 := openLiveDummySink(t, logger, jd)
	liveWriteAndDrain(t, p2)
	if err := p2.Close(); err != nil {
		t.Fatalf("Close reopened sink: %v", err)
	}
}

// liveLogger writes to the test log; kept separate from headless tests' logger.
func liveLogger(t *testing.T) *slog.Logger {
	return slog.New(slog.NewTextHandler(testWriter{t}, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// testWriter routes slog output into t.Log without failing tests.
type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Log(string(p))
	return len(p), nil
}

func liveAPIConfig() apisink.Config {
	return apisink.Config{
		Name: "jack2",
		Format: types.PCMFormat{
			SampleRate:   22050,
			Channels:     1,
			SampleFormat: types.FormatS16LE,
		},
		Extra: map[string]any{
			"client_name":      "voicego-jack-live",
			"drain_fudge_ms":   20,
			"ring_periods":     8,
			"max_chunk_frames": 8192,
		},
	}
}

func liveChunk(nFrames, rate int) apisink.AudioChunk {
	pcm := make([]byte, nFrames*2)
	for i := 0; i < nFrames; i++ {
		v := int16((i % 64) * 200)
		pcm[2*i] = byte(v)
		pcm[2*i+1] = byte(v >> 8)
	}
	return apisink.AudioChunk{
		PCM:    pcm,
		Format: types.PCMFormat{SampleRate: rate, Channels: 1, SampleFormat: types.FormatS16LE},
	}
}

// openLiveDummySink retries Open until the freshly started dummy jackd is
// accepting clients (or fails with jackd diagnostics). Each attempt uses a
// fresh APIPlugin because a closed plugin cannot be reopened.
func openLiveDummySink(t *testing.T, logger *slog.Logger, jd *testutil.JackDummy) *APIPlugin {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	var lastErr error
	for {
		p := NewAPIPlugin(logger)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		err := p.Open(ctx, liveAPIConfig())
		cancel()
		if err == nil {
			ach := p.Info().Achieved
			t.Logf("real jack sink opened against private server %s: %+v", jd.ServerName, ach)
			if ach.SampleRate != 48000 {
				_ = p.Close()
				t.Fatalf("achieved SampleRate=%d; want dummy jackd rate 48000", ach.SampleRate)
			}
			if ach.PeriodFrames <= 0 || ach.Channels != 2 {
				_ = p.Close()
				t.Fatalf("achieved params=%+v; want PeriodFrames>0, Channels=2", ach)
			}
			return p
		}
		lastErr = err
		_ = p.Close()
		if time.Now().After(deadline) {
			t.Fatalf("Open against private dummy jackd failed after 10s: %v\njackd log:\n%s", lastErr, jd.LogTail())
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func liveWriteAndDrain(t *testing.T, p *APIPlugin) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := p.Write(ctx, liveChunk(22050*200/1000, 22050)); err != nil {
		t.Fatalf("Write 200 ms to real jack sink: %v", err)
	}
	if err := p.Drain(ctx); err != nil {
		t.Fatalf("Drain 200 ms on real jack sink: %v", err)
	}
}
