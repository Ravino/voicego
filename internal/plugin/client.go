package enginehost

import (
	"context"
	"errors"
	"fmt"
	"io"

	enginev1 "voicego/pkg/api/engine/v1"
)

// Client is the host-side ergonomic wrapper over a dialed EngineServiceClient
// (SPEC_V2 §1). It is what the dispatcher calls in 4.4. One Client corresponds
// to one live plugin process connection; the supervisor hands a *Client out of
// EnsureReady when the plugin is READY.
//
// Every method takes a context. The control-plane calls (GetInfo, ListLanguages,
// ListVoices, Validate) are unary; Synthesize returns a streaming receiver
// (SynthStream). All gRPC errors propagate as-is so the caller (the dispatcher,
// 4.8) can map status codes to SSIP replies per §1.6.
type Client struct {
	grpc enginev1.EngineServiceClient
	// gen is the manager-owned generation epoch id this client belongs to
	// (stamped before publication; immutable afterwards). Unexported: no public
	// API change; used for identity invariants and diagnostics.
	gen uint64
}

// newClient wraps a generated EngineServiceClient. Unexported: Clients are
// minted by the supervisor from a successful dispense, never by callers.
func newClient(c enginev1.EngineServiceClient) *Client {
	return &Client{grpc: c}
}

// GetInfo fetches the engine's identity + capabilities (SPEC_V2 §1.3).
func (c *Client) GetInfo(ctx context.Context) (*enginev1.EngineInfo, error) {
	info, err := c.grpc.GetInfo(ctx, &enginev1.Empty{})
	if err != nil {
		return nil, fmt.Errorf("engine GetInfo: %w", err)
	}
	return info, nil
}

// ListLanguages fetches the engine's language catalog (SPEC_V2 §1.2).
func (c *Client) ListLanguages(ctx context.Context) ([]*enginev1.Language, error) {
	out, err := c.grpc.ListLanguages(ctx, &enginev1.Empty{})
	if err != nil {
		return nil, fmt.Errorf("engine ListLanguages: %w", err)
	}
	return out.GetLanguages(), nil
}

// ListVoices fetches the engine's voice catalog, filtered by language ("" =
// all) (SPEC_V2 §1.1).
func (c *Client) ListVoices(ctx context.Context, language string) ([]*enginev1.Voice, error) {
	out, err := c.grpc.ListVoices(ctx, &enginev1.ListVoicesRequest{Language: language})
	if err != nil {
		return nil, fmt.Errorf("engine ListVoices(%q): %w", language, err)
	}
	return out.GetVoices(), nil
}

// Validate runs the cascade check (SPEC_V2 §7.1). Empty voice+language =
// "validate the engine overall".
func (c *Client) Validate(ctx context.Context, voice, language string) (*enginev1.ValidationResult, error) {
	out, err := c.grpc.Validate(ctx, &enginev1.ValidateRequest{Voice: voice, Language: language})
	if err != nil {
		return nil, fmt.Errorf("engine Validate(voice=%q,lang=%q): %w", voice, language, err)
	}
	return out, nil
}

// Cancel cooperatively cancels an in-flight utterance (SPEC_V2 §2.3). It is
// best-effort and deadline-bounded by ctx; the caller is responsible for ALSO
// cancelling the Synthesize stream context (the guaranteed stop, §2.3).
func (c *Client) Cancel(ctx context.Context, utteranceID string) (bool, error) {
	out, err := c.grpc.Cancel(ctx, &enginev1.CancelRequest{UtteranceId: utteranceID})
	if err != nil {
		return false, fmt.Errorf("engine Cancel(%q): %w", utteranceID, err)
	}
	return out.GetAccepted(), nil
}

// Shutdown asks the plugin to release its TTS lib and return (SPEC_V2 §3
// graceful shutdown step 3). The supervisor calls this during drain; callers
// outside the supervisor should not.
func (c *Client) Shutdown(ctx context.Context) error {
	if _, err := c.grpc.Shutdown(ctx, &enginev1.Empty{}); err != nil {
		return fmt.Errorf("engine Shutdown: %w", err)
	}
	return nil
}

// Synthesize starts a synthesis stream (SPEC_V2 §2.1). It returns a SynthStream
// the caller pumps with Recv until io.EOF (synthesis complete) or an error
// (§1.6). Cancelling ctx tears the stream down (the guaranteed stop, §2.3): the
// caller MUST either drain the stream to EOF or cancel ctx, or the plugin-side
// synth loop is left producing into a stalled window.
func (c *Client) Synthesize(ctx context.Context, req *enginev1.SynthRequest) (*SynthStream, error) {
	stream, err := c.grpc.Synthesize(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("engine Synthesize: %w", err)
	}
	return &SynthStream{stream: stream}, nil
}

// SynthStream is the host-side receiver for the Synthesize server-stream
// (SPEC_V2 §2.1). It surfaces each AudioChunk verbatim (PCM and/or an
// interleaved IndexMark/Progress event, §2.4) in stream order — the host does
// NOT reorder (§2.4). The PCM bytes are the gRPC codec's allocation; the caller
// (dispatcher → sink) owns them after Recv returns.
type SynthStream struct {
	stream enginev1.EngineService_SynthesizeClient
}

// Recv returns the next AudioChunk, or io.EOF when the stream completes cleanly
// (the engine closed it = synthesis done, §2.1), or a non-EOF error for a
// failed/cancelled stream (§1.6). A returned chunk MAY carry PCM, an event, or
// both (§1.5).
func (s *SynthStream) Recv() (*enginev1.AudioChunk, error) {
	chunk, err := s.stream.Recv()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil, io.EOF
		}
		return nil, err // verbatim status for §1.6 mapping by the caller
	}
	return chunk, nil
}
