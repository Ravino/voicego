package null_test

import (
	"context"
	"testing"

	apisink "voicego/pkg/api/sink"
	"voicego/pkg/api/types"
	outnull "voicego/plugins/output/null"
)

func TestNullAPIPluginAcceptsBothFormatsAndPauseCap(t *testing.T) {
	for _, sf := range []types.SampleFormat{types.FormatS16LE, types.FormatF32LE} {
		p := outnull.NewAPIPlugin()
		if !p.Info().Caps.Pausable {
			t.Fatalf("format %v: Info().Caps.Pausable=false, want true", sf)
		}
		if _, ok := any(p).(apisink.PauseController); !ok {
			t.Fatalf("format %v: null APIPlugin does not implement PauseController", sf)
		}
		cfg := apisink.Config{
			Name:   "null",
			Format: types.PCMFormat{SampleRate: 22050, Channels: 1, SampleFormat: sf},
		}
		if err := p.Open(t.Context(), cfg); err != nil {
			t.Fatalf("Open(%v): %v", sf, err)
		}
		pcm := make([]byte, 64)
		if sf == types.FormatF32LE {
			pcm = make([]byte, 128)
		}
		if err := p.Write(t.Context(), apisink.AudioChunk{PCM: pcm, Format: cfg.Format}); err != nil {
			t.Fatalf("Write(%v): %v", sf, err)
		}
		ctx := context.Background()
		if err := p.Pause(ctx); err != nil {
			t.Fatalf("Pause: %v", err)
		}
		if err := p.Pause(ctx); err != nil {
			t.Fatalf("Pause twice: %v", err)
		}
		if err := p.Resume(ctx); err != nil {
			t.Fatalf("Resume: %v", err)
		}
		if err := p.Resume(ctx); err != nil {
			t.Fatalf("Resume twice: %v", err)
		}
		if err := p.Drain(ctx); err != nil {
			t.Fatalf("Drain: %v", err)
		}
		if err := p.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}
}
