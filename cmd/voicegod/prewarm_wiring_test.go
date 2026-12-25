package main

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	"voicego/internal/config"
	enginehost "voicego/internal/plugin"
	enginev1 "voicego/pkg/api/engine/v1"
	apisink "voicego/pkg/api/sink"
	apitypes "voicego/pkg/api/types"
)

type wiringSinkPlugin struct {
	name     string
	methodSC bool // SupportsStreamConfigurable() return value
	capsSC   bool // Info().Caps.StreamConfigurable value
}

func (p *wiringSinkPlugin) Info() apisink.Info {
	return apisink.Info{
		Name: p.name,
		Caps: apisink.Caps{StreamConfigurable: p.capsSC},
	}
}
func (p *wiringSinkPlugin) Open(context.Context, apisink.Config) error { return nil }
func (p *wiringSinkPlugin) SupportsStreamConfigurable() bool {
	return p.methodSC
}
func (p *wiringSinkPlugin) Write(context.Context, apisink.AudioChunk) error { return nil }
func (p *wiringSinkPlugin) Drain(context.Context) error                     { return nil }
func (p *wiringSinkPlugin) Cancel(context.Context) error                    { return nil }
func (p *wiringSinkPlugin) Close() error                                    { return nil }

var _ apisink.Plugin = (*wiringSinkPlugin)(nil)

func prewarmRoot(enabled bool, rate int, module string) config.Root {
	var root config.Root
	root.Server.SinkPrewarm = enabled
	root.Server.SinkPrewarmRateHz = rate
	root.Defaults.OutputModule = module
	root.Defaults.Engine = "espeak-ng"
	return root
}

var knownMonoS16 = prewarmEngineFormat{
	Name:         "espeak-ng",
	Known:        true,
	Channels:     1,
	SampleFormat: apitypes.FormatS16LE,
}

func TestSinkPrewarmPlan(t *testing.T) {
	streamable := &wiringSinkPlugin{name: "null", methodSC: true, capsSC: true}
	fixed := &wiringSinkPlugin{name: "fixed"}

	t.Run("default true and default rate", func(t *testing.T) {
		module, pcm, ok, reason := sinkPrewarmPlan(
			prewarmRoot(true, config.DefaultSinkPrewarmRateHz, "null"),
			map[string]apisink.Plugin{"null": streamable},
			knownMonoS16,
		)
		if !ok || reason != "" {
			t.Fatalf("ok=%t reason=%q, want enabled", ok, reason)
		}
		if module != "null" {
			t.Errorf("module = %q, want null", module)
		}
		want := apitypes.PCMFormat{SampleRate: 22050, Channels: 1, SampleFormat: apitypes.FormatS16LE}
		if pcm != want {
			t.Errorf("pcm = %+v, want %+v", pcm, want)
		}
	})

	t.Run("explicit disabled", func(t *testing.T) {
		_, _, ok, reason := sinkPrewarmPlan(
			prewarmRoot(false, config.DefaultSinkPrewarmRateHz, "null"),
			map[string]apisink.Plugin{"null": streamable},
			knownMonoS16,
		)
		if ok || reason != prewarmSkipDisabled {
			t.Fatalf("ok=%t reason=%q, want disabled", ok, reason)
		}
	})

	t.Run("custom rate", func(t *testing.T) {
		_, pcm, ok, _ := sinkPrewarmPlan(
			prewarmRoot(true, 48000, "null"),
			map[string]apisink.Plugin{"null": streamable},
			knownMonoS16,
		)
		if !ok || pcm.SampleRate != 48000 || pcm.Channels != 1 || pcm.SampleFormat != apitypes.FormatS16LE {
			t.Fatalf("pcm = %+v ok=%t, want 48000/mono/s16le", pcm, ok)
		}
	})

	t.Run("zero rate selects default", func(t *testing.T) {
		_, pcm, ok, _ := sinkPrewarmPlan(
			prewarmRoot(true, 0, "null"),
			map[string]apisink.Plugin{"null": streamable},
			knownMonoS16,
		)
		if !ok || pcm.SampleRate != config.DefaultSinkPrewarmRateHz {
			t.Fatalf("pcm = %+v ok=%t, want default rate", pcm, ok)
		}
	})

	t.Run("non-stream-configurable skipped", func(t *testing.T) {
		module, _, ok, reason := sinkPrewarmPlan(
			prewarmRoot(true, config.DefaultSinkPrewarmRateHz, "fixed"),
			map[string]apisink.Plugin{"fixed": fixed},
			knownMonoS16,
		)
		if ok || reason != prewarmSkipNotStreamConfigurable || module != "fixed" {
			t.Fatalf("ok=%t reason=%q module=%q, want not-stream-configurable", ok, reason, module)
		}
	})

	t.Run("method false overrides conflicting Info capability", func(t *testing.T) {
		conflict := &wiringSinkPlugin{name: "conflict", methodSC: false, capsSC: true}
		module, _, ok, reason := sinkPrewarmPlan(
			prewarmRoot(true, config.DefaultSinkPrewarmRateHz, "conflict"),
			map[string]apisink.Plugin{"conflict": conflict},
			knownMonoS16,
		)
		if ok || reason != prewarmSkipNotStreamConfigurable || module != "conflict" {
			t.Fatalf("ok=%t reason=%q module=%q, want not-stream-configurable", ok, reason, module)
		}
	})

	t.Run("method true overrides conflicting Info capability", func(t *testing.T) {
		conflict := &wiringSinkPlugin{name: "conflict", methodSC: true, capsSC: false}
		_, _, ok, reason := sinkPrewarmPlan(
			prewarmRoot(true, config.DefaultSinkPrewarmRateHz, "conflict"),
			map[string]apisink.Plugin{"conflict": conflict},
			knownMonoS16,
		)
		if !ok || reason != "" {
			t.Fatalf("ok=%t reason=%q, want allowed (method is authoritative)", ok, reason)
		}
	})

	t.Run("unknown module", func(t *testing.T) {
		module, _, ok, reason := sinkPrewarmPlan(
			prewarmRoot(true, config.DefaultSinkPrewarmRateHz, "missing"),
			map[string]apisink.Plugin{"null": streamable},
			knownMonoS16,
		)
		if ok || reason != prewarmSkipUnknownModule || module != "missing" {
			t.Fatalf("ok=%t reason=%q module=%q", ok, reason, module)
		}
	})

	t.Run("no default module", func(t *testing.T) {
		_, _, ok, reason := sinkPrewarmPlan(
			prewarmRoot(true, config.DefaultSinkPrewarmRateHz, ""),
			map[string]apisink.Plugin{"null": streamable},
			knownMonoS16,
		)
		if ok || reason != prewarmSkipNoModule {
			t.Fatalf("ok=%t reason=%q, want no-default-module", ok, reason)
		}
	})

	t.Run("unknown engine format skipped", func(t *testing.T) {
		unknown := prewarmEngineFormat{Name: "lazy-engine"}
		module, _, ok, reason := sinkPrewarmPlan(
			prewarmRoot(true, config.DefaultSinkPrewarmRateHz, "null"),
			map[string]apisink.Plugin{"null": streamable},
			unknown,
		)
		if ok || reason != prewarmSkipUnknownEngineFormat || module != "null" {
			t.Fatalf("ok=%t reason=%q module=%q, want unknown-engine-format", ok, reason, module)
		}
	})

	t.Run("F32LE engine allowed at default format", func(t *testing.T) {
		f32 := prewarmEngineFormat{Name: "f32", Known: true, Channels: 1, SampleFormat: apitypes.FormatF32LE}
		_, pcm, ok, reason := sinkPrewarmPlan(
			prewarmRoot(true, config.DefaultSinkPrewarmRateHz, "null"),
			map[string]apisink.Plugin{"null": streamable},
			f32,
		)
		if !ok || reason != "" {
			t.Fatalf("ok=%t reason=%q, want F32LE prewarm allowed", ok, reason)
		}
		if pcm.SampleFormat != apitypes.FormatF32LE || pcm.Channels != 1 {
			t.Fatalf("pcm = %+v, want mono F32LE", pcm)
		}
	})

	t.Run("unknown sample format skipped", func(t *testing.T) {
		bad := prewarmEngineFormat{Name: "bad", Known: true, Channels: 1, SampleFormat: apitypes.SampleFormat(9)}
		_, _, ok, reason := sinkPrewarmPlan(
			prewarmRoot(true, config.DefaultSinkPrewarmRateHz, "null"),
			map[string]apisink.Plugin{"null": streamable},
			bad,
		)
		if ok || reason != prewarmSkipUnknownEngineFormat {
			t.Fatalf("ok=%t reason=%q, want unknown-engine-format", ok, reason)
		}
	})

	t.Run("stereo engine skipped", func(t *testing.T) {
		stereo := prewarmEngineFormat{Name: "stereo", Known: true, Channels: 2, SampleFormat: apitypes.FormatS16LE}
		_, _, ok, reason := sinkPrewarmPlan(
			prewarmRoot(true, config.DefaultSinkPrewarmRateHz, "null"),
			map[string]apisink.Plugin{"null": streamable},
			stereo,
		)
		if ok || reason != prewarmSkipEngineFormat {
			t.Fatalf("ok=%t reason=%q, want engine-not-mono", ok, reason)
		}
	})
}

func TestEngineInfoPrewarmFormat(t *testing.T) {
	if got := engineInfoPrewarmFormat("lazy", nil); got.Known {
		t.Fatalf("nil info = %+v, want unknown", got)
	}
	s16 := engineInfoPrewarmFormat("espeak", &enginev1.EngineInfo{Name: "espeak", DefaultFormat: enginev1.PCMFormat_PCM_S16LE})
	if !s16.Known || s16.Channels != 1 || s16.SampleFormat != apitypes.FormatS16LE {
		t.Fatalf("S16LE info = %+v, want known mono S16LE", s16)
	}
	f32 := engineInfoPrewarmFormat("f32", &enginev1.EngineInfo{Name: "f32", DefaultFormat: enginev1.PCMFormat_PCM_F32LE})
	if !f32.Known || f32.SampleFormat != apitypes.FormatF32LE {
		t.Fatalf("F32LE info = %+v, want known F32LE", f32)
	}
	unknown := engineInfoPrewarmFormat("bad", &enginev1.EngineInfo{Name: "bad", DefaultFormat: enginev1.PCMFormat(99)})
	if unknown.Known {
		t.Fatalf("unknown format info = %+v, want unknown", unknown)
	}
}

func TestMaybeStartSinkPrewarmSkipsNonConfigurableAndLogs(t *testing.T) {
	var b strings.Builder
	logger := slog.New(slog.NewTextHandler(&b, &slog.HandlerOptions{Level: slog.LevelInfo}))
	fixed := &wiringSinkPlugin{name: "fixed"}
	started := maybeStartSinkPrewarm(
		t.Context(), nil, logger,
		prewarmRoot(true, config.DefaultSinkPrewarmRateHz, "fixed"),
		map[string]apisink.Plugin{"fixed": fixed},
		knownMonoS16,
	)
	if started {
		t.Fatal("maybeStartSinkPrewarm started for a non-stream-configurable plugin")
	}
	if got := b.String(); !strings.Contains(got, "sink prewarm skipped: module not stream-configurable") {
		t.Fatalf("missing skip log: %s", got)
	}
}

func TestMaybeStartSinkPrewarmSkipsStereoEngineAndLogs(t *testing.T) {
	var b strings.Builder
	logger := slog.New(slog.NewTextHandler(&b, &slog.HandlerOptions{Level: slog.LevelInfo}))
	streamable := &wiringSinkPlugin{name: "null", methodSC: true, capsSC: true}
	started := maybeStartSinkPrewarm(
		t.Context(), nil, logger,
		prewarmRoot(true, config.DefaultSinkPrewarmRateHz, "null"),
		map[string]apisink.Plugin{"null": streamable},
		prewarmEngineFormat{Name: "stereo", Known: true, Channels: 2, SampleFormat: apitypes.FormatS16LE},
	)
	if started {
		t.Fatal("maybeStartSinkPrewarm started for a stereo engine")
	}
	if got := b.String(); !strings.Contains(got, "sink prewarm skipped: default engine is not mono") {
		t.Fatalf("missing skip log: %s", got)
	}
}

func TestMaybeStartSinkPrewarmDisabledDoesNotStart(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	streamable := &wiringSinkPlugin{name: "null", methodSC: true, capsSC: true}
	started := maybeStartSinkPrewarm(
		t.Context(), nil, logger,
		prewarmRoot(false, config.DefaultSinkPrewarmRateHz, "null"),
		map[string]apisink.Plugin{"null": streamable},
		knownMonoS16,
	)
	if started {
		t.Fatal("maybeStartSinkPrewarm started while sink_prewarm=false")
	}
}

// A lazy default engine stays REGISTERED at boot with no handshake catalog,
// but startup prewarm must still open the default sink at the static mono
// S16LE format instead of skipping ("default engine format unknown"). The
// engine itself must remain unspawned; excluded/unknown engines still skip.
func TestPrewarmEngineFormatForLazyRegistered(t *testing.T) {
	dir := pluginDirFor(t, stubEngineSpec{name: "lazy-default", load: enginehost.LoadLazy})
	logger := slog.New(slog.DiscardHandler)
	sup := buildTestSupervisor(t, dir, logger,
		enginehost.EngineSpec{
			Name:       "lazy-default",
			Load:       enginehost.LoadLazy,
			ConfigPath: writeStubTOML(t, `mode = "silence"`),
		},
	)
	if st, ok := sup.State("lazy-default"); !ok || st != enginehost.StateRegistered {
		t.Fatalf("lazy engine state = %s (ok=%t), want REGISTERED", st, ok)
	}
	f := prewarmEngineFormatFor(sup, "lazy-default")
	if !f.Known || f.Name != "lazy-default" || f.Channels != 1 || f.SampleFormat != apitypes.FormatS16LE {
		t.Fatalf("prewarm format for lazy engine = %+v, want known mono S16LE", f)
	}
	// Lazy spawn semantics are preserved: prewarm only resolved the format.
	if st, _ := sup.State("lazy-default"); st != enginehost.StateRegistered {
		t.Fatalf("lazy engine state after format lookup = %s, want REGISTERED", st)
	}

	streamable := &wiringSinkPlugin{name: "null", methodSC: true, capsSC: true}
	module, pcm, ok, reason := sinkPrewarmPlan(
		prewarmRoot(true, config.DefaultSinkPrewarmRateHz, "null"),
		map[string]apisink.Plugin{"null": streamable},
		f,
	)
	if !ok || reason != "" || module != "null" {
		t.Fatalf("plan for lazy engine = (%q, ok=%t, reason=%q), want allowed", module, ok, reason)
	}
	if pcm.SampleRate != config.DefaultSinkPrewarmRateHz || pcm.Channels != 1 || pcm.SampleFormat != apitypes.FormatS16LE {
		t.Fatalf("pcm = %+v, want default-rate mono S16LE", pcm)
	}

	if unknown := prewarmEngineFormatFor(sup, "absent"); unknown.Known {
		t.Fatalf("prewarm format for absent engine = %+v, want unknown", unknown)
	}
}
