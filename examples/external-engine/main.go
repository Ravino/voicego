// Command voicego-engine-hello is a minimal out-of-tree voicego engine plugin.
//
// It lives in its own Go module (module example.com/voicego-engine-hello) and
// imports only public voicego packages: pkg/api/engine/v1, pkg/api/types and
// pkg/sdk/engine. It emits mono S16LE silence and demonstrates:
//
//   - the thin enginesdk.Engine interface wrapped with enginesdk.Adapt (the SDK
//     stamps protocol_version/protocol_minor/sdk_version and frames PCM),
//   - a catalog with two languages matched via apitypes.MatchLanguage,
//   - an OPTIONAL plugin config read from VOICEGO_PLUGIN_CONFIG (built-in
//     defaults apply when the host omits it),
//   - context cancellation in Synthesize.
//
// The binary MUST be named voicego-engine-hello: EngineInfo.Name ("hello") must
// equal the <name> suffix of voicego-engine-<name> (ADR-0007 §2.2 rule 4).
//
// Build: cd examples/external-engine && go build -o voicego-engine-hello .
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	enginev1 "voicego/pkg/api/engine/v1"
	apitypes "voicego/pkg/api/types"
	enginesdk "voicego/pkg/sdk/engine"
)

const (
	engineName        = "hello"
	defaultSampleRate = 22050
	defaultDurationMS = 120
	blockMillis       = 20
)

// config is the plugin's own (optional) configuration. The host never parses
// this file; it only passes its path in VOICEGO_PLUGIN_CONFIG.
type config struct {
	SampleRate uint32
	DurationMS uint32
}

func defaultConfig() config {
	return config{SampleRate: defaultSampleRate, DurationMS: defaultDurationMS}
}

// parseConfig reads the trivial `key = value` sample format (one per line,
// '#' starts a comment). A real plugin may use TOML/JSON; only the file path
// handoff is part of the contract.
func parseConfig(data []byte) (config, error) {
	cfg := defaultConfig()
	for i, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return cfg, fmt.Errorf("line %d: expected key = value", i+1)
		}
		key = strings.TrimSpace(key)
		value = strings.Trim(strings.TrimSpace(value), `"'`)
		switch key {
		case "sample_rate":
			n, err := strconv.ParseUint(value, 10, 32)
			if err != nil || n == 0 || n > 384000 {
				return cfg, fmt.Errorf("line %d: invalid sample_rate %q (want 1..384000)", i+1, value)
			}
			cfg.SampleRate = uint32(n)
		case "duration_ms":
			n, err := strconv.ParseUint(value, 10, 32)
			if err != nil || n == 0 || n > 60000 {
				return cfg, fmt.Errorf("line %d: invalid duration_ms %q (want 1..60000)", i+1, value)
			}
			cfg.DurationMS = uint32(n)
		default:
			return cfg, fmt.Errorf("line %d: unknown key %q", i+1, key)
		}
	}
	return cfg, nil
}

// loadConfig reads VOICEGO_PLUGIN_CONFIG when the host provided one and falls
// back to built-in defaults when it did not ([[engines.engine]].config optional,
// ADR-0007 §2.6). Config errors are returned before Serve so the handshake
// fails loudly instead of serving with a half-initialised engine.
func loadConfig() (config, error) {
	data, err := enginesdk.ConfigBytes()
	if errors.Is(err, enginesdk.ErrNoConfig) {
		return defaultConfig(), nil
	}
	if err != nil {
		return config{}, err
	}
	return parseConfig(data)
}

type helloEngine struct {
	cfg config
}

var _ enginesdk.Engine = (*helloEngine)(nil)

func (e *helloEngine) Info(_ context.Context) (*enginev1.EngineInfo, error) {
	return &enginev1.EngineInfo{
		Name:           engineName,
		PluginVersion:  "1.0.0",
		LibraryVersion: "none (external silence example)",
		Caps: &enginev1.Capabilities{
			SupportsCancel:     false,
			SupportsIndexMarks: true,
			SupportsSsml:       false,
			SupportsProgress:   false,
			ReentrantSynthesis: true,
			SharingMode:        enginev1.SharingMode_SHARING_SHARED,
		},
		DefaultFormat:   enginev1.PCMFormat_PCM_S16LE,
		DefaultVoice:    "hello",
		DefaultLanguage: "en-US",
	}, nil
}

func (e *helloEngine) Languages(_ context.Context) ([]*enginev1.Language, error) {
	return []*enginev1.Language{
		{Code: "en-US", Name: "English (US)"},
		{Code: "en-GB", Name: "English (UK)"},
	}, nil
}

func (e *helloEngine) Voices(_ context.Context, language string) ([]*enginev1.Voice, error) {
	all := []*enginev1.Voice{
		{Name: "hello", Language: "en-US", Variant: "default", SampleRate: e.cfg.SampleRate},
		{Name: "hello-uk", Language: "en-GB", Variant: "default", SampleRate: e.cfg.SampleRate},
	}
	if language == "" {
		return all, nil
	}
	out := make([]*enginev1.Voice, 0, len(all))
	for _, v := range all {
		// MatchLanguage handles "en" against "en-US" and casing/underscore
		// variants the same way the host does (pkg/api/types helpers).
		if apitypes.MatchLanguage(v.Language, language) {
			out = append(out, v)
		}
	}
	return out, nil
}

func (e *helloEngine) Validate(ctx context.Context, req *enginev1.ValidateRequest) (*enginev1.ValidationResult, error) {
	voice := req.GetVoice()
	lang := req.GetLanguage()
	if voice == "" && lang == "" {
		return &enginev1.ValidationResult{Valid: true}, nil
	}
	var missing []string
	if lang != "" {
		langs, err := e.Languages(ctx)
		if err != nil {
			return nil, err
		}
		found := false
		for _, l := range langs {
			if apitypes.MatchLanguage(l.GetCode(), lang) {
				found = true
				break
			}
		}
		if !found {
			missing = append(missing, "language "+lang)
		}
	}
	if voice != "" {
		voices, err := e.Voices(ctx, "")
		if err != nil {
			return nil, err
		}
		found := false
		for _, v := range voices {
			if v.GetName() == voice {
				found = true
				break
			}
		}
		if !found {
			missing = append(missing, "voice "+voice)
		}
	}
	if len(missing) > 0 {
		return &enginev1.ValidationResult{
			Valid:   false,
			Detail:  fmt.Sprintf("hello: not in catalogue: %s", strings.Join(missing, ", ")),
			Missing: missing,
		}, nil
	}
	return &enginev1.ValidationResult{Valid: true}, nil
}

// Synthesize emits mono S16LE silence for cfg.DurationMS in ~20 ms blocks and
// emits one index mark at the start. It honours context cancellation between
// blocks (the host's guaranteed stop mechanism).
func (e *helloEngine) Synthesize(ctx context.Context, _ *enginev1.SynthRequest, sink enginesdk.Sink) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := sink.Mark("hello"); err != nil {
		return err
	}
	remaining := e.cfg.DurationMS
	for remaining > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		ms := uint32(blockMillis)
		if remaining < ms {
			ms = remaining
		}
		frames := e.cfg.SampleRate * ms / 1000
		if frames == 0 {
			frames = 1
		}
		if err := sink.WritePCM(make([]byte, frames*2), e.cfg.SampleRate, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
			return err
		}
		remaining -= ms
	}
	return nil
}

func (e *helloEngine) Cancel(_ context.Context, _ string) (bool, error) {
	// No native cooperative cancel: the host's stream-context cancellation is
	// the stop mechanism (ADR-0007 §2.2 rule 5).
	return false, nil
}

func (e *helloEngine) Shutdown(_ context.Context) error { return nil }

func main() {
	cfg, err := loadConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "voicego-engine-hello: config error: %v\n", err)
		os.Exit(1)
	}
	enginesdk.Serve(enginesdk.Adapt(&helloEngine{cfg: cfg}))
}
