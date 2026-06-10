package engine

import (
	"context"

	enginev1 "voicego/pkg/api/engine/v1"
)

// Adapt wraps a thin Engine into the gRPC enginev1.EngineServiceServer the SDK
// serves (SPEC_V2 §4.5). It applies the default chunker (§2.2), plumbs index
// marks / progress (§2.4), and stamps protocol_version / protocol_minor /
// sdk_version onto GetInfo so the author never hand-fills the negotiation
// fields. Pass the result to Serve.
func Adapt(e Engine) enginev1.EngineServiceServer {
	return &adapter{eng: e}
}

// adapter implements enginev1.EngineServiceServer over a thin Engine.
type adapter struct {
	enginev1.UnimplementedEngineServiceServer
	eng Engine
}

func (a *adapter) GetInfo(ctx context.Context, _ *enginev1.Empty) (*enginev1.EngineInfo, error) {
	info, err := a.eng.Info(ctx)
	if err != nil {
		return nil, err
	}
	if info == nil {
		info = &enginev1.EngineInfo{}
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

func (a *adapter) ListLanguages(ctx context.Context, _ *enginev1.Empty) (*enginev1.LanguageList, error) {
	langs, err := a.eng.Languages(ctx)
	if err != nil {
		return nil, err
	}
	return &enginev1.LanguageList{Languages: langs}, nil
}

func (a *adapter) ListVoices(ctx context.Context, req *enginev1.ListVoicesRequest) (*enginev1.VoiceList, error) {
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

func (a *adapter) Validate(ctx context.Context, req *enginev1.ValidateRequest) (*enginev1.ValidationResult, error) {
	if req == nil {
		req = &enginev1.ValidateRequest{}
	}
	return a.eng.Validate(ctx, req)
}

func (a *adapter) Synthesize(req *enginev1.SynthRequest, stream enginev1.EngineService_SynthesizeServer) error {
	ctx := stream.Context()
	// The chunker forwards each formed chunk onto the gRPC stream. SendMsg
	// surfaces the host's stream-context cancel as an error, which stops the
	// engine's synth loop promptly (SPEC_V2 §2.3 guaranteed stop).
	var seq int64
	ck := newChunker(func(c *enginev1.AudioChunk) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		seq++
		streamDebugSend(seq, len(c.GetPcm()))
		return stream.Send(c)
	})
	s := &sdkSink{ctx: ctx, ck: ck}
	if err := a.eng.Synthesize(ctx, req, s); err != nil {
		return err
	}
	return ck.close()
}

func (a *adapter) Cancel(ctx context.Context, req *enginev1.CancelRequest) (*enginev1.CancelResult, error) {
	id := ""
	if req != nil {
		id = req.GetUtteranceId()
	}
	accepted, err := a.eng.Cancel(ctx, id)
	if err != nil {
		return nil, err
	}
	return &enginev1.CancelResult{Accepted: accepted}, nil
}

func (a *adapter) Shutdown(ctx context.Context, _ *enginev1.Empty) (*enginev1.Empty, error) {
	if err := a.eng.Shutdown(ctx); err != nil {
		return nil, err
	}
	return &enginev1.Empty{}, nil
}

// sdkSink is the Sink handed to Engine.Synthesize. It feeds the chunker and
// short-circuits on stream-context cancel so the engine stops promptly.
type sdkSink struct {
	ctx context.Context
	ck  *chunker
}

func (s *sdkSink) WritePCM(pcm []byte, sampleRate, channels uint32, format enginev1.PCMFormat) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	return s.ck.writePCM(pcm, sampleRate, channels, format)
}

func (s *sdkSink) Mark(name string) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	return s.ck.mark(name)
}

func (s *sdkSink) Progress(percent uint32) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	return s.ck.progress(percent)
}
