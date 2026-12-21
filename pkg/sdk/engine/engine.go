package engine

import (
	"context"

	enginev1 "voicego/pkg/api/engine/v1"
)

// Engine is the thin, idiomatic-Go interface a plugin author implements instead
// of the raw gRPC EngineServiceServer (SPEC_V2 §4.5). Adapt wraps an Engine
// into an enginev1.EngineServiceServer, applying the default chunker (§2.2) and
// index-mark plumbing, so the author writes only synthesis logic — no gRPC
// stream bookkeeping, no chunk re-framing.
//
// Concurrency contract: the SDK may invoke the control-plane methods (Info,
// Languages, Voices, Validate) and Synthesize from different goroutines. An
// engine that advertises Capabilities.ReentrantSynthesis=false MUST still be
// safe for concurrent control-plane calls; the HOST is responsible for
// serialising Synthesize for a non-reentrant engine (SPEC_V2 §1.3, §3) — the
// SDK does not serialise on the engine's behalf.
type Engine interface {
	// Info returns the static identity + capability payload (SPEC_V2 §1.3). The
	// SDK fills protocol_version/protocol_minor/sdk_version automatically (so a
	// returned EngineInfo MAY leave them zero); the author supplies name,
	// versions, caps, and default_format. Cached by the host at handshake.
	Info(ctx context.Context) (*enginev1.EngineInfo, error)

	// Languages returns the BCP-47 languages the engine supports (SPEC_V2 §1.2).
	Languages(ctx context.Context) ([]*enginev1.Language, error)

	// Voices returns the voices for the given language ("" = all) (SPEC_V2 §1.1).
	Voices(ctx context.Context, language string) ([]*enginev1.Voice, error)

	// Validate runs the cascade check (SPEC_V2 §7.1). Empty voice+language =
	// "validate the engine overall".
	Validate(ctx context.Context, req *enginev1.ValidateRequest) (*enginev1.ValidationResult, error)

	// Synthesize produces audio for req and writes it to sink. The SDK supplies
	// a Sink that re-frames whatever buffer sizes the engine pushes into the
	// §2.2 target chunk size and forwards each chunk on the gRPC stream. The
	// engine MUST honour ctx cancellation promptly (the host's guaranteed stop,
	// §2.3) and SHOULD return when ctx.Err() != nil. Returning a non-nil error
	// fails the stream with that error's gRPC status (§1.6); returning nil ends
	// the stream cleanly (EOF = synthesis complete).
	Synthesize(ctx context.Context, req *enginev1.SynthRequest, sink Sink) error

	// Cancel cooperatively cancels the named in-flight utterance (SPEC_V2 §2.3).
	// Contract v1.3 (ADR-0014 §2.2): the host invokes the Cancel RPC only when
	// Capabilities.SupportsCancel is true. Engines advertising false must rely
	// on the SDK's stream-context cancellation (always the guaranteed stop),
	// need not implement native cancel, and should still answer safely:
	// returning accepted=false without blocking or panicking is always valid
	// (the RPC remains callable). Unknown, finished or already-cancelled
	// utterance IDs return accepted=false.
	Cancel(ctx context.Context, utteranceID string) (accepted bool, err error)

	// Shutdown releases engine-owned resources (SPEC_V2 §3 graceful shutdown
	// step 3: espeak_Terminate, free onnx session). Called once; no method runs
	// after it returns.
	Shutdown(ctx context.Context) error
}

// Sink is the SDK-provided audio target an Engine.Synthesize pushes PCM and
// events into. The SDK implementation re-frames raw PCM into §2.2-sized chunks
// and forwards them on the gRPC stream; the first chunk flushes as early as
// possible (§2.2 first-chunk rule). All methods return an error if the
// downstream stream has failed (e.g. the host cancelled) so the engine can stop
// promptly.
type Sink interface {
	// WritePCM appends raw little-endian PCM at the given rate/channels/format.
	// The SDK chunker accumulates and flushes at the §2.2 target size; the
	// engine may call it with arbitrary buffer sizes (espeak's variable
	// callback buffers are re-chunked here).
	//
	// v1.2 strict payload rules (ADR-0007 §2.5): a non-empty write MUST carry a
	// known format (PCM_S16LE or PCM_F32LE), channels == 1 (mono), sampleRate > 0
	// and a length that is a multiple of channels*bytesPerSample (2 or 4). One
	// constant (sampleRate, channels, format) must be used for the whole
	// Synthesize call; a mid-utterance change returns an error before anything
	// is emitted. Empty writes are no-ops.
	WritePCM(pcm []byte, sampleRate, channels uint32, format enginev1.PCMFormat) error

	// Mark emits an IndexMark event at the current stream position (SPEC_V2
	// §2.4). The SDK flushes any buffered PCM first so causal order is preserved
	// (the mark arrives after the PCM that precedes it).
	Mark(name string) error

	// Progress emits an optional coarse Progress event (SPEC_V2 §2.4).
	Progress(percent uint32) error
}
