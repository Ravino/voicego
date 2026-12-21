package main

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

// stubEngine implements the SDK's thin Engine interface (SPEC_V2 §11). It links
// no TTS library and emits silence PCM, with behaviour driven entirely by its
// parsed config. It is the integration-test + manual-debug workhorse (§9.4).
type stubEngine struct {
	cfg    *parsed
	logger *slog.Logger

	// synthCount counts Synthesize calls (for crash_on_synth_n). Atomic: the
	// host may run concurrent streams against a reentrant stub.
	synthCount atomic.Int64

	// activeMu guards activeIDs, the set of in-flight utterance IDs. Cancel
	// reports accepted=true only for an ID currently being synthesised, so
	// unknown/empty/already-finished IDs answer accepted=false (contract
	// §2.3). A concurrent map is unnecessary: streams are short and updates
	// are two map ops per utterance.
	activeMu  sync.Mutex
	activeIDs map[string]struct{}
}

func newStubEngine(cfg *parsed, logger *slog.Logger) *stubEngine {
	if logger == nil {
		logger = slog.Default()
	}
	return &stubEngine{cfg: cfg, logger: logger, activeIDs: make(map[string]struct{})}
}

var _ enginesdk.Engine = (*stubEngine)(nil)

func (e *stubEngine) Info(_ context.Context) (*enginev1.EngineInfo, error) {
	return &enginev1.EngineInfo{
		Name:           e.cfg.name,
		PluginVersion:  "1.0.0", // semver: Enginetest rejects a prefixed version
		LibraryVersion: "none (silence)",
		// Version fields: advertise the configured values to exercise §4.4
		// negotiation. The SDK only auto-fills these when zero, so we set them
		// explicitly here (protoMajor defaults to the contract MAJOR).
		ProtocolVersion: e.cfg.protoMajor,
		ProtocolMinor:   e.cfg.protoMinor,
		Caps: &enginev1.Capabilities{
			SupportsCancel:       e.cfg.supportsCancel,
			SupportsIndexMarks:   e.cfg.supportsIndexMarks,
			SupportsSsml:         e.cfg.supportsSsml,
			SupportsProgress:     e.cfg.supportsProgress,
			ReentrantSynthesis:   e.cfg.reentrant,
			SharingMode:          enginev1.SharingMode_SHARING_SHARED,
			SupportsPunctuation:  e.cfg.supportsPunctuation,
			SupportsCapLetRecogn: e.cfg.supportsCapLetRecogn,
			SupportsPitchRange:   e.cfg.supportsPitchRange,
			SupportsVoiceType:    e.cfg.supportsVoiceType,
			SupportsSpelling:     e.cfg.supportsSpelling,
		},
		DefaultFormat: e.cfg.format,
		// v2.0.3 (Bug #6): report the plugin's per-config defaults so voicegod's
		// catalog-aware fallback can substitute a valid voice/language when the
		// client requests one outside this plugin's catalog. The stub forwards
		// its own configured defaults so integration tests can exercise the
		// host-side fallback path; both default empty.
		DefaultVoice:       e.cfg.defaultVoice,
		DefaultLanguage:    e.cfg.defaultLanguage,
		DefaultPunctuation: e.cfg.defaultPunctuation, // v1.3 (ProtocolMinor 3)
	}, nil
}

func (e *stubEngine) Languages(_ context.Context) ([]*enginev1.Language, error) {
	return []*enginev1.Language{
		{Code: "en-US", Name: "English (US)"},
		{Code: "en-GB", Name: "English (UK)"},
	}, nil
}

func (e *stubEngine) Voices(_ context.Context, language string) ([]*enginev1.Voice, error) {
	all := []*enginev1.Voice{
		{Name: "stub-en-us", Language: "en-US", Gender: "female", SampleRate: e.cfg.sampleRate},
		{Name: "stub-en-gb", Language: "en-GB", Gender: "male", SampleRate: e.cfg.sampleRate},
	}
	if language == "" {
		return all, nil
	}
	out := all[:0:0]
	for _, v := range all {
		if v.Language == language {
			out = append(out, v)
		}
	}
	return out, nil
}

func (e *stubEngine) Validate(_ context.Context, _ *enginev1.ValidateRequest) (*enginev1.ValidationResult, error) {
	if e.cfg.mode == modeValidateFail {
		return &enginev1.ValidationResult{
			Valid:   false,
			Detail:  "stub configured mode=validate_fail",
			Missing: []string{"stub-forced-failure"},
		}, nil
	}
	return &enginev1.ValidationResult{Valid: true}, nil
}

func (e *stubEngine) Synthesize(ctx context.Context, req *enginev1.SynthRequest, sink enginesdk.Sink) error {
	if id := req.GetUtteranceId(); id != "" {
		e.activeMu.Lock()
		e.activeIDs[id] = struct{}{}
		e.activeMu.Unlock()
		defer func() {
			e.activeMu.Lock()
			delete(e.activeIDs, id)
			e.activeMu.Unlock()
		}()
	}
	n := e.synthCount.Add(1)
	if e.cfg.startMarker != "" {
		// Best-effort test synchronization marker (see Config.StartMarker).
		if werr := os.WriteFile(e.cfg.startMarker, []byte(req.GetUtteranceId()), 0o600); werr != nil {
			e.logger.Warn("stub: start_marker write failed", "err", werr)
		}
	}

	switch e.cfg.mode {
	case modeCrashOnSynth:
		if int(n) >= e.cfg.crashOnSynthN {
			// Hard process abort → the supervisor's go-plugin client observes
			// the exit and drives CRASHED → restart/backoff (§3, §6). os.Exit so
			// there is no chance of a deferred recover. Log through the
			// pre-Serve env-configured logger (go-plugin redirects os.Stderr
			// during Serve) so the host stderr relay captures the crash cause.
			e.logger.Error("stub: crash_on_synth aborting process")
			os.Exit(2)
		}
	case modeErrorSynth:
		return status.Error(errorCode(e.cfg.errorCode), "stub configured mode=error_synth")
	case modeSlowSynth:
		select {
		case <-time.After(e.cfg.firstChunkDelay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	return e.streamSilence(ctx, req, sink)
}

// streamSilence emits silence PCM for a deterministic duration derived from
// len(text) (SPEC_V2 §11), interleaving any configured IndexMarks in causal
// order (§2.4). The SDK chunker re-frames the PCM into §2.2-sized chunks, so
// the stub can push in coarse blocks.
func (e *stubEngine) streamSilence(ctx context.Context, req *enginev1.SynthRequest, sink enginesdk.Sink) error {
	total := e.utteranceDuration(req.GetText())
	bytesPerSample := bytesPerSampleFor(e.cfg.format)
	frameBytes := int(e.cfg.channels) * bytesPerSample

	// Block granularity: ~10ms blocks so marks land at the right position and
	// cancellation is observed promptly. The SDK chunker re-frames anyway.
	const blockMillis = 10
	blockFrames := int(e.cfg.sampleRate) * blockMillis / 1000
	if blockFrames <= 0 {
		blockFrames = 1
	}
	blockBytes := blockFrames * frameBytes
	blockDur := time.Duration(blockFrames) * time.Second / time.Duration(e.cfg.sampleRate)

	silence := make([]byte, blockBytes) // all-zero == silence in both S16LE and F32LE

	marks := append([]mark(nil), e.cfg.marks...)
	var elapsed time.Duration
	for elapsed < total {
		if err := ctx.Err(); err != nil {
			return err // host stream-context cancel (§2.3 guaranteed stop)
		}
		// Emit any marks whose offset falls within this block, BEFORE the PCM so
		// the mark precedes the audio that follows it (causal order, §2.4).
		for len(marks) > 0 && marks[0].offset <= elapsed {
			if e.cfg.emitMarks {
				if err := sink.Mark(marks[0].name); err != nil {
					return err
				}
			}
			marks = marks[1:]
		}
		if err := sink.WritePCM(silence, e.cfg.sampleRate, e.cfg.channels, e.cfg.format); err != nil {
			return err
		}
		elapsed += blockDur
	}
	// Flush any trailing marks at/after the end.
	for _, m := range marks {
		if e.cfg.emitMarks {
			if err := sink.Mark(m.name); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *stubEngine) utteranceDuration(text string) time.Duration {
	d := time.Duration(len(text)) * e.cfg.durationPerChar
	if d < e.cfg.minDuration {
		d = e.cfg.minDuration
	}
	return d
}

func (e *stubEngine) Cancel(_ context.Context, utteranceID string) (bool, error) {
	if e.cfg.ignoreCancel {
		// Only the stream-context cancel stops us (§2.3 dual mechanism); report
		// not-accepted so the host falls back to the guaranteed stop.
		return false, nil
	}
	if utteranceID == "" {
		return false, nil
	}
	e.activeMu.Lock()
	_, active := e.activeIDs[utteranceID]
	e.activeMu.Unlock()
	if !active {
		// Unknown, already finished or already cancelled.
		return false, nil
	}
	// The SDK cancels the Synthesize ctx for this utterance, which
	// streamSilence observes via ctx.Err().
	return true, nil
}

// Shutdown honours the slow_shutdown / hang_on_shutdown knobs (SPEC_V2 §11):
//   - shutdown_delay > 0 sleeps that long (or until ctx is done) before
//     returning — exercises the supervisor's ShutdownRPCTimeout (§3 step 3) +
//     the bounded Kill fallback (§3 step 5).
//   - hang_on_shutdown blocks until ctx is done, exercising the hard-kill
//     fallback when the plugin never voluntarily exits.
func (e *stubEngine) Shutdown(ctx context.Context) error {
	if e.cfg.hangOnShutdown {
		<-ctx.Done()
		return ctx.Err()
	}
	if e.cfg.shutdownDelay > 0 {
		select {
		case <-time.After(e.cfg.shutdownDelay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func bytesPerSampleFor(f enginev1.PCMFormat) int {
	if f == enginev1.PCMFormat_PCM_F32LE {
		return 4
	}
	return 2
}

func errorCode(name string) codes.Code {
	switch name {
	case "INVALID_ARGUMENT":
		return codes.InvalidArgument
	case "UNAVAILABLE":
		return codes.Unavailable
	case "DEADLINE_EXCEEDED":
		return codes.DeadlineExceeded
	case "FAILED_PRECONDITION":
		return codes.FailedPrecondition
	default:
		return codes.Internal
	}
}
