package enginehost

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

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
	// tracker counts active Synthesize streams on this generation's client so
	// Retire can drain in-flight work within reloadDrainGrace. nil (zero-value
	// Clients in older tests) disables tracking.
	tracker *clientTracker
}

// newClient wraps a generated EngineServiceClient. Unexported: Clients are
// minted by the supervisor from a successful dispense, never by callers.
func newClient(c enginev1.EngineServiceClient) *Client {
	return &Client{grpc: c}
}

// clientTracker tracks active Synthesize streams and pending utterance tokens
// for one engine generation. All state is guarded by mu; zeroCh is closed when
// active transitions to zero so Retire waiters wake without polling.
type clientTracker struct {
	mu      sync.Mutex
	active  int
	zeroCh  chan struct{}
	nextUtt map[string]map[*streamToken]struct{}
}

func newClientTracker() *clientTracker {
	ch := make(chan struct{})
	close(ch) // active is initially zero
	return &clientTracker{zeroCh: ch, nextUtt: make(map[string]map[*streamToken]struct{})}
}

// acquire registers a Synthesize attempt for utteranceID and returns its
// release token. The token must be released on stream terminal (EOF/error), an
// accepted Cancel, context cancellation, or a failed Synthesize RPC.
func (t *clientTracker) acquire(utteranceID string) *streamToken {
	if t == nil {
		return nil
	}
	tok := &streamToken{tracker: t, utteranceID: utteranceID}
	t.mu.Lock()
	if t.active == 0 {
		t.zeroCh = make(chan struct{})
	}
	t.active++
	if t.nextUtt == nil {
		t.nextUtt = make(map[string]map[*streamToken]struct{})
	}
	if utteranceID != "" {
		set := t.nextUtt[utteranceID]
		if set == nil {
			set = make(map[*streamToken]struct{})
			t.nextUtt[utteranceID] = set
		}
		set[tok] = struct{}{}
	}
	t.mu.Unlock()
	return tok
}

func (t *clientTracker) releaseToken(tok *streamToken) {
	if t == nil || tok == nil {
		return
	}
	t.mu.Lock()
	if tok.utteranceID != "" {
		if set := t.nextUtt[tok.utteranceID]; set != nil {
			delete(set, tok)
			if len(set) == 0 {
				delete(t.nextUtt, tok.utteranceID)
			}
		}
	}
	if t.active > 0 {
		t.active--
		if t.active == 0 {
			close(t.zeroCh)
		}
	}
	t.mu.Unlock()
}

func (t *clientTracker) releaseUtterance(utteranceID string) {
	if t == nil || utteranceID == "" {
		return
	}
	t.mu.Lock()
	set := t.nextUtt[utteranceID]
	toks := make([]*streamToken, 0, len(set))
	for tok := range set {
		toks = append(toks, tok)
	}
	t.mu.Unlock()
	for _, tok := range toks {
		tok.release()
	}
}

// activeCount returns the number of active Synthesize streams.
func (t *clientTracker) activeCount() int {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.active
}

// waitZero waits until active reaches zero, ctx or stopCtx is cancelled, or
// grace expires. It returns true iff the generation drained cleanly.
func (t *clientTracker) waitZero(ctx, stopCtx context.Context, grace time.Duration) bool {
	if t == nil {
		return true
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	for {
		t.mu.Lock()
		if t.active == 0 {
			t.mu.Unlock()
			return true
		}
		ch := t.zeroCh
		t.mu.Unlock()
		select {
		case <-ctx.Done():
			return false
		case <-stopCtx.Done():
			return false
		case <-timer.C:
			return false
		case <-ch:
		}
	}
}

// streamToken is the idempotent release handle for one tracked Synthesize
// stream. mu protects released/stop against concurrent Recv/Cancel/context
// cancellation.
type streamToken struct {
	tracker     *clientTracker
	utteranceID string
	mu          sync.Mutex
	released    bool
	stop        func() bool
}

func (tok *streamToken) release() {
	if tok == nil {
		return
	}
	tok.mu.Lock()
	if tok.released {
		tok.mu.Unlock()
		return
	}
	tok.released = true
	stop := tok.stop
	tok.stop = nil
	tok.mu.Unlock()
	if stop != nil {
		stop()
	}
	if tok.tracker != nil {
		tok.tracker.releaseToken(tok)
	}
}

// setStop installs the context.AfterFunc stop func, immediately stopping it if
// the token was already released concurrently.
func (tok *streamToken) setStop(stop func() bool) {
	if tok == nil || stop == nil {
		return
	}
	tok.mu.Lock()
	if tok.released {
		tok.mu.Unlock()
		stop()
		return
	}
	tok.stop = stop
	tok.mu.Unlock()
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
	accepted := out.GetAccepted()
	if accepted && c.tracker != nil {
		c.tracker.releaseUtterance(utteranceID)
	}
	return accepted, nil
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
	var tok *streamToken
	if c.tracker != nil {
		// Track before the RPC so a concurrent Retire waits for this stream.
		// Context cancellation and a failed RPC both release the token.
		tok = c.tracker.acquire(req.GetUtteranceId())
		if ctx != nil {
			tok.setStop(context.AfterFunc(ctx, tok.release))
		}
	}
	stream, err := c.grpc.Synthesize(ctx, req)
	if err != nil {
		tok.release()
		return nil, fmt.Errorf("engine Synthesize: %w", err)
	}
	return &SynthStream{stream: stream, token: tok}, nil
}

// SynthStream is the host-side receiver for the Synthesize server-stream
// (SPEC_V2 §2.1). It surfaces each AudioChunk verbatim (PCM and/or an
// interleaved IndexMark/Progress event, §2.4) in stream order — the host does
// NOT reorder (§2.4). The PCM bytes are the gRPC codec's allocation; the caller
// (dispatcher → sink) owns them after Recv returns.
type SynthStream struct {
	stream enginev1.EngineService_SynthesizeClient
	token  *streamToken
}

// Recv returns the next AudioChunk, or io.EOF when the stream completes cleanly
// (the engine closed it = synthesis done, §2.1), or a non-EOF error for a
// failed/cancelled stream (§1.6). A returned chunk MAY carry PCM, an event, or
// both (§1.5).
func (s *SynthStream) Recv() (*enginev1.AudioChunk, error) {
	chunk, err := s.stream.Recv()
	if err != nil {
		s.token.release()
		if errors.Is(err, io.EOF) {
			return nil, io.EOF
		}
		return nil, err // verbatim status for §1.6 mapping by the caller
	}
	return chunk, nil
}
