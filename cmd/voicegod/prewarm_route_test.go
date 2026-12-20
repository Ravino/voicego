package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"voicego/internal/config"
	"voicego/internal/dispatch"
	apisink "voicego/pkg/api/sink"
	apitypes "voicego/pkg/api/types"
)

func TestEngineOutputOverridesOnlyEnabledNonEmpty(t *testing.T) {
	root := config.Root{Engines: config.EnginesSection{Engine: []config.EngineV2Spec{
		{Name: "a", Enabled: true, Load: config.LoadEagerToken, OutputModule: "alsa"},
		{Name: "b", Enabled: false, Load: config.LoadEagerToken, OutputModule: "null"},
		{Name: "c", Enabled: true, Load: config.LoadEagerToken},
		{Name: "d", Enabled: true, Load: config.LoadEagerToken, OutputModule: config.OutputModuleAuto},
	}}}
	got := engineOutputOverrides(root)
	if len(got) != 2 || got["a"] != "alsa" || got["d"] != config.OutputModuleAuto {
		t.Fatalf("engineOutputOverrides = %v, want {a:alsa d:auto}", got)
	}
	if _, ok := got["b"]; ok {
		t.Error("disabled engine override included")
	}
	if _, ok := got["c"]; ok {
		t.Error("empty engine override included")
	}
}

func TestSinkPrewarmPlanForCandidates(t *testing.T) {
	streamable := &wiringSinkPlugin{name: "null", methodSC: true, capsSC: true}
	fixed := &wiringSinkPlugin{name: "fixed"}
	sinks := map[string]apisink.Plugin{"null": streamable, "fixed": fixed}

	module, pcm, ok, reason := sinkPrewarmPlanForCandidates(
		prewarmRoot(true, config.DefaultSinkPrewarmRateHz, "auto"),
		sinks, knownMonoS16, []string{"null", "fixed"},
	)
	if !ok || reason != "" || module != "null" || pcm.SampleRate != config.DefaultSinkPrewarmRateHz {
		t.Fatalf("plan = (%q,%+v,%t,%q), want first candidate null", module, pcm, ok, reason)
	}

	module, _, ok, reason = sinkPrewarmPlanForCandidates(
		prewarmRoot(true, config.DefaultSinkPrewarmRateHz, "auto"),
		sinks, knownMonoS16, nil,
	)
	if ok || reason != prewarmSkipNoModule || module != "" {
		t.Fatalf("empty candidates = (%q,%t,%q)", module, ok, reason)
	}

	module, _, ok, reason = sinkPrewarmPlanForCandidates(
		prewarmRoot(true, config.DefaultSinkPrewarmRateHz, "auto"),
		sinks, knownMonoS16, []string{"fixed", "null"},
	)
	if ok || reason != prewarmSkipNotStreamConfigurable || module != "fixed" {
		t.Fatalf("non-stream-configurable first = (%q,%t,%q)", module, ok, reason)
	}

	module, _, ok, reason = sinkPrewarmPlanForCandidates(
		prewarmRoot(false, config.DefaultSinkPrewarmRateHz, "auto"),
		sinks, knownMonoS16, []string{"null"},
	)
	if ok || reason != prewarmSkipDisabled {
		t.Fatalf("disabled = (%q,%t,%q)", module, ok, reason)
	}
}

// prewarmFakeSink is a counting stream-configurable plugin with an optional
// open error for main-level prewarm route tests.
type prewarmFakeSink struct {
	name    string
	openErr error
	opens   atomic.Int32
}

func (s *prewarmFakeSink) Info() apisink.Info {
	return apisink.Info{Name: s.name, Caps: apisink.Caps{StreamConfigurable: true}}
}
func (s *prewarmFakeSink) SupportsStreamConfigurable() bool { return true }
func (s *prewarmFakeSink) Open(context.Context, apisink.Config) error {
	s.opens.Add(1)
	return s.openErr
}
func (s *prewarmFakeSink) Write(context.Context, apisink.AudioChunk) error { return nil }
func (s *prewarmFakeSink) Drain(context.Context) error                     { return nil }
func (s *prewarmFakeSink) Cancel(context.Context) error                    { return nil }
func (s *prewarmFakeSink) Close() error                                    { return nil }

type lockedLogBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedLogBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedLogBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestMaybeStartSinkPrewarmUsesEngineOverride(t *testing.T) {
	alsa := &prewarmFakeSink{name: "alsa"}
	null := &prewarmFakeSink{name: "null"}
	disp, err := dispatch.New(
		activationTestRouter{},
		map[string]apisink.Plugin{"alsa": alsa, "null": null},
		map[string]apisink.Config{"alsa": {Name: "alsa"}, "null": {Name: "null"}},
		dispatch.Defaults{
			Engine:              "espeak-ng",
			OutputModule:        "null",
			EngineOutputModules: map[string]string{"espeak-ng": "alsa"},
		},
		dispatch.Config{IdleTTL: time.Second},
		slog.New(slog.DiscardHandler),
	)
	if err != nil {
		t.Fatalf("dispatch.New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = disp.Shutdown(ctx)
		_ = disp.CloseSinks(ctx)
	})
	root := prewarmRoot(true, config.DefaultSinkPrewarmRateHz, "null")
	root.Engines.Engine = []config.EngineV2Spec{
		{Name: "espeak-ng", Enabled: true, Load: config.LoadEagerToken, OutputModule: "alsa"},
	}
	sinks := map[string]apisink.Plugin{"alsa": alsa, "null": null}
	if !maybeStartSinkPrewarm(t.Context(), disp, slog.New(slog.DiscardHandler), root, sinks, knownMonoS16) {
		t.Fatal("maybeStartSinkPrewarm did not start")
	}
	waitOpens(t, alsa, 1)
	if got := null.opens.Load(); got != 0 {
		t.Fatalf("defaults null opens = %d, want 0 (engine override wins prewarm)", got)
	}
}

func TestMaybeStartSinkPrewarmAutoFallback(t *testing.T) {
	pw := &prewarmFakeSink{name: "pipewire", openErr: errors.New("no pipewire")}
	alsa := &prewarmFakeSink{name: "alsa"}
	buf := &lockedLogBuffer{}
	logger := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	disp, err := dispatch.New(
		activationTestRouter{},
		map[string]apisink.Plugin{"pipewire": pw, "alsa": alsa},
		map[string]apisink.Config{"pipewire": {Name: "pipewire"}, "alsa": {Name: "alsa"}},
		dispatch.Defaults{Engine: "espeak-ng", OutputModule: "auto"},
		dispatch.Config{IdleTTL: time.Second},
		logger,
	)
	if err != nil {
		t.Fatalf("dispatch.New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = disp.Shutdown(ctx)
		_ = disp.CloseSinks(ctx)
	})
	root := prewarmRoot(true, config.DefaultSinkPrewarmRateHz, "auto")
	sinks := map[string]apisink.Plugin{"pipewire": pw, "alsa": alsa}
	if !maybeStartSinkPrewarm(t.Context(), disp, logger, root, sinks, knownMonoS16) {
		t.Fatal("maybeStartSinkPrewarm did not start")
	}
	waitOpens(t, alsa, 1)
	if got := pw.opens.Load(); got != 1 {
		t.Fatalf("pipewire opens = %d, want 1", got)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		logs := buf.String()
		if strings.Contains(logs, "voicegod: sink prewarm complete") &&
			strings.Contains(logs, "module=alsa") {
			if !strings.Contains(logs, "voicegod: output module fallback") ||
				!strings.Contains(logs, "from=pipewire") || !strings.Contains(logs, "to=alsa") {
				t.Fatalf("missing fallback log:\n%s", logs)
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("prewarm completion log missing:\n%s", buf.String())
}

func waitOpens(t *testing.T, s *prewarmFakeSink, want int32) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if s.opens.Load() >= want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("sink %s opens = %d, want >= %d", s.name, s.opens.Load(), want)
}

var _ = apitypes.FormatS16LE
