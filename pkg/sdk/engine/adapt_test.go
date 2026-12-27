package engine

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	enginev1 "voicego/pkg/api/engine/v1"
)

// fakeEngine is a configurable in-process Engine used to exercise the Adapt
// adapter and (via TestServeHelperProcess) the real gRPC transport.
type fakeEngine struct {
	info        *enginev1.EngineInfo
	infoErr     error
	languages   []*enginev1.Language
	langErr     error
	voices      []*enginev1.Voice
	voicesErr   error
	voiceLang   string
	validateRes *enginev1.ValidationResult
	validateErr error
	validateReq *enginev1.ValidateRequest
	synthFn     func(context.Context, *enginev1.SynthRequest, Sink) error
	synthReq    *enginev1.SynthRequest
	cancelID    string
	cancelRes   bool
	cancelErr   error
	shutdownErr error
	shutdownHit bool
	mu          sync.Mutex
}

func (f *fakeEngine) Info(context.Context) (*enginev1.EngineInfo, error) {
	return f.info, f.infoErr
}

func (f *fakeEngine) Languages(context.Context) ([]*enginev1.Language, error) {
	return f.languages, f.langErr
}

func (f *fakeEngine) Voices(_ context.Context, language string) ([]*enginev1.Voice, error) {
	f.mu.Lock()
	f.voiceLang = language
	f.mu.Unlock()
	return f.voices, f.voicesErr
}

func (f *fakeEngine) Validate(_ context.Context, req *enginev1.ValidateRequest) (*enginev1.ValidationResult, error) {
	f.mu.Lock()
	f.validateReq = req
	f.mu.Unlock()
	return f.validateRes, f.validateErr
}

func (f *fakeEngine) Synthesize(ctx context.Context, req *enginev1.SynthRequest, sink Sink) error {
	f.mu.Lock()
	f.synthReq = req
	fn := f.synthFn
	f.mu.Unlock()
	if fn == nil {
		return nil
	}
	return fn(ctx, req, sink)
}

func (f *fakeEngine) Cancel(_ context.Context, utteranceID string) (bool, error) {
	f.mu.Lock()
	f.cancelID = utteranceID
	f.mu.Unlock()
	return f.cancelRes, f.cancelErr
}

func (f *fakeEngine) Shutdown(context.Context) error {
	f.mu.Lock()
	f.shutdownHit = true
	f.mu.Unlock()
	return f.shutdownErr
}

// newFakeEngine returns a small fully-populated engine for integration use.
func newFakeEngine() *fakeEngine {
	return &fakeEngine{
		info: &enginev1.EngineInfo{
			Name:          "fake",
			PluginVersion: "0.1.0",
			DefaultFormat: enginev1.PCMFormat_PCM_S16LE,
		},
		languages: []*enginev1.Language{{Code: "en", Name: "English"}},
		voices:    []*enginev1.Voice{{Name: "default", Language: "en"}},
		validateRes: &enginev1.ValidationResult{
			Valid: true,
		},
		cancelRes: true,
		synthFn: func(_ context.Context, _ *enginev1.SynthRequest, sink Sink) error {
			// 1000 Hz mono S16LE -> 20 ms target chunk = 40 bytes.
			pcm := make([]byte, 60)
			if err := sink.WritePCM(pcm, 1000, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
				return err
			}
			if err := sink.Progress(50); err != nil {
				return err
			}
			if err := sink.Mark("mark-a"); err != nil {
				return err
			}
			return nil
		},
	}
}

// fakeSynthStream implements the gRPC server-side Synthesize stream in
// memory, capturing every emitted chunk or failing on demand.
type fakeSynthStream struct {
	ctx     context.Context
	mu      sync.Mutex
	sent    []*enginev1.AudioChunk
	sendErr error
	headers int
}

var _ enginev1.EngineService_SynthesizeServer = (*fakeSynthStream)(nil)

func (s *fakeSynthStream) Send(c *enginev1.AudioChunk) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sendErr != nil {
		return s.sendErr
	}
	s.sent = append(s.sent, c)
	return nil
}

func (s *fakeSynthStream) SetHeader(metadata.MD) error { s.headers++; return nil }
func (s *fakeSynthStream) SendHeader(metadata.MD) error {
	s.headers++
	return nil
}
func (s *fakeSynthStream) SetTrailer(metadata.MD)   {}
func (s *fakeSynthStream) Context() context.Context { return s.ctx }
func (s *fakeSynthStream) SendMsg(any) error        { return nil }
func (s *fakeSynthStream) RecvMsg(any) error        { return io.EOF }
func (s *fakeSynthStream) chunks() []*enginev1.AudioChunk {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*enginev1.AudioChunk(nil), s.sent...)
}

func ctxWithValue() context.Context {
	return context.WithValue(context.Background(), struct{}{}, "probe")
}

func TestAdapt_GetInfo_StampsDefaultsAndPreservesOverrides(t *testing.T) {
	t.Run("nil info gets stamped", func(t *testing.T) {
		a := Adapt(&fakeEngine{})
		got, err := a.GetInfo(ctxWithValue(), &enginev1.Empty{})
		if err != nil {
			t.Fatalf("GetInfo: %v", err)
		}
		if got == nil {
			t.Fatal("GetInfo returned nil info")
		}
		if got.GetProtocolVersion() != enginev1.ProtocolVersion {
			t.Errorf("protocol_version = %d, want %d", got.GetProtocolVersion(), enginev1.ProtocolVersion)
		}
		if got.GetProtocolMinor() != enginev1.ProtocolMinor {
			t.Errorf("protocol_minor = %d, want %d", got.GetProtocolMinor(), enginev1.ProtocolMinor)
		}
		if got.GetSdkVersion() != Version {
			t.Errorf("sdk_version = %q, want %q", got.GetSdkVersion(), Version)
		}
	})
	t.Run("author fields preserved and zeros stamped", func(t *testing.T) {
		in := &enginev1.EngineInfo{Name: "my-engine", PluginVersion: "2.0.0"}
		got, err := Adapt(&fakeEngine{info: in}).GetInfo(context.Background(), &enginev1.Empty{})
		if err != nil {
			t.Fatalf("GetInfo: %v", err)
		}
		if got.GetName() != "my-engine" || got.GetPluginVersion() != "2.0.0" {
			t.Errorf("author fields changed: name=%q version=%q", got.GetName(), got.GetPluginVersion())
		}
		if got.GetProtocolVersion() != enginev1.ProtocolVersion ||
			got.GetProtocolMinor() != enginev1.ProtocolMinor ||
			got.GetSdkVersion() != Version {
			t.Errorf("defaults not stamped: %+v", got)
		}
	})
	t.Run("explicit overrides preserved", func(t *testing.T) {
		in := &enginev1.EngineInfo{
			Name:            "deliberate",
			ProtocolVersion: 7,
			ProtocolMinor:   9,
			SdkVersion:      "custom-sdk",
		}
		got, err := Adapt(&fakeEngine{info: in}).GetInfo(context.Background(), &enginev1.Empty{})
		if err != nil {
			t.Fatalf("GetInfo: %v", err)
		}
		if got.GetProtocolVersion() != 7 || got.GetProtocolMinor() != 9 || got.GetSdkVersion() != "custom-sdk" {
			t.Errorf("explicit overrides changed: %+v", got)
		}
	})
	t.Run("error propagates", func(t *testing.T) {
		sentinel := errors.New("info boom")
		_, err := Adapt(&fakeEngine{infoErr: sentinel}).GetInfo(context.Background(), &enginev1.Empty{})
		if !errors.Is(err, sentinel) {
			t.Fatalf("GetInfo error = %v, want %v", err, sentinel)
		}
	})
}

func TestAdapt_ControlPlane(t *testing.T) {
	fe := &fakeEngine{
		languages:   []*enginev1.Language{{Code: "en"}},
		voices:      []*enginev1.Voice{{Name: "v1"}},
		validateRes: &enginev1.ValidationResult{Valid: true, Detail: "ok"},
		cancelRes:   true,
	}
	a := Adapt(fe)

	langs, err := a.ListLanguages(context.Background(), &enginev1.Empty{})
	if err != nil || len(langs.GetLanguages()) != 1 || langs.GetLanguages()[0].GetCode() != "en" {
		t.Fatalf("ListLanguages = (%v, %v)", langs, err)
	}
	if _, err := Adapt(&fakeEngine{langErr: errors.New("lang")}).ListLanguages(context.Background(), &enginev1.Empty{}); err == nil {
		t.Fatal("ListLanguages should propagate error")
	}

	// nil request means "all languages" (empty filter).
	voices, err := a.ListVoices(context.Background(), nil)
	if err != nil || len(voices.GetVoices()) != 1 || fe.voiceLang != "" {
		t.Fatalf("ListVoices(nil) = (%v, %v), lang=%q", voices, err, fe.voiceLang)
	}
	if _, err := a.ListVoices(context.Background(), &enginev1.ListVoicesRequest{Language: "ru"}); err != nil || fe.voiceLang != "ru" {
		t.Fatalf("ListVoices(ru) err=%v lang=%q", err, fe.voiceLang)
	}
	if _, err := Adapt(&fakeEngine{voicesErr: errors.New("voices")}).ListVoices(context.Background(), nil); err == nil {
		t.Fatal("ListVoices should propagate error")
	}

	// nil ValidateRequest is normalised to a non-nil empty request.
	res, err := a.Validate(context.Background(), nil)
	if err != nil || !res.GetValid() || fe.validateReq == nil {
		t.Fatalf("Validate(nil) = (%v, %v), req=%v", res, err, fe.validateReq)
	}
	req := &enginev1.ValidateRequest{Voice: "v1", Language: "en"}
	if _, err := a.Validate(context.Background(), req); err != nil || fe.validateReq != req {
		t.Fatalf("Validate(req) did not pass request through: %v", fe.validateReq)
	}
	if _, err := Adapt(&fakeEngine{validateErr: errors.New("val")}).Validate(context.Background(), req); err == nil {
		t.Fatal("Validate should propagate error")
	}

	// nil CancelRequest -> empty utterance id.
	cres, err := a.Cancel(context.Background(), nil)
	if err != nil || !cres.GetAccepted() || fe.cancelID != "" {
		t.Fatalf("Cancel(nil) = (%v, %v), id=%q", cres, err, fe.cancelID)
	}
	if _, err := a.Cancel(context.Background(), &enginev1.CancelRequest{UtteranceId: "utt-9"}); err != nil || fe.cancelID != "utt-9" {
		t.Fatalf("Cancel(utt-9) err=%v id=%q", err, fe.cancelID)
	}
	if _, err := Adapt(&fakeEngine{cancelErr: errors.New("cancel")}).Cancel(context.Background(), nil); err == nil {
		t.Fatal("Cancel should propagate error")
	}

	// Shutdown success returns a non-nil Empty; failure propagates.
	empty, err := a.Shutdown(context.Background(), &enginev1.Empty{})
	if err != nil || empty == nil || !fe.shutdownHit {
		t.Fatalf("Shutdown = (%v, %v), hit=%v", empty, err, fe.shutdownHit)
	}
	sentinel := errors.New("shutdown boom")
	if _, err := Adapt(&fakeEngine{shutdownErr: sentinel}).Shutdown(context.Background(), &enginev1.Empty{}); !errors.Is(err, sentinel) {
		t.Fatalf("Shutdown error = %v, want %v", err, sentinel)
	}
}

func TestAdapt_Synthesize_ChunkOrderingAndFormat(t *testing.T) {
	fe := &fakeEngine{
		synthFn: func(_ context.Context, req *enginev1.SynthRequest, sink Sink) error {
			if req.GetText() != "hello" || req.GetUtteranceId() != "u-1" {
				return errors.New("request not forwarded verbatim")
			}
			// 1000 Hz mono S16LE: 20 ms target = 40 bytes.
			pcm := make([]byte, 60)
			for i := range pcm {
				pcm[i] = byte(i)
			}
			if err := sink.WritePCM(pcm, 1000, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
				return err
			}
			// Mutating the caller buffer after WritePCM must not alter the
			// bytes already handed to the stream (chunker copies).
			pcm[0] = 0xFF
			if err := sink.Progress(25); err != nil {
				return err
			}
			if err := sink.WritePCM([]byte{1, 2, 3, 4}, 1000, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
				return err
			}
			return sink.Mark("mark-1")
		},
	}
	stream := &fakeSynthStream{ctx: context.Background()}
	req := &enginev1.SynthRequest{Text: "hello", UtteranceId: "u-1"}
	if err := Adapt(fe).Synthesize(req, stream); err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if fe.synthReq != req {
		t.Fatalf("Synthesize did not forward the request pointer")
	}

	chunks := stream.chunks()
	if len(chunks) != 5 {
		t.Fatalf("got %d chunks, want 5", len(chunks))
	}
	// 1: first 40-byte chunk immediately.
	if got := chunks[0].GetPcm(); len(got) != 40 || got[0] != 0 || got[39] != 39 {
		t.Fatalf("chunk[0] pcm len=%d first=%d last=%d, want 40/0/39", len(got), got[0], got[len(got)-1])
	}
	if chunks[0].GetSampleRate() != 1000 || chunks[0].GetChannels() != 1 ||
		chunks[0].GetFormat() != enginev1.PCMFormat_PCM_S16LE {
		t.Fatalf("chunk[0] format = rate %d ch %d fmt %v", chunks[0].GetSampleRate(), chunks[0].GetChannels(), chunks[0].GetFormat())
	}
	// 2: Progress flushes the remaining 20 bytes first.
	if got := chunks[1].GetPcm(); len(got) != 20 || got[0] != 40 || got[19] != 59 {
		t.Fatalf("chunk[1] pcm len=%d first=%d last=%d, want 20/40/59", len(got), got[0], got[len(got)-1])
	}
	// 3: Progress event.
	if chunks[2].GetProgress() == nil || chunks[2].GetProgress().GetPercent() != 25 {
		t.Fatalf("chunk[2] = %v, want progress 25", chunks[2])
	}
	if len(chunks[2].GetPcm()) != 0 {
		t.Fatalf("chunk[2] carries pcm %v with event", chunks[2].GetPcm())
	}
	// 4: Mark flushes the trailing 4 bytes.
	if got := chunks[3].GetPcm(); len(got) != 4 || got[0] != 1 || got[3] != 4 {
		t.Fatalf("chunk[3] pcm = %v, want [1 2 3 4]", got)
	}
	// 5: IndexMark event.
	if chunks[4].GetMark() == nil || chunks[4].GetMark().GetName() != "mark-1" {
		t.Fatalf("chunk[4] = %v, want mark-1", chunks[4])
	}
}

func TestAdapt_Synthesize_PartialBufferFlushedOnClose(t *testing.T) {
	fe := &fakeEngine{
		synthFn: func(_ context.Context, _ *enginev1.SynthRequest, sink Sink) error {
			return sink.WritePCM([]byte{9, 8}, 1000, 1, enginev1.PCMFormat_PCM_S16LE)
		},
	}
	stream := &fakeSynthStream{ctx: context.Background()}
	if err := Adapt(fe).Synthesize(&enginev1.SynthRequest{}, stream); err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	chunks := stream.chunks()
	if len(chunks) != 1 || len(chunks[0].GetPcm()) != 2 {
		t.Fatalf("got %d chunks (first len %d), want 1 trailing chunk of 2 bytes", len(chunks), len(chunks[0].GetPcm()))
	}
}

func TestAdapt_Synthesize_ErrorPaths(t *testing.T) {
	t.Run("engine error propagates", func(t *testing.T) {
		sentinel := errors.New("synth failed")
		fe := &fakeEngine{synthFn: func(context.Context, *enginev1.SynthRequest, Sink) error { return sentinel }}
		stream := &fakeSynthStream{ctx: context.Background()}
		if err := Adapt(fe).Synthesize(&enginev1.SynthRequest{}, stream); !errors.Is(err, sentinel) {
			t.Fatalf("Synthesize error = %v, want %v", err, sentinel)
		}
	})
	t.Run("stream send error propagates through sink", func(t *testing.T) {
		sentinel := errors.New("stream closed")
		fe := &fakeEngine{
			synthFn: func(_ context.Context, _ *enginev1.SynthRequest, sink Sink) error {
				return sink.WritePCM([]byte{1, 2}, 1000, 1, enginev1.PCMFormat_PCM_S16LE)
			},
		}
		stream := &fakeSynthStream{ctx: context.Background(), sendErr: sentinel}
		if err := Adapt(fe).Synthesize(&enginev1.SynthRequest{}, stream); !errors.Is(err, sentinel) {
			t.Fatalf("Synthesize error = %v, want %v", err, sentinel)
		}
	})
	t.Run("cancelled stream context short-circuits all sink methods", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		var gotErr error
		fe := &fakeEngine{
			synthFn: func(_ context.Context, _ *enginev1.SynthRequest, sink Sink) error {
				if err := sink.WritePCM([]byte{1}, 1000, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
					gotErr = err
					return nil
				}
				return errors.New("WritePCM did not observe cancellation")
			},
		}
		stream := &fakeSynthStream{ctx: ctx}
		if err := Adapt(fe).Synthesize(&enginev1.SynthRequest{}, stream); err != nil {
			t.Fatalf("Synthesize: %v", err)
		}
		if !errors.Is(gotErr, context.Canceled) {
			t.Fatalf("WritePCM error = %v, want context.Canceled", gotErr)
		}
		if len(stream.chunks()) != 0 {
			t.Fatalf("emitted %d chunks after ctx cancel, want 0", len(stream.chunks()))
		}
	})
	t.Run("cancelled context blocks Mark and Progress", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		fe := &fakeEngine{
			synthFn: func(_ context.Context, _ *enginev1.SynthRequest, sink Sink) error {
				if err := sink.Mark("m"); !errors.Is(err, context.Canceled) {
					t.Errorf("Mark err = %v, want context.Canceled", err)
				}
				if err := sink.Progress(10); !errors.Is(err, context.Canceled) {
					t.Errorf("Progress err = %v, want context.Canceled", err)
				}
				return nil
			},
		}
		stream := &fakeSynthStream{ctx: ctx}
		if err := Adapt(fe).Synthesize(&enginev1.SynthRequest{}, stream); err != nil {
			t.Fatalf("Synthesize: %v", err)
		}
		if len(stream.chunks()) != 0 {
			t.Fatalf("emitted %d chunks after ctx cancel, want 0", len(stream.chunks()))
		}
	})
}

func TestAdapt_Synthesize_LateSinkCallsAfterReturn(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var saved Sink
	fe := &fakeEngine{
		synthFn: func(_ context.Context, _ *enginev1.SynthRequest, sink Sink) error {
			saved = sink
			cancel()
			return ctx.Err()
		},
	}
	stream := &fakeSynthStream{ctx: ctx}
	if err := Adapt(fe).Synthesize(&enginev1.SynthRequest{}, stream); status.Code(err) != codes.Canceled {
		t.Fatalf("Synthesize error = %v, want grpc Canceled", err)
	}
	if err := saved.WritePCM([]byte{1, 2}, 1000, 1, enginev1.PCMFormat_PCM_S16LE); !errors.Is(err, errSinkClosed) {
		t.Fatalf("late WritePCM error = %v, want errSinkClosed", err)
	}
	if err := saved.Mark("late"); !errors.Is(err, errSinkClosed) {
		t.Fatalf("late Mark error = %v, want errSinkClosed", err)
	}
	if err := saved.Progress(50); !errors.Is(err, errSinkClosed) {
		t.Fatalf("late Progress error = %v, want errSinkClosed", err)
	}
	if got := len(stream.chunks()); got != 0 {
		t.Fatalf("late sink calls emitted %d chunks, want 0", got)
	}
}

func TestAdapt_Synthesize_BackgroundSinkWriterAfterReturn(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{})
	var wg sync.WaitGroup
	var writerErr error
	fe := &fakeEngine{
		synthFn: func(_ context.Context, _ *enginev1.SynthRequest, sink Sink) error {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; ; i++ {
					err := sink.WritePCM([]byte{1, 2}, 1000, 1, enginev1.PCMFormat_PCM_S16LE)
					if i == 0 {
						close(started)
					}
					if err != nil {
						writerErr = err
						return
					}
				}
			}()
			<-started
			cancel()
			return ctx.Err()
		},
	}
	stream := &fakeSynthStream{ctx: ctx}
	if err := Adapt(fe).Synthesize(&enginev1.SynthRequest{}, stream); status.Code(err) != codes.Canceled {
		t.Fatalf("Synthesize error = %v, want grpc Canceled", err)
	}
	wg.Wait()
	if !errors.Is(writerErr, errSinkClosed) && !errors.Is(writerErr, context.Canceled) {
		t.Fatalf("background writer error = %v, want errSinkClosed or context.Canceled", writerErr)
	}
}
