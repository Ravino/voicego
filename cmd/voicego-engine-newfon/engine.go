package main

import (
	"context"
	"fmt"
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
	engineName   = "newfon"
	languageCode = "ru"
	pcmFormat    = enginev1.PCMFormat_PCM_S16LE

	// backendShutdownTimeout bounds backend resource cleanup once in-flight
	// work has drained. It is independent of any single Shutdown caller's
	// context so a short deadline cannot permanently skip cleanup.
	backendShutdownTimeout = 5 * time.Second
)

// Ordered as in newfon_core.h. These IDs are part of the advertised catalog.
var voices = [...]struct{ name, gender string }{
	{"newfon-male-1", "male"},
	{"newfon-female-1", "female"},
	{"newfon-male-2", "male"},
	{"newfon-female-2", "female"},
}

type newfon struct {
	cfg    config
	mu     sync.Mutex
	active map[string]context.CancelFunc
	closed bool

	inFlight sync.WaitGroup

	backendOnce sync.Once
	backend     backend

	shutdownStart sync.Once
	shutdownDone  chan struct{}
	shutdownErr   error
}

var _ enginesdk.Engine = (*newfon)(nil)

// newEngine snapshots cfg, constructs the build-selected backend and warms the
// resampler table at startup.
func newEngine(cfg config) *newfon {
	snapshot := cloneConfig(cfg)
	eng := &newfon{
		cfg:     snapshot,
		backend: newBackend(snapshot),
		active:  make(map[string]context.CancelFunc),
	}
	warmResampler(coreSampleRate, snapshot.outputRate())
	return eng
}

func cloneStringMap(source map[string]string) map[string]string {
	if source == nil {
		return nil
	}
	cloned := make(map[string]string, len(source))
	for key, value := range source {
		cloned[key] = value
	}
	return cloned
}

func cloneConfig(cfg config) config {
	cloned := cfg
	cloned.Characters = cloneStringMap(cfg.Characters)
	cloned.SingleCharacters = cloneStringMap(cfg.SingleCharacters)
	cloned.Dictionary = cloneStringMap(cfg.Dictionary)
	return cloned
}

func (e *newfon) getBackend() backend {
	e.backendOnce.Do(func() {
		if e.backend == nil {
			e.backend = newBackend(e.cfg)
		}
	})
	return e.backend
}

func (e *newfon) Info(context.Context) (*enginev1.EngineInfo, error) {
	b := e.getBackend()
	return &enginev1.EngineInfo{
		Name:            engineName,
		PluginVersion:   "0.5.0",
		LibraryVersion:  b.libraryVersion(),
		DefaultFormat:   pcmFormat,
		DefaultVoice:    e.cfg.DefaultVoice,
		DefaultLanguage: languageCode,
		Caps: &enginev1.Capabilities{
			SupportsCancel:     true,
			SupportsPitchRange: true,
			SupportsSpelling:   true,
			ReentrantSynthesis: b.reentrant(),
			SharingMode:        enginev1.SharingMode_SHARING_SHARED,
			SupportsSsml:       false,
		},
	}, nil
}

func (e *newfon) Languages(context.Context) ([]*enginev1.Language, error) {
	return []*enginev1.Language{{Code: languageCode, Name: "Russian"}}, nil
}

func (e *newfon) Voices(_ context.Context, language string) ([]*enginev1.Voice, error) {
	if !supportsLanguage(language) {
		return nil, nil
	}
	result := make([]*enginev1.Voice, 0, len(voices))
	for _, voice := range voices {
		result = append(result, &enginev1.Voice{
			Name: voice.name, Language: languageCode, Gender: voice.gender, SampleRate: e.cfg.outputRate(),
		})
	}
	return result, nil
}

func supportsLanguage(language string) bool {
	return language == "" || apitypes.MatchLanguage(language, languageCode)
}

func voiceIndex(name string) int {
	if name == "" {
		return 0
	}
	for i, voice := range voices {
		if strings.EqualFold(name, voice.name) {
			return i
		}
	}
	return -1
}

func (e *newfon) Validate(_ context.Context, req *enginev1.ValidateRequest) (*enginev1.ValidationResult, error) {
	result := &enginev1.ValidationResult{Valid: true}
	if voiceIndex(req.GetVoice()) < 0 {
		result.Missing = append(result.Missing, "voice "+req.GetVoice())
	}
	if !supportsLanguage(req.GetLanguage()) {
		result.Missing = append(result.Missing, "language "+req.GetLanguage())
	}
	if len(result.Missing) != 0 {
		result.Valid = false
		result.Detail = "unknown Newfon voice or language"
	}
	return result, nil
}

func (e *newfon) beginUtterance(ctx context.Context, id string) (context.Context, context.CancelFunc, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil, nil, status.Error(codes.FailedPrecondition, "Newfon engine is shut down")
	}
	if id != "" {
		if _, exists := e.active[id]; exists {
			return nil, nil, status.Error(codes.AlreadyExists, "Newfon utterance ID is already active")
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

func (e *newfon) finishUtterance(id string, cancel context.CancelFunc) {
	cancel()
	if id != "" {
		e.mu.Lock()
		delete(e.active, id)
		e.mu.Unlock()
	}
	e.inFlight.Done()
}

func (e *newfon) Synthesize(ctx context.Context, req *enginev1.SynthRequest, sink enginesdk.Sink) error {
	name := req.GetVoice()
	if name == "" {
		name = e.cfg.DefaultVoice
	}
	voice := voiceIndex(name)
	if voice < 0 || !supportsLanguage(req.GetLanguage()) {
		return status.Error(codes.InvalidArgument, "unknown Newfon voice or language")
	}
	text := req.GetText()
	if req.GetSsml() {
		// SupportsSsml is false; if a direct caller still sets ssml=true,
		// strip markup exactly like the host does.
		text = ssml.Strip(text)
	}
	text = strings.TrimSpace(text)
	if text == "" {
		e.mu.Lock()
		closed := e.closed
		e.mu.Unlock()
		if closed {
			return status.Error(codes.FailedPrecondition, "Newfon engine is shut down")
		}
		return nil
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
	spell := req.GetSpelling() || req.GetKind() == enginev1.UtteranceKind_UTTERANCE_KIND_CHAR
	var processed string
	if spell {
		processed = spellingText(text, e.cfg)
	} else {
		processed = processText(text, e.cfg)
	}
	lookup := func(_ context.Context, word string) (string, bool, error) {
		return e.getBackend().lookup(childCtx, word)
	}
	var segments [][]byte
	for _, chunk := range sourceSegments(processed) {
		if err := childCtx.Err(); err != nil {
			return err
		}
		encoded, err := encodeChunk(chunk, e.cfg, lookup)
		if err != nil {
			return err
		}
		if len(encoded) > 0 {
			segments = append(segments, encoded)
		}
	}
	if len(segments) == 0 {
		return nil
	}
	if err := childCtx.Err(); err != nil {
		return err
	}
	stream, err := newPCMStream(childCtx, sink, e.cfg.outputRate(), req.GetVolume())
	if err != nil {
		return status.Errorf(codes.Internal, "Newfon resampler: %v", err)
	}
	if err := e.getBackend().synthesize(childCtx, e.cfg, voice, segments, req, stream); err != nil {
		return err
	}
	if err := childCtx.Err(); err != nil {
		return err
	}
	// Flush the resampler tail only after natural completion; cancellation or
	// sink/backend errors must not emit a padded tail.
	return stream.flush()
}

func (e *newfon) Cancel(_ context.Context, id string) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	cancel := e.active[id]
	if cancel == nil {
		return false, nil
	}
	// Keep the entry until Synthesize exits, preventing ID reuse during unwind.
	e.active[id] = nil
	cancel()
	return true, nil
}

func (e *newfon) Shutdown(ctx context.Context) error {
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
			e.shutdownErr = e.getBackend().shutdown(cleanupCtx)
		}()
	})
	select {
	case <-e.shutdownDone:
		return e.shutdownErr
	default:
	}
	select {
	case <-e.shutdownDone:
		return e.shutdownErr
	case <-ctx.Done():
		return fmt.Errorf("newfon shutdown: %w", ctx.Err())
	}
}
