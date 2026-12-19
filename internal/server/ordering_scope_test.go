package server

import (
	"context"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"voicego/internal/dispatch"
	"voicego/internal/transport"
	"voicego/internal/types"
)

// sharedWireFixture hosts several sessions on one Server/Dispatcher so tests
// can exercise STOP/CANCEL scopes across clients.
type sharedWireFixture struct {
	t      *testing.T
	srv    *Server
	disp   *dispatch.Dispatcher
	router *fakeRouter
	dir    *fakeEngineDir
	ctx    context.Context
	cancel context.CancelFunc

	mu       sync.Mutex
	sessions []*wireSession
}

type wireSession struct {
	t      *testing.T
	sess   *session
	client net.Conn
	frames <-chan ssipFrame
	done   chan struct{}
}

func newSharedWireFixture(t *testing.T) *sharedWireFixture {
	t.Helper()
	router, disp := mustNewDispatcherR(t)
	tr := newSilentTransport(t)
	ctx, cancel := context.WithCancel(t.Context())
	srv, err := New(ctx, []Listener{NewListener(tr, Policy{})}, disp, types.NewAtomicIDSource(), slog.New(slog.DiscardHandler), defaultSettings(), 0)
	if err != nil {
		cancel()
		t.Fatalf("server.New: %v", err)
	}
	dir := newFakeEngineDir()
	srv.SetEngineDirectory(dir)
	f := &sharedWireFixture{t: t, srv: srv, disp: disp, router: router, dir: dir, ctx: ctx, cancel: cancel}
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

func (f *sharedWireFixture) newSession() *wireSession {
	f.t.Helper()
	clientConn, serverConn := net.Pipe()
	sessCtx, sessCancel := context.WithCancel(f.ctx)
	sess := newSession(sessCtx, sessCancel, transport.WrapConn(serverConn), f.srv, 0)
	done := make(chan struct{})
	go func() {
		defer close(done)
		sess.run()
	}()
	sf := &sessionFixture{t: f.t, client: clientConn}
	ws := &wireSession{t: f.t, sess: sess, client: clientConn, frames: sf.readFrames(f.t.Context()), done: done}
	f.mu.Lock()
	f.sessions = append(f.sessions, ws)
	f.mu.Unlock()
	return ws
}

func (w *wireSession) sendSpeak(text string) {
	w.t.Helper()
	if _, err := io.WriteString(w.client, "SPEAK\r\n"+text+"\r\n.\r\n"); err != nil {
		w.t.Fatalf("sendSpeak: %v", err)
	}
}

func (w *wireSession) sendLine(line string) {
	w.t.Helper()
	if _, err := io.WriteString(w.client, line+"\r\n"); err != nil {
		w.t.Fatalf("sendLine %q: %v", line, err)
	}
}

func (w *wireSession) quit() {
	w.t.Helper()
	w.sendLine("QUIT")
	expectCode(w.t, w.frames, 2*time.Second, 231)
	waitClosed(w.t, w.done, 2*time.Second)
}

func frameID(fr ssipFrame) (string, bool) {
	if len(fr.body) == 0 {
		return "", false
	}
	id := fr.body[0]
	if _, err := strconv.ParseUint(id, 10, 64); err != nil {
		return "", false
	}
	return id, true
}

// TestServer_225BeforeEventsStress pipelines many SPEAKs and verifies the
// per-message ordering contract on the wire: 225 precedes every event;
// 701 precedes terminal; at most one 701 and exactly one terminal; no event
// after terminal.
func TestServer_225BeforeEventsStress(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.router.client.setMark("stress-mark")
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	const n = 30
	sendErr := make(chan error, 1)
	go func() {
		for i := 0; i < n; i++ {
			if _, err := io.WriteString(f.client, "SPEAK\r\nhello\r\n.\r\n"); err != nil {
				sendErr <- err
				return
			}
			// Pace just enough that the default 16-deep queue never
			// overflows while keeping multiple responses in flight.
			time.Sleep(2 * time.Millisecond)
		}
		sendErr <- nil
	}()

	type msgState struct {
		seen225  bool
		begin    bool
		origins  int
		terminal int
		marks    int
	}
	states := map[string]*msgState{}
	terminals := 0
	deadline := time.After(8 * time.Second)
	handle := func(fr ssipFrame) {
		switch fr.code {
		case 230, 200, 231, 213, 210:
			return
		case 225:
			id, ok := frameID(fr)
			if !ok {
				t.Fatalf("225 without numeric id: %+v", fr)
			}
			st := states[id]
			if st == nil {
				st = &msgState{}
				states[id] = st
			}
			if st.seen225 {
				t.Fatalf("duplicate 225 for msg %s", id)
			}
			if st.begin || st.terminal > 0 || st.marks > 0 {
				t.Fatalf("225 for msg %s arrived after an event: %+v", id, st)
			}
			st.seen225 = true
		case 701, 700, 702, 703:
			id, ok := frameID(fr)
			if !ok {
				t.Fatalf("event %d without numeric id: %+v", fr.code, fr)
			}
			st := states[id]
			if st == nil || !st.seen225 {
				t.Fatalf("event %d for msg %s before 225", fr.code, id)
			}
			if st.terminal > 0 {
				t.Fatalf("event %d for msg %s after terminal", fr.code, id)
			}
			switch fr.code {
			case 701:
				if st.begin {
					t.Fatalf("duplicate 701 for msg %s", id)
				}
				st.begin = true
			case 700:
				if !st.begin {
					t.Fatalf("700 INDEX_MARK for msg %s before 701", id)
				}
				st.marks++
			case 702:
				if !st.begin {
					t.Fatalf("702 END for msg %s before 701", id)
				}
				st.terminal = fr.code
				terminals++
			case 703:
				st.terminal = fr.code
				terminals++
			}
		default:
			if fr.code >= 500 && fr.code < 600 {
				id, _ := frameID(fr)
				st := states[id]
				if st == nil || !st.seen225 {
					t.Fatalf("%d for msg %s before 225", fr.code, id)
				}
				if st.terminal > 0 {
					t.Fatalf("%d for msg %s after terminal", fr.code, id)
				}
				st.terminal = fr.code
				terminals++
				return
			}
			t.Fatalf("unexpected frame code %d body=%v", fr.code, fr.body)
		}
	}

	for terminals < n {
		select {
		case fr, ok := <-frames:
			if !ok {
				t.Fatalf("frames closed with %d/%d terminals", terminals, n)
			}
			handle(fr)
		case <-deadline:
			t.Fatalf("timeout: %d/%d terminals", terminals, n)
		}
	}
	select {
	case err := <-sendErr:
		if err != nil {
			t.Fatalf("sender: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("sender did not finish")
	}
	if len(states) != n {
		t.Fatalf("distinct messages=%d want %d", len(states), n)
	}
	for id, st := range states {
		if st.terminal != 702 || !st.begin || st.marks != 1 {
			t.Fatalf("msg %s state=%+v want begin, one 700 mark and 702 terminal", id, st)
		}
	}

	// Send a sentinel command and make sure no late duplicate/terminal event
	// for any stress message arrives before its reply.
	f.sendLine("HELLO")
	for {
		select {
		case fr := <-frames:
			if fr.code == 200 {
				goto sentinel
			}
			handle(fr)
		case <-time.After(2 * time.Second):
			t.Fatal("timeout waiting for sentinel reply")
		}
	}
sentinel:
	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestServer_EmptyUtteranceOrder: an engine producing no PCM yields 225, 701,
// 702 and no mark or terminal duplication.
func TestServer_EmptyUtteranceOrder(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.router.client.setEmpty(true)
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendSpeak("nothing")
	expectCode(t, frames, time.Second, 230)
	q := nextFrame(t, frames)
	if q.code != 225 {
		t.Fatalf("frame after 230 = %d, want 225", q.code)
	}
	begin := nextFrame(t, frames)
	if begin.code != 701 {
		t.Fatalf("frame after 225 = %d, want 701", begin.code)
	}
	end := nextFrame(t, frames)
	if end.code != 702 {
		t.Fatalf("frame after 701 = %d, want 702", end.code)
	}
	qid, _ := frameID(q)
	bid, _ := frameID(begin)
	eid, _ := frameID(end)
	if qid == "" || qid != bid || bid != eid {
		t.Fatalf("id mismatch 225=%q 701=%q 702=%q", qid, bid, eid)
	}
	f.sendLine("HELLO")
	if fr := nextFrame(t, frames); fr.code != 200 {
		t.Fatalf("frame after 702 = %d, want 200 (no extra event)", fr.code)
	}
	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestServer_CancelNumericIsClientUID: CANCEL <n> addresses client UID n, never
// message id n. Client 2 has message id 1; "CANCEL 1" cancels client 1's
// active+queued messages and leaves client 2's message id 1 alone.
func TestServer_CancelNumericIsClientUID(t *testing.T) {
	f := newSharedWireFixture(t)
	c1 := f.newSession() // client UID 1
	c2 := f.newSession() // client UID 2
	if c1.sess.id != 1 || c2.sess.id != 2 {
		t.Fatalf("client ids=%d,%d want 1,2", c1.sess.id, c2.sess.id)
	}
	f.router.client.gate.gate(true)
	defer f.router.client.gate.releaseAll()

	// c2 speaks first so its message id is 1.
	c2.sendSpeak("three")
	expectCode(t, c2.frames, time.Second, 230)
	q2 := expectCode(t, c2.frames, time.Second, 225)
	if id, _ := frameID(q2); id != "1" {
		t.Fatalf("c2 message id=%q want 1", id)
	}
	deadline := time.Now().Add(2 * time.Second)
	for f.router.client.synthCount() < 1 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if f.router.client.synthCount() < 1 {
		t.Fatal("c2 never reached Synthesize")
	}

	// c1 has one active and one queued TEXT message (ids 2 and 3).
	c1.sendSpeak("one")
	expectCode(t, c1.frames, time.Second, 230)
	q1 := expectCode(t, c1.frames, time.Second, 225)
	if id, _ := frameID(q1); id != "2" {
		t.Fatalf("c1 first message id=%q want 2", id)
	}
	c1.sendSpeak("two")
	expectCode(t, c1.frames, time.Second, 230)
	q3 := expectCode(t, c1.frames, time.Second, 225)
	if id, _ := frameID(q3); id != "3" {
		t.Fatalf("c1 second message id=%q want 3", id)
	}

	c2.sendLine("CANCEL 1")
	expectCode(t, c2.frames, time.Second, 213)

	// Queued c1 message id 3 is cancelled before start: 703, no 701.
	cancel3 := nextFrame(t, c1.frames)
	if cancel3.code != 703 {
		t.Fatalf("c1 frame=%d want 703 for queued id 3", cancel3.code)
	}
	if id, _ := frameID(cancel3); id != "3" {
		t.Fatalf("c1 cancelled id=%q want 3", id)
	}

	// c2's own message id 1 must not be cancelled by CANCEL 1.
	select {
	case fr := <-c2.frames:
		t.Fatalf("c2 got frame %d body=%v from CANCEL 1; client 2's msg id 1 must survive", fr.code, fr.body)
	case <-time.After(60 * time.Millisecond):
	}

	// Release the engine gate: c2 completes, c1's active message cancels once
	// it gets through the engine gate.
	f.router.client.gate.releaseAll()
	b2 := nextFrame(t, c2.frames)
	if b2.code != 701 {
		t.Fatalf("c2 frame=%d want 701", b2.code)
	}
	if id, _ := frameID(b2); id != "1" {
		t.Fatalf("c2 begin id=%q want 1", id)
	}
	e2 := nextFrame(t, c2.frames)
	if e2.code != 702 {
		t.Fatalf("c2 frame=%d want 702", e2.code)
	}
	cancel2 := nextFrame(t, c1.frames)
	if cancel2.code != 703 {
		t.Fatalf("c1 frame=%d want 703 for active id 2", cancel2.code)
	}
	if id, _ := frameID(cancel2); id != "2" {
		t.Fatalf("c1 active cancelled id=%q want 2", id)
	}
	c1.quit()
	c2.quit()
}

// TestServer_AllScopes: STOP ALL and CANCEL ALL cancel every client's requests
// and reply with their respective command codes.
func TestServer_AllScopes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		command  string
		wantCode int
	}{
		{"cancel-all", "CANCEL all", 213},
		{"stop-all", "STOP all", 210},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSharedWireFixture(t)
			c1 := f.newSession()
			c2 := f.newSession()
			f.router.client.gate.gate(true)
			defer f.router.client.gate.releaseAll()

			c2.sendSpeak("first")
			expectCode(t, c2.frames, time.Second, 230)
			q2 := expectCode(t, c2.frames, time.Second, 225)
			id2, _ := frameID(q2)
			deadline := time.Now().Add(2 * time.Second)
			for f.router.client.synthCount() < 1 && time.Now().Before(deadline) {
				time.Sleep(2 * time.Millisecond)
			}
			c1.sendSpeak("second")
			expectCode(t, c1.frames, time.Second, 230)
			q1 := expectCode(t, c1.frames, time.Second, 225)
			id1, _ := frameID(q1)

			c2.sendLine(tc.command)

			// The STOP/CANCEL reply and each cancelled message's 703 are
			// independent asynchronous frames (conformance contract G8): the
			// active worker emits its 703 while the command reply is queued, so
			// either order is legal on c2's wire. Collect every frame until the
			// reply plus both 703s are observed, rejecting extra/duplicate
			// frames (no 701/702 for a cancelled message).
			replyDeadline := time.NewTimer(2 * time.Second)
			defer replyDeadline.Stop()
			gotReply := false
			got1, got2 := false, false
			for !gotReply || !got1 || !got2 {
				select {
				case fr := <-c1.frames:
					if fr.code != 703 {
						t.Fatalf("c1 frame=%d body=%v want 703", fr.code, fr.body)
					}
					id, _ := frameID(fr)
					if id != id1 {
						t.Fatalf("c1 cancelled id=%q want %q", id, id1)
					}
					if got1 {
						t.Fatalf("c1 duplicate 703 for id %q", id1)
					}
					got1 = true
				case fr := <-c2.frames:
					switch fr.code {
					case tc.wantCode:
						if gotReply {
							t.Fatalf("c2 duplicate %d reply", tc.wantCode)
						}
						gotReply = true
					case 703:
						id, _ := frameID(fr)
						if id != id2 {
							t.Fatalf("c2 cancelled id=%q want %q", id, id2)
						}
						if got2 {
							t.Fatalf("c2 duplicate 703 for id %q", id2)
						}
						got2 = true
					default:
						t.Fatalf("c2 unexpected frame=%d body=%v (want %d or 703)", fr.code, fr.body, tc.wantCode)
					}
				case <-replyDeadline.C:
					t.Fatalf("timeout waiting for reply+703s: reply=%v c1=%v c2=%v", gotReply, got1, got2)
				}
			}
			c1.quit()
			c2.quit()
		})
	}
}

// TestServer_StopSelfThenSpeakFreshWorker: STOP retires the worker; a SPEAK
// sent after it runs on a fresh worker and completes instead of being
// cancelled by the preceding STOP.
func TestServer_StopSelfThenSpeakFreshWorker(t *testing.T) {
	f := newSharedWireFixture(t)
	c := f.newSession()
	f.router.client.gate.gate(true)
	defer f.router.client.gate.releaseAll()

	c.sendSpeak("first")
	expectCode(t, c.frames, time.Second, 230)
	q1 := expectCode(t, c.frames, time.Second, 225)
	id1, _ := frameID(q1)
	deadline := time.Now().Add(2 * time.Second)
	for f.router.client.synthCount() < 1 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	c.sendLine("STOP")
	gotStop, gotCancel := false, false
	for !gotStop || !gotCancel {
		fr := nextFrame(t, c.frames)
		switch fr.code {
		case 210:
			gotStop = true
		case 703:
			id, _ := frameID(fr)
			if id != id1 {
				t.Fatalf("703 id=%q want %q", id, id1)
			}
			gotCancel = true
		case 701:
			t.Fatalf("stopped message emitted 701 before 703")
		default:
			t.Fatalf("unexpected frame %d body=%v", fr.code, fr.body)
		}
	}

	c.sendSpeak("second")
	expectCode(t, c.frames, time.Second, 230)
	q2 := expectCode(t, c.frames, time.Second, 225)
	id2, _ := frameID(q2)
	if id2 == id1 {
		t.Fatalf("second SPEAK reused message id %q", id2)
	}
	deadline = time.Now().Add(2 * time.Second)
	for f.router.client.synthCount() < 2 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if f.router.client.synthCount() < 2 {
		t.Fatal("post-STOP SPEAK did not reach Synthesize on a fresh worker")
	}
	f.router.client.gate.releaseAll()
	b := nextFrame(t, c.frames)
	if b.code != 701 {
		t.Fatalf("post-STOP SPEAK frame=%d want 701", b.code)
	}
	if id, _ := frameID(b); id != id2 {
		t.Fatalf("post-STOP begin id=%q want %q", id, id2)
	}
	e := nextFrame(t, c.frames)
	if e.code != 702 {
		t.Fatalf("post-STOP SPEAK frame=%d want 702", e.code)
	}
	c.quit()
}

// TestServer_ConcurrentSpeakCancelStop runs two sessions issuing concurrent
// SPEAK/STOP/CANCEL traffic under -race. Every session must drain and exit
// cleanly without deadlock or corrupted framing.
func TestServer_ConcurrentSpeakCancelStop(t *testing.T) {
	f := newSharedWireFixture(t)
	sessions := []*wireSession{f.newSession(), f.newSession()}
	counts := make(chan int, len(sessions))
	errCh := make(chan error, len(sessions))
	var wg sync.WaitGroup
	for _, ws := range sessions {
		ws := ws
		go func() {
			n := 0
			for range ws.frames {
				n++
			}
			counts <- n
		}()
		wg.Add(1)
		go func() {
			defer wg.Done()
			cmds := []string{"STOP self", "CANCEL self", "STOP all", "CANCEL all"}
			for i := 0; i < 30; i++ {
				if _, err := io.WriteString(ws.client, "SPEAK\r\nhello\r\n.\r\n"); err != nil {
					errCh <- err
					return
				}
				if _, err := io.WriteString(ws.client, cmds[i%len(cmds)]+"\r\n"); err != nil {
					errCh <- err
					return
				}
			}
			if _, err := io.WriteString(ws.client, "QUIT\r\n"); err != nil {
				errCh <- err
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("concurrent session traffic: %v", err)
		}
	}
	// Wait for both sessions to finish their QUIT-driven loops and readers to
	// drain until the server closes the connections.
	for _, ws := range sessions {
		select {
		case <-ws.done:
		case <-time.After(3 * time.Second):
			t.Fatal("session did not exit after QUIT")
		}
	}
	for range sessions {
		select {
		case n := <-counts:
			if n == 0 {
				t.Fatal("session produced no wire frames")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timeout draining session frames")
		}
	}
}

// TestServer_Binary225BeforeError: binary framing carries the message id on
// continuation lines; a SPEAK admitted to a dead engine still replies 225
// before the asynchronous 502 error for the same id.
func TestServer_Binary225BeforeError(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.router.dead = true
	done := f.startSessionLoop()
	if _, err := f.client.Write([]byte{0xAA, 'V', 'G', 0x01}); err != nil {
		t.Fatal(err)
	}
	writeFrame(t, f.client, "HELLO")
	if got := readFrame(t, f.client); !strings.HasPrefix(got, "200") {
		t.Fatalf("HELLO reply = %q", got)
	}
	writeFrame(t, f.client, "SPEAK 5")
	writeFrame(t, f.client, "hello")

	var order []string
	deadline := time.Now().Add(2 * time.Second)
	for len(order) < 3 && time.Now().Before(deadline) {
		fr := readFrame(t, f.client) // fails the test on timeout
		switch {
		case strings.HasPrefix(fr, "230"):
			order = append(order, "230")
		case strings.HasPrefix(fr, "225-"):
			order = append(order, "225")
		case strings.HasPrefix(fr, "503-"):
			order = append(order, "503")
			if !strings.Contains(fr, "503 ERR ENGINE_DEAD") {
				t.Fatalf("error frame = %q, want 503 ERR ENGINE_DEAD", fr)
			}
		default:
			t.Fatalf("unexpected binary frame %q", fr)
		}
	}
	if len(order) != 3 || order[0] != "230" || order[1] != "225" || order[2] != "503" {
		t.Fatalf("binary frame order=%v want [230 225 503]", order)
	}
	writeFrame(t, f.client, "QUIT")
	_ = readFrame(t, f.client)
	waitClosed(t, done, time.Second)
}

var _ = strings.Contains
