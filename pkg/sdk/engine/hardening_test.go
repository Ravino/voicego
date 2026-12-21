package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	enginev1 "voicego/pkg/api/engine/v1"
)

func TestSDKVersionIs1300(t *testing.T) {
	if Version != "1.3.0" {
		t.Fatalf("SDK Version = %q, want 1.3.0 (ADR-0007 §2.3, ADR-0014)", Version)
	}
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

// TestChunkerLeadingEventDoesNotDisableFirstChunkEarlyFlush pins P2-3: a
// Mark/Progress emitted before the first PCM must not make the chunker buffer
// sub-target first PCM until close or until 20 ms accumulates.
func TestChunkerLeadingEventDoesNotDisableFirstChunkEarlyFlush(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		event func(c *chunker) error
		check func(*enginev1.AudioChunk) bool
	}{
		{
			name:  "mark before pcm",
			event: func(c *chunker) error { return c.mark("start") },
			check: func(ch *enginev1.AudioChunk) bool { return ch.GetMark().GetName() == "start" },
		},
		{
			name:  "progress before pcm",
			event: func(c *chunker) error { return c.progress(10) },
			check: func(ch *enginev1.AudioChunk) bool { return ch.GetProgress().GetPercent() == 10 },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// 1000 Hz mono S16LE target is 40 bytes; write a sub-target 4 bytes.
			out, err := collect(func(c *chunker) error {
				if err := tc.event(c); err != nil {
					return err
				}
				return c.writePCM([]byte{1, 2, 3, 4}, 1000, 1, enginev1.PCMFormat_PCM_S16LE)
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(out) != 2 {
				t.Fatalf("got %d chunks, want event + immediately flushed PCM: %v", len(out), out)
			}
			if !tc.check(out[0]) {
				t.Fatalf("chunk[0] = %v, want leading event", out[0])
			}
			if got := out[1].GetPcm(); len(got) != 4 {
				t.Fatalf("chunk[1] pcm len = %d, want 4 (emitted immediately, not buffered)", len(got))
			}
		})
	}
}

func TestAdapt_RecoversUnaryPanic(t *testing.T) {
	a := Adapt(&fakeEngine{info: nil}).(*adapter)
	a.logger = discardLogger()
	// Override engine with a panicking implementation.
	a.eng = &panicEngine{fakeEngine: &fakeEngine{}}
	_, err := a.GetInfo(context.Background(), &enginev1.Empty{})
	if status.Code(err) != codes.Internal {
		t.Fatalf("GetInfo panic err = %v (code %v), want codes.Internal", err, status.Code(err))
	}
	_, err = a.ListLanguages(context.Background(), &enginev1.Empty{})
	if status.Code(err) != codes.Internal {
		t.Fatalf("ListLanguages panic err = %v, want codes.Internal", err)
	}
	_, err = a.Validate(context.Background(), nil)
	if status.Code(err) != codes.Internal {
		t.Fatalf("Validate panic err = %v, want codes.Internal", err)
	}
}

func TestAdapt_RecoversStreamingPanic(t *testing.T) {
	fe := &fakeEngine{synthFn: func(context.Context, *enginev1.SynthRequest, Sink) error {
		panic("synth exploded")
	}}
	a := Adapt(fe).(*adapter)
	a.logger = discardLogger()
	stream := &fakeSynthStream{ctx: context.Background()}
	err := a.Synthesize(&enginev1.SynthRequest{}, stream)
	if status.Code(err) != codes.Internal {
		t.Fatalf("Synthesize panic err = %v (code %v), want codes.Internal", err, status.Code(err))
	}
}

type panicEngine struct{ *fakeEngine }

func (*panicEngine) Info(context.Context) (*enginev1.EngineInfo, error) { panic("info exploded") }
func (*panicEngine) Languages(context.Context) ([]*enginev1.Language, error) {
	panic("languages exploded")
}
func (*panicEngine) Validate(context.Context, *enginev1.ValidateRequest) (*enginev1.ValidationResult, error) {
	panic("validate exploded")
}

func TestAdapt_ErrorMappingAndTruncation(t *testing.T) {
	t.Run("context canceled maps to codes.Canceled", func(t *testing.T) {
		fe := &fakeEngine{infoErr: fmt.Errorf("synth stopped: %w", context.Canceled)}
		a := Adapt(fe).(*adapter)
		a.logger = discardLogger()
		_, err := a.GetInfo(context.Background(), &enginev1.Empty{})
		if status.Code(err) != codes.Canceled {
			t.Fatalf("err = %v (code %v), want Canceled", err, status.Code(err))
		}
	})
	t.Run("context deadline maps to codes.DeadlineExceeded", func(t *testing.T) {
		fe := &fakeEngine{validateErr: context.DeadlineExceeded}
		a := Adapt(fe).(*adapter)
		a.logger = discardLogger()
		_, err := a.Validate(context.Background(), nil)
		if status.Code(err) != codes.DeadlineExceeded {
			t.Fatalf("err = %v, want DeadlineExceeded", err)
		}
	})
	t.Run("existing gRPC status preserved", func(t *testing.T) {
		want := status.Error(codes.InvalidArgument, "bad request")
		fe := &fakeEngine{cancelErr: want}
		a := Adapt(fe).(*adapter)
		a.logger = discardLogger()
		_, err := a.Cancel(context.Background(), nil)
		if status.Code(err) != codes.InvalidArgument || status.Convert(err).Message() != "bad request" {
			t.Fatalf("err = %v, want InvalidArgument/bad request", err)
		}
	})
	t.Run("long plain error truncated preserving identity", func(t *testing.T) {
		sentinel := errors.New(strings.Repeat("x", 5000))
		fe := &fakeEngine{shutdownErr: sentinel}
		a := Adapt(fe).(*adapter)
		a.logger = discardLogger()
		_, err := a.Shutdown(context.Background(), &enginev1.Empty{})
		if err == nil {
			t.Fatal("expected error")
		}
		if len(err.Error()) > maxErrorMessageBytes {
			t.Fatalf("error length = %d, want <= %d", len(err.Error()), maxErrorMessageBytes)
		}
		if !errors.Is(err, sentinel) {
			t.Fatal("truncated error lost errors.Is identity")
		}
	})
	t.Run("long status error truncated preserving code", func(t *testing.T) {
		long := status.Error(codes.Unavailable, strings.Repeat("y", 5000))
		fe := &fakeEngine{infoErr: long}
		a := Adapt(fe).(*adapter)
		a.logger = discardLogger()
		_, err := a.GetInfo(context.Background(), &enginev1.Empty{})
		if status.Code(err) != codes.Unavailable {
			t.Fatalf("code = %v, want Unavailable", status.Code(err))
		}
		if len(status.Convert(err).Message()) > maxErrorMessageBytes {
			t.Fatalf("status message length = %d, want <= %d", len(status.Convert(err).Message()), maxErrorMessageBytes)
		}
	})
}

func TestAdapt_GetInfoClonesEngineInfo(t *testing.T) {
	shared := &enginev1.EngineInfo{Name: "shared"}
	got, err := Adapt(&fakeEngine{info: shared}).(*adapter).GetInfo(context.Background(), &enginev1.Empty{})
	if err != nil {
		t.Fatal(err)
	}
	if shared.GetProtocolVersion() != 0 || shared.GetProtocolMinor() != 0 || shared.GetSdkVersion() != "" {
		t.Fatalf("GetInfo mutated engine-owned info: %+v", shared)
	}
	if got.GetProtocolVersion() != enginev1.ProtocolVersion ||
		got.GetProtocolMinor() != enginev1.ProtocolMinor ||
		got.GetSdkVersion() != Version {
		t.Fatalf("stamped clone missing defaults: %+v", got)
	}
}

func TestAdapt_RejectsInvalidPCMBeforeWire(t *testing.T) {
	cases := []struct {
		name  string
		write func(Sink) error
	}{
		{"unknown format", func(s Sink) error { return s.WritePCM([]byte{1, 2}, 1000, 1, enginev1.PCMFormat(99)) }},
		{"stereo", func(s Sink) error { return s.WritePCM([]byte{1, 2, 3, 4}, 1000, 2, enginev1.PCMFormat_PCM_S16LE) }},
		{"zero rate", func(s Sink) error { return s.WritePCM([]byte{1, 2}, 0, 1, enginev1.PCMFormat_PCM_S16LE) }},
		{"misaligned", func(s Sink) error { return s.WritePCM([]byte{1, 2, 3}, 1000, 1, enginev1.PCMFormat_PCM_S16LE) }},
		{"mid-utterance change", func(s Sink) error {
			if err := s.WritePCM([]byte{1, 2}, 1000, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
				return err
			}
			return s.WritePCM([]byte{1, 2, 3, 4}, 1000, 1, enginev1.PCMFormat_PCM_F32LE)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var sinkErr error
			fe := &fakeEngine{synthFn: func(_ context.Context, _ *enginev1.SynthRequest, sink Sink) error {
				sinkErr = tc.write(sink)
				return sinkErr
			}}
			a := Adapt(fe).(*adapter)
			a.logger = discardLogger()
			stream := &fakeSynthStream{ctx: context.Background()}
			if err := a.Synthesize(&enginev1.SynthRequest{}, stream); err == nil {
				t.Fatalf("Synthesize err = nil, want validation error (sinkErr=%v)", sinkErr)
			}
			if sinkErr == nil {
				t.Fatal("invalid WritePCM returned nil")
			}
			// No chunk may carry the invalid data; the first valid write in the
			// mid-utterance case may have been emitted.
			for _, ch := range stream.chunks() {
				if len(ch.GetPcm()) > 0 && ch.GetFormat() == enginev1.PCMFormat_PCM_F32LE {
					t.Fatalf("invalid chunk reached the wire: %+v", ch)
				}
			}
		})
	}
}

// rawPanicServer is a Route A EngineServiceServer (no Adapt) used to prove
// Serve's interceptors recover panics and map errors.
type rawPanicServer struct {
	enginev1.UnimplementedEngineServiceServer
}

func (rawPanicServer) GetInfo(context.Context, *enginev1.Empty) (*enginev1.EngineInfo, error) {
	panic("raw handler exploded")
}
func (rawPanicServer) ListLanguages(context.Context, *enginev1.Empty) (*enginev1.LanguageList, error) {
	return nil, context.Canceled
}
func (rawPanicServer) Synthesize(_ *enginev1.SynthRequest, stream enginev1.EngineService_SynthesizeServer) error {
	_ = stream.Send(&enginev1.AudioChunk{})
	panic("raw stream exploded")
}

func TestServeInterceptorsRecoverRouteA(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := grpc.NewServer(serverOptions(nil, discardLogger())...)
	enginev1.RegisterEngineServiceServer(srv, rawPanicServer{})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() { srv.Stop(); _ = lis.Close() })

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	client := enginev1.NewEngineServiceClient(conn)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := client.GetInfo(ctx, &enginev1.Empty{}); status.Code(err) != codes.Internal {
		t.Fatalf("unary panic over gRPC: err = %v, want Internal", err)
	}
	if _, err := client.ListLanguages(ctx, &enginev1.Empty{}); status.Code(err) != codes.Canceled {
		t.Fatalf("unary ctx error over gRPC: err = %v, want Canceled", err)
	}
	stream, err := client.Synthesize(ctx, &enginev1.SynthRequest{})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	for {
		_, rerr := stream.Recv()
		if rerr == nil {
			continue
		}
		if status.Code(rerr) != codes.Internal {
			t.Fatalf("streaming panic Recv err = %v, want Internal", rerr)
		}
		break
	}
	// Server must still be alive after both recovered panics.
	if _, err := client.GetInfo(ctx, &enginev1.Empty{}); status.Code(err) != codes.Internal {
		t.Fatalf("post-panic GetInfo err = %v, want Internal (server alive)", err)
	}
}
