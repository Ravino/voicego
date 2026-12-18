// Command voicego-engine-skeleton is a minimal voicego engine plugin example.
//
// It implements the thin SDK interface (pkg/sdk/engine) and streams short
// chunks of silence PCM so the host/SSIP/sink path can be exercised without a
// TTS library. To adapt it into a real engine:
//
//  1. Rename the directory to cmd/voicego-engine-<name> (the binary name must
//     match EngineInfo.Name = "<name>").
//  2. Replace Synthesize's silence loop with your synth; push raw little-endian
//     PCM via sink.WritePCM (any buffer size; the SDK frames it) and emit
//     sink.Mark for SSML index marks.
//  3. Read your own config through enginesdk.ConfigPath/ConfigBytes if needed.
//  4. Add a configs/engines/<name>.toml and reference the plugin from
//     voicego.toml's [[engines.engine]] list.
//
// Build: go build -o voicego-engine-skeleton ./examples/skeleton
package main

import (
	"context"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
	enginesdk "voicego/pkg/sdk/engine"
)

const (
	engineName = "skeleton"
	sampleRate = 22050
)

type skeletonEngine struct{}

var _ enginesdk.Engine = (*skeletonEngine)(nil)

func (e *skeletonEngine) Info(_ context.Context) (*enginev1.EngineInfo, error) {
	return &enginev1.EngineInfo{
		Name:           engineName,
		PluginVersion:  "0.1.0",
		LibraryVersion: "none (silence example)",
		Caps: &enginev1.Capabilities{
			SupportsCancel:     false,
			SupportsIndexMarks: true,
			SupportsSsml:       false,
			SupportsProgress:   false,
			ReentrantSynthesis: true,
			SharingMode:        enginev1.SharingMode_SHARING_SHARED,
		},
		DefaultFormat:   enginev1.PCMFormat_PCM_S16LE,
		DefaultVoice:    "skeleton-default",
		DefaultLanguage: "en-US",
	}, nil
}

func (e *skeletonEngine) Languages(_ context.Context) ([]*enginev1.Language, error) {
	return []*enginev1.Language{
		{Code: "en-US", Name: "English (US)"},
	}, nil
}

func (e *skeletonEngine) Voices(_ context.Context, language string) ([]*enginev1.Voice, error) {
	all := []*enginev1.Voice{
		{Name: "skeleton-default", Language: "en-US", SampleRate: sampleRate},
	}
	if language == "" {
		return all, nil
	}
	for _, v := range all {
		if v.Language == language {
			return []*enginev1.Voice{v}, nil
		}
	}
	return nil, nil
}

func (e *skeletonEngine) Validate(_ context.Context, _ *enginev1.ValidateRequest) (*enginev1.ValidationResult, error) {
	return &enginev1.ValidationResult{Valid: true}, nil
}

// Synthesize emits mono S16LE silence for roughly 80 ms per input character
// (clamped to 100 ms..2 s), plus one index mark at the start.
func (e *skeletonEngine) Synthesize(ctx context.Context, req *enginev1.SynthRequest, sink enginesdk.Sink) error {
	duration := time.Duration(len(req.GetText())) * 80 * time.Millisecond
	if duration < 100*time.Millisecond {
		duration = 100 * time.Millisecond
	}
	if duration > 2*time.Second {
		duration = 2 * time.Second
	}
	if err := sink.Mark("start"); err != nil {
		return err
	}

	const blockMillis = 20
	blockFrames := sampleRate * blockMillis / 1000
	block := make([]byte, blockFrames*2) // S16LE mono = 2 bytes/frame; zero = silence
	elapsed := time.Duration(0)
	for elapsed < duration {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := sink.WritePCM(block, sampleRate, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
			return err
		}
		elapsed += blockMillis * time.Millisecond
	}
	return nil
}

func (e *skeletonEngine) Cancel(_ context.Context, _ string) (bool, error) {
	// The host cancels the Synthesize context on STOP/CANCEL; returning false
	// means "no extra cooperative cancel needed".
	return false, nil
}

func (e *skeletonEngine) Shutdown(_ context.Context) error { return nil }

func main() {
	enginesdk.Serve(enginesdk.Adapt(&skeletonEngine{}))
}
