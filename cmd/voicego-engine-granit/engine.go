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
	"voicego/pkg/api/ssml"
	apitypes "voicego/pkg/api/types"
	enginesdk "voicego/pkg/sdk/engine"
)

const (
	// engineName MUST equal the <name> in the binary voicego-engine-<name>.
	engineName   = "granit"
	languageCode = "ru"

	// pluginVersion is the semver of this plugin BINARY.
	pluginVersion = "1.0.1"

	pcmFormat = enginev1.PCMFormat_PCM_S16LE

	// defaultChunkSamples is the PCM callback granularity requested from the
	// backend: 512 samples = 32 ms at 16 kHz (23 ms at 11025 Hz). The
	// synthesizer runs far faster than realtime, so this bounds first-chunk
	// latency without adding meaningful callback overhead.
	defaultChunkSamples = 512

	// backendShutdownTimeout bounds backend resource cleanup once in-flight
	// work has drained, independent of any single Shutdown caller's deadline.
	backendShutdownTimeout = 5 * time.Second
)

// granitEngine implements enginesdk.Engine over the build-selected backend.
// Concurrent Synthesize calls are safe (each stream owns an independent
// synthesizer); the Rust engine handle is shared read-only with internal
// caches. Control-plane calls are lock-free against the cached catalog.
type granitEngine struct {
	logger  *slog.Logger
	cfg     config
	backend backend
	cat     *catalog
	presets map[string]string // canonical voice id -> timbre preset

	mu     sync.Mutex
	active map[string]context.CancelFunc
	closed bool

	inFlight sync.WaitGroup

	shutdownStart sync.Once
	shutdownDone  chan struct{}
	shutdownErr   error

	warner unsupportedKnobWarner
}

var _ enginesdk.Engine = (*granitEngine)(nil)

// newEngine builds the build-selected backend and caches the voice catalogue
// built from installed packs.
func newEngine(cfg config, logger *slog.Logger) (*granitEngine, error) {
	b, err := newBackend(cfg)
	if err != nil {
		return nil, err
	}
	eng, err := newEngineWithBackend(cfg, b, logger)
	if err != nil {
		_ = b.shutdown(context.Background())
		return nil, err
	}
	return eng, nil
}

// newEngineWithBackend builds the engine over a supplied backend (tests use a
// fake; production uses newEngine).
func newEngineWithBackend(cfg config, b backend, logger *slog.Logger) (*granitEngine, error) {
	if logger == nil {
		logger = slog.Default()
	}
	var (
		entries []catalogEntry
		listErr error
	)
	if b != nil {
		entries, listErr = b.listVoices(cfg.VoicesDir)
	}
	if listErr != nil {
		logger.Warn("granit: voice catalogue unavailable", "voices_dir", cfg.VoicesDir, "err", listErr)
	}
	cat, err := buildCatalog(entries, listErr, cfg.VoicesDir, cfg, logger)
	if err != nil {
		return nil, err
	}
	if cat.issue != "" {
		logger.Warn("granit: no usable voice packs", "voices_dir", cfg.VoicesDir, "detail", cat.issue)
	}
	presets := make(map[string]string, len(cfg.VoicePresets))
	for voice, preset := range cfg.VoicePresets {
		if entry, ok := cat.find(voice); ok {
			presets[entry.ID] = preset
		}
	}
	return &granitEngine{
		logger:  logger,
		cfg:     cfg,
		backend: b,
		cat:     cat,
		presets: presets,
		active:  make(map[string]context.CancelFunc),
	}, nil
}

func (e *granitEngine) Info(context.Context) (*enginev1.EngineInfo, error) {
	libVersion := ""
	if e.backend != nil {
		libVersion = e.backend.libraryVersion()
	}
	reentrant := e.backend == nil || e.backend.reentrant()
	return &enginev1.EngineInfo{
		Name:            engineName,
		PluginVersion:   pluginVersion,
		LibraryVersion:  libVersion,
		DefaultFormat:   pcmFormat,
		DefaultVoice:    e.cat.defaultVoice,
		DefaultLanguage: languageCode,
		Caps: &enginev1.Capabilities{
			SupportsCancel:     true,
			SupportsIndexMarks: false,
			SupportsSsml:       false,
			SupportsProgress:   false,
			ReentrantSynthesis: reentrant,
			SharingMode:        enginev1.SharingMode_SHARING_SHARED,
			// Advisory per-request parameters the engine does not implement.
			SupportsPunctuation:  false,
			SupportsCapLetRecogn: false,
			SupportsPitchRange:   false,
			SupportsVoiceType:    false,
			SupportsSpelling:     false,
		},
	}, nil
}

func (e *granitEngine) Languages(context.Context) ([]*enginev1.Language, error) {
	return e.cat.languages, nil
}

func (e *granitEngine) Voices(_ context.Context, language string) ([]*enginev1.Voice, error) {
	return e.cat.listVoices(language), nil
}

func supportsLanguage(language string) bool {
	return language == "" || apitypes.MatchLanguage(language, languageCode)
}

func (e *granitEngine) Validate(_ context.Context, req *enginev1.ValidateRequest) (*enginev1.ValidationResult, error) {
	voice := req.GetVoice()
	lang := req.GetLanguage()
	result := &enginev1.ValidationResult{Valid: true}
	if e.cat.issue != "" {
		result.Valid = false
		result.Detail = "granit: " + e.cat.issue
		result.Missing = append(result.Missing, "voice packs in "+e.cfg.VoicesDir)
	}
	if voice != "" {
		if _, ok := e.cat.find(voice); !ok {
			result.Valid = false
			result.Missing = append(result.Missing, "voice "+voice)
		}
	}
	if lang != "" && !supportsLanguage(lang) {
		result.Valid = false
		result.Missing = append(result.Missing, "language "+lang)
	}
	if result.Valid && voice == "" && lang == "" && e.cat.defaultVoice == "" {
		result.Valid = false
		result.Detail = "granit: no default voice in the catalogue"
		result.Missing = append(result.Missing, "default voice")
	}
	if !result.Valid && result.Detail == "" {
		result.Detail = fmt.Sprintf("granit: not in catalogue: voice=%q language=%q", voice, lang)
	}
	return result, nil
}

func (e *granitEngine) presetFor(voiceID string) string {
	if preset, ok := e.presets[voiceID]; ok {
		return preset
	}
	if e.cfg.DefaultPreset != "" {
		return e.cfg.DefaultPreset
	}
	return "neutral"
}

func (e *granitEngine) beginUtterance(ctx context.Context, id string) (context.Context, context.CancelFunc, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil, nil, status.Error(codes.FailedPrecondition, "granit engine is shut down")
	}
	if id != "" {
		if _, exists := e.active[id]; exists {
			return nil, nil, status.Error(codes.AlreadyExists, "granit utterance ID is already active")
		}
	}
	child, cancel := context.WithCancel(ctx)
	if id != "" {
		if e.active == nil {
			e.active = make(map[string]context.CancelFunc)
		}
		e.active[id] = cancel
	}
	e.inFlight.Add(1)
	return child, cancel, nil
}

func (e *granitEngine) finishUtterance(id string, cancel context.CancelFunc) {
	cancel()
	if id != "" {
		e.mu.Lock()
		delete(e.active, id)
		e.mu.Unlock()
	}
	e.inFlight.Done()
}

func (e *granitEngine) Synthesize(ctx context.Context, req *enginev1.SynthRequest, sink enginesdk.Sink) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil {
		req = &enginev1.SynthRequest{}
	}
	name := req.GetVoice()
	if name == "" {
		name = e.cat.defaultVoice
	}
	entry, ok := e.cat.find(name)
	if !ok || !supportsLanguage(req.GetLanguage()) {
		if e.cat.issue != "" {
			return status.Error(codes.FailedPrecondition, e.cat.issue)
		}
		return status.Error(codes.InvalidArgument, "unknown granit voice or language")
	}
	text := req.GetText()
	if req.GetSsml() {
		// SupportsSsml is false; strip markup exactly like the host does when
		// a direct caller still sets ssml=true.
		text = ssml.Strip(text)
	}
	// The text crosses the C ABI as a NUL-terminated string; NUL cannot be
	// spoken, so map it to a space before trimming.
	text = strings.TrimSpace(strings.ReplaceAll(text, "\x00", " "))
	if text == "" {
		e.mu.Lock()
		closed := e.closed
		e.mu.Unlock()
		if closed {
			return status.Error(codes.FailedPrecondition, "granit engine is shut down")
		}
		return nil
	}
	if sink == nil {
		return status.Error(codes.Internal, "granit: nil PCM sink")
	}
	id := req.GetUtteranceId()
	childCtx, cancel, err := e.beginUtterance(ctx, id)
	if err != nil {
		return err
	}
	defer e.finishUtterance(id, cancel)
	if err := childCtx.Err(); err != nil {
		return err
	}
	e.logger.Debug("granit: synthesize",
		"utterance_id", id,
		"voice", entry.ID,
		"language", req.GetLanguage(),
		"text_len", len(text),
		"rate_wire", req.GetRate(),
		"pitch_wire", req.GetPitch(),
		"volume_wire", req.GetVolume(),
		"preset", e.presetFor(entry.ID),
	)
	e.warner.warnIfSeen(e.logger,
		req.GetPunctuation(), req.GetCapLetRecogn(), req.GetPitchRange(),
		req.GetVoiceType(), req.GetSpelling())
	mapped := mapParams(req.GetRate(), req.GetPitch(), req.GetVolume())
	sr := synthRequest{
		VoiceID:   entry.ID,
		VoiceRate: entry.SampleRate,
		Text:      text,
		Rate:      mapped.Rate,
		Pitch:     mapped.Pitch,
		PitchSet:  mapped.PitchSet,
		Preset:    e.presetFor(entry.ID),
		Gain:      mapped.Volume,
		DictDir:   e.cfg.effectiveDictDir(),
	}
	if err := e.backend.synthesize(childCtx, sr, sink); err != nil {
		if ctxErr := childCtx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err == context.Canceled || err == context.DeadlineExceeded {
			return err
		}
		return status.Errorf(codes.Internal, "granit: %v", err)
	}
	if err := childCtx.Err(); err != nil {
		return err
	}
	return nil
}

func (e *granitEngine) Cancel(_ context.Context, utteranceID string) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	cancel := e.active[utteranceID]
	if cancel == nil {
		return false, nil
	}
	// Keep the entry until Synthesize exits, preventing ID reuse during unwind.
	e.active[utteranceID] = nil
	cancel()
	return true, nil
}

func (e *granitEngine) Shutdown(ctx context.Context) error {
	e.shutdownStart.Do(func() {
		e.mu.Lock()
		e.closed = true
		cancels := make([]context.CancelFunc, 0, len(e.active))
		for id, cancel := range e.active {
			if cancel != nil {
				cancels = append(cancels, cancel)
				e.active[id] = nil
			}
		}
		e.mu.Unlock()
		for _, cancel := range cancels {
			cancel()
		}
		done := make(chan struct{})
		e.shutdownDone = done
		// Drain in-flight work and then release backend resources once, even
		// if the caller's deadline expires first. Callers wait for done only
		// within their own context; later calls observe the stored result.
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
		return fmt.Errorf("granit shutdown: %w", ctx.Err())
	}
}
