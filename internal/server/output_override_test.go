package server

import (
	"context"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"voicego/internal/dispatch"
	"voicego/internal/transport"
	"voicego/internal/types"
	apisink "voicego/pkg/api/sink"
)

type namedTestPlugin struct {
	name    string
	mu      sync.Mutex
	opens   int
	writes  int
	streamC bool
}

func (p *namedTestPlugin) Info() apisink.Info {
	return apisink.Info{Name: p.name, Caps: apisink.Caps{StreamConfigurable: p.streamC}}
}
func (p *namedTestPlugin) SupportsStreamConfigurable() bool { return p.streamC }
func (p *namedTestPlugin) Open(context.Context, apisink.Config) error {
	p.mu.Lock()
	p.opens++
	p.mu.Unlock()
	return nil
}
func (p *namedTestPlugin) Write(ctx context.Context, _ apisink.AudioChunk) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.mu.Lock()
	p.writes++
	p.mu.Unlock()
	return nil
}
func (p *namedTestPlugin) Drain(context.Context) error  { return nil }
func (p *namedTestPlugin) Cancel(context.Context) error { return nil }
func (p *namedTestPlugin) Close() error                 { return nil }

func (p *namedTestPlugin) counts() (opens, writes int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.opens, p.writes
}

func TestDefaultsToWireLeavesOutputModuleEmpty(t *testing.T) {
	wire := defaultsToWire(defaultSettings())
	if wire.OutputModule != "" {
		t.Fatalf("defaultsToWire OutputModule = %q, want empty (dispatcher resolves per request)", wire.OutputModule)
	}
}

func TestSession_SpeakUsesEngineSinkOverrideAndSetOutputModuleIsEngineOnly(t *testing.T) {
	router := newFakeRouter()
	nullSink := &namedTestPlugin{name: "null", streamC: true}
	alsaSink := &namedTestPlugin{name: "alsa", streamC: true}
	d, err := dispatch.New(
		router,
		map[string]apisink.Plugin{"null": nullSink, "alsa": alsaSink},
		map[string]apisink.Config{"null": {Name: "null"}, "alsa": {Name: "alsa"}},
		dispatch.Defaults{
			Engine:              "fake",
			OutputModule:        "null",
			EngineOutputModules: map[string]string{"fake": "alsa"},
		},
		dispatch.Config{QueueSize: 16, IdleTTL: time.Second},
		slog.New(slog.DiscardHandler),
	)
	if err != nil {
		t.Fatalf("dispatch.New: %v", err)
	}
	registerTestClient(d, router.client)

	tr := newSilentTransport(t)
	ctx, cancel := context.WithCancel(t.Context())
	srv, err := New(ctx, []Listener{NewListener(tr, Policy{})}, d, types.NewAtomicIDSource(),
		slog.New(slog.DiscardHandler), defaultSettings(), 0)
	if err != nil {
		cancel()
		t.Fatalf("server.New: %v", err)
	}
	dir := newFakeEngineDir()
	srv.SetEngineDirectory(dir)

	clientConn, serverConn := net.Pipe()
	sessCtx, sessCancel := context.WithCancel(ctx)
	sess := newSession(sessCtx, sessCancel, transport.WrapConn(serverConn), srv, 0)
	f := &sessionFixture{
		t:          t,
		srv:        srv,
		dispatcher: d,
		router:     router,
		dir:        dir,
		sess:       sess,
		client:     clientConn,
		cancel:     cancel,
	}
	t.Cleanup(func() {
		cancel()
		_ = clientConn.Close()
		ctxShut, cancelShut := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancelShut()
		_ = srv.Shutdown(ctxShut)
		_ = d.Shutdown(ctxShut)
	})

	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	// SET OUTPUT_MODULE selects the (only) engine; it must not select a sink.
	f.sendLine("SET self OUTPUT_MODULE fake")
	expectCode(t, frames, time.Second, 216)
	f.sendLine("GET OUTPUT_MODULE")
	fr := expectCode(t, frames, time.Second, 251)
	if len(fr.body) < 1 || fr.body[0] != "fake" {
		t.Fatalf("GET OUTPUT_MODULE body=%v, want [fake]", fr.body)
	}

	f.sendSpeak("hello")
	expectCode(t, frames, time.Second, 230)
	expectCode(t, frames, time.Second, 225)
	_ = f.waitSynthSeen(t, 1, 2*time.Second)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, w := alsaSink.counts(); w > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	alsaOpens, alsaWrites := alsaSink.counts()
	nullOpens, nullWrites := nullSink.counts()
	if alsaOpens == 0 || alsaWrites == 0 {
		t.Fatalf("effective engine override sink alsa: opens=%d writes=%d, want >0 each", alsaOpens, alsaWrites)
	}
	if nullOpens != 0 || nullWrites != 0 {
		t.Fatalf("defaults sink null was used despite engine override: opens=%d writes=%d", nullOpens, nullWrites)
	}

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}
