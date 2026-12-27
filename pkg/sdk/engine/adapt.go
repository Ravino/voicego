package engine

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	enginev1 "voicego/pkg/api/engine/v1"
)

// Adapt wraps a thin Engine into the gRPC enginev1.EngineServiceServer the SDK
// serves (SPEC_V2 §4.5). It applies the default chunker (§2.2), plumbs index
// marks / progress (§2.4), validates PCM per ADR-0007 §2.5, recovers handler
// panics as codes.Internal and maps/normalises errors, and stamps
// protocol_version / protocol_minor / sdk_version onto GetInfo so the author
// never hand-fills the negotiation fields. Pass the result to Serve.
func Adapt(e Engine) enginev1.EngineServiceServer {
	return &adapter{eng: e}
}

// adapter implements enginev1.EngineServiceServer over a thin Engine.
type adapter struct {
	enginev1.UnimplementedEngineServiceServer
	eng    Engine
	logger *slog.Logger
}

func (a *adapter) log() *slog.Logger {
	if a.logger != nil {
		return a.logger
	}
	return defaultLogger()
}

func (a *adapter) GetInfo(ctx context.Context, _ *enginev1.Empty) (resp *enginev1.EngineInfo, err error) {
	defer func() {
		if r := recover(); r != nil {
			logPanic(a.log(), "GetInfo", r)
			resp, err = nil, panicStatus("GetInfo", r)
			return
		}
		err = normalizeRPCError(err)
	}()
	info, err := a.eng.Info(ctx)
	if err != nil {
		return nil, err
	}
	if info == nil {
		info = &enginev1.EngineInfo{}
	} else {
		// Clone so stamping never mutates an engine-owned/shared struct.
		info = proto.Clone(info).(*enginev1.EngineInfo)
	}
	// Stamp the negotiation fields from the contract + SDK so the author cannot
	// drift them (SPEC_V2 §4.4 axis 2, §4.5). protocol_version MUST equal the
	// host's expected MAJOR; protocol_minor is the SDK's additive level. An
	// author who deliberately advertises a different version (e.g. the stub
	// testing mismatch) overrides these explicitly in their Info().
	if info.ProtocolVersion == 0 {
		info.ProtocolVersion = enginev1.ProtocolVersion
	}
	if info.ProtocolMinor == 0 {
		info.ProtocolMinor = enginev1.ProtocolMinor
	}
	if info.SdkVersion == "" {
		info.SdkVersion = Version
	}
	return info, nil
}

func (a *adapter) ListLanguages(ctx context.Context, _ *enginev1.Empty) (resp *enginev1.LanguageList, err error) {
	defer func() {
		if r := recover(); r != nil {
			logPanic(a.log(), "ListLanguages", r)
			resp, err = nil, panicStatus("ListLanguages", r)
			return
		}
		err = normalizeRPCError(err)
	}()
	langs, err := a.eng.Languages(ctx)
	if err != nil {
		return nil, err
	}
	return &enginev1.LanguageList{Languages: langs}, nil
}

func (a *adapter) ListVoices(ctx context.Context, req *enginev1.ListVoicesRequest) (resp *enginev1.VoiceList, err error) {
	defer func() {
		if r := recover(); r != nil {
			logPanic(a.log(), "ListVoices", r)
			resp, err = nil, panicStatus("ListVoices", r)
			return
		}
		err = normalizeRPCError(err)
	}()
	lang := ""
	if req != nil {
		lang = req.GetLanguage()
	}
	voices, err := a.eng.Voices(ctx, lang)
	if err != nil {
		return nil, err
	}
	return &enginev1.VoiceList{Voices: voices}, nil
}

func (a *adapter) Validate(ctx context.Context, req *enginev1.ValidateRequest) (resp *enginev1.ValidationResult, err error) {
	defer func() {
		if r := recover(); r != nil {
			logPanic(a.log(), "Validate", r)
			resp, err = nil, panicStatus("Validate", r)
			return
		}
		err = normalizeRPCError(err)
	}()
	if req == nil {
		req = &enginev1.ValidateRequest{}
	}
	return a.eng.Validate(ctx, req)
}

func (a *adapter) Synthesize(req *enginev1.SynthRequest, stream enginev1.EngineService_SynthesizeServer) (err error) {
	defer func() {
		if r := recover(); r != nil {
			logPanic(a.log(), "Synthesize", r)
			err = panicStatus("Synthesize", r)
			return
		}
		err = normalizeRPCError(err)
	}()
	ctx := stream.Context()
	log := a.log()
	utteranceID := req.GetUtteranceId()
	// Diagnostic breadcrumbs at DEBUG only; never log raw speech text (only
	// its length) and keep fields bounded. At info/warn/error the engine logger
	// filters these out (LoggerFromEnv matches the host level).
	log.Debug("engine synthesize start",
		"utterance_id", utteranceID,
		"voice", req.GetVoice(),
		"language", req.GetLanguage(),
		"text_len", len(req.GetText()))
	start := time.Now()
	var seq int64
	var chunks int
	var pcmBytes int64
	// The chunker forwards each formed chunk onto the gRPC stream. SendMsg
	// surfaces the host's stream-context cancel as an error, which stops the
	// engine's synth loop promptly (SPEC_V2 §2.3 guaranteed stop).
	ck := newChunker(func(c *enginev1.AudioChunk) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		seq++
		chunks++
		pcmBytes += int64(len(c.GetPcm()))
		streamDebugSend(seq, len(c.GetPcm()))
		return stream.Send(c)
	})
	s := &sdkSink{ctx: ctx, ck: ck}
	synthErr := a.eng.Synthesize(ctx, req, s)
	// Detach the Sink under its mutex: a cancellable engine (for example
	// piper's cold-load grace path) may return from Synthesize while a
	// background synth goroutine is still winding down its emit callback.
	// Closing the Sink first makes any late write fail without touching the
	// chunker, stream, or diagnostic counters after the gRPC handler returns.
	s.mu.Lock()
	if synthErr == nil {
		synthErr = ck.close()
	}
	s.closed = true
	chunksSnap := chunks
	pcmBytesSnap := pcmBytes
	s.mu.Unlock()
	durMS := time.Since(start).Milliseconds()
	switch {
	case synthErr == nil:
		log.Debug("engine synthesize complete",
			"utterance_id", utteranceID,
			"chunks", chunksSnap,
			"bytes", pcmBytesSnap,
			"duration_ms", durMS)
	case isSynthCanceled(synthErr, ctx):
		log.Debug("engine synthesize canceled",
			"utterance_id", utteranceID,
			"chunks", chunksSnap,
			"duration_ms", durMS,
			"err", truncateErrorMessage(synthErr.Error()))
	default:
		log.Error("engine synthesize failed",
			"utterance_id", utteranceID,
			"voice", req.GetVoice(),
			"language", req.GetLanguage(),
			"duration_ms", durMS,
			"err", truncateErrorMessage(synthErr.Error()))
	}
	return synthErr
}

// isSynthCanceled reports whether err reflects host cancellation rather than
// an engine synthesis failure.
func isSynthCanceled(err error, ctx context.Context) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if ctx != nil && ctx.Err() != nil {
		return true
	}
	if st, ok := status.FromError(err); ok {
		return st.Code() == codes.Canceled || st.Code() == codes.DeadlineExceeded
	}
	return false
}

func (a *adapter) Cancel(ctx context.Context, req *enginev1.CancelRequest) (resp *enginev1.CancelResult, err error) {
	defer func() {
		if r := recover(); r != nil {
			logPanic(a.log(), "Cancel", r)
			resp, err = nil, panicStatus("Cancel", r)
			return
		}
		err = normalizeRPCError(err)
	}()
	id := ""
	if req != nil {
		id = req.GetUtteranceId()
	}
	log := a.log()
	log.Debug("engine cancel request", "utterance_id", id)
	accepted, err := a.eng.Cancel(ctx, id)
	if err != nil {
		log.Warn("engine cancel failed",
			"utterance_id", id,
			"err", truncateErrorMessage(err.Error()))
		return nil, err
	}
	log.Debug("engine cancel handled", "utterance_id", id, "accepted", accepted)
	return &enginev1.CancelResult{Accepted: accepted}, nil
}

func (a *adapter) Shutdown(ctx context.Context, _ *enginev1.Empty) (resp *enginev1.Empty, err error) {
	defer func() {
		if r := recover(); r != nil {
			logPanic(a.log(), "Shutdown", r)
			resp, err = nil, panicStatus("Shutdown", r)
			return
		}
		err = normalizeRPCError(err)
	}()
	if err := a.eng.Shutdown(ctx); err != nil {
		return nil, err
	}
	return &enginev1.Empty{}, nil
}

// errSinkClosed reports a Sink call made after its Synthesize RPC returned.
var errSinkClosed = errors.New("enginesdk: synth sink closed")

// sdkSink is the Sink handed to Engine.Synthesize. It feeds the chunker and
// short-circuits on stream-context cancel so the engine stops promptly.
//
// Synthesize and the Sink methods are serialized by mu so an engine whose
// cancellation path returns while a background emit is still in flight cannot
// race the handler's return and diagnostic counters, and a late callback
// after the gRPC handler returns never touches the stream.
type sdkSink struct {
	ctx    context.Context
	ck     *chunker
	mu     sync.Mutex
	closed bool
}

func (s *sdkSink) WritePCM(pcm []byte, sampleRate, channels uint32, format enginev1.PCMFormat) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errSinkClosed
	}
	if err := s.ctx.Err(); err != nil {
		return err
	}
	return s.ck.writePCM(pcm, sampleRate, channels, format)
}

func (s *sdkSink) Mark(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errSinkClosed
	}
	if err := s.ctx.Err(); err != nil {
		return err
	}
	return s.ck.mark(name)
}

func (s *sdkSink) Progress(percent uint32) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errSinkClosed
	}
	if err := s.ctx.Err(); err != nil {
		return err
	}
	return s.ck.progress(percent)
}
