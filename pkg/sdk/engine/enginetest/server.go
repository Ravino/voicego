package enginetest

import (
	"context"
	"net"
	"runtime/debug"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	enginev1 "voicego/pkg/api/engine/v1"
	enginesdk "voicego/pkg/sdk/engine"
)

// CheckEngine runs the conformance checks against a thin enginesdk.Engine. It
// wraps impl with enginesdk.Adapt (the SDK's default chunker, index-mark
// plumbing and protocol/SDK version stamping) and then calls CheckServer.
//
// The checks run in-process over bufconn: no daemon, socket path, audio device
// or plugin subprocess is involved. An implementation whose RPC handler panics
// is reported as a failed check with the RPC name; the panic is contained by
// the kit's server interceptors and never crashes the test process.
func CheckEngine(t testing.TB, impl enginesdk.Engine) {
	t.Helper()
	if impl == nil {
		t.Fatal("enginetest: CheckEngine called with nil Engine")
	}
	CheckServer(t, enginesdk.Adapt(impl))
}

// CheckServer runs the conformance checks against a raw
// enginev1.EngineServiceServer served in-process over bufconn. Use CheckEngine
// for the thin SDK interface; use CheckServer when you implement the gRPC
// server directly (Route A) or have already wrapped your Engine with Adapt.
//
// The server is instrumented to (a) recover panics in unary and streaming RPC
// handlers, reporting them as codes.Internal with the RPC name, and (b) observe
// when a Synthesize handler returns after its stream context is cancelled, so
// bounded cancellation can be verified server-side. Shutdown is called once at
// the end; no RPC runs after it.
func CheckServer(t testing.TB, impl enginev1.EngineServiceServer) {
	t.Helper()
	if impl == nil {
		t.Fatal("enginetest: CheckServer called with nil EngineServiceServer")
	}

	lis := bufconn.Listen(1024 * 1024)
	rec := &panicRecorder{rep: t}
	obs := &observeState{dones: make(map[string]chan struct{})}

	srv := grpc.NewServer(
		grpc.UnaryInterceptor(rec.unary),
		grpc.StreamInterceptor(rec.stream),
	)
	enginev1.RegisterEngineServiceServer(srv, &observingServer{impl: impl, obs: obs})

	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = srv.Serve(lis)
	}()

	conn, err := grpc.NewClient(
		"passthrough:///enginetest",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		srv.Stop()
		_ = lis.Close()
		t.Fatalf("enginetest: create in-process gRPC client: %v", err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
		srv.Stop()
		_ = lis.Close()
		select {
		case <-serveDone:
		case <-time.After(time.Second):
		}
	})

	c := enginev1.NewEngineServiceClient(conn)
	checkClient(newCheckRun(context.Background(), t), c, obs, "")
}

// observingServer delegates every RPC to impl while recording Synthesize
// handler start/return per utterance ID. Embedding UnimplementedEngineServiceServer
// satisfies the forward-compatibility mustEmbed method.
type observingServer struct {
	enginev1.UnimplementedEngineServiceServer
	impl enginev1.EngineServiceServer
	obs  *observeState
}

func (s *observingServer) GetInfo(ctx context.Context, _ *enginev1.Empty) (*enginev1.EngineInfo, error) {
	return s.impl.GetInfo(ctx, &enginev1.Empty{})
}

func (s *observingServer) ListLanguages(ctx context.Context, _ *enginev1.Empty) (*enginev1.LanguageList, error) {
	return s.impl.ListLanguages(ctx, &enginev1.Empty{})
}

func (s *observingServer) ListVoices(ctx context.Context, req *enginev1.ListVoicesRequest) (*enginev1.VoiceList, error) {
	return s.impl.ListVoices(ctx, req)
}

func (s *observingServer) Validate(ctx context.Context, req *enginev1.ValidateRequest) (*enginev1.ValidationResult, error) {
	return s.impl.Validate(ctx, req)
}

func (s *observingServer) Synthesize(req *enginev1.SynthRequest, stream enginev1.EngineService_SynthesizeServer) error {
	id := req.GetUtteranceId()
	s.obs.begin(id)
	defer s.obs.end(id)
	return s.impl.Synthesize(req, stream)
}

func (s *observingServer) Cancel(ctx context.Context, req *enginev1.CancelRequest) (*enginev1.CancelResult, error) {
	return s.impl.Cancel(ctx, req)
}

func (s *observingServer) Shutdown(ctx context.Context, _ *enginev1.Empty) (*enginev1.Empty, error) {
	return s.impl.Shutdown(ctx, &enginev1.Empty{})
}

// observeState tracks Synthesize handler completion per utterance ID.
type observeState struct {
	mu    sync.Mutex
	dones map[string]chan struct{}
}

func (o *observeState) begin(id string) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.dones == nil {
		o.dones = make(map[string]chan struct{})
	}
	if old, ok := o.dones[id]; ok {
		// Defensive: a duplicate ID should not happen (host IDs are unique);
		// close the stale entry so a waiter is not stuck.
		select {
		case <-old:
		default:
			close(old)
		}
	}
	o.dones[id] = make(chan struct{})
}

func (o *observeState) end(id string) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if ch, ok := o.dones[id]; ok {
		select {
		case <-ch:
		default:
			close(ch)
		}
	}
}

func (o *observeState) waitDone(ctx context.Context, id string, bound time.Duration) bool {
	if o == nil {
		return true
	}
	if ctx == nil {
		ctx = context.Background()
	}
	o.mu.Lock()
	ch, ok := o.dones[id]
	if !ok {
		ch = make(chan struct{})
		o.dones[id] = ch
	}
	o.mu.Unlock()
	timer := time.NewTimer(bound)
	defer timer.Stop()
	select {
	case <-ch:
		return true
	case <-timer.C:
		return false
	case <-ctx.Done():
		return false
	}
}

// panicRecorder recovers panics in RPC handlers and converts them to a
// codes.Internal error naming the RPC, so a panicking engine fails the check
// with an actionable diagnostic instead of crashing the test process.
type panicRecorder struct {
	rep Reporter
}

func (p *panicRecorder) recover(method string, r any) error {
	if p.rep != nil {
		p.rep.Helper()
		if lr, ok := p.rep.(interface{ Logf(string, ...any) }); ok {
			lr.Logf("enginetest: recovered panic in %s: %v\n%s", method, r, debug.Stack())
		}
	}
	return status.Errorf(codes.Internal, "enginetest: panic in %s: %v", method, r)
}

func (p *panicRecorder) unary(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
	defer func() {
		if r := recover(); r != nil {
			resp = nil
			err = p.recover(info.FullMethod, r)
		}
	}()
	return handler(ctx, req)
}

func (p *panicRecorder) stream(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = p.recover(info.FullMethod, r)
		}
	}()
	return handler(srv, ss)
}
