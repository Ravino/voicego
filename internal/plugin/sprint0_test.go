package enginehost

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/go-plugin"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

type blockingHealthServer struct {
	grpc_health_v1.UnimplementedHealthServer
}

func (blockingHealthServer) Check(ctx context.Context, _ *grpc_health_v1.HealthCheckRequest) (*grpc_health_v1.HealthCheckResponse, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestHealthCheckContextTimeout proves the health ping cannot hang forever:
// a plugin whose health handler is blocked returns promptly with a
// deadline error when the per-ping context expires.
func TestHealthCheckContextTimeout(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := grpc.NewServer()
	grpc_health_v1.RegisterHealthServer(srv, blockingHealthServer{})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() { srv.Stop(); _ = lis.Close() })

	conn, err := grpc.NewClient(lis.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = healthCheck(ctx, conn)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("healthCheck took %s, want bounded by ~50ms", elapsed)
	}
	if err == nil {
		t.Fatal("healthCheck returned nil for a blocked handler")
	}
	if !errors.Is(err, context.DeadlineExceeded) && status.Code(err) != codes.DeadlineExceeded {
		t.Errorf("healthCheck error = %v, want deadline exceeded", err)
	}
}

type notServingHealthServer struct {
	grpc_health_v1.UnimplementedHealthServer
}

func (notServingHealthServer) Check(ctx context.Context, _ *grpc_health_v1.HealthCheckRequest) (*grpc_health_v1.HealthCheckResponse, error) {
	return &grpc_health_v1.HealthCheckResponse{Status: grpc_health_v1.HealthCheckResponse_NOT_SERVING}, nil
}

// TestHealthCheckRequiresServing proves healthCheck rejects a non-SERVING
// gRPC health response (ADR-0022 §2.1).
func TestHealthCheckRequiresServing(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := grpc.NewServer()
	grpc_health_v1.RegisterHealthServer(srv, notServingHealthServer{})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() { srv.Stop(); _ = lis.Close() })

	conn, err := grpc.NewClient(lis.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err = healthCheck(ctx, conn)
	if err == nil || !errors.Is(err, errHealthNotServing) {
		t.Fatalf("healthCheck NOT_SERVING = %v, want errHealthNotServing", err)
	}
}

type blockingProtocol struct{}

func (blockingProtocol) Close() error                         { return nil }
func (blockingProtocol) Dispense(string) (interface{}, error) { return nil, errors.New("unused") }
func (blockingProtocol) Ping() error                          { select {} }

// TestPingProtocolBounded exercises the non-gRPC fallback path: an unbounded
// ClientProtocol.Ping is still bounded by the caller's context.
func TestPingProtocolBounded(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := pingProtocolBounded(ctx, blockingProtocol{})
	if err == nil {
		t.Fatal("pingProtocolBounded returned nil")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("pingProtocolBounded took %s, want bounded", elapsed)
	}
}

// TestStopHealthWatcherBounded: a watcher that ignores stop (simulating a
// stuck RPC) must not block stopHealthWatcher forever.
func TestStopHealthWatcherBounded(t *testing.T) {
	var wg sync.WaitGroup
	p := newEnginePlugin(Discovered{Name: "x"}, LoadLazy, "",
		Config{Logger: slog.New(slog.DiscardHandler), HealthPingTimeout: 20 * time.Millisecond}, &wg)
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	p.healthStop = stopCh
	p.healthDone = doneCh
	release := make(chan struct{})
	go func() {
		defer close(doneCh)
		<-stopCh
		<-release
	}()
	start := time.Now()
	p.stopHealthWatcher()
	elapsed := time.Since(start)
	close(release)
	if elapsed > 500*time.Millisecond {
		t.Fatalf("stopHealthWatcher took %s, want bounded", elapsed)
	}
	if p.healthStop != nil || p.healthDone != nil {
		t.Fatal("health watcher state not cleared after stop")
	}
}

// TestKickSpawnNonBlocking: with no manager goroutine receiving (the manager
// busy in spawn/backoff case), repeated KickSpawn calls must return
// immediately and coalesce instead of blocking the session loop.
func TestKickSpawnNonBlocking(t *testing.T) {
	var wg sync.WaitGroup
	p := newEnginePlugin(Discovered{Name: "stub"}, LoadLazy, "",
		Config{Logger: slog.New(slog.DiscardHandler)}, &wg)
	s := &Supervisor{
		ctx:     context.Background(),
		plugins: map[string]*enginePlugin{"stub": p},
	}
	done := make(chan error, 1)
	go func() {
		for range 5 {
			if err := s.KickSpawn("stub"); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("KickSpawn: %v", err)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("KickSpawn blocked without a receiving manager")
	}
	if got := len(p.spawnReq); got != 1 {
		t.Errorf("queued spawn requests = %d, want 1 (coalesced)", got)
	}
}

var _ plugin.ClientProtocol = blockingProtocol{}
