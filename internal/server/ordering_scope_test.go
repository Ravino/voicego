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
	// Register the test session in the server's live-session map exactly as
	// production spawnSession does, so SET all / SET <uid> scope broadcast and
	// lookup behave like production. Remove it when the session exits.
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

func (w *wireSession) subscribeAll() {
	w.t.Helper()
	w.sendLine("SET self NOTIFICATION all on")
	expectCode(w.t, w.frames, 2*time.Second, 220)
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
	f.subscribeAll(t, frames)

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
	f.subscribeAll(t, frames)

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
	c1.subscribeAll()
	c2.subscribeAll()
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

	// c1's queued message id 3 and active (engine-gate-waiting) message id 2
	// both receive 703; the active gate-wait cancellation must be prompt and
	// must NOT wait for c2's healthy gate holder to release. Cross-message
	// order between the two 703s is unspecified.
	gotIDs := map[string]bool{}
	for len(gotIDs) < 2 {
		fr := nextFrame(t, c1.frames)
		if fr.code != 703 {
			t.Fatalf("c1 frame=%d body=%v want 703", fr.code, fr.body)
		}
		id, ok := frameID(fr)
		if !ok {
			t.Fatalf("c1 703 without numeric id: %+v", fr)
		}
		if gotIDs[id] {
			t.Fatalf("c1 duplicate 703 for id %q", id)
		}
		gotIDs[id] = true
	}
	if !gotIDs["2"] || !gotIDs["3"] {
		t.Fatalf("c1 cancelled ids=%v want 2 (active) and 3 (queued)", gotIDs)
	}

	// c2's own message id 1 must not be cancelled by CANCEL 1.
	select {
	case fr := <-c2.frames:
		t.Fatalf("c2 got frame %d body=%v from CANCEL 1; client 2's msg id 1 must survive", fr.code, fr.body)
	case <-time.After(60 * time.Millisecond):
	}

	// Release the engine gate: c2 completes with 701/702.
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
	c1.quit()
	c2.quit()
}

// waitActiveRequests waits until at least want triple workers have a request
// popped into their active slot.
func waitActiveRequests(t *testing.T, f *sharedWireFixture, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		got := f.disp.ActiveRequestsPublic()
		if got >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("active requests=%d, want at least %d", got, want)
		}
		time.Sleep(time.Millisecond)
	}
}

// TestServer_AllScopes: STOP ALL and CANCEL ALL cancel every active request
// and reply with their respective command codes. CANCEL ALL also retires
// workers and drains queued requests (703 each); STOP ALL is active-only and
// leaves queues intact (ADR-0002 §6.1).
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
			c1.subscribeAll()
			c2.subscribeAll()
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
			// 225 is emitted at admission, before c1's worker pops the
			// request into its active slot. STOP ALL only cancels active
			// requests, so wait until both requests are active; otherwise
			// STOP may legally leave c1's queued request untouched (no 703).
			waitActiveRequests(t, f, 2)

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

// TestServer_StopAllQueuedOnlyClientSurvives: STOP all cancels the active
// request of every triple (703) and clears pause state, but leaves a request
// still queued on another client's worker untouched (no 703); once unpaused it
// runs to completion (701/702). Covers the active-only STOP semantics that
// TestServer_AllScopes previously raced against worker admission timing.
func TestServer_StopAllQueuedOnlyClientSurvives(t *testing.T) {
	f := newSharedWireFixture(t)
	c1 := f.newSession()
	c2 := f.newSession()
	c1.subscribeAll()
	c2.subscribeAll()
	f.router.client.gate.gate(true)
	defer f.router.client.gate.releaseAll()

	// c2's request becomes active and parks inside Synthesize, holding the
	// per-engine gate.
	c2.sendSpeak("active")
	expectCode(t, c2.frames, time.Second, 230)
	q2 := expectCode(t, c2.frames, time.Second, 225)
	id2, _ := frameID(q2)
	waitForCond(t, "c2 enters Synthesize", 2*time.Second, func() bool {
		return f.router.client.synthCount() >= 1
	})

	// Pause c1 before admitting its SPEAK so the request stays queued in
	// c1's worker and is never popped into the active slot.
	c1.sendLine("PAUSE self")
	if fr := nextFrame(t, c1.frames); fr.code != 211 {
		t.Fatalf("PAUSE self reply=%d want 211", fr.code)
	}
	c1.sendSpeak("queued")
	expectCode(t, c1.frames, time.Second, 230)
	q1 := expectCode(t, c1.frames, time.Second, 225)
	id1, _ := frameID(q1)
	if got := f.disp.ActiveRequestsPublic(); got != 1 {
		t.Fatalf("active requests=%d before STOP all, want 1 (c1 request must be queued)", got)
	}

	c2.sendLine("STOP all")
	gotReply, gotCancel := false, false
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for !gotReply || !gotCancel {
		select {
		case fr := <-c2.frames:
			switch fr.code {
			case 210:
				if gotReply {
					t.Fatal("duplicate 210 STOP all reply")
				}
				gotReply = true
			case 703:
				id, _ := frameID(fr)
				if id != id2 {
					t.Fatalf("c2 cancelled id=%q want active %q", id, id2)
				}
				if gotCancel {
					t.Fatalf("duplicate 703 for id %q", id2)
				}
				gotCancel = true
			default:
				t.Fatalf("c2 unexpected frame=%d body=%v (want 210 or 703)", fr.code, fr.body)
			}
		case <-timer.C:
			t.Fatalf("timeout waiting for STOP all reply+703: reply=%v cancel=%v", gotReply, gotCancel)
		}
	}

	// STOP all cleared c1's pause gate, but its queued request must not be
	// cancelled and must not complete while c2 still holds the engine gate.
	select {
	case fr := <-c1.frames:
		t.Fatalf("queued-only c1 got frame %d body=%v after STOP all, want none", fr.code, fr.body)
	case <-time.After(100 * time.Millisecond):
	}

	// Releasing the gate lets the queued request run normally.
	f.router.client.gate.releaseAll()
	b := nextFrame(t, c1.frames)
	if b.code != 701 || !frameMatchesID(b, id1) {
		t.Fatalf("queued c1 frame=%d body=%v, want 701 id %s", b.code, b.body, id1)
	}
	e := nextFrame(t, c1.frames)
	if e.code != 702 || !frameMatchesID(e, id1) {
		t.Fatalf("queued c1 end=%d body=%v, want 702 id %s", e.code, e.body, id1)
	}
	c1.quit()
	c2.quit()
}

// TestServer_StopSelfLeavesQueuedAndWorker: STOP self cancels only the active
// request (703) and leaves the queued second message and its worker intact;
// the queued message then runs and completes with 701/702 (ADR-0002 §6.1).
func TestServer_StopSelfLeavesQueuedAndWorker(t *testing.T) {
	f := newSharedWireFixture(t)
	c := f.newSession()
	c.subscribeAll()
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

	// Queue a second message behind the active one.
	c.sendSpeak("second")
	expectCode(t, c.frames, time.Second, 230)
	q2 := expectCode(t, c.frames, time.Second, 225)
	id2, _ := frameID(q2)
	if id2 == id1 {
		t.Fatalf("second SPEAK reused message id %q", id2)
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
				t.Fatalf("703 id=%q want active %q (STOP must not cancel queued %q)", id, id1, id2)
			}
			gotCancel = true
		case 701, 702:
			t.Fatalf("stopped message emitted %d", fr.code)
		default:
			t.Fatalf("unexpected frame %d body=%v", fr.code, fr.body)
		}
	}

	// The queued message must not have been cancelled by STOP.
	select {
	case fr := <-c.frames:
		t.Fatalf("unexpected frame after STOP: %d body=%v", fr.code, fr.body)
	case <-time.After(50 * time.Millisecond):
	}

	// Release the gate: the queued message starts and completes on the intact
	// worker.
	f.router.client.gate.releaseAll()
	deadline = time.Now().Add(2 * time.Second)
	for f.router.client.synthCount() < 2 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if f.router.client.synthCount() < 2 {
		t.Fatal("queued post-STOP SPEAK never reached Synthesize")
	}
	b := nextFrame(t, c.frames)
	if b.code != 701 {
		t.Fatalf("queued SPEAK frame=%d want 701", b.code)
	}
	if id, _ := frameID(b); id != id2 {
		t.Fatalf("queued begin id=%q want %q", id, id2)
	}
	e := nextFrame(t, c.frames)
	if e.code != 702 {
		t.Fatalf("queued SPEAK frame=%d want 702", e.code)
	}
	if id, _ := frameID(e); id != id2 {
		t.Fatalf("queued end id=%q want %q", id, id2)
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

// TestServer_AllScopesQueueSemantics verifies the G8/ADR-0002 split for ALL
// scopes: STOP all cancels active requests only and leaves queued messages to
// run; CANCEL all cancels active AND drains queued messages (one 703 each).
func TestServer_AllScopesQueueSemantics(t *testing.T) {
	for _, tc := range []struct {
		name       string
		command    string
		wantReply  int
		wantQueued bool // true: queued message survives and completes
	}{
		{"stop-all-keeps-queue", "STOP all", 210, true},
		{"cancel-all-drains-queue", "CANCEL all", 213, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSharedWireFixture(t)
			c1 := f.newSession()
			c2 := f.newSession()
			c1.subscribeAll()
			c2.subscribeAll()
			f.router.client.gate.gate(true)
			defer f.router.client.gate.releaseAll()

			// c1 has one active + one queued message.
			c1.sendSpeak("active")
			expectCode(t, c1.frames, time.Second, 230)
			q1 := expectCode(t, c1.frames, time.Second, 225)
			id1, _ := frameID(q1)
			deadline := time.Now().Add(2 * time.Second)
			for f.router.client.synthCount() < 1 && time.Now().Before(deadline) {
				time.Sleep(2 * time.Millisecond)
			}
			c1.sendSpeak("queued")
			expectCode(t, c1.frames, time.Second, 230)
			q2 := expectCode(t, c1.frames, time.Second, 225)
			id2, _ := frameID(q2)

			c2.sendLine(tc.command)
			expectCode(t, c2.frames, time.Second, tc.wantReply)

			if tc.wantQueued {
				// Only the active id1 is cancelled.
				fr := nextFrame(t, c1.frames)
				if fr.code != 703 {
					t.Fatalf("c1 frame=%d want 703 for active id %s", fr.code, id1)
				}
				if id, _ := frameID(fr); id != id1 {
					t.Fatalf("c1 cancelled id=%q want active %q", id, id1)
				}
				select {
				case fr := <-c1.frames:
					t.Fatalf("unexpected frame after STOP all: %d body=%v", fr.code, fr.body)
				case <-time.After(50 * time.Millisecond):
				}
				f.router.client.gate.releaseAll()
				deadline = time.Now().Add(2 * time.Second)
				for f.router.client.synthCount() < 2 && time.Now().Before(deadline) {
					time.Sleep(2 * time.Millisecond)
				}
				b := nextFrame(t, c1.frames)
				if b.code != 701 {
					t.Fatalf("queued msg frame=%d want 701", b.code)
				}
				if id, _ := frameID(b); id != id2 {
					t.Fatalf("queued begin id=%q want %q", id, id2)
				}
				if e := nextFrame(t, c1.frames); e.code != 702 {
					t.Fatalf("queued msg frame=%d want 702", e.code)
				}
			} else {
				// Both active id1 and queued id2 receive 703; no 701/702.
				got := map[string]bool{}
				for len(got) < 2 {
					fr := nextFrame(t, c1.frames)
					if fr.code != 703 {
						t.Fatalf("c1 frame=%d body=%v want 703", fr.code, fr.body)
					}
					id, _ := frameID(fr)
					if got[id] {
						t.Fatalf("duplicate 703 for id %q", id)
					}
					got[id] = true
				}
				if !got[id1] || !got[id2] {
					t.Fatalf("cancelled ids=%v want active %q and queued %q", got, id1, id2)
				}
				f.router.client.gate.releaseAll()
				select {
				case fr := <-c1.frames:
					t.Fatalf("unexpected frame after CANCEL all: %d body=%v", fr.code, fr.body)
				case <-time.After(50 * time.Millisecond):
				}
			}
			c1.quit()
			c2.quit()
		})
	}
}

// TestServer_StopUIDScope: STOP <uid> targets only that client's active
// request, leaving its queue intact and other clients unaffected; an unknown
// positive UID is a successful no-op. STOP with no active work is a no-op.
func TestServer_StopUIDScope(t *testing.T) {
	f := newSharedWireFixture(t)
	c1 := f.newSession()
	c2 := f.newSession()
	c1.subscribeAll()
	c2.subscribeAll()
	f.router.client.gate.gate(true)
	defer f.router.client.gate.releaseAll()

	c1.sendSpeak("active")
	expectCode(t, c1.frames, time.Second, 230)
	q1 := expectCode(t, c1.frames, time.Second, 225)
	id1, _ := frameID(q1)
	deadline := time.Now().Add(2 * time.Second)
	for f.router.client.synthCount() < 1 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	c1.sendSpeak("queued")
	expectCode(t, c1.frames, time.Second, 230)
	q2 := expectCode(t, c1.frames, time.Second, 225)
	id2, _ := frameID(q2)

	// c2 targets c1's numeric client UID.
	c2.sendLine("STOP 1")
	expectCode(t, c2.frames, time.Second, 210)

	fr := nextFrame(t, c1.frames)
	if fr.code != 703 {
		t.Fatalf("c1 frame=%d want 703 for active id %s", fr.code, id1)
	}
	if id, _ := frameID(fr); id != id1 {
		t.Fatalf("c1 cancelled id=%q want %q", id, id1)
	}
	select {
	case fr := <-c1.frames:
		t.Fatalf("unexpected c1 frame after STOP 1: %d body=%v", fr.code, fr.body)
	case <-time.After(50 * time.Millisecond):
	}

	f.router.client.gate.releaseAll()
	deadline = time.Now().Add(2 * time.Second)
	for f.router.client.synthCount() < 2 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	b := nextFrame(t, c1.frames)
	if b.code != 701 {
		t.Fatalf("queued msg frame=%d want 701", b.code)
	}
	if id, _ := frameID(b); id != id2 {
		t.Fatalf("queued begin id=%q want %q", id, id2)
	}
	if e := nextFrame(t, c1.frames); e.code != 702 {
		t.Fatalf("queued msg frame=%d want 702", e.code)
	}

	// Unknown positive UID: success no-op, no events.
	c2.sendLine("STOP 9999")
	if fr := nextFrame(t, c2.frames); fr.code != 210 {
		t.Fatalf("STOP unknown UID frame=%d want 210", fr.code)
	}
	c2.sendLine("CANCEL 9999")
	if fr := nextFrame(t, c2.frames); fr.code != 213 {
		t.Fatalf("CANCEL unknown UID frame=%d want 213", fr.code)
	}
	select {
	case fr := <-c1.frames:
		t.Fatalf("c1 got event from unknown-UID STOP/CANCEL: %d", fr.code)
	case <-time.After(50 * time.Millisecond):
	}

	// STOP when nothing is active: success no-op.
	c2.sendLine("STOP self")
	if fr := nextFrame(t, c2.frames); fr.code != 210 {
		t.Fatalf("idle STOP frame=%d want 210", fr.code)
	}
	c1.quit()
	c2.quit()
}

// TestServer_StopAtEngineGateWait: c2 holds the per-engine gate inside
// Synthesize; c1's active request is waiting on that gate (no 701 yet). STOP
// self cancels c1's active request promptly with 703 without waiting for c2's
// healthy gate holder, and c2 completes normally once released.
func TestServer_StopAtEngineGateWait(t *testing.T) {
	f := newSharedWireFixture(t)
	c1 := f.newSession()
	c2 := f.newSession()
	c1.subscribeAll()
	c2.subscribeAll()
	f.router.client.gate.gate(true)
	defer f.router.client.gate.releaseAll()

	// c2 enters Synthesize and parks on the gate, owning the engine gate.
	c2.sendSpeak("holder")
	expectCode(t, c2.frames, time.Second, 230)
	q2 := expectCode(t, c2.frames, time.Second, 225)
	id2, _ := frameID(q2)
	deadline := time.Now().Add(2 * time.Second)
	for f.router.client.synthCount() < 1 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if f.router.client.synthCount() < 1 {
		t.Fatal("c2 never entered Synthesize")
	}

	// c1's SPEAK becomes active and blocks waiting for the engine gate.
	c1.sendSpeak("waiter")
	expectCode(t, c1.frames, time.Second, 230)
	q1 := expectCode(t, c1.frames, time.Second, 225)
	id1, _ := frameID(q1)
	// 225 is emitted at admission; wait until c1's request is actually in
	// the active slot before STOP self, so the test does not rely on a sleep
	// for the worker pop.
	waitActiveRequests(t, f, 2)
	if got := f.router.client.synthCount(); got != 1 {
		t.Fatalf("synthCount=%d want 1 (c1 still blocked on the engine gate)", got)
	}

	start := time.Now()
	c1.sendLine("STOP self")
	gotStop, gotCancel := false, false
	for !gotStop || !gotCancel {
		fr := nextFrame(t, c1.frames)
		switch fr.code {
		case 210:
			if gotStop {
				t.Fatal("duplicate 210 STOP reply")
			}
			gotStop = true
		case 703:
			id, _ := frameID(fr)
			if id != id1 {
				t.Fatalf("703 id=%q want active %q", id, id1)
			}
			if gotCancel {
				t.Fatal("duplicate 703")
			}
			gotCancel = true
		case 701:
			t.Fatal("stopped gate-waiting request emitted 701")
		default:
			t.Fatalf("unexpected c1 frame %d body=%v", fr.code, fr.body)
		}
	}
	if el := time.Since(start); el > time.Second {
		t.Fatalf("STOP at engine-gate wait took %s, want prompt 703", el)
	}
	if got := f.router.client.synthCount(); got != 1 {
		t.Fatalf("synthCount=%d want 1 (cancelled gate waiter must not call Synthesize)", got)
	}

	// c2 was unaffected; releasing the gate lets it complete with 701/702.
	select {
	case fr := <-c2.frames:
		t.Fatalf("c2 got unexpected frame %d body=%v while c1 was stopped", fr.code, fr.body)
	case <-time.After(30 * time.Millisecond):
	}
	f.router.client.gate.releaseAll()
	b2 := nextFrame(t, c2.frames)
	if b2.code != 701 {
		t.Fatalf("c2 frame=%d want 701", b2.code)
	}
	if id, _ := frameID(b2); id != id2 {
		t.Fatalf("c2 begin id=%q want %q", id, id2)
	}
	e2 := nextFrame(t, c2.frames)
	if e2.code != 702 {
		t.Fatalf("c2 frame=%d want 702", e2.code)
	}
	c1.quit()
	c2.quit()
}

// TestServer_StopCancelRaceOrdering pipelines SPEAK + STOP self + CANCEL self
// traffic and verifies the per-message wire invariants under the STOP/CANCEL
// race: 225 precedes every event for that id, at most one 701, exactly one
// terminal (702 or 703) per id, 702 only after 701, and no event after the
// terminal.
func TestServer_StopCancelRaceOrdering(t *testing.T) {
	f := newSharedWireFixture(t)
	c := f.newSession()
	c.subscribeAll()

	const n = 20
	for i := 0; i < n; i++ {
		if _, err := io.WriteString(c.client, "SPEAK\r\nhello\r\n.\r\nSTOP self\r\nCANCEL self\r\n"); err != nil {
			t.Fatalf("write iteration %d: %v", i, err)
		}
	}

	type msgState struct {
		seen225  bool
		begin    int
		terminal int
	}
	states := map[string]*msgState{}
	var speaks230, replies210, replies213, terminals int
	deadline := time.After(8 * time.Second)
	for terminals < n || replies210 < n || replies213 < n {
		select {
		case fr, ok := <-c.frames:
			if !ok {
				t.Fatalf("frames closed early: terminals=%d/20 210=%d 213=%d", terminals, replies210, replies213)
			}
			switch fr.code {
			case 230:
				speaks230++
			case 210:
				replies210++
			case 213:
				replies213++
			case 225:
				id, ok := frameID(fr)
				if !ok {
					t.Fatalf("225 without id: %+v", fr)
				}
				st := states[id]
				if st == nil {
					st = &msgState{}
					states[id] = st
				}
				if st.seen225 {
					t.Fatalf("duplicate 225 for id %s", id)
				}
				if st.begin != 0 || st.terminal != 0 {
					t.Fatalf("225 for id %s after an event: %+v", id, st)
				}
				st.seen225 = true
			case 701, 702, 703:
				id, ok := frameID(fr)
				if !ok {
					t.Fatalf("event %d without id: %+v", fr.code, fr)
				}
				st := states[id]
				if st == nil || !st.seen225 {
					t.Fatalf("event %d for id %s before 225", fr.code, id)
				}
				if st.terminal != 0 {
					t.Fatalf("event %d for id %s after terminal %d", fr.code, id, st.terminal)
				}
				switch fr.code {
				case 701:
					st.begin++
					if st.begin > 1 {
						t.Fatalf("duplicate 701 for id %s", id)
					}
				case 702:
					if st.begin == 0 {
						t.Fatalf("702 before 701 for id %s", id)
					}
					st.terminal = 702
					terminals++
				case 703:
					st.terminal = 703
					terminals++
				}
			case 500, 501, 502, 503, 511, 513, 514, 310:
				t.Fatalf("unexpected error frame code=%d body=%v", fr.code, fr.body)
			default:
				t.Fatalf("unexpected frame code=%d body=%v", fr.code, fr.body)
			}
		case <-deadline:
			t.Fatalf("timeout: terminals=%d/20 210=%d/20 213=%d/20", terminals, replies210, replies213)
		}
	}
	if speaks230 != n {
		t.Fatalf("230 replies=%d want %d", speaks230, n)
	}
	if len(states) != n {
		t.Fatalf("distinct message ids=%d want %d", len(states), n)
	}
	for id, st := range states {
		if st.terminal != 702 && st.terminal != 703 {
			t.Fatalf("msg %s terminal=%d want 702 or 703", id, st.terminal)
		}
	}
	// No late frame should arrive after all terminals are accounted for.
	select {
	case fr, ok := <-c.frames:
		if ok {
			t.Fatalf("unexpected late frame code=%d body=%v", fr.code, fr.body)
		}
	case <-time.After(50 * time.Millisecond):
	}
	c.quit()
}
