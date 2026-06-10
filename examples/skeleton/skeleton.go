//go:build ignore

// Package example/skeleton is a minimal voicego synth module.
//
// Copy this file to internal/module/skeleton.go, drop the `//go:build ignore`
// line, fill in the Speak() body, and register the module in
// cmd/voicegod/main.go:
//
//	reg.Register(module.NewSkeleton(sink))
//
// That's the entire integration: voicego does scheduling, parallel dispatch,
// preempt, event fan-out, audio sink selection. Your module only has to turn
// text into PCM and hand it to the sink.
package skeleton

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"voicego/internal/audio"
	"voicego/internal/log"
	"voicego/internal/types"
)

// Skeleton is the demo module. Replace the field set with whatever state
// your engine needs (a *grpc.ClientConn, an *exec.Cmd handle, a model file
// path, etc.).
type Skeleton struct {
	sink   audio.Sink
	format audio.Format
}

// NewSkeleton constructs the module. Validate config / availability here —
// return an error if the engine isn't installed or reachable. main.go will
// log the failure and skip registration.
func NewSkeleton(sink audio.Sink) (*Skeleton, error) {
	if sink == nil {
		sink = audio.NullSink{}
	}
	return &Skeleton{
		sink: sink,
		// Format your engine emits. If your engine produces WAV with a
		// header (espeak --stdout style), leave Rate=0 and the sink will
		// auto-detect via the WAV header. For raw PCM, fill in all fields.
		format: audio.Format{Rate: 22050, Channels: 1, Bits: 16, LE: true},
	}, nil
}

// Name must be unique across registered modules. SSIP clients set this via
// SET self OUTPUT_MODULE <name>.
func (s *Skeleton) Name() string { return "skeleton" }

// Close is called at daemon shutdown — release subprocesses, network
// connections, file handles. Safe to leave empty if there's nothing to
// release.
func (s *Skeleton) Close() error { return nil }

// Speak is the heart of every module. The scheduler calls it with:
//
//	ctx     — cancel signal (STOP, CANCEL, preempt by higher priority all
//	          trigger ctx.Done()). Honour it: stop synthesis, return early.
//	m       — the message: m.Text is the utterance, m.Settings carries
//	          rate / pitch / volume / language / voice / ssml-mode.
//	events  — emit at least EventBegin before audio starts and EventEnd /
//	          EventCancel when synthesis finishes. INDEX MARK / WORD events
//	          are optional but help clients like Orca.
//
// The scheduler serialises Speak() per module worker — implement Concurrent
// (below) if your engine can safely run concurrent Speaks.
func (s *Skeleton) Speak(ctx context.Context, m *types.Message, events chan<- types.Event) error {
	text := strings.TrimSpace(m.Text)
	if text == "" {
		sendEvent(ctx, events, types.Event{Kind: types.EventBegin, MessageID: m.ID, ClientID: m.ClientID})
		sendEvent(ctx, events, types.Event{Kind: types.EventEnd, MessageID: m.ID, ClientID: m.ClientID})
		return nil
	}

	// (1) Mark synthesis start. Clients use this to start any cancel timers.
	sendEvent(ctx, events, types.Event{Kind: types.EventBegin, MessageID: m.ID, ClientID: m.ClientID})

	// (2) === REPLACE THIS BLOCK WITH YOUR ENGINE CALL ===
	// Produce PCM bytes for `text`. Honour m.Settings.{Rate,Pitch,Volume,
	// Language,Voice,SsmlMode}. Examples already in voicego:
	//   internal/module/espeak.go        — subprocess fork-per-call
	//   internal/module/espeak_cgo.go    — cgo + libespeak callbacks
	//   internal/module/generic.go       — shell template
	//   internal/module/piper_persistent.go — persistent process pool
	pcm := fakeSynthesise(text, m.Settings)
	// === END REPLACE ===

	// (3) Stream the PCM into the audio sink. The sink owns playback timing
	// and ctx cancellation — it'll stop early on STOP / CANCEL.
	log.Debugf("skeleton: speak text=%q bytes=%d", text, len(pcm))
	if err := s.sink.Play(ctx, s.format, bytes.NewReader(pcm)); err != nil && ctx.Err() == nil {
		return fmt.Errorf("skeleton: sink: %w", err)
	}

	// (4) Mark end. If ctx was cancelled, emit EventCancel instead.
	if ctx.Err() != nil {
		sendEvent(ctx, events, types.Event{Kind: types.EventCancel, MessageID: m.ID, ClientID: m.ClientID})
		return ctx.Err()
	}
	sendEvent(ctx, events, types.Event{Kind: types.EventEnd, MessageID: m.ID, ClientID: m.ClientID})
	return nil
}

// --- optional interfaces ---

// Parallelism advertises how many Speak goroutines the scheduler may run
// against this module concurrently. Implement Concurrent only if it's safe.
// Modules with shared process-wide state (libraries, single subprocess) must
// stay at 1.
//
//   func (s *Skeleton) Parallelism() int { return 4 }

// Prewarm is called at startup if this module's name is in cfg.Prewarm[] or
// it's the default_module. Use it to pay one-time loading costs (model
// files, JIT caches, network handshakes) before the first client request.
//
//   func (s *Skeleton) Prewarm(ctx context.Context) error { return nil }

// Voices populates SSIP LIST SYNTHESIS_VOICES when this module is selected.
//
//   func (s *Skeleton) Voices() []module.VoiceInfo {
//       return []module.VoiceInfo{
//           {Name: "Default", Language: "en", Variant: ""},
//       }
//   }

// --- helpers (copied from espeak.go for self-containedness) ---

func sendEvent(ctx context.Context, ch chan<- types.Event, ev types.Event) {
	select {
	case ch <- ev:
	case <-ctx.Done():
	}
}

func fakeSynthesise(text string, settings types.Settings) []byte {
	// Replace with the real synth. For the skeleton we return empty PCM —
	// the sink will play silence and the test plumbing still works.
	return nil
}
