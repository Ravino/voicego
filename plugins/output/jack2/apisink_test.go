//go:build !jack_real

package jack2

import (
	"testing"
	"time"

	apisink "voicego/pkg/api/sink"
	"voicego/pkg/api/types"
)

// apiDefaultCfg is the device-open config the dispatcher passes the JACK
// APIPlugin: the device rate (here the engine's 22050 default open rate; the
// stub negotiates 48000) plus the test ring tuning. Per-utterance input rates
// arrive on each chunk's Format under Variant C.
func apiDefaultCfg() apisink.Config {
	return apisink.Config{
		Name: "jack2",
		Format: types.PCMFormat{
			SampleRate:   22050,
			Channels:     1,
			SampleFormat: types.FormatS16LE,
		},
		Extra: map[string]any{
			"ring_periods":     512, // big ring: no producer backpressure
			"max_chunk_frames": 8192,
			"drain_fudge_ms":   1,
		},
	}
}

// stubFromAPISink reaches through APIPlugin → jack2Sink → writer to the stub
// backend (default !jack_real build only).
func stubFromAPISink(t *testing.T, p *APIPlugin) *stubBackend {
	t.Helper()
	if p.sink == nil {
		t.Fatal("APIPlugin not opened")
	}
	stub, ok := p.sink.w.handle.(*stubBackend)
	if !ok {
		t.Fatalf("handle is %T not *stubBackend", p.sink.w.handle)
	}
	return stub
}

func rampChunk(nFrames, rate int) apisink.AudioChunk {
	return apisink.AudioChunk{
		PCM:    makeRampS16(nFrames),
		Format: types.PCMFormat{SampleRate: rate, Channels: 1, SampleFormat: types.FormatS16LE},
	}
}

// TestAPISinkReuseMultiRate is the Variant C regression for the JACK sink under
// the pkg/api/sink.Plugin contract: ONE opened sink handling a sequence of
// utterances at DIFFERENT input rates (22050 → 24000 → 16000) on the same open
// handle — no reopen — asserting each is accepted and produces output resampled
// at THIS utterance's ratio (not a ratio frozen at Open). The per-utterance
// rate flows off each chunk's Format (no BeginStream in the v2 interface).
//
// The frame-count assertion proves the ratio is per-utterance: a lower input
// rate (16000) upsamples to MORE output frames than a higher one (24000); a
// ratio stuck at the open rate would produce the wrong counts.
func TestAPISinkReuseMultiRate(t *testing.T) {
	p := NewAPIPlugin(discardLogger())
	if err := p.Open(t.Context(), apiDefaultCfg()); err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer p.Close()

	if !p.SupportsStreamConfigurable() {
		t.Fatal("JACK APIPlugin must report SupportsStreamConfigurable()=true")
	}
	ach := p.Info().Achieved
	stub := stubFromAPISink(t, p)

	const utterMS = 50
	rates := []int{22050, 24000, 16000} // espeak-ng, rhvoice, piper

	for i, inputRate := range rates {
		inFrames := inputRate * utterMS / 1000

		before := stub.writtenFrames()
		if err := p.Write(t.Context(), rampChunk(inFrames, inputRate)); err != nil {
			t.Fatalf("utterance %d (%d Hz) Write: %v", i, inputRate, err)
		}

		// Output frames pushed this utterance = prefill period + SRC body at
		// THIS utterance's ratio. The load-bearing assertion: the ratio must
		// track inputRate, not the open rate.
		wantOut := outFramesFor(inFrames, inputRate, ach.SampleRate, ach.PeriodFrames)
		gotOut := int(stub.writtenFrames() - before)
		if gotOut < wantOut-4 || gotOut > wantOut+4 {
			t.Fatalf("utterance %d (%d Hz): writer pushed %d output frames, want ~%d (prefill %d + %d*%d/%d) — SRC ratio not per-utterance",
				i, inputRate, gotOut, wantOut, ach.PeriodFrames, inFrames, ach.SampleRate, inputRate)
		}

		start := time.Now()
		if err := p.Drain(t.Context()); err != nil {
			t.Fatalf("utterance %d (%d Hz) Drain: %v", i, inputRate, err)
		}
		if elapsed := time.Since(start); elapsed >= 4*time.Second {
			t.Fatalf("utterance %d (%d Hz): Drain hung (%s)", i, inputRate, elapsed)
		}
		if rs := stub.readSpace(); rs != 0 {
			t.Fatalf("utterance %d (%d Hz): Drain returned with readSpace=%d; ring not empty", i, inputRate, rs)
		}
	}
}

// TestAPISinkReuse3Utterances is the multi-utterance cut regression under the
// v2 interface: ONE opened sink, 3 sequential same-rate utterances, each Drain
// must wait out its OWN playout (not return early because the resampler stayed
// in EOF state after the previous Drain's flush). This is the Phase 2 bug the
// per-utterance src_reset re-arm fixes, now exercised through APIPlugin.
func TestAPISinkReuse3Utterances(t *testing.T) {
	p := NewAPIPlugin(discardLogger())
	if err := p.Open(t.Context(), apiDefaultCfg()); err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer p.Close()

	ach := p.Info().Achieved
	stub := stubFromAPISink(t, p)

	const (
		utterances   = 3
		utterMS      = 250
		chunkMS      = 25
		engineRate   = 22050
		inFramesUtt  = engineRate * utterMS / 1000
		inFramesChnk = engineRate * chunkMS / 1000
	)

	outFrames := outFramesFor(inFramesUtt, engineRate, ach.SampleRate, ach.PeriodFrames)
	wantPlayout := playoutFor(outFrames, ach.SampleRate)
	floor := wantPlayout - 3*playoutFor(ach.PeriodFrames, ach.SampleRate)
	if floor <= 0 {
		t.Fatalf("test misconfigured: floor=%s <= 0", floor)
	}

	for i := 1; i <= utterances; i++ {
		for off := 0; off < inFramesUtt; off += inFramesChnk {
			n := inFramesChnk
			if off+n > inFramesUtt {
				n = inFramesUtt - off
			}
			if err := p.Write(t.Context(), rampChunk(n, engineRate)); err != nil {
				t.Fatalf("utterance %d Write: %v", i, err)
			}
		}
		start := time.Now()
		if err := p.Drain(t.Context()); err != nil {
			t.Fatalf("drain failed on utterance %d: %v", i, err)
		}
		elapsed := time.Since(start)
		if elapsed >= 4*time.Second {
			t.Fatalf("drain hung on utterance %d: %s", i, elapsed)
		}
		if elapsed < floor {
			t.Fatalf("drain too early on utterance %d: %s (want >= ~%s); EARLY RETURN = the multi-utterance cut bug",
				i, elapsed, floor)
		}
		if rs := stub.readSpace(); rs != 0 {
			t.Fatalf("utterance %d: Drain returned with readSpace=%d; ring not empty", i, rs)
		}
	}
}
