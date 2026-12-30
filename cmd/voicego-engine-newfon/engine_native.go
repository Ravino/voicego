//go:build linux && newfon_real && cgo

package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	enginev1 "voicego/pkg/api/engine/v1"
	"voicego/pkg/api/ssml"
	enginesdk "voicego/pkg/sdk/engine"
)

// newfon is the C ABI implementation of the plugin (build tag newfon_real).
// All text processing, segmentation, KOI8-R encoding, synthesis, int8->S16
// scaling, volume and resampling happen inside the pinned libnewfon_tts.a.
type newfon struct {
	cfg     config
	backend *nativeBackend

	mu     sync.Mutex
	active map[string]context.CancelFunc
	closed bool

	inFlight sync.WaitGroup

	shutdownStart sync.Once
	shutdownDone  chan struct{}
	shutdownErr   error
}

var _ enginesdk.Engine = (*newfon)(nil)

func newEngine(cfg config) *newfon {
	snapshot := cloneConfig(cfg)
	b := newNativeBackend(snapshot)
	if b.initErr != nil {
		fmt.Fprintf(os.Stderr, "voicego-engine-newfon: native engine init failed: %v\n", b.initErr)
	}
	return &newfon{
		cfg:     snapshot,
		backend: b,
		active:  make(map[string]context.CancelFunc),
	}
}

// newEngineWithBackend is used by tests to inject a native backend built with
// custom config (for example custom tables for parity fixtures).
func newEngineWithBackend(cfg config, b *nativeBackend) *newfon {
	return &newfon{
		cfg:     cloneConfig(cfg),
		backend: b,
		active:  make(map[string]context.CancelFunc),
	}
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

func (e *newfon) Info(context.Context) (*enginev1.EngineInfo, error) {
	return &enginev1.EngineInfo{
		Name:            engineName,
		PluginVersion:   pluginVersion,
		LibraryVersion:  e.backend.libraryVersion(),
		DefaultFormat:   pcmFormat,
		DefaultVoice:    e.cfg.DefaultVoice,
		DefaultLanguage: languageCode,
		Caps: &enginev1.Capabilities{
			SupportsCancel:     true,
			SupportsPitchRange: true,
			SupportsSpelling:   true,
			ReentrantSynthesis: e.backend.reentrant(),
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
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil {
		req = &enginev1.SynthRequest{}
	}
	name := req.GetVoice()
	if name == "" {
		name = e.cfg.DefaultVoice
	}
	voice := voiceIndex(name)
	if voice < 0 || !supportsLanguage(req.GetLanguage()) {
		return status.Error(codes.InvalidArgument, "unknown Newfon voice or language")
	}
	if e.backend == nil {
		return status.Error(codes.Internal, "newfon: native backend is missing")
	}
	if e.backend.initErr != nil {
		return status.Errorf(codes.Internal, "newfon: %v", e.backend.initErr)
	}
	text := req.GetText()
	if req.GetSsml() {
		// SupportsSsml is false; if a direct caller still sets ssml=true,
		// strip markup exactly like the host does.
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
			return status.Error(codes.FailedPrecondition, "Newfon engine is shut down")
		}
		return nil
	}
	if sink == nil {
		return status.Error(codes.Internal, "newfon: nil PCM sink")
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
	if err := e.backend.synthesize(childCtx, e.cfg, voice, text, req, sink); err != nil {
		if ctxErr := childCtx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err == context.Canceled || err == context.DeadlineExceeded {
			return err
		}
		return status.Errorf(codes.Internal, "newfon: %v", err)
	}
	if err := childCtx.Err(); err != nil {
		return err
	}
	return nil
}

// encodeSegments exposes the C ABI frontend encoding for parity tests.
func (e *newfon) encodeSegments(text string, voice int, req *enginev1.SynthRequest) (string, error) {
	if voice < 0 || voice >= len(voices) {
		return "", fmt.Errorf("voice index %d out of range", voice)
	}
	return e.backend.encodeSegments(text, e.cfg, voice, req)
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
		return fmt.Errorf("newfon shutdown: %w", ctx.Err())
	}
}
