package fakeengine

import (
	"context"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	enginev1 "voicego/pkg/api/engine/v1"
	enginesdk "voicego/pkg/sdk/engine"
)

// Engine implements enginesdk.Engine. It is exported so tests can drive it
// directly without spawning a subprocess when that is useful; harness tests
// normally use the binary through the supervisor.
type Engine struct {
	cfg    *parsed
	logger *slog.Logger

	synthCount atomic.Int64

	mu     sync.Mutex
	active map[string]*activeUtterance
}

type activeUtterance struct {
	cancel chan struct{}
	closed bool
}

// NewEngine validates cfg and returns a fake Engine. A nil logger discards logs.
func NewEngine(cfg Config, logger *slog.Logger) (*Engine, error) {
	p, err := parseConfig(cfg)
	if err != nil {
		return nil, err
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Engine{cfg: p, logger: logger, active: make(map[string]*activeUtterance)}, nil
}

var _ enginesdk.Engine = (*Engine)(nil)

// Info implements enginesdk.Engine.
func (e *Engine) Info(_ context.Context) (*enginev1.EngineInfo, error) {
	info := &enginev1.EngineInfo{
		Name:           e.cfg.name,
		PluginVersion:  "1.0.0",
		LibraryVersion: "none (fake)",
		Caps: &enginev1.Capabilities{
			SupportsCancel:     true,
			SupportsIndexMarks: false,
			SupportsSsml:       false,
			SupportsProgress:   false,
			ReentrantSynthesis: true,
			SharingMode:        enginev1.SharingMode_SHARING_SHARED,
		},
		DefaultFormat: e.cfg.format,
	}
	if len(e.cfg.voices) > 0 {
		info.DefaultVoice = e.cfg.voices[0].Name
		info.DefaultLanguage = e.cfg.voices[0].Language
	}
	return info, nil
}

// Languages implements enginesdk.Engine.
func (e *Engine) Languages(_ context.Context) ([]*enginev1.Language, error) {
	if e.cfg.mode == ModeCatalogFail && e.cfg.catalogFailAt == "languages" {
		return nil, status.Errorf(grpcCode(e.cfg.catalogError), "fake: configured catalog failure at languages")
	}
	seen := make(map[string]struct{}, len(e.cfg.voices))
	out := make([]*enginev1.Language, 0, len(e.cfg.voices))
	for _, v := range e.cfg.voices {
		if _, ok := seen[v.Language]; ok {
			continue
		}
		seen[v.Language] = struct{}{}
		out = append(out, &enginev1.Language{Code: v.Language, Name: languageName(v.Language)})
	}
	return out, nil
}

// Voices implements enginesdk.Engine.
func (e *Engine) Voices(_ context.Context, language string) ([]*enginev1.Voice, error) {
	if e.cfg.mode == ModeCatalogFail && e.cfg.catalogFailAt == "voices" {
		return nil, status.Errorf(grpcCode(e.cfg.catalogError), "fake: configured catalog failure at voices")
	}
	out := make([]*enginev1.Voice, 0, len(e.cfg.voices))
	for _, v := range e.cfg.voices {
		if language != "" && v.Language != language {
			continue
		}
		out = append(out, &enginev1.Voice{
			Name:       v.Name,
			Language:   v.Language,
			Variant:    v.Variant,
			Gender:     v.Gender,
			SampleRate: v.SampleRate,
		})
	}
	return out, nil
}

// Validate implements enginesdk.Engine.
func (e *Engine) Validate(_ context.Context, _ *enginev1.ValidateRequest) (*enginev1.ValidationResult, error) {
	if e.cfg.mode == ModeValidateFail {
		return &enginev1.ValidationResult{
			Valid:   false,
			Detail:  "fake configured mode=validate_fail",
			Missing: []string{"fake-forced-failure"},
		}, nil
	}
	return &enginev1.ValidationResult{Valid: true}, nil
}

// Synthesize implements enginesdk.Engine.
func (e *Engine) Synthesize(ctx context.Context, req *enginev1.SynthRequest, sink enginesdk.Sink) error {
	if req == nil {
		req = &enginev1.SynthRequest{}
	}
	id := req.GetUtteranceId()
	var active *activeUtterance
	if id != "" {
		active = &activeUtterance{cancel: make(chan struct{})}
		e.mu.Lock()
		e.active[id] = active
		e.mu.Unlock()
		defer func() {
			e.mu.Lock()
			if cur, ok := e.active[id]; ok && cur == active {
				delete(e.active, id)
			}
			e.mu.Unlock()
		}()
	}
	n := e.synthCount.Add(1)
	if e.cfg.startMarker != "" {
		if err := os.WriteFile(e.cfg.startMarker, []byte(id), 0o600); err != nil {
			e.logger.Warn("fake: start_marker write failed", "err", err)
		}
	}

	if e.cfg.mode == ModeCrashOnSynth && int(n) >= e.cfg.crashOnSynthN {
		// Hard abort: the supervisor observes the gRPC connection loss and
		// drives CRASHED -> restart/backoff. os.Exit skips deferred cleanup.
		e.logger.Error("fake: crash_on_synth aborting process", "synth_n", n, "utterance_id", id)
		os.Exit(2)
	}
	if e.cfg.mode == ModeLongSynth {
		return e.streamLong(ctx, active, sink)
	}
	return e.streamShort(ctx, active, req.GetText(), sink)
}

func (e *Engine) streamShort(ctx context.Context, active *activeUtterance, text string, sink enginesdk.Sink) error {
	total := time.Duration(len(text)) * e.cfg.durationPerChar
	if total < e.cfg.minDuration {
		total = e.cfg.minDuration
	}
	const blockMillis = 10
	blockFrames := int(e.cfg.sampleRate) * blockMillis / 1000
	if blockFrames <= 0 {
		blockFrames = 1
	}
	blockBytes := blockFrames * e.cfg.bytesPerSample
	blockDur := time.Duration(blockFrames) * time.Second / time.Duration(e.cfg.sampleRate)
	pcm := make([]byte, blockBytes) // zero bytes are silence in S16LE and F32LE

	var elapsed time.Duration
	for elapsed < total {
		if err := streamStopped(ctx, active); err != nil {
			return err
		}
		if err := sink.WritePCM(pcm, e.cfg.sampleRate, 1, e.cfg.format); err != nil {
			return err
		}
		elapsed += blockDur
	}
	return nil
}

func (e *Engine) streamLong(ctx context.Context, active *activeUtterance, sink enginesdk.Sink) error {
	interval := e.cfg.longChunkEvery
	frames := int(int64(e.cfg.sampleRate) * int64(interval) / int64(time.Second))
	if frames <= 0 {
		frames = 1
	}
	pcm := make([]byte, frames*e.cfg.bytesPerSample) // zero bytes are silence
	start := time.Now()
	for {
		if err := streamStopped(ctx, active); err != nil {
			return err
		}
		if err := sink.WritePCM(pcm, e.cfg.sampleRate, 1, e.cfg.format); err != nil {
			return err
		}
		if e.cfg.longDuration > 0 && time.Since(start) >= e.cfg.longDuration {
			return nil
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-cancelChan(active):
			timer.Stop()
			return status.Error(codes.Canceled, "fake: utterance canceled")
		case <-timer.C:
		}
	}
}

// Cancel implements enginesdk.Engine. It reports accepted=true only for an
// in-flight utterance and asks that stream to stop.
func (e *Engine) Cancel(_ context.Context, utteranceID string) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	cur, ok := e.active[utteranceID]
	if !ok || cur.closed {
		return false, nil
	}
	cur.closed = true
	close(cur.cancel)
	return true, nil
}

// Shutdown implements enginesdk.Engine.
func (e *Engine) Shutdown(context.Context) error { return nil }

func streamStopped(ctx context.Context, active *activeUtterance) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if active == nil {
		return nil
	}
	select {
	case <-active.cancel:
		return status.Error(codes.Canceled, "fake: utterance canceled")
	default:
		return nil
	}
}

func cancelChan(active *activeUtterance) <-chan struct{} {
	if active == nil {
		return nil
	}
	return active.cancel
}

func languageName(code string) string {
	switch code {
	case "en-US":
		return "English (US)"
	case "en-GB":
		return "English (UK)"
	default:
		return code
	}
}

func grpcCode(name string) codes.Code {
	switch name {
	case "OK":
		return codes.OK
	case "CANCELED":
		return codes.Canceled
	case "UNKNOWN":
		return codes.Unknown
	case "INVALID_ARGUMENT":
		return codes.InvalidArgument
	case "DEADLINE_EXCEEDED":
		return codes.DeadlineExceeded
	case "NOT_FOUND":
		return codes.NotFound
	case "FAILED_PRECONDITION":
		return codes.FailedPrecondition
	case "RESOURCE_EXHAUSTED":
		return codes.ResourceExhausted
	case "UNIMPLEMENTED":
		return codes.Unimplemented
	case "UNAVAILABLE":
		return codes.Unavailable
	case "INTERNAL":
		return codes.Internal
	default:
		return codes.Internal
	}
}
