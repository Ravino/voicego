package sink

import (
	"context"
	"errors"

	"voicego/pkg/api/types"
)

// ConcurrencyMode describes how many simultaneous playback streams an endpoint
// can carry. The zero value is the pre-ADR-0016 behaviour: one active stream,
// serialised by the host admission queue.
type ConcurrencyMode uint8

const (
	// ConcurrencyExclusive: at most one active stream; the host serialises
	// admission (priority queue + strict-higher preemption) for this endpoint.
	// Zero value: every legacy Plugin behaves this way.
	ConcurrencyExclusive ConcurrencyMode = iota
	// ConcurrencyShared: the backend accepts multiple simultaneous streams and
	// mixes/renders them in the backend or downstream. The host never mixes
	// PCM. Honoured only when the sink also implements Endpoint.
	ConcurrencyShared
)

// ErrBusy is returned by Endpoint.OpenStream when a shared backend refuses a
// new stream because it cannot actually mix concurrently (for example EBUSY
// from an ALSA PCM that turned out to be exclusive). The host demotes the
// endpoint to exclusive for the session and retries admission.
var ErrBusy = errors.New("sink: stream capacity busy")

// ErrEndpointLost is returned by a Stream operation when the whole endpoint
// session became unusable (device removed, remote connection lost). The host
// fails every active stream on the endpoint and reopens it for queued waiters.
var ErrEndpointLost = errors.New("sink: endpoint lost")

// Endpoint is the optional additive interface implemented by sinks that
// support shared concurrency or per-stream lifecycle. The host owns exactly
// one Endpoint instance per configured endpoint; OpenEndpoint/CloseEndpoint
// are serialised by the endpoint runtime, while OpenStream may be called
// concurrently from different workers while the endpoint is Ready.
type Endpoint interface {
	// OpenEndpoint establishes shared resources (PipeWire context/core, JACK
	// client, network connection, device policy). Called only by the endpoint
	// runtime controller; timed out by the host like Plugin.Open.
	OpenEndpoint(ctx context.Context, cfg Config) error

	// OpenStream creates one independent playback stream on the open endpoint.
	// The stream is ready for Write on success. May return ErrBusy on a shared
	// endpoint (transient capacity refusal).
	OpenStream(ctx context.Context, cfg StreamConfig) (Stream, error)

	// CloseEndpoint tears down shared resources. Called only after every
	// stream is closed and no OpenStream is in flight.
	CloseEndpoint(ctx context.Context) error
}

// StreamConfig describes one per-utterance stream creation request.
type StreamConfig struct {
	// StreamID is unique per endpoint, host-assigned.
	StreamID uint64
	// Format is the initial format; per-chunk Variant C formats still apply.
	Format types.PCMFormat
	// Priority is advisory metadata only; never a preemption command.
	Priority types.Priority
	// ClientID and MessageID are advisory metadata (logging/routing hints).
	ClientID  types.ClientID
	MessageID types.MessageID
	// PeriodFrames and BufferFrames are hints; 0 lets the backend choose.
	PeriodFrames int
	BufferFrames int
}

// Stream is one per-utterance playback path. Methods are NOT safe for
// concurrent callers: the owning triple worker is the only caller of
// Write/Drain/Cancel/Close, and Pause/Resume (when supported) are invoked
// through the same worker. Exactly one terminal Drain or Cancel follows any
// Write attempt; Close is always last. Cancel and Close must be prompt and
// must not affect any other stream or the endpoint session.
type Stream interface {
	// Write enqueues one PCM chunk, blocking on this stream's backpressure and
	// returning promptly on ctx cancellation.
	Write(ctx context.Context, chunk AudioChunk) error
	// Drain waits only for this stream's audio to play out.
	Drain(ctx context.Context) error
	// Cancel discards only this stream's buffered audio; idempotent.
	Cancel(ctx context.Context) error
	// Close releases this stream's resources.
	Close(ctx context.Context) error
}

// PausableStream is the optional per-stream pause extension (advertised by
// Caps.Pausable). Pause affects only the targeted stream.
type PausableStream interface {
	Pause(ctx context.Context) error
	Resume(ctx context.Context) error
}

// StreamDiagnostics is the optional per-stream health extension.
type StreamDiagnostics interface {
	Underruns() uint64
}

// LegacyEndpoint adapts a legacy single-stream Plugin to the Endpoint/Stream
// contract. The host still treats the wrapped plugin as exclusive: only one
// stream is admitted at a time by the host endpoint runtime. The Plugin.Open
// handle stays owned by the endpoint; Stream.Close does not close it.
type LegacyEndpoint struct {
	plugin Plugin
}

// WrapLegacyPlugin wraps a legacy single-stream Plugin as an exclusive
// Endpoint. It returns nil when plugin is nil.
func WrapLegacyPlugin(plugin Plugin) *LegacyEndpoint {
	if plugin == nil {
		return nil
	}
	return &LegacyEndpoint{plugin: plugin}
}

// OpenEndpoint implements Endpoint by opening the wrapped Plugin.
func (e *LegacyEndpoint) OpenEndpoint(ctx context.Context, cfg Config) error {
	if e == nil || e.plugin == nil {
		return errors.New("sink: legacy endpoint has no plugin")
	}
	return e.plugin.Open(ctx, cfg)
}

// OpenStream implements Endpoint by returning a single-stream facade over the
// open Plugin. The host enforces the one-active-stream rule.
func (e *LegacyEndpoint) OpenStream(_ context.Context, _ StreamConfig) (Stream, error) {
	if e == nil || e.plugin == nil {
		return nil, errors.New("sink: legacy endpoint has no plugin")
	}
	if _, ok := e.plugin.(PauseController); ok {
		return &legacyPausableStream{legacyStream: legacyStream{plugin: e.plugin}}, nil
	}
	return &legacyStream{plugin: e.plugin}, nil
}

// CloseEndpoint implements Endpoint by closing the wrapped Plugin.
func (e *LegacyEndpoint) CloseEndpoint(_ context.Context) error {
	if e == nil || e.plugin == nil {
		return nil
	}
	return e.plugin.Close()
}

// Plugin returns the wrapped plugin (useful for host-side diagnostics and
// optional interface discovery).
func (e *LegacyEndpoint) Plugin() Plugin {
	if e == nil {
		return nil
	}
	return e.plugin
}

type legacyStream struct {
	plugin Plugin
}

func (s *legacyStream) Write(ctx context.Context, chunk AudioChunk) error {
	if ctx == nil {
		ctx = context.Background()
	}
	return s.plugin.Write(ctx, chunk)
}

func (s *legacyStream) Drain(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	return s.plugin.Drain(ctx)
}

func (s *legacyStream) Cancel(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	return s.plugin.Cancel(ctx)
}

func (s *legacyStream) Close(context.Context) error { return nil }

type legacyPausableStream struct {
	legacyStream
}

func (s *legacyPausableStream) Pause(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	pc, ok := s.plugin.(PauseController)
	if !ok {
		return nil
	}
	return pc.Pause(ctx)
}

func (s *legacyPausableStream) Resume(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	pc, ok := s.plugin.(PauseController)
	if !ok {
		return nil
	}
	return pc.Resume(ctx)
}

var (
	_ Endpoint       = (*LegacyEndpoint)(nil)
	_ Stream         = (*legacyStream)(nil)
	_ PausableStream = (*legacyPausableStream)(nil)
)
