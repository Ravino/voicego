package main

import (
	"context"
	"fmt"
	"log/slog"
	"runtime"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	enginev1 "voicego/pkg/api/engine/v1"
	enginesdk "voicego/pkg/sdk/engine"
)

// engineName MUST equal the <name> in the binary voicego-engine-<name>.
const engineName = "piper-streaming"

// pluginVersion is the semver of this plugin binary.
const pluginVersion = "1.1.0"

// shutdownWait is the deadline the engine gives in-flight work on Shutdown.
const shutdownWait = 5 * time.Second

// queuePurgeWindow mirrors the wrapper's queue purge window (K=2). It is kept
// here so diagnostics and the lifecycle contract document the same constant.
const queuePurgeWindow int64 = 2

// piperEngine implements enginesdk.Engine over the piper-streaming backend.
// The external C ABI wrapper owns model discovery, the catalogue, LRU/preload,
// sanitizer, wire-param mapping, cold-load grace and the streaming scheduler;
// this layer owns utterance lifecycle, cancellation mapping and shutdown.
type piperEngine struct {
	logger *slog.Logger
	cfg    *parsedConfig

	backend          backend
	libVersion       string
	catalog          *catalog
	resolvedModelDir string
	warner           unsupportedKnobWarner

	mu         sync.Mutex
	activeSet  map[uint64]*activeUtterance
	activeByID map[string]*activeUtterance
	nextToken  uint64
	closed     bool

	inFlight      sync.WaitGroup
	shutdownStart sync.Once
	shutdownDone  chan struct{}
	shutdownErr   error
}

type activeUtterance struct {
	id        string
	cancel    context.CancelFunc
	cancelled bool
}

var _ enginesdk.Engine = (*piperEngine)(nil)

func newEngine(cfg *parsedConfig, logger *slog.Logger) *piperEngine {
	if logger == nil {
		logger = slog.Default()
	}
	if defaultBackendCtor == nil {
		panic("piper-streaming: no backend constructor registered (build tag misconfiguration)")
	}
	return &piperEngine{
		logger:       logger,
		cfg:          cfg,
		backend:      defaultBackendCtor(cfg, logger),
		libVersion:   "unknown",
		activeSet:    make(map[uint64]*activeUtterance),
		activeByID:   make(map[string]*activeUtterance),
		shutdownDone: make(chan struct{}),
	}
}

func (e *piperEngine) init() error {
	if e.cfg == nil {
		return fmt.Errorf("%w: nil config", ErrPluginInit)
	}
	if e.backend == nil {
		return fmt.Errorf("%w: no backend", ErrPluginInit)
	}
	if err := e.backend.init(); err != nil {
		return err
	}
	e.catalog = e.backend.catalog()
	if e.catalog == nil || len(e.catalog.listVoices("")) == 0 {
		return fmt.Errorf("%w: empty voice catalogue (models_path %q)", ErrPluginInit, e.backend.modelsDir())
	}
	e.resolvedModelDir = e.backend.modelsDir()
	if v := e.backend.version(); v != "" {
		e.libVersion = v
	}
	if e.cfg.defaultVoice != "" && !e.catalog.hasVoice(e.cfg.defaultVoice) {
		return fmt.Errorf("%w: default_voice %q not in catalogue from models_path %q",
			ErrPluginInit, e.cfg.defaultVoice, e.resolvedModelDir)
	}
	e.logger.Info("piper-streaming: catalogue ready",
		"models_path", e.resolvedModelDir,
		"voices", len(e.catalog.listVoices("")),
		"languages", len(e.catalog.listLanguages()),
		"num_threads", e.cfg.numThreads, "load", e.cfg.load, "voice_lru_cap", defaultVoiceLRUCap)
	e.warnSuboptimalConfig()
	return nil
}

func (e *piperEngine) warnSuboptimalConfig() {
	numCPU := runtime.NumCPU()
	if e.cfg.numThreads < numCPU/2 {
		e.logger.Warn("piper-streaming: num_threads underutilises CPU",
			"num_threads", e.cfg.numThreads, "num_cpu", numCPU, "default", defaultNumThreads)
	}
}

func (e *piperEngine) Info(_ context.Context) (*enginev1.EngineInfo, error) {
	return &enginev1.EngineInfo{
		Name:           engineName,
		PluginVersion:  pluginVersion,
		LibraryVersion: e.libVersion,
		Caps: &enginev1.Capabilities{
			SupportsCancel:       true,
			SupportsIndexMarks:   false,
			SupportsSsml:         false,
			SupportsProgress:     false,
			ReentrantSynthesis:   false,
			SharingMode:          enginev1.SharingMode_SHARING_SHARED,
			SupportsPunctuation:  false,
			SupportsCapLetRecogn: false,
			SupportsPitchRange:   false,
			SupportsVoiceType:    false,
			SupportsSpelling:     false,
		},
		DefaultFormat:      enginev1.PCMFormat_PCM_S16LE,
		DefaultVoice:       e.cfg.defaultVoice,
		DefaultLanguage:    e.cfg.defaultLanguage,
		DefaultPunctuation: "",
	}, nil
}

func (e *piperEngine) Languages(_ context.Context) ([]*enginev1.Language, error) {
	return e.catalog.listLanguages(), nil
}

func (e *piperEngine) Voices(_ context.Context, language string) ([]*enginev1.Voice, error) {
	return e.catalog.listVoices(language), nil
}

func (e *piperEngine) Validate(_ context.Context, req *enginev1.ValidateRequest) (*enginev1.ValidationResult, error) {
	voice := req.GetVoice()
	lang := req.GetLanguage()
	if voice == "" && lang == "" {
		if len(e.catalog.listVoices("")) == 0 {
			return &enginev1.ValidationResult{
				Valid:   false,
				Detail:  fmt.Sprintf("piper-streaming: empty voice catalogue (models_path=%q)", e.resolvedModelDir),
				Missing: []string{"piper-streaming split model bundles"},
			}, nil
		}
		return &enginev1.ValidationResult{Valid: true}, nil
	}
	var missing []string
	if lang != "" && !e.catalog.hasLanguage(lang) {
		missing = append(missing, "language "+lang)
	}
	if voice != "" && !e.catalog.hasVoice(voice) {
		missing = append(missing, "voice "+voice)
	}
	if len(missing) > 0 {
		return &enginev1.ValidationResult{
			Valid:   false,
			Detail:  fmt.Sprintf("piper-streaming: not in catalogue: voice=%q language=%q", voice, lang),
			Missing: missing,
		}, nil
	}
	return &enginev1.ValidationResult{Valid: true}, nil
}

func (e *piperEngine) beginUtterance(ctx context.Context, id string) (context.Context, uint64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil, 0, ErrClosed
	}
	if id != "" {
		if _, exists := e.activeByID[id]; exists {
			return nil, 0, status.Error(codes.AlreadyExists, "piper-streaming utterance ID is already active")
		}
	}
	child, cancel := context.WithCancel(ctx)
	e.nextToken++
	token := e.nextToken
	u := &activeUtterance{id: id, cancel: cancel}
	e.activeSet[token] = u
	if id != "" {
		e.activeByID[id] = u
	}
	e.inFlight.Add(1)
	return child, token, nil
}

func (e *piperEngine) finishUtterance(token uint64) {
	e.mu.Lock()
	u := e.activeSet[token]
	delete(e.activeSet, token)
	if u != nil {
		if cur := e.activeByID[u.id]; cur == u {
			delete(e.activeByID, u.id)
		}
	}
	e.mu.Unlock()
	if u != nil {
		u.cancel()
	}
	e.inFlight.Done()
}

func (e *piperEngine) Synthesize(ctx context.Context, req *enginev1.SynthRequest, sink enginesdk.Sink) error {
	if req == nil {
		req = &enginev1.SynthRequest{}
	}
	childCtx, token, err := e.beginUtterance(ctx, req.GetUtteranceId())
	if err != nil {
		return err
	}
	defer e.finishUtterance(token)
	if tracePiperTextEnabled {
		e.logger.Debug("piper-streaming: raw text bytes received",
			"voice", req.GetVoice(), "text", req.GetText())
	}
	e.logger.Debug("piper-streaming: received SynthRequest",
		"voice", req.GetVoice(), "lang", req.GetLanguage(),
		"text_len", len(req.GetText()), "ssml_flag", req.GetSsml())
	e.warner.warnRequestParams(e.logger, req.GetPunctuation(), req.GetCapLetRecogn(),
		req.GetPitchRange(), req.GetVoiceType(), req.GetSpelling())
	e.warner.warnIfSeen(e.logger, mapParams(req.GetRate(), req.GetPitch(), req.GetVolume()))
	tr := newTraceCtx(req.GetText(), req.GetVoice())
	tr.stage(e.logger, "synth_enter")
	if err := e.backend.synthesize(childCtx, req, sink, tr); err != nil {
		if childCtx.Err() != nil && err != ErrSuperseded {
			return childCtx.Err()
		}
		return err
	}
	return nil
}

func (e *piperEngine) Cancel(_ context.Context, utteranceID string) (bool, error) {
	if utteranceID == "" {
		return false, nil
	}
	e.mu.Lock()
	u := e.activeByID[utteranceID]
	if u == nil || u.cancelled {
		e.mu.Unlock()
		return false, nil
	}
	u.cancelled = true
	cancel := u.cancel
	e.mu.Unlock()
	cancel()
	return true, nil
}

func (e *piperEngine) Shutdown(ctx context.Context) error {
	e.shutdownStart.Do(func() {
		e.mu.Lock()
		e.closed = true
		cancels := make([]context.CancelFunc, 0, len(e.activeSet))
		for _, u := range e.activeSet {
			if !u.cancelled {
				u.cancelled = true
				cancels = append(cancels, u.cancel)
			}
		}
		e.mu.Unlock()
		for _, cancel := range cancels {
			cancel()
		}
		done := make(chan struct{})
		e.shutdownDone = done
		go func() {
			defer close(done)
			e.inFlight.Wait()
			cleanupCtx, cancel := context.WithTimeout(context.Background(), shutdownWait)
			defer cancel()
			if e.backend != nil {
				e.shutdownErr = e.backend.shutdown(cleanupCtx)
			}
		}()
	})
	select {
	case <-e.shutdownDone:
		return e.shutdownErr
	default:
	}
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-e.shutdownDone:
		return e.shutdownErr
	case <-ctx.Done():
		return fmt.Errorf("piper-streaming shutdown: %w", ctx.Err())
	}
}
