//go:build !alsa_real

package alsa

import (
	"io"
	"log/slog"
	"testing"

	apisink "voicego/pkg/api/sink"
	"voicego/pkg/api/types"
)

// apiCfg builds the device-open config the dispatcher passes the ALSA APIPlugin
// (the device rate + device string). Per-utterance input rates ride each chunk
// Format under Variant C.
func apiCfg(device string, deviceRate int) apisink.Config {
	return apisink.Config{
		Name:   "alsa",
		Format: types.PCMFormat{SampleRate: deviceRate, Channels: 1, SampleFormat: types.FormatS16LE},
		Extra: map[string]any{
			"device":         device,
			"period_us":      10000,
			"buffer_us":      30000,
			"headroom_db":    0, // identity scale: front-stage frame counts unaffected
			"drain_fudge_ms": 1,
		},
	}
}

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

func s16Ramp(nFrames int) []byte {
	b := make([]byte, nFrames*2)
	for i := range nFrames {
		v := int16((i % 100) * 100)
		b[2*i] = byte(v)
		b[2*i+1] = byte(v >> 8)
	}
	return b
}

func apiChunk(nFrames, rate int) apisink.AudioChunk {
	return apisink.AudioChunk{
		PCM:    s16Ramp(nFrames),
		Format: types.PCMFormat{SampleRate: rate, Channels: 1, SampleFormat: types.FormatS16LE},
	}
}

// TestAPISinkResampleFrontStage asserts the Variant C front-stage resamples a
// sub-device-rate input UP to the device rate before the Phase 2 writei path:
// open at the device rate (48000 via the stub override), feed 22050 input, and
// the stub must see ~device-rate output frames (not the 22050 input count).
// This proves one ALSA handle at the device rate serves a lower input rate via
// the libsamplerate (here linear stub) front-stage — the deferred ALSA piece.
func TestAPISinkResampleFrontStage(t *testing.T) {
	const device = "apitest-resample"
	setStubRateOverride(device, 48000) // achieved device rate ≠ open/input rate
	t.Cleanup(func() { clearStubRateOverride(device) })

	p := NewAPIPlugin(slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := p.Open(t.Context(), apiCfg(device, 22050)); err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer p.Close()
	if !p.SupportsStreamConfigurable() {
		t.Fatal("ALSA APIPlugin must report SupportsStreamConfigurable()=true")
	}
	if got := p.Info().Achieved.SampleRate; got != 48000 {
		t.Fatalf("achieved rate=%d want 48000 (device rate)", got)
	}
	stub := stubFromAPISink(t, p)

	// 1 s of 22050 input, streamed in chunks well under max_chunk_frames (8192)
	// the way an engine streams. The front-stage resamples each chunk; the stub
	// accumulates accepted device-rate frames until the next Drain.
	const inRate, devRate, totalIn, chunk = 22050, 48000, 22050, 2205
	for off := 0; off < totalIn; off += chunk {
		n := chunk
		if off+n > totalIn {
			n = totalIn - off
		}
		if err := p.Write(t.Context(), apiChunk(n, inRate)); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}
	got := stub.framesAcceptedSinceDrain()
	want := totalIn * devRate / inRate // ~48000
	// Linear resampler ± a few frames of phase carry per chunk.
	if got < want-64 || got > want+64 {
		t.Fatalf("device received %d frames, want ~%d (resampled %d Hz → %d Hz) — front-stage not resampling",
			got, want, inRate, devRate)
	}
}

// TestAPISinkIdentityNoResample asserts that when the input rate equals the
// device rate the front-stage is a pass-through: the stub receives exactly the
// input frame count (no resample). This is the Phase 2 no-resample behaviour,
// preserved bit-for-bit.
func TestAPISinkIdentityNoResample(t *testing.T) {
	const device = "apitest-identity"
	p := NewAPIPlugin(slog.New(slog.NewTextHandler(io.Discard, nil)))
	// No rate override → achieved == requested == 22050, so input 22050 is the
	// device rate and the front-stage is identity.
	if err := p.Open(t.Context(), apiCfg(device, 22050)); err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer p.Close()
	stub := stubFromAPISink(t, p)

	const inFrames = 4410 // 200 ms @ 22050
	if err := p.Write(t.Context(), apiChunk(inFrames, 22050)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if got := stub.framesAcceptedSinceDrain(); got != inFrames {
		t.Fatalf("device received %d frames, want exactly %d (identity path, no resample)", got, inFrames)
	}
}

// TestAPISinkMultiRateReuse is the ALSA Variant C reuse regression: ONE opened
// ALSA handle (at the device rate) serving heterogeneous input rates
// (22050 → 24000 → 16000) across sequential utterances, asserting each is
// accepted (begin→end via Write+Drain succeed) and resampled to the device
// rate — no device reopen. The frame-count per utterance proves the ratio is
// per-utterance: a lower input rate upsamples to more device frames.
func TestAPISinkMultiRateReuse(t *testing.T) {
	const device = "apitest-multirate"
	const devRate = 48000
	setStubRateOverride(device, devRate)
	t.Cleanup(func() { clearStubRateOverride(device) })

	p := NewAPIPlugin(slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := p.Open(t.Context(), apiCfg(device, 22050)); err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer p.Close()
	stub := stubFromAPISink(t, p)

	const utterMS = 100
	rates := []int{22050, 24000, 16000}
	for i, inRate := range rates {
		inFrames := inRate * utterMS / 1000
		if err := p.Write(t.Context(), apiChunk(inFrames, inRate)); err != nil {
			t.Fatalf("utterance %d (%d Hz) Write: %v", i, inRate, err)
		}
		got := stub.framesAcceptedSinceDrain()
		want := inFrames * devRate / inRate
		if got < want-64 || got > want+64 {
			t.Fatalf("utterance %d (%d Hz): device received %d frames, want ~%d (per-utterance ratio %d→%d)",
				i, inRate, got, want, inRate, devRate)
		}
		if err := p.Drain(t.Context()); err != nil {
			t.Fatalf("utterance %d (%d Hz) Drain: %v", i, inRate, err)
		}
	}
}
