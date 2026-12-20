package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"voicego/internal/dispatch"
	enginehost "voicego/internal/plugin"
	"voicego/internal/server"
	"voicego/internal/transport"
	"voicego/internal/types"
	enginev1 "voicego/pkg/api/engine/v1"
	apisink "voicego/pkg/api/sink"
	apitypes "voicego/pkg/api/types"
)

// ---- in-process fake engine for host strict-PCM contract tests ----

type pcmContractEngine struct {
	mu       sync.Mutex
	chunks   []*enginev1.AudioChunk
	requests []*enginev1.SynthRequest
	cancels  []string
}

func (e *pcmContractEngine) setChunks(chunks ...*enginev1.AudioChunk) {
	e.mu.Lock()
	e.chunks = append([]*enginev1.AudioChunk(nil), chunks...)
	e.mu.Unlock()
}

func (e *pcmContractEngine) Synthesize(_ context.Context, req *enginev1.SynthRequest) (dispatch.SynthStream, error) {
	e.mu.Lock()
	chunks := append([]*enginev1.AudioChunk(nil), e.chunks...)
	e.requests = append(e.requests, req)
	e.mu.Unlock()
	return &pcmContractStream{chunks: chunks}, nil
}

func (e *pcmContractEngine) Cancel(_ context.Context, utteranceID string) error {
	e.mu.Lock()
	e.cancels = append(e.cancels, utteranceID)
	e.mu.Unlock()
	return nil
}

type pcmContractStream struct {
	chunks []*enginev1.AudioChunk
	i      int
}

func (s *pcmContractStream) Recv() (*enginev1.AudioChunk, error) {
	if s.i >= len(s.chunks) {
		return nil, io.EOF
	}
	c := s.chunks[s.i]
	s.i++
	return c, nil
}

type pcmContractRouter struct{ eng *pcmContractEngine }

func (r pcmContractRouter) EnsureReady(_ context.Context, engine string) (dispatch.SynthClient, error) {
	if engine != "fake" {
		return nil, errors.New("pcmContractRouter: unknown engine " + engine)
	}
	return r.eng, nil
}

func (r pcmContractRouter) Catalog(engine string) (dispatch.RouterCatalog, bool) {
	if engine != "fake" {
		return dispatch.RouterCatalog{}, false
	}
	return dispatch.RouterCatalog{Info: &enginev1.EngineInfo{
		Name: "fake", ProtocolVersion: enginev1.ProtocolVersion,
		ProtocolMinor: enginev1.ProtocolMinor,
		DefaultFormat: enginev1.PCMFormat_PCM_S16LE,
		DefaultVoice:  "stub-en-us", DefaultLanguage: "en-US",
		Caps: &enginev1.Capabilities{
			ReentrantSynthesis: true,
			SupportsCancel:     true,
			SharingMode:        enginev1.SharingMode_SHARING_SHARED,
		},
	}}, true
}

func (pcmContractRouter) RestartOnWedge(string) {}

// pcmContractDir implements server.EngineDirectory for the fake engine.
type pcmContractDir struct{}

func (pcmContractDir) Engines() []string { return []string{"fake"} }
func (pcmContractDir) Catalog(name string) (server.EngineCatalogSnapshot, bool) {
	if name != "fake" {
		return server.EngineCatalogSnapshot{}, false
	}
	return server.EngineCatalogSnapshot{
		Languages: []*enginev1.Language{{Code: "en-US", Name: "English (US)"}},
		Voices:    []*enginev1.Voice{{Name: "stub-en-us", Language: "en-US"}},
	}, true
}
func (pcmContractDir) IsExcluded(string) bool { return false }
func (pcmContractDir) KickSpawn(string) error { return nil }

func newPCMContractFixture(t *testing.T) (*integrationHarness, *pcmContractEngine, *pauseIntegrationSink) {
	t.Helper()
	eng := &pcmContractEngine{}
	sink := newPauseIntegrationSink("rec")
	logger := slog.New(slog.DiscardHandler)
	disp, err := dispatch.New(
		pcmContractRouter{eng: eng},
		map[string]apisink.Plugin{"rec": sink},
		map[string]apisink.Config{"rec": {Name: "rec"}},
		dispatch.Defaults{Engine: "fake", OutputModule: "rec"},
		dispatch.Config{QueueSize: 16, IdleTTL: 2 * time.Second},
		logger,
	)
	if err != nil {
		t.Fatalf("dispatch.New: %v", err)
	}
	sock := uniqueShortSocketPath(t, "pcm")
	defaults := configDefaults("fake")
	defaults.OutputModule = "rec"
	srv, err := server.New(
		t.Context(),
		[]server.Listener{server.NewListener(transport.NewUnix(sock), server.Policy{})},
		disp, types.NewAtomicIDSource(), logger, defaults, 0,
	)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	srv.SetEngineDirectory(pcmContractDir{})
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(t.Context()) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = disp.Shutdown(ctx)
		select {
		case <-serveErr:
		case <-ctx.Done():
		}
	})
	return &integrationHarness{t: t, socketPath: sock}, eng, sink
}

func pcmChunk(pcm []byte, rate, channels uint32, format enginev1.PCMFormat) *enginev1.AudioChunk {
	return &enginev1.AudioChunk{Pcm: pcm, SampleRate: rate, Channels: channels, Format: format}
}

func pcmBinaryReplyID(t *testing.T, frame []byte, code int) string {
	t.Helper()
	prefix := strconv.Itoa(code) + "-"
	for _, line := range strings.Split(string(frame), "\r\n") {
		if strings.HasPrefix(line, prefix) {
			id := strings.TrimPrefix(line, prefix)
			if id != "" {
				return id
			}
		}
	}
	t.Fatalf("binary frame %q has no %d-<id> continuation line", frame, code)
	return ""
}

type pcmWireCase struct {
	name       string
	chunks     []*enginev1.AudioChunk
	firstFails bool // true: first chunk invalid -> no BEGIN, no sink touch
}

var pcmWireCases = []pcmWireCase{
	{"unknown enum", []*enginev1.AudioChunk{
		pcmChunk([]byte{0x11, 0x11, 0x11, 0x11}, 22050, 1, enginev1.PCMFormat(9)),
	}, true},
	{"stereo", []*enginev1.AudioChunk{
		pcmChunk(make([]byte, 8), 22050, 2, enginev1.PCMFormat_PCM_S16LE),
	}, true},
	{"zero channels", []*enginev1.AudioChunk{
		pcmChunk(make([]byte, 4), 22050, 0, enginev1.PCMFormat_PCM_S16LE),
	}, true},
	{"zero rate", []*enginev1.AudioChunk{
		pcmChunk(make([]byte, 4), 0, 1, enginev1.PCMFormat_PCM_S16LE),
	}, true},
	{"misaligned S16LE", []*enginev1.AudioChunk{
		pcmChunk(make([]byte, 3), 22050, 1, enginev1.PCMFormat_PCM_S16LE),
	}, true},
	{"misaligned F32LE", []*enginev1.AudioChunk{
		pcmChunk(make([]byte, 6), 48000, 1, enginev1.PCMFormat_PCM_F32LE),
	}, true},
	{"mid-utterance rate change", []*enginev1.AudioChunk{
		pcmChunk([]byte{0x11, 0x11, 0x11, 0x11}, 22050, 1, enginev1.PCMFormat_PCM_S16LE),
		pcmChunk([]byte{0x22, 0x22, 0x22, 0x22}, 16000, 1, enginev1.PCMFormat_PCM_S16LE),
	}, false},
	{"mid-utterance format change", []*enginev1.AudioChunk{
		pcmChunk([]byte{0x11, 0x11, 0x11, 0x11}, 22050, 1, enginev1.PCMFormat_PCM_S16LE),
		pcmChunk([]byte{0x22, 0x22, 0x22, 0x22}, 22050, 1, enginev1.PCMFormat_PCM_F32LE),
	}, false},
	{"mid-utterance channels change", []*enginev1.AudioChunk{
		pcmChunk([]byte{0x11, 0x11, 0x11, 0x11}, 22050, 1, enginev1.PCMFormat_PCM_S16LE),
		pcmChunk(make([]byte, 8), 22050, 2, enginev1.PCMFormat_PCM_S16LE),
	}, false},
	{"mid-utterance misaligned second chunk", []*enginev1.AudioChunk{
		pcmChunk([]byte{0x11, 0x11, 0x11, 0x11}, 22050, 1, enginev1.PCMFormat_PCM_S16LE),
		pcmChunk(make([]byte, 3), 22050, 1, enginev1.PCMFormat_PCM_S16LE),
	}, false},
}

// TestPCMContractInvalidChunkWireMapping drives every host invalid-PCM class
// through a real SSIP session, dispatcher and engine router: text sessions get
// terminal 703 CANCELED, binary sessions get id-carrying 502 ERR INTERNAL, the
// invalid chunk never reaches the sink, and the session keeps serving.
func TestPCMContractInvalidChunkWireMapping(t *testing.T) {
	valid := pcmChunk([]byte{0x33, 0x33, 0x33, 0x33}, 22050, 1, enginev1.PCMFormat_PCM_S16LE)
	for _, tc := range pcmWireCases {
		for _, wire := range []string{"text", "binary"} {
			t.Run(tc.name+"/"+wire, func(t *testing.T) {
				h, eng, sink := newPCMContractFixture(t)
				eng.setChunks(tc.chunks...)

				var id string
				if wire == "text" {
					c := h.dialClient(t)
					c.send(t, "HELLO")
					if fr := pauseNextFrame(t, c, 2*time.Second); fr.code != 200 {
						t.Fatalf("HELLO = %d body=%v", fr.code, fr.body)
					}
					id = pauseSpeak(t, c, "invalid pcm")
					frames := pauseReadCode(t, c, 703, 4*time.Second)
					gotCodes := frameCodes(frames)
					wantCodes := []int{703}
					if !tc.firstFails {
						wantCodes = []int{701, 703}
					}
					if !eqCodes(gotCodes, wantCodes) {
						t.Fatalf("text frames = %v, want %v", gotCodes, wantCodes)
					}
					fr, _ := pauseHasCode(frames, 703)
					if !pauseFrameMatchesID(fr, id) {
						t.Fatalf("703 body=%v, want id %s", fr.body, id)
					}
					if len(fr.body) == 0 || fr.body[len(fr.body)-1] != "CANCELED" {
						t.Fatalf("703 body=%v, want CANCELED terminator", fr.body)
					}
					if tc.firstFails {
						sn := sink.snapshot()
						if sn.openCalls != 0 || sn.writeCalls != 0 || sn.cancelCalls != 0 {
							t.Fatalf("sink touched on invalid first chunk: opens=%d writes=%d cancels=%d ops=%v",
								sn.openCalls, sn.writeCalls, sn.cancelCalls, sn.ops)
						}
					} else {
						pauseWaitFor(t, "sink cancel after invalid second chunk", 3*time.Second, func() bool {
							return sink.snapshot().cancelCalls >= 1
						})
						sn := sink.snapshot()
						if sn.openCalls != 1 || sn.writes != 1 {
							t.Fatalf("mid-utterance sink opens/writes = %d/%d, want 1/1 (second chunk must not be written; ops=%v)",
								sn.openCalls, sn.writes, sn.ops)
						}
					}

					// The session and worker survive; a valid follow-up speaks.
					eng.setChunks(valid)
					id2 := pauseSpeak(t, c, "recovery")
					rec := pauseReadCode(t, c, 702, 4*time.Second)
					if got := eventsForID(rec, id2); !eqCodes(got, []int{701, 702}) {
						t.Fatalf("recovery events = %v, want [701 702]", got)
					}
					wantWrites := 1
					if !tc.firstFails {
						wantWrites = 2
					}
					if sink.writeCount() < wantWrites {
						t.Fatalf("recovery write count = %d, want >= %d", sink.writeCount(), wantWrites)
					}
					c.send(t, "QUIT")
					_ = pauseReadCode(t, c, 231, 2*time.Second)
				} else {
					b := h.dialBinClient(t)
					b.command(t, "HELLO")
					b.expectCode(t, 2*time.Second, 200)
					b.speak(t, "invalid pcm")
					ack := b.expectCode(t, 4*time.Second, 225)
					id = pcmBinaryReplyID(t, ack, 225)

					var codes []int
					var errFrame []byte
					end := time.Now().Add(4 * time.Second)
					for {
						if time.Now().After(end) {
							t.Fatalf("binary: timeout waiting for 502; codes=%v", codes)
						}
						frame := b.readFrame(t, time.Until(end))
						code := frameTerminatorCode(frame)
						codes = append(codes, code)
						if code == 502 {
							errFrame = frame
							break
						}
					}
					wantCodes := []int{502}
					if !tc.firstFails {
						wantCodes = []int{701, 502}
					}
					if !eqCodes(codes, wantCodes) {
						t.Fatalf("binary codes = %v, want %v", codes, wantCodes)
					}
					if got, want := string(errFrame), "502-"+id+"\r\n502 ERR INTERNAL\r\n"; got != want {
						t.Fatalf("binary error frame = %q, want %q", got, want)
					}
					if tc.firstFails {
						sn := sink.snapshot()
						if sn.openCalls != 0 || sn.writeCalls != 0 || sn.cancelCalls != 0 {
							t.Fatalf("sink touched on invalid first chunk: opens=%d writes=%d cancels=%d ops=%v",
								sn.openCalls, sn.writeCalls, sn.cancelCalls, sn.ops)
						}
					} else {
						pauseWaitFor(t, "sink cancel after invalid second chunk", 3*time.Second, func() bool {
							return sink.snapshot().cancelCalls >= 1
						})
						sn := sink.snapshot()
						if sn.openCalls != 1 || sn.writes != 1 {
							t.Fatalf("mid-utterance sink opens/writes = %d/%d, want 1/1 (second chunk must not be written; ops=%v)",
								sn.openCalls, sn.writes, sn.ops)
						}
					}

					eng.setChunks(valid)
					b.speak(t, "recovery")
					b.expectCode(t, 4*time.Second, 225)
					b.expectCode(t, 4*time.Second, 701)
					b.expectCode(t, 4*time.Second, 702)
					wantWrites := 1
					if !tc.firstFails {
						wantWrites = 2
					}
					if sink.writeCount() < wantWrites {
						t.Fatalf("recovery write count = %d, want >= %d", sink.writeCount(), wantWrites)
					}
					b.command(t, "QUIT")
					b.expectCode(t, 2*time.Second, 231)
				}
			})
		}
	}
}

// ---- daemon-level F32LE/S16LE parity ----

type pcmCaptureSink struct {
	mu     sync.Mutex
	name   string
	opens  []apitypes.PCMFormat
	chunks []apisink.AudioChunk
}

var _ apisink.Plugin = (*pcmCaptureSink)(nil)

func newPcmCaptureSink(name string) *pcmCaptureSink { return &pcmCaptureSink{name: name} }

func (s *pcmCaptureSink) Info() apisink.Info {
	return apisink.Info{Name: s.name, Caps: apisink.Caps{StreamConfigurable: true}}
}
func (s *pcmCaptureSink) SupportsStreamConfigurable() bool { return true }
func (s *pcmCaptureSink) Open(_ context.Context, cfg apisink.Config) error {
	s.mu.Lock()
	s.opens = append(s.opens, cfg.Format)
	s.mu.Unlock()
	return nil
}
func (s *pcmCaptureSink) Write(_ context.Context, chunk apisink.AudioChunk) error {
	s.mu.Lock()
	s.chunks = append(s.chunks, apisink.AudioChunk{
		PCM: append([]byte(nil), chunk.PCM...), Format: chunk.Format,
	})
	s.mu.Unlock()
	return nil
}
func (s *pcmCaptureSink) Drain(context.Context) error  { return nil }
func (s *pcmCaptureSink) Cancel(context.Context) error { return nil }
func (s *pcmCaptureSink) Close() error                 { return nil }

func (s *pcmCaptureSink) snapshot() (opens []apitypes.PCMFormat, chunks []apisink.AudioChunk) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]apitypes.PCMFormat(nil), s.opens...),
		append([]apisink.AudioChunk(nil), s.chunks...)
}

// TestIntegrationF32LE_S16LERenderingParity runs the real stub engine plugin
// through the daemon with identical text and rate, once S16LE and once F32LE.
// The host must accept the aligned mono F32LE stream, pass it to the sink with
// the F32LE format intact, and produce the same frame count/chunk boundaries
// as S16LE (frame-aligned, no silent conversion or truncation).
func TestIntegrationF32LE_S16LERenderingParity(t *testing.T) {
	const text = "pcm parity test"
	type run struct {
		frames     int
		chunks     int
		bytes      int
		opens      []apitypes.PCMFormat
		chunkSizes []int
	}
	runOne := func(format string, want apitypes.SampleFormat) run {
		sink := newPcmCaptureSink("cap-" + format)
		h := startPauseHarness(t, pauseHarnessOptions{
			defaultEngine: "stub",
			specs: []pauseEngineSpec{{name: "stub", load: enginehost.LoadEager, tomlBody: `mode = "silence"
sample_rate = 48000
format = "` + format + `"
duration_per_char = "10ms"
min_duration = "60ms"
`}},
			outputs:       map[string]apisink.Plugin{sink.name: sink},
			defaultOutput: sink.name,
		})
		c := h.dialClient(t)
		c.send(t, "HELLO")
		if fr := pauseNextFrame(t, c, 2*time.Second); fr.code != 200 {
			t.Fatalf("%s HELLO = %d", format, fr.code)
		}
		id := pauseSpeak(t, c, text)
		frames := pauseReadCode(t, c, 702, 5*time.Second)
		if got := eventsForID(frames, id); !eqCodes(got, []int{701, 702}) {
			t.Fatalf("%s events = %v, want [701 702]", format, got)
		}
		c.send(t, "QUIT")
		_ = pauseReadCode(t, c, 231, 2*time.Second)

		opens, chunks := sink.snapshot()
		if len(opens) == 0 {
			t.Fatalf("%s: sink never opened", format)
		}
		for _, f := range opens {
			if f.SampleRate != 48000 || f.Channels != 1 || f.SampleFormat != want {
				t.Fatalf("%s: sink open format = %s, want 48000/mono/%s", format, f, want)
			}
		}
		if len(chunks) == 0 {
			t.Fatalf("%s: sink received no PCM chunks", format)
		}
		bpf := want.BytesPerSample()
		res := run{chunks: len(chunks), opens: opens}
		for i, ch := range chunks {
			if ch.Format.SampleRate != 48000 || ch.Format.Channels != 1 || ch.Format.SampleFormat != want {
				t.Fatalf("%s: chunk[%d] format = %s, want 48000/mono/%s", format, i, ch.Format, want)
			}
			if len(ch.PCM) == 0 || len(ch.PCM)%bpf != 0 {
				t.Fatalf("%s: chunk[%d] len=%d, want non-empty multiple of %d", format, i, len(ch.PCM), bpf)
			}
			res.frames += len(ch.PCM) / bpf
			res.bytes += len(ch.PCM)
			res.chunkSizes = append(res.chunkSizes, len(ch.PCM)/bpf)
		}
		return res
	}

	s16 := runOne("s16le", apitypes.FormatS16LE)
	f32 := runOne("f32le", apitypes.FormatF32LE)
	if s16.frames == 0 || s16.frames != f32.frames {
		t.Fatalf("frame parity: s16le=%d f32le=%d, want equal and > 0", s16.frames, f32.frames)
	}
	if s16.chunks != f32.chunks {
		t.Fatalf("chunk count parity: s16le=%d f32le=%d, want equal", s16.chunks, f32.chunks)
	}
	if f32.bytes != s16.bytes*2 {
		t.Fatalf("byte parity: s16le=%d f32le=%d, want f32le = 2*s16le", s16.bytes, f32.bytes)
	}
	for i := range s16.chunkSizes {
		if s16.chunkSizes[i] != f32.chunkSizes[i] {
			t.Fatalf("chunk frame-size parity at %d: s16le=%d f32le=%d", i, s16.chunkSizes[i], f32.chunkSizes[i])
		}
	}
	for _, f := range s16.opens {
		if f.SampleFormat != apitypes.FormatS16LE {
			t.Fatalf("s16le sink open format = %s", f)
		}
	}
	for _, f := range f32.opens {
		if f.SampleFormat != apitypes.FormatF32LE {
			t.Fatalf("f32le sink open format = %s", f)
		}
	}
}
