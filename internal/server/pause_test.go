package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"voicego/internal/config"
	"voicego/internal/dispatch"
	"voicego/internal/transport"
	"voicego/internal/types"
	enginev1 "voicego/pkg/api/engine/v1"
	apisink "voicego/pkg/api/sink"
)

// ---- controllable pause-capable server test fixture ----

type srvRecvItem struct {
	chunk *enginev1.AudioChunk
}

type srvPauseStream struct {
	out <-chan srvRecvItem
	ctx context.Context
}

func (s *srvPauseStream) Recv() (*enginev1.AudioChunk, error) {
	item, ok := <-s.out
	if !ok {
		if s.ctx != nil && s.ctx.Err() != nil {
			return nil, s.ctx.Err()
		}
		return nil, io.EOF
	}
	return item.chunk, nil
}

// srvPauseEngine streams configured chunks, gating every chunk on gate (when
// non-nil) so a test can stop mid-utterance and pause in-audio.
type srvPauseEngine struct {
	mu          sync.Mutex
	chunks      []*enginev1.AudioChunk
	gate        chan struct{}
	synthCount  int
	cancelCalls int
	synthIDs    []string
	cancelIDs   []string
}

func (e *srvPauseEngine) Synthesize(ctx context.Context, req *enginev1.SynthRequest) (dispatch.SynthStream, error) {
	e.mu.Lock()
	e.synthCount++
	e.synthIDs = append(e.synthIDs, req.GetUtteranceId())
	chunks := e.chunks
	gate := e.gate
	e.mu.Unlock()
	out := make(chan srvRecvItem)
	go func() {
		defer close(out)
		for _, ch := range chunks {
			if gate != nil {
				select {
				case <-gate:
				case <-ctx.Done():
					return
				}
			}
			select {
			case out <- srvRecvItem{chunk: ch}:
			case <-ctx.Done():
				return
			}
		}
	}()
	return &srvPauseStream{out: out, ctx: ctx}, nil
}

func (e *srvPauseEngine) Cancel(_ context.Context, utteranceID string) error {
	e.mu.Lock()
	e.cancelCalls++
	e.cancelIDs = append(e.cancelIDs, utteranceID)
	e.mu.Unlock()
	return nil
}

func (e *srvPauseEngine) synthCounts() (synth, cancel int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.synthCount, e.cancelCalls
}

type srvPauseRouter struct {
	engine *srvPauseEngine
}

func (r *srvPauseRouter) EnsureReady(_ context.Context, engine string) (dispatch.SynthClient, error) {
	if engine != "fake" {
		return nil, errors.New("srvPauseRouter: unknown engine " + engine)
	}
	return r.engine, nil
}

func (r *srvPauseRouter) Catalog(engine string) (dispatch.RouterCatalog, bool) {
	if engine != "fake" {
		return dispatch.RouterCatalog{}, false
	}
	return dispatch.RouterCatalog{Info: &enginev1.EngineInfo{
		Name: "fake", ProtocolVersion: enginev1.ProtocolVersion,
		ProtocolMinor: enginev1.ProtocolMinor,
		DefaultFormat: enginev1.PCMFormat_PCM_S16LE,
		Caps:          &enginev1.Capabilities{},
	}}, true
}

func (r *srvPauseRouter) RestartOnWedge(string) {}

// srvPauseSink implements Plugin + PauseController and records ordered ops.
type srvPauseSink struct {
	mu          sync.Mutex
	ops         []string
	opens       int
	writes      int
	pauseCalls  int
	resumeCalls int
	cancelCalls int
	drainCalls  int
	closeCalls  int
	paused      bool
}

var _ apisink.Plugin = (*srvPauseSink)(nil)
var _ apisink.PauseController = (*srvPauseSink)(nil)

func (s *srvPauseSink) Info() apisink.Info {
	return apisink.Info{Name: "rec", Caps: apisink.Caps{StreamConfigurable: true, Pausable: true}}
}
func (*srvPauseSink) SupportsStreamConfigurable() bool { return true }
func (s *srvPauseSink) Open(context.Context, apisink.Config) error {
	s.mu.Lock()
	s.opens++
	s.paused = false
	s.ops = append(s.ops, "open")
	s.mu.Unlock()
	return nil
}
func (s *srvPauseSink) Write(ctx context.Context, chunk apisink.AudioChunk) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.writes++
	op := "write"
	if len(chunk.PCM) > 0 {
		op = fmt.Sprintf("write:%x", chunk.PCM[0])
	}
	s.ops = append(s.ops, op)
	s.mu.Unlock()
	return nil
}
func (s *srvPauseSink) Drain(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.drainCalls++
	s.paused = false
	s.ops = append(s.ops, "drain")
	s.mu.Unlock()
	return nil
}
func (s *srvPauseSink) Cancel(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.cancelCalls++
	s.paused = false
	s.ops = append(s.ops, "cancel")
	s.mu.Unlock()
	return nil
}
func (s *srvPauseSink) Close() error {
	s.mu.Lock()
	s.closeCalls++
	s.paused = false
	s.ops = append(s.ops, "close")
	s.mu.Unlock()
	return nil
}
func (s *srvPauseSink) Pause(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.pauseCalls++
	s.paused = true
	s.ops = append(s.ops, "pause")
	s.mu.Unlock()
	return nil
}
func (s *srvPauseSink) Resume(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.resumeCalls++
	s.paused = false
	s.ops = append(s.ops, "resume")
	s.mu.Unlock()
	return nil
}

func (s *srvPauseSink) state() (ops []string, writes, pauseCalls, resumeCalls, cancelCalls int, paused bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ops = append([]string(nil), s.ops...)
	return ops, s.writes, s.pauseCalls, s.resumeCalls, s.cancelCalls, s.paused
}

type srvPauseFixture struct {
	t      *testing.T
	srv    *Server
	disp   *dispatch.Dispatcher
	router *srvPauseRouter
	engine *srvPauseEngine
	sink   *srvPauseSink
	ctx    context.Context
	cancel context.CancelFunc

	mu       sync.Mutex
	sessions []*wireSession
}

func newSrvPauseFixture(t *testing.T, chunks ...*enginev1.AudioChunk) *srvPauseFixture {
	t.Helper()
	if len(chunks) == 0 {
		chunks = []*enginev1.AudioChunk{srvPauseChunk(0x11)}
	}
	engine := &srvPauseEngine{chunks: chunks, gate: make(chan struct{}, 16)}
	router := &srvPauseRouter{engine: engine}
	sink := &srvPauseSink{}
	disp, err := dispatch.New(
		router,
		map[string]apisink.Plugin{"rec": sink},
		map[string]apisink.Config{"rec": {Name: "rec"}},
		dispatch.Defaults{Engine: "fake", OutputModule: "rec"},
		dispatch.Config{QueueSize: 16, IdleTTL: time.Second},
		slog.New(slog.DiscardHandler),
	)
	if err != nil {
		t.Fatalf("dispatch.New: %v", err)
	}
	tr := newSilentTransport(t)
	ctx, cancel := context.WithCancel(t.Context())
	srv, err := New(ctx, []Listener{NewListener(tr, Policy{})}, disp, types.NewAtomicIDSource(), slog.New(slog.DiscardHandler), defaultSettings(), 0)
	if err != nil {
		cancel()
		t.Fatalf("server.New: %v", err)
	}
	srv.SetEngineDirectory(newFakeEngineDir())
	f := &srvPauseFixture{
		t: t, srv: srv, disp: disp, router: router, engine: engine, sink: sink,
		ctx: ctx, cancel: cancel,
	}
	t.Cleanup(func() {
		f.mu.Lock()
		sessions := append([]*wireSession(nil), f.sessions...)
		f.mu.Unlock()
		for _, ws := range sessions {
			_ = ws.client.Close()
		}
		cancel()
		ctxShut, cancelShut := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancelShut()
		_ = srv.Shutdown(ctxShut)
		_ = disp.Shutdown(ctxShut)
	})
	return f
}

func srvPauseChunk(b byte) *enginev1.AudioChunk {
	pcm := make([]byte, 4)
	for i := range pcm {
		pcm[i] = b
	}
	return &enginev1.AudioChunk{
		Pcm: pcm, SampleRate: 22050, Channels: 1,
		Format: enginev1.PCMFormat_PCM_S16LE,
	}
}

func (f *srvPauseFixture) newSession() *wireSession {
	f.t.Helper()
	clientConn, serverConn := net.Pipe()
	sessCtx, sessCancel := context.WithCancel(f.ctx)
	sess := newSession(sessCtx, sessCancel, transport.WrapConn(serverConn), f.srv, 0)
	f.srv.mu.Lock()
	f.srv.sessions[sess] = struct{}{}
	f.srv.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		sess.run()
		f.srv.mu.Lock()
		delete(f.srv.sessions, sess)
		f.srv.mu.Unlock()
	}()
	sf := &sessionFixture{t: f.t, client: clientConn}
	ws := &wireSession{
		t: f.t, sess: sess, client: clientConn,
		frames: sf.readFrames(f.t.Context()), done: done,
	}
	f.mu.Lock()
	f.sessions = append(f.sessions, ws)
	f.mu.Unlock()
	return ws
}

func waitForCond(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// startSpeak sends SPEAK and consumes the 230 + 225 frames, returning the id.
func startSpeak(t *testing.T, ws *wireSession, text string) string {
	t.Helper()
	ws.sendSpeak(text)
	if fr := nextFrame(t, ws.frames); fr.code != 230 {
		t.Fatalf("SPEAK first frame=%d body=%v, want 230", fr.code, fr.body)
	}
	q := nextFrame(t, ws.frames)
	if q.code != 225 || len(q.body) == 0 {
		t.Fatalf("SPEAK reply=%d body=%v, want 225 with id", q.code, q.body)
	}
	return q.body[0]
}

// readUntil collects frames until done returns true (failing after timeout).
func readUntil(t *testing.T, frames <-chan ssipFrame, timeout time.Duration, done func([]ssipFrame) bool) []ssipFrame {
	t.Helper()
	timer := time.After(timeout)
	var got []ssipFrame
	for {
		select {
		case fr, ok := <-frames:
			if !ok {
				t.Fatalf("frames closed while reading; got=%v", got)
			}
			got = append(got, fr)
			if done(got) {
				return got
			}
		case <-timer:
			t.Fatalf("timed out waiting for frames; got=%v", got)
		}
	}
}

func hasCode(frames []ssipFrame, code int) (ssipFrame, bool) {
	for _, fr := range frames {
		if fr.code == code {
			return fr, true
		}
	}
	return ssipFrame{}, false
}

func frameMatchesID(fr ssipFrame, id string) bool {
	return len(fr.body) > 0 && fr.body[0] == id
}

// ---- G2.2 session tests ----

func TestSession_PauseResumeScopeGrammar(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	cases := []struct {
		line string
		code int
	}{
		{"PAUSE self", 211},
		{"RESUME self", 212},
		{"PAUSE", 211}, // missing scope defaults to self
		{"RESUME", 212},
		{"PAUSE all", 211},
		{"RESUME all", 212},
		{"PAUSE 9999", 211}, // unknown positive UID: successful no-op
		{"RESUME 9999", 212},
		{"PAUSE 0", 406},
		{"PAUSE -1", 406},
		{"RESUME 0", 406},
		{"RESUME -7", 406},
		{"PAUSE bogus", 514},
		{"RESUME bogus", 514},
	}
	for _, tc := range cases {
		f.sendLine(tc.line)
		fr := nextFrame(t, frames)
		if fr.code != tc.code {
			t.Fatalf("%q -> code=%d body=%v, want %d", tc.line, fr.code, fr.body, tc.code)
		}
	}
	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

func TestSession_PauseResumeLegacyInvalidScopeCode(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.srv.SetReplyCodeProfile(config.ReplyCodeProfileLegacy)
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	for _, tc := range []struct {
		line string
		code int
	}{
		{"PAUSE whatever", 410},
		{"RESUME whatever", 410},
		{"PAUSE 0", 406},
		{"RESUME self", 212},
	} {
		f.sendLine(tc.line)
		if fr := nextFrame(t, frames); fr.code != tc.code {
			t.Fatalf("legacy %q -> code=%d body=%v, want %d", tc.line, fr.code, fr.body, tc.code)
		}
	}
	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// OnPause/OnResume honour each message's admission-time mask snapshot and are
// dropped for messages that already went terminal.
func TestSession_OnPauseOnResumeMaskGatingAndLateDrop(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sess.markActiveWithMask(101, types.NotifyPause)
	f.sess.markActiveWithMask(102, types.NotifyAll)
	f.sess.markActiveWithMask(103, types.NotifyResume)
	f.sess.markActiveWithMask(104, types.NotifyBegin|types.NotifyEnd)

	for _, id := range []types.MessageID{101, 102, 103, 104} {
		f.sess.OnPause(id)
	}
	for _, id := range []types.MessageID{101, 102, 103, 104} {
		f.sess.OnResume(id)
	}
	// Strict FIFO writer: the HELLO reply is the barrier after all events.
	f.sendLine("HELLO")
	want := []struct {
		code int
		id   string
	}{
		{704, "101"},
		{704, "102"},
		{705, "102"},
		{705, "103"},
		{200, ""},
	}
	for _, w := range want {
		fr := nextFrame(t, frames)
		if fr.code != w.code {
			t.Fatalf("frame code=%d body=%v, want %d", fr.code, fr.body, w.code)
		}
		if w.id != "" && !frameMatchesID(fr, w.id) {
			t.Fatalf("frame %d body=%v, want msg id %s", fr.code, fr.body, w.id)
		}
	}

	// Terminal clears the active entry: late pause/resume callbacks are dropped.
	// Use masks without END/CANCEL so clearing itself emits no event.
	f.sess.markActiveWithMask(105, types.NotifyPause)
	f.sess.markActiveWithMask(106, types.NotifyResume)
	f.sess.OnEnd(105)
	f.sess.OnCancel(106)
	f.sess.OnPause(105)
	f.sess.OnResume(105)
	f.sess.OnPause(106)
	f.sess.OnResume(106)
	f.sendLine("HELLO")
	if fr := nextFrame(t, frames); fr.code != 200 {
		t.Fatalf("frame after late callbacks = %d body=%v, want 200 (no late 704/705)", fr.code, fr.body)
	}
	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// Real in-audio PAUSE/RESUME produces 704/705 between BEGIN and END with the
// mandated wire ordering and no extra terminal.
func TestServer_InAudioPauseResumeOrdering(t *testing.T) {
	f := newSrvPauseFixture(t, srvPauseChunk(0x11), srvPauseChunk(0x22))
	c := f.newSession()
	c.subscribeAll()

	f.engine.gate <- struct{}{} // let chunk 1 flow; worker then waits for chunk 2
	id := startSpeak(t, c, "hello")
	b := nextFrame(t, c.frames)
	if b.code != 701 || !frameMatchesID(b, id) {
		t.Fatalf("frame after 225 = %d body=%v, want 701 id %s", b.code, b.body, id)
	}
	waitForCond(t, "first sink write", 2*time.Second, func() bool {
		_, writes, _, _, _, _ := f.sink.state()
		return writes == 1
	})

	c.sendLine("PAUSE self")
	if fr := nextFrame(t, c.frames); fr.code != 211 {
		t.Fatalf("PAUSE reply = %d body=%v, want 211", fr.code, fr.body)
	}
	// Release chunk 2 while paused: it is stashed, then the in-audio pause
	// episode runs (sink Pause + 704).
	f.engine.gate <- struct{}{}
	p := nextFrame(t, c.frames)
	if p.code != 704 || !frameMatchesID(p, id) {
		t.Fatalf("frame after pause+chunk = %d body=%v, want 704 id %s", p.code, p.body, id)
	}
	_, writes, pc, _, _, paused := f.sink.state()
	if writes != 1 || pc != 1 || !paused {
		t.Fatalf("sink after 704: writes=%d pauseCalls=%d paused=%t, want 1/1/true", writes, pc, paused)
	}

	c.sendLine("RESUME self")
	// 212 vs the resumed 705/702 order is unspecified (ADR-0008 §2.2), so
	// collect until both the reply and the terminal END have arrived.
	rest := readUntil(t, c.frames, 2*time.Second, func(got []ssipFrame) bool {
		_, has212 := hasCode(got, 212)
		_, has702 := hasCode(got, 702)
		return has212 && has702
	})
	if fr, ok := hasCode(rest, 212); !ok || len(rest) < 2 {
		t.Fatalf("RESUME frames = %v, want 212 plus 705 + 702", rest)
	} else {
		_ = fr
	}
	if fr, ok := hasCode(rest, 705); !ok || !frameMatchesID(fr, id) {
		t.Fatalf("RESUME frames = %v, want 705 id %s", rest, id)
	}
	if _, ok := hasCode(rest, 703); ok {
		t.Fatalf("unexpected 703 in RESUME frames: %v", rest)
	}
	// 705 must precede 702 in the collected suffix.
	idx705, idx702 := -1, -1
	for i, fr := range rest {
		if fr.code == 705 {
			idx705 = i
		}
		if fr.code == 702 {
			idx702 = i
		}
	}
	if idx705 < 0 || idx702 < 0 || idx705 > idx702 {
		t.Fatalf("705/702 order wrong (705=%d 702=%d): %v", idx705, idx702, rest)
	}

	ops, writes, pc, rc, cancelCalls, paused := f.sink.state()
	if writes != 2 || pc != 1 || rc != 1 || cancelCalls != 0 || paused {
		t.Fatalf("sink final: writes=%d pc=%d rc=%d cancel=%d paused=%t, want 2/1/1/0/false",
			writes, pc, rc, cancelCalls, paused)
	}
	idxP, idxR := -1, -1
	for i, op := range ops {
		if op == "pause" && idxP < 0 {
			idxP = i
		}
		if op == "resume" && idxR < 0 {
			idxR = i
		}
	}
	if idxP < 0 || idxR < idxP {
		t.Fatalf("sink ops pause/resume order wrong (pause=%d resume=%d): %v", idxP, idxR, ops)
	}
	c.quit()
}

// Real pause/resume events obey the admission-time notification snapshot:
// pause-only sees 704 but not 705 (or 702), resume-only sees 705 but not 704.
func TestServer_PauseResumeNotificationSnapshotGating(t *testing.T) {
	t.Run("pause only", func(t *testing.T) {
		f := newSrvPauseFixture(t, srvPauseChunk(0x11), srvPauseChunk(0x22))
		c := f.newSession()
		c.sendLine("SET self NOTIFICATION pause on")
		if fr := nextFrame(t, c.frames); fr.code != 220 {
			t.Fatalf("SET NOTIFICATION reply=%d want 220", fr.code)
		}
		f.engine.gate <- struct{}{}
		id := startSpeak(t, c, "pause only")
		waitForCond(t, "write1", 2*time.Second, func() bool {
			_, w, _, _, _, _ := f.sink.state()
			return w == 1
		})
		c.sendLine("PAUSE self")
		if fr := nextFrame(t, c.frames); fr.code != 211 {
			t.Fatalf("PAUSE reply=%d want 211", fr.code)
		}
		f.engine.gate <- struct{}{}
		p := nextFrame(t, c.frames)
		if p.code != 704 || !frameMatchesID(p, id) {
			t.Fatalf("frame=%d body=%v, want 704 id %s", p.code, p.body, id)
		}
		c.sendLine("RESUME self")
		waitForCond(t, "resume call", 2*time.Second, func() bool {
			_, _, _, rc, _, _ := f.sink.state()
			return rc == 1
		})
		// 212 is the only permitted reply; END/RESUMED are filtered by mask.
		if fr := nextFrame(t, c.frames); fr.code != 212 {
			t.Fatalf("next frame after RESUME=%d body=%v, want 212 (no 705/702)", fr.code, fr.body)
		}
		c.sendLine("HELLO")
		if fr := nextFrame(t, c.frames); fr.code != 200 {
			t.Fatalf("frame after HELLO=%d body=%v, want 200 (no 705/702)", fr.code, fr.body)
		}
		c.quit()
	})

	t.Run("resume only", func(t *testing.T) {
		f := newSrvPauseFixture(t, srvPauseChunk(0x11), srvPauseChunk(0x22))
		c := f.newSession()
		c.sendLine("SET self NOTIFICATION resume on")
		if fr := nextFrame(t, c.frames); fr.code != 220 {
			t.Fatalf("SET NOTIFICATION reply=%d want 220", fr.code)
		}
		f.engine.gate <- struct{}{}
		id := startSpeak(t, c, "resume only")
		waitForCond(t, "write1", 2*time.Second, func() bool {
			_, w, _, _, _, _ := f.sink.state()
			return w == 1
		})
		c.sendLine("PAUSE self")
		if fr := nextFrame(t, c.frames); fr.code != 211 {
			t.Fatalf("PAUSE reply=%d want 211", fr.code)
		}
		f.engine.gate <- struct{}{}
		waitForCond(t, "sink pause call", 2*time.Second, func() bool {
			_, _, pc, _, _, _ := f.sink.state()
			return pc == 1
		})
		c.sendLine("RESUME self")
		got := readUntil(t, c.frames, 2*time.Second, func(got []ssipFrame) bool {
			_, has212 := hasCode(got, 212)
			_, has705 := hasCode(got, 705)
			return has212 && has705
		})
		if fr, ok := hasCode(got, 705); !ok || !frameMatchesID(fr, id) {
			t.Fatalf("frames=%v, want 705 id %s", got, id)
		}
		if _, ok := hasCode(got, 704); ok {
			t.Fatalf("unexpected 704 with pause bit off: %v", got)
		}
		c.sendLine("HELLO")
		if fr := nextFrame(t, c.frames); fr.code != 200 {
			t.Fatalf("frame after HELLO=%d body=%v, want 200 (no 702/704)", fr.code, fr.body)
		}
		c.quit()
	})
}

// STOP while paused: 704 then 703 (no 705), STOP reply 210, sink Cancel clears
// paused state, and the pause gate is cleared so the next SPEAK runs without
// RESUME.
func TestServer_StopWhilePausedOrderingAndClearing(t *testing.T) {
	f := newSrvPauseFixture(t, srvPauseChunk(0x11), srvPauseChunk(0x22))
	c := f.newSession()
	c.subscribeAll()
	f.engine.gate <- struct{}{}
	id := startSpeak(t, c, "stop me")
	if b := nextFrame(t, c.frames); b.code != 701 || !frameMatchesID(b, id) {
		t.Fatalf("frame after 225=%d body=%v, want 701 id %s", b.code, b.body, id)
	}
	waitForCond(t, "write1", 2*time.Second, func() bool {
		_, w, _, _, _, _ := f.sink.state()
		return w == 1
	})
	c.sendLine("PAUSE self")
	if fr := nextFrame(t, c.frames); fr.code != 211 {
		t.Fatalf("PAUSE reply=%d want 211", fr.code)
	}
	f.engine.gate <- struct{}{}
	if p := nextFrame(t, c.frames); p.code != 704 || !frameMatchesID(p, id) {
		t.Fatalf("frame=%d body=%v, want 704 id %s", p.code, p.body, id)
	}

	c.sendLine("STOP self")
	got := readUntil(t, c.frames, 2*time.Second, func(got []ssipFrame) bool {
		_, a := hasCode(got, 210)
		_, b := hasCode(got, 703)
		return a && b
	})
	for _, fr := range got {
		if fr.code == 703 && !frameMatchesID(fr, id) {
			t.Fatalf("703 id mismatch: %v, want %s", fr.body, id)
		}
		if fr.code == 705 || fr.code == 702 {
			t.Fatalf("unexpected terminal/event after STOP while paused: %v", got)
		}
	}
	waitForCond(t, "sink cancel", 2*time.Second, func() bool {
		_, _, _, _, cc, paused := f.sink.state()
		return cc >= 1 && !paused
	})
	ops, _, _, _, _, _ := f.sink.state()
	idxP, idxC := -1, -1
	for i, op := range ops {
		if op == "pause" && idxP < 0 {
			idxP = i
		}
		if op == "cancel" && idxP >= 0 && idxC < 0 {
			idxC = i
		}
	}
	if idxP < 0 || idxC <= idxP {
		t.Fatalf("sink ops pause/cancel order wrong (pause=%d cancel=%d): %v", idxP, idxC, ops)
	}

	// Pause state cleared by STOP: a fresh SPEAK runs without RESUME.
	close(f.engine.gate)
	id2 := startSpeak(t, c, "after stop")
	if b := nextFrame(t, c.frames); b.code != 701 || !frameMatchesID(b, id2) {
		t.Fatalf("next SPEAK frame=%d body=%v, want 701 id %s", b.code, b.body, id2)
	}
	if e := nextFrame(t, c.frames); e.code != 702 || !frameMatchesID(e, id2) {
		t.Fatalf("next SPEAK end=%d body=%v, want 702 id %s", e.code, e.body, id2)
	}
	c.quit()
}

// CANCEL while paused: 704 then 703 (no 705), 213 reply, pause state removed so
// the next SPEAK runs unpaused without RESUME.
func TestServer_CancelWhilePausedOrderingAndClearing(t *testing.T) {
	f := newSrvPauseFixture(t, srvPauseChunk(0x11), srvPauseChunk(0x22))
	c := f.newSession()
	c.subscribeAll()
	f.engine.gate <- struct{}{}
	id := startSpeak(t, c, "cancel me")
	if b := nextFrame(t, c.frames); b.code != 701 || !frameMatchesID(b, id) {
		t.Fatalf("frame after 225=%d body=%v, want 701 id %s", b.code, b.body, id)
	}
	waitForCond(t, "write1", 2*time.Second, func() bool {
		_, w, _, _, _, _ := f.sink.state()
		return w == 1
	})
	c.sendLine("PAUSE self")
	if fr := nextFrame(t, c.frames); fr.code != 211 {
		t.Fatalf("PAUSE reply=%d want 211", fr.code)
	}
	f.engine.gate <- struct{}{}
	if p := nextFrame(t, c.frames); p.code != 704 || !frameMatchesID(p, id) {
		t.Fatalf("frame=%d body=%v, want 704 id %s", p.code, p.body, id)
	}

	c.sendLine("CANCEL self")
	got := readUntil(t, c.frames, 2*time.Second, func(got []ssipFrame) bool {
		_, a := hasCode(got, 213)
		_, b := hasCode(got, 703)
		return a && b
	})
	for _, fr := range got {
		if fr.code == 703 && !frameMatchesID(fr, id) {
			t.Fatalf("703 id mismatch: %v, want %s", fr.body, id)
		}
		if fr.code == 705 || fr.code == 702 {
			t.Fatalf("unexpected 705/702 after CANCEL while paused: %v", got)
		}
	}
	waitForCond(t, "sink cancel", 2*time.Second, func() bool {
		_, _, _, _, cc, paused := f.sink.state()
		return cc >= 1 && !paused
	})

	close(f.engine.gate)
	id2 := startSpeak(t, c, "after cancel")
	if b := nextFrame(t, c.frames); b.code != 701 || !frameMatchesID(b, id2) {
		t.Fatalf("next SPEAK frame=%d body=%v, want 701 id %s", b.code, b.body, id2)
	}
	if e := nextFrame(t, c.frames); e.code != 702 || !frameMatchesID(e, id2) {
		t.Fatalf("next SPEAK end=%d body=%v, want 702 id %s", e.code, e.body, id2)
	}
	c.quit()
}

// PAUSE/RESUME all applies to every live session (including the caller),
// new sessions start unpaused, and RESUME all lets blocked requests complete.
func TestServer_PauseResumeAllScope(t *testing.T) {
	f := newSrvPauseFixture(t, srvPauseChunk(0x11))
	c1 := f.newSession()
	c2 := f.newSession()
	c1.subscribeAll()
	c2.subscribeAll()

	// Gate every engine stream even for retries; release with tokens.
	id1 := startSpeak(t, c1, "one")
	id2 := startSpeak(t, c2, "two")
	// The per-engine gate serialises streams, so only c1 reaches Synthesize
	// while c2 waits at the gate; wait for c1's stream to arm its chunk gate.
	waitForCond(t, "first synth call", 2*time.Second, func() bool {
		s, _ := f.engine.synthCounts()
		return s >= 1
	})

	c1.sendLine("PAUSE all")
	if fr := nextFrame(t, c1.frames); fr.code != 211 {
		t.Fatalf("PAUSE all reply=%d want 211", fr.code)
	}
	f.engine.gate <- struct{}{}
	f.engine.gate <- struct{}{}
	time.Sleep(80 * time.Millisecond)

	// Both pre-BEGIN messages are parked silently (no 701/704/705).
	select {
	case fr := <-c1.frames:
		t.Fatalf("c1 unexpected frame while globally paused: %d %v", fr.code, fr.body)
	case fr := <-c2.frames:
		t.Fatalf("c2 unexpected frame while globally paused: %d %v", fr.code, fr.body)
	default:
	}

	// A session created after PAUSE all starts unpaused and completes.
	c3 := f.newSession()
	c3.subscribeAll()
	f.engine.gate <- struct{}{}
	id3 := startSpeak(t, c3, "three")
	if b := nextFrame(t, c3.frames); b.code != 701 || !frameMatchesID(b, id3) {
		t.Fatalf("c3 frame=%d body=%v, want 701 id %s", b.code, b.body, id3)
	}
	if e := nextFrame(t, c3.frames); e.code != 702 || !frameMatchesID(e, id3) {
		t.Fatalf("c3 end=%d body=%v, want 702 id %s", e.code, e.body, id3)
	}

	// RESUME all releases c1 and c2; each retry needs an engine chunk token.
	// Reply-vs-event order for 212 against the caller's resumed 701/702 is
	// unspecified (ADR-0008 §2.2; WIRE_DIVERGENCES "Events"): the reply
	// acknowledges the gate without waiting for worker progress, so the
	// worker can enqueue BEGIN/END before the session enqueues 212.
	c1.sendLine("RESUME all")
	f.engine.gate <- struct{}{}
	f.engine.gate <- struct{}{}
	gotC1 := readUntil(t, c1.frames, 2*time.Second, func(got []ssipFrame) bool {
		n212, n701, n702 := 0, 0, 0
		for _, fr := range got {
			switch {
			case fr.code == 212:
				n212++
			case fr.code == 701 && frameMatchesID(fr, id1):
				n701++
			case fr.code == 702 && frameMatchesID(fr, id1):
				n702++
			}
		}
		return n212 >= 1 && n702 >= 1
	})
	idx701, idx702, n212, n701, n702 := -1, -1, 0, 0, 0
	for i, fr := range gotC1 {
		switch {
		case fr.code == 212:
			n212++
		case fr.code == 701 && frameMatchesID(fr, id1):
			n701++
			idx701 = i
		case fr.code == 702 && frameMatchesID(fr, id1):
			n702++
			idx702 = i
		default:
			t.Fatalf("c1 unexpected frame while resuming: %d %v", fr.code, fr.body)
		}
	}
	if n212 != 1 || n701 != 1 || n702 != 1 || idx701 > idx702 {
		t.Fatalf("c1 resumed frames=%v, want one 212 and 701 before 702 for id %s", gotC1, id1)
	}
	if b := nextFrame(t, c2.frames); b.code != 701 || !frameMatchesID(b, id2) {
		t.Fatalf("c2 resumed frame=%d body=%v, want 701 id %s", b.code, b.body, id2)
	}
	if e := nextFrame(t, c2.frames); e.code != 702 || !frameMatchesID(e, id2) {
		t.Fatalf("c2 resumed end=%d body=%v, want 702 id %s", e.code, e.body, id2)
	}
	c1.quit()
	c2.quit()
	c3.quit()
}

// PAUSE/RESUME with an explicit client UID targets only that session; other
// sessions and unknown positive UIDs are unaffected.
func TestServer_PauseResumeUIDScope(t *testing.T) {
	f := newSrvPauseFixture(t, srvPauseChunk(0x11))
	c1 := f.newSession()
	c2 := f.newSession()
	c1.subscribeAll()
	c2.subscribeAll()

	c2.sendLine("HISTORY GET CLIENT_ID")
	fr := nextFrame(t, c2.frames)
	if fr.code != 245 || len(fr.body) < 1 {
		t.Fatalf("HISTORY GET CLIENT_ID reply=%d body=%v", fr.code, fr.body)
	}
	c2uid := fr.body[0]
	if c2uid != strconv.FormatUint(uint64(c2.sess.id), 10) {
		t.Fatalf("client id frame=%q, want %d", c2uid, c2.sess.id)
	}

	c1.sendLine("PAUSE " + c2uid)
	if fr := nextFrame(t, c1.frames); fr.code != 211 {
		t.Fatalf("PAUSE uid reply=%d want 211", fr.code)
	}
	// c2's SPEAK is admitted (225) but its worker is paused: no Synthesize.
	id2 := startSpeak(t, c2, "paused via uid")
	time.Sleep(60 * time.Millisecond)
	if s, _ := f.engine.synthCounts(); s != 0 {
		t.Fatalf("engine synth calls while c2 paused = %d, want 0", s)
	}

	// c1 is not paused: its SPEAK completes normally.
	f.engine.gate <- struct{}{}
	id1 := startSpeak(t, c1, "c1 unaffected")
	if b := nextFrame(t, c1.frames); b.code != 701 || !frameMatchesID(b, id1) {
		t.Fatalf("c1 frame=%d body=%v, want 701 id %s", b.code, b.body, id1)
	}
	if e := nextFrame(t, c1.frames); e.code != 702 || !frameMatchesID(e, id1) {
		t.Fatalf("c1 end=%d body=%v, want 702 id %s", e.code, e.body, id1)
	}

	// Unknown positive UID: successful no-op, c1 remains unpaused.
	c1.sendLine("PAUSE 999999")
	if fr := nextFrame(t, c1.frames); fr.code != 211 {
		t.Fatalf("PAUSE unknown uid reply=%d want 211", fr.code)
	}
	f.engine.gate <- struct{}{}
	id1b := startSpeak(t, c1, "still unpaused")
	if b := nextFrame(t, c1.frames); b.code != 701 || !frameMatchesID(b, id1b) {
		t.Fatalf("c1b frame=%d body=%v, want 701 id %s", b.code, b.body, id1b)
	}
	if e := nextFrame(t, c1.frames); e.code != 702 || !frameMatchesID(e, id1b) {
		t.Fatalf("c1b end=%d body=%v, want 702 id %s", e.code, e.body, id1b)
	}

	// RESUME targeting scopes only c2; c1 is not required to resume c2 itself.
	c1.sendLine("RESUME " + c2uid)
	if fr := nextFrame(t, c1.frames); fr.code != 212 {
		t.Fatalf("RESUME uid reply=%d want 212", fr.code)
	}
	// One token for c2's retry.
	f.engine.gate <- struct{}{}
	if b := nextFrame(t, c2.frames); b.code != 701 || !frameMatchesID(b, id2) {
		t.Fatalf("c2 frame=%d body=%v, want 701 id %s", b.code, b.body, id2)
	}
	if e := nextFrame(t, c2.frames); e.code != 702 || !frameMatchesID(e, id2) {
		t.Fatalf("c2 end=%d body=%v, want 702 id %s", e.code, e.body, id2)
	}
	c1.quit()
	c2.quit()
}

// STOP all and CANCEL all clear pause state: STOP all lets a queued message
// run, CANCEL all cancels a queued message and a subsequent SPEAK runs without
// RESUME.
func TestServer_StopCancelAllClearPause(t *testing.T) {
	t.Run("stop all", func(t *testing.T) {
		f := newSrvPauseFixture(t, srvPauseChunk(0x11))
		c1 := f.newSession()
		c2 := f.newSession()
		c1.subscribeAll()
		c2.subscribeAll()
		c1.sendLine("PAUSE all")
		if fr := nextFrame(t, c1.frames); fr.code != 211 {
			t.Fatalf("PAUSE all reply=%d want 211", fr.code)
		}
		// c2's SPEAK is admitted while paused and remains queued (no synth).
		id := startSpeak(t, c2, "queued while paused")
		time.Sleep(50 * time.Millisecond)
		if s, _ := f.engine.synthCounts(); s != 0 {
			t.Fatalf("synth calls while paused = %d, want 0", s)
		}
		c1.sendLine("STOP all")
		expectCode(t, c1.frames, time.Second, 210)
		// STOP all cleared the global pause gate; queued message runs without
		// RESUME once an engine chunk token is available.
		f.engine.gate <- struct{}{}
		if b := nextFrame(t, c2.frames); b.code != 701 || !frameMatchesID(b, id) {
			t.Fatalf("queued after STOP all frame=%d body=%v, want 701 id %s", b.code, b.body, id)
		}
		if e := nextFrame(t, c2.frames); e.code != 702 || !frameMatchesID(e, id) {
			t.Fatalf("queued after STOP all end=%d body=%v, want 702 id %s", e.code, e.body, id)
		}
		c1.quit()
		c2.quit()
	})

	t.Run("cancel all", func(t *testing.T) {
		f := newSrvPauseFixture(t, srvPauseChunk(0x11))
		c1 := f.newSession()
		c2 := f.newSession()
		c1.subscribeAll()
		c2.subscribeAll()
		c1.sendLine("PAUSE all")
		if fr := nextFrame(t, c1.frames); fr.code != 211 {
			t.Fatalf("PAUSE all reply=%d want 211", fr.code)
		}
		id := startSpeak(t, c2, "cancel queued")
		time.Sleep(50 * time.Millisecond)
		c1.sendLine("CANCEL all")
		expectCode(t, c1.frames, time.Second, 213)
		got := readUntil(t, c2.frames, 2*time.Second, func(got []ssipFrame) bool {
			_, ok := hasCode(got, 703)
			return ok
		})
		if fr, ok := hasCode(got, 703); !ok || !frameMatchesID(fr, id) {
			t.Fatalf("c2 frames after CANCEL all=%v, want 703 id %s", got, id)
		}
		// Pause entry removed by CancelAll: a new SPEAK runs without RESUME.
		f.engine.gate <- struct{}{}
		id2 := startSpeak(t, c2, "after cancel all")
		if b := nextFrame(t, c2.frames); b.code != 701 || !frameMatchesID(b, id2) {
			t.Fatalf("post-cancel-all frame=%d body=%v, want 701 id %s", b.code, b.body, id2)
		}
		if e := nextFrame(t, c2.frames); e.code != 702 || !frameMatchesID(e, id2) {
			t.Fatalf("post-cancel-all end=%d body=%v, want 702 id %s", e.code, e.body, id2)
		}
		c1.quit()
		c2.quit()
	})
}

// Invalid PCM from the engine maps to the existing terminal error mapping:
// text sessions receive 703 CANCELED; binary sessions receive id-carrying
// 502 ERR INTERNAL.
func TestServer_InvalidPCMErrorMapping(t *testing.T) {
	wrapped := fmt.Errorf("dispatch: invalid PCM chunk: %w", dispatch.ErrInvalidPCM)
	t.Run("text", func(t *testing.T) {
		f := newSessionFixture(t, defaultSettings())
		done := f.startSessionLoop()
		frames := f.readFrames(t.Context())
		f.sendLine("HELLO")
		expectCode(t, frames, 2*time.Second, 200)
		f.sess.markActive(4242)
		f.sess.OnError(4242, wrapped)
		fr := expectCode(t, frames, 2*time.Second, 703)
		if !frameMatchesID(fr, "4242") {
			t.Fatalf("text 703 body=%v, want id 4242", fr.body)
		}
		if last := fr.body[len(fr.body)-1]; last != "CANCELED" {
			t.Fatalf("text 703 last body=%q, want CANCELED", last)
		}
		f.sendLine("QUIT")
		expectCode(t, frames, time.Second, 231)
		waitClosed(t, done, time.Second)
	})
	t.Run("binary", func(t *testing.T) {
		f := newSessionFixture(t, defaultSettings())
		done := f.startSessionLoop()
		if _, err := f.client.Write([]byte{0xAA, 'V', 'G', 0x01}); err != nil {
			t.Fatal(err)
		}
		writeFrame(t, f.client, "HELLO")
		if got := readFrame(t, f.client); !strings.HasPrefix(got, "200") {
			t.Fatalf("HELLO reply=%q", got)
		}
		f.sess.markActive(4242)
		f.sess.OnError(4242, wrapped)
		if got := readFrame(t, f.client); got != "502-4242\r\n502 ERR INTERNAL\r\n" {
			t.Fatalf("binary invalid-PCM frame=%q, want id-carrying 502", got)
		}
		writeFrame(t, f.client, "QUIT")
		readFrame(t, f.client)
		waitClosed(t, done, time.Second)
	})
}
