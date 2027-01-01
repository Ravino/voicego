//go:build linux && rhvoice_real && cgo

package main

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	enginev1 "voicego/pkg/api/engine/v1"
	enginesdk "voicego/pkg/sdk/engine"
)

const backendShutdownTimeout = 5 * time.Second

// rhvoiceEngine implements enginesdk.Engine over the external C ABI v1 static
// library (libRHVoice_tts.a). The wrapper serialises synthesis internally;
// this layer owns utterance lifecycle, cancellation mapping and shutdown.
type rhvoiceEngine struct {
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

var _ enginesdk.Engine = (*rhvoiceEngine)(nil)

func newEngine(cfg *parsedConfig, logger *slog.Logger) *rhvoiceEngine {
	if logger == nil {
		logger = slog.Default()
	}
	return &rhvoiceEngine{
		logger:       logger,
		cfg:          cfg,
		libVersion:   "unknown",
		activeSet:    make(map[uint64]*activeUtterance),
		activeByID:   make(map[string]*activeUtterance),
		shutdownDone: make(chan struct{}),
	}
}

func (e *rhvoiceEngine) init() error {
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
	if len(e.catalog.listVoices("")) == 0 {
		return fmt.Errorf("%w: empty voice catalogue (check data_path %q)", ErrRHVoiceInit, e.cfg.dataPath)
	}
	if e.cfg.defaultVoice != "" && !e.catalog.hasVoice(e.cfg.defaultVoice) {
		return e.defaultVoiceError(e.cfg.defaultVoice)
	}
	return nil
}

// defaultVoiceError explains an unknown default_voice with the voices that are
// actually installed. RHVoice profile names are case-sensitive ("Bdl", not
// "BDL"), and English-only installations (rhvoice-english without a Russian
// voice package) cannot use the sample config's "Irina" default.
func (e *rhvoiceEngine) defaultVoiceError(configured string) error {
	voices := e.catalog.listVoices("")
	names := make([]string, 0, len(voices))
	suggestion := ""
	onlyEnglish := len(voices) > 0
	for _, v := range voices {
		name := v.GetName()
		names = append(names, name)
		if suggestion == "" && strings.EqualFold(name, configured) {
			suggestion = name
		}
		lang := strings.ToLower(v.GetLanguage())
		if lang != "en" && !strings.HasPrefix(lang, "en-") && !strings.HasPrefix(lang, "en_") {
			onlyEnglish = false
		}
	}
	suffix := ""
	if suggestion != "" {
		suffix += fmt.Sprintf(" (voice names are case-sensitive; did you mean %q?)", suggestion)
	}
	if onlyEnglish {
		suffix += " (only English voices are installed; install an RHVoice language package or set default_language = \"en\")"
	}
	return fmt.Errorf("%w: default_voice %q not in catalogue; available voices: %s%s",
		ErrRHVoiceInit, configured, strings.Join(names, ", "), suffix)
}

func (e *rhvoiceEngine) Info(_ context.Context) (*enginev1.EngineInfo, error) {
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
			SupportsPitchRange:   false,
			SupportsVoiceType:    true,
			SupportsSpelling:     true,
		},
		DefaultFormat:      enginev1.PCMFormat_PCM_S16LE,
		DefaultVoice:       e.cfg.defaultVoice,
		DefaultLanguage:    e.cfg.defaultLanguage,
		DefaultPunctuation: e.cfg.defaultPunctuation,
	}, nil
}

func (e *rhvoiceEngine) Languages(_ context.Context) ([]*enginev1.Language, error) {
	return e.catalog.listLanguages(), nil
}

func (e *rhvoiceEngine) Voices(_ context.Context, language string) ([]*enginev1.Voice, error) {
	return e.catalog.listVoices(language), nil
}

func (e *rhvoiceEngine) Validate(_ context.Context, req *enginev1.ValidateRequest) (*enginev1.ValidationResult, error) {
	voice := req.GetVoice()
	lang := req.GetLanguage()

	if voice == "" && lang == "" {
		if len(e.catalog.listVoices("")) == 0 {
			return &enginev1.ValidationResult{
				Valid:   false,
				Detail:  "rhvoice: empty voice catalogue (check data_path)",
				Missing: []string{"RHVoice voices"},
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
			Detail:  fmt.Sprintf("rhvoice: not in catalogue: voice=%q language=%q", voice, lang),
			Missing: missing,
		}, nil
	}
	return &enginev1.ValidationResult{Valid: true}, nil
}

func (e *rhvoiceEngine) beginUtterance(ctx context.Context, id string) (context.Context, uint64, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil, 0, status.Error(codes.FailedPrecondition, "rhvoice engine is shut down")
	}
	if id != "" {
		if _, exists := e.activeByID[id]; exists {
			return nil, 0, status.Error(codes.AlreadyExists, "rhvoice utterance ID is already active")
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

func (e *rhvoiceEngine) finishUtterance(token uint64) {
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

func (e *rhvoiceEngine) Synthesize(ctx context.Context, req *enginev1.SynthRequest, sink enginesdk.Sink) error {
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
	e.logger.Debug("rhvoice: received SynthRequest",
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

func (e *rhvoiceEngine) Cancel(_ context.Context, utteranceID string) (bool, error) {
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

func (e *rhvoiceEngine) Shutdown(ctx context.Context) error {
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
		return fmt.Errorf("rhvoice shutdown: %w", ctx.Err())
	}
}
