//go:build linux && espeak_real && cgo

package main

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	enginev1 "voicego/pkg/api/engine/v1"
	enginesdk "voicego/pkg/sdk/engine"
)

const backendShutdownTimeout = 5 * time.Second

// espeakEngine implements enginesdk.Engine over the external C ABI v1 static
// library (libespeak_tts.a). The wrapper serialises synthesis internally;
// this layer owns utterance lifecycle, cancellation mapping and shutdown.
type espeakEngine struct {
	logger *slog.Logger
	cfg    *parsedConfig

	backend    *nativeBackend
	libVersion string
	sampleRate uint32
	catalog    *catalog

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

var _ enginesdk.Engine = (*espeakEngine)(nil)

func newEngine(cfg *parsedConfig, logger *slog.Logger) *espeakEngine {
	if logger == nil {
		logger = slog.Default()
	}
	return &espeakEngine{
		logger:       logger,
		cfg:          cfg,
		libVersion:   "unknown",
		activeSet:    make(map[uint64]*activeUtterance),
		activeByID:   make(map[string]*activeUtterance),
		shutdownDone: make(chan struct{}),
	}
}

func (e *espeakEngine) init() error {
	b, err := newNativeBackend(e.cfg)
	if err != nil {
		return err
	}
	e.backend = b
	if b.libVer != "" {
		e.libVersion = b.libVer
	}
	e.sampleRate = b.sampleRate
	e.catalog = b.catalog
	return nil
}

func (e *espeakEngine) Info(_ context.Context) (*enginev1.EngineInfo, error) {
	return &enginev1.EngineInfo{
		Name:           engineName,
		PluginVersion:  pluginVersion,
		LibraryVersion: e.libVersion,
		Caps: &enginev1.Capabilities{
			SupportsCancel:       true,
			SupportsIndexMarks:   true,
			SupportsSsml:         true,
			SupportsProgress:     false,
			ReentrantSynthesis:   false,
			SharingMode:          enginev1.SharingMode_SHARING_SHARED,
			SupportsPunctuation:  true,
			SupportsCapLetRecogn: true,
			SupportsPitchRange:   true,
			SupportsVoiceType:    true,
			SupportsSpelling:     true,
		},
		DefaultFormat:      enginev1.PCMFormat_PCM_S16LE,
		DefaultVoice:       e.cfg.defaultVoice,
		DefaultLanguage:    e.cfg.defaultLanguage,
		DefaultPunctuation: e.cfg.defaultPunctuation,
	}, nil
}

func (e *espeakEngine) Languages(_ context.Context) ([]*enginev1.Language, error) {
	return e.catalog.listLanguages(), nil
}

func (e *espeakEngine) Voices(_ context.Context, language string) ([]*enginev1.Voice, error) {
	return e.catalog.listVoices(language), nil
}

func (e *espeakEngine) Validate(_ context.Context, req *enginev1.ValidateRequest) (*enginev1.ValidationResult, error) {
	voice := req.GetVoice()
	lang := req.GetLanguage()

	if voice == "" && lang == "" {
		if len(e.catalog.listVoices("")) == 0 {
			return &enginev1.ValidationResult{
				Valid:   false,
				Detail:  "espeak: empty voice catalogue (check voice_data_path)",
				Missing: []string{"espeak-data voices"},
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
			Detail:  fmt.Sprintf("espeak: not in catalogue: voice=%q language=%q", voice, lang),
			Missing: missing,
		}, nil
	}
	return &enginev1.ValidationResult{Valid: true}, nil
}

func (e *espeakEngine) beginUtterance(ctx context.Context, id string) (context.Context, uint64, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil, 0, status.Error(codes.FailedPrecondition, "espeak engine is shut down")
	}
	if id != "" {
		if _, exists := e.activeByID[id]; exists {
			return nil, 0, status.Error(codes.AlreadyExists, "espeak utterance ID is already active")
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

func (e *espeakEngine) finishUtterance(token uint64) {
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

func (e *espeakEngine) Synthesize(ctx context.Context, req *enginev1.SynthRequest, sink enginesdk.Sink) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil {
		req = &enginev1.SynthRequest{}
	}
	childCtx, token, err := e.beginUtterance(ctx, req.GetUtteranceId())
	if err != nil {
		return err
	}
	defer e.finishUtterance(token)
	if err := childCtx.Err(); err != nil {
		return err
	}
	e.logger.Debug("espeak: received SynthRequest",
		"voice", req.GetVoice(),
		"lang", req.GetLanguage(),
		"text_len", len(req.GetText()),
		"utterance_id", req.GetUtteranceId(),
	)
	if err := e.backend.synthesize(childCtx, req, sink); err != nil {
		if ctxErr := childCtx.Err(); ctxErr != nil {
			return ctxErr
		}
		return err
	}
	if err := childCtx.Err(); err != nil {
		return err
	}
	return nil
}

func (e *espeakEngine) Cancel(_ context.Context, utteranceID string) (bool, error) {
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

func (e *espeakEngine) Shutdown(ctx context.Context) error {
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
			cleanupCtx, cancel := context.WithTimeout(context.Background(), backendShutdownTimeout)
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
		return fmt.Errorf("espeak shutdown: %w", ctx.Err())
	}
}
