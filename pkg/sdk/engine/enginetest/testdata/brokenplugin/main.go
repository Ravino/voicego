// Command voicego-engine-broken is a deliberately non-conformant test plugin
// used by enginetest's black-box self-tests. ENGINETEST_BREAK selects the
// injected defect:
//
//	name   — EngineInfo.name does not match the binary suffix
//	format — Synthesize emits a stereo PCM chunk (violates mono-only v1.2)
//	panic  — Info panics
//
// It is built in a temporary nested module by binary_test.go; the testdata
// directory is ignored by go build ./... and go test ./....
package main

import (
	"context"
	"os"

	enginev1 "voicego/pkg/api/engine/v1"
	enginesdk "voicego/pkg/sdk/engine"
)

type brokenEngine struct {
	mode string
}

var _ enginesdk.Engine = (*brokenEngine)(nil)

func (e *brokenEngine) Info(_ context.Context) (*enginev1.EngineInfo, error) {
	if e.mode == "panic" {
		panic("boom from broken plugin")
	}
	name := "broken"
	if e.mode == "name" {
		name = "wrongname"
	}
	return &enginev1.EngineInfo{
		Name:           name,
		PluginVersion:  "1.0.0",
		LibraryVersion: "none (broken test plugin)",
		Caps: &enginev1.Capabilities{
			ReentrantSynthesis: true,
			SharingMode:        enginev1.SharingMode_SHARING_SHARED,
		},
		DefaultFormat:   enginev1.PCMFormat_PCM_S16LE,
		DefaultVoice:    "broken",
		DefaultLanguage: "en-US",
	}, nil
}

func (e *brokenEngine) Languages(_ context.Context) ([]*enginev1.Language, error) {
	return []*enginev1.Language{{Code: "en-US", Name: "English (US)"}}, nil
}

func (e *brokenEngine) Voices(_ context.Context, language string) ([]*enginev1.Voice, error) {
	all := []*enginev1.Voice{{Name: "broken", Language: "en-US", SampleRate: 22050}}
	if language == "" || language == "en-US" || language == "en" {
		return all, nil
	}
	return nil, nil
}

func (e *brokenEngine) Validate(_ context.Context, _ *enginev1.ValidateRequest) (*enginev1.ValidationResult, error) {
	return &enginev1.ValidationResult{Valid: true}, nil
}

func (e *brokenEngine) Synthesize(ctx context.Context, _ *enginev1.SynthRequest, sink enginesdk.Sink) error {
	if e.mode == "format" {
		// Stereo chunk: not allowed by the v1.2 mono contract. The SDK may
		// reject it in WritePCM or pass it to the wire; both must fail.
		return sink.WritePCM(make([]byte, 4), 22050, 2, enginev1.PCMFormat_PCM_S16LE)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := sink.Mark("start"); err != nil {
		return err
	}
	block := make([]byte, 22050*20/1000*2) // 20 ms mono S16LE silence
	for i := 0; i < 3; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := sink.WritePCM(block, 22050, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
			return err
		}
	}
	return nil
}

func (e *brokenEngine) Cancel(_ context.Context, _ string) (bool, error) { return false, nil }

func (e *brokenEngine) Shutdown(_ context.Context) error { return nil }

func main() {
	enginesdk.Serve(enginesdk.Adapt(&brokenEngine{mode: os.Getenv("ENGINETEST_BREAK")}))
}
