package server

import (
	"bufio"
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

// sessionFixture wires a session against an in-process net.Pipe and a
// real dispatch.Dispatcher with the no-op fake engine/sink defined in
// fakes_test.go. The fixture exposes the client side of the pipe so
// tests read SSIP frames from the writer goroutine.
type sessionFixture struct {
	t          *testing.T
	srv        *Server
	dispatcher *dispatch.Dispatcher
	router     *fakeRouter
	dir        *fakeEngineDir
	sess       *session
	client     net.Conn
	cancel     context.CancelFunc
}

// newSessionFixture builds the harness. The session runs on its own
// goroutine; the test interacts via the client side of net.Pipe.
func newSessionFixture(t *testing.T, defaults config.DefaultsSection) *sessionFixture {
	t.Helper()
	// Build a dispatcher with a fake router + sink so the session can resolve
	// engine/output names.
	router, disp := mustNewDispatcherR(t)

	// Open a silent transport so the Server type's invariants (≥1
	// transport) hold, but tests will NOT call Serve. Sessions are built
	// by hand and driven via net.Pipe.
	tr := newSilentTransport(t)

	ctx, cancel := context.WithCancel(t.Context())
	logger := slog.New(slog.DiscardHandler)
	srv, err := New(ctx, []Listener{NewListener(tr, Policy{})}, disp, types.NewAtomicIDSource(), logger, defaults, 0)
	if err != nil {
		cancel()
		t.Fatalf("server.New: %v", err)
	}
	dir := newFakeEngineDir()
	srv.SetEngineDirectory(dir)

	clientConn, serverConn := net.Pipe()
	sessCtx, sessCancel := context.WithCancel(ctx)
	sess := newSession(sessCtx, sessCancel, transport.WrapConn(serverConn), srv, 0)

	t.Cleanup(func() {
		cancel()
		_ = clientConn.Close()
		ctxShut, cancelShut := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancelShut()
		_ = srv.Shutdown(ctxShut)
		_ = disp.Shutdown(ctxShut)
	})

	return &sessionFixture{
		t:          t,
		srv:        srv,
		dispatcher: disp,
		router:     router,
		dir:        dir,
		sess:       sess,
		client:     clientConn,
		cancel:     cancel,
	}
}

// startSessionLoop launches sess.run on a goroutine that the cleanup hook
// joins via the writer-done signal. Sessions started this way exit when
// the client closes its conn (sends BYE/QUIT, or the test closes the
// client side of the pipe).
func (f *sessionFixture) startSessionLoop() chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.sess.run()
	}()
	return done
}

// sendLine writes one CRLF-terminated SSIP line from the client side.
func (f *sessionFixture) sendLine(line string) {
	f.t.Helper()
	if _, err := io.WriteString(f.client, line+"\r\n"); err != nil {
		f.t.Fatalf("sendLine %q: %v", line, err)
	}
}

// subscribeAll enables all SSE/SSIP notification events for this session
// (SET self NOTIFICATION all on) and waits for its 220 ack. Tests that expect
// 700/701/702/703 events must call this after starting the session loop and
// reading frames: notifications default OFF (upstream speech-dispatcher
// behaviour, conformance contract C-6).
func (f *sessionFixture) subscribeAll(t *testing.T, frames <-chan ssipFrame) {
	t.Helper()
	f.sendLine("SET self NOTIFICATION all on")
	expectCode(t, frames, time.Second, 220)
}

// sendSpeak writes a SPEAK header + body + terminator.
func (f *sessionFixture) sendSpeak(text string) {
	f.t.Helper()
	if _, err := io.WriteString(f.client, "SPEAK\r\n"+text+"\r\n.\r\n"); err != nil {
		f.t.Fatalf("sendSpeak: %v", err)
	}
}

// readFrames pulls SSIP wire frames off the client side until ctx is
// cancelled, dropping them onto the returned channel. Each frame is a
// (code, body lines) pair.
func (f *sessionFixture) readFrames(ctx context.Context) <-chan ssipFrame {
	out := make(chan ssipFrame, 64)
	br := bufio.NewReader(f.client)
	go func() {
		defer close(out)
		var pending []string
		for {
			if ctx.Err() != nil {
				return
			}
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimRight(line, "\r\n")
			if len(line) < 4 {
				continue
			}
			if !isDigitByte(line[0]) || !isDigitByte(line[1]) || !isDigitByte(line[2]) {
				continue
			}
			code, _ := strconv.Atoi(line[:3])
			sep := line[3]
			body := line[4:]
			if sep == '-' {
				pending = append(pending, body)
				continue
			}
			fr := ssipFrame{code: code, body: append([]string{}, pending...)}
			fr.body = append(fr.body, body)
			select {
			case out <- fr:
			case <-ctx.Done():
				return
			}
			pending = nil
		}
	}()
	return out
}

func isDigitByte(b byte) bool { return b >= '0' && b <= '9' }

type ssipFrame struct {
	code int
	body []string
}

// expectCode waits for a frame whose code equals want within timeout.
// Other frames are skipped (not buffered — these per-test sessions don't
// need the re-order machinery the integration tests use).
func expectCode(t *testing.T, frames <-chan ssipFrame, timeout time.Duration, want int) ssipFrame {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case fr, ok := <-frames:
			if !ok {
				t.Fatalf("expectCode %d: frames channel closed", want)
			}
			if fr.code == want {
				return fr
			}
		case <-deadline:
			t.Fatalf("expectCode %d: timeout", want)
		}
	}
}

// --- silentTransport: a transport.Transport stub that blocks Accept
//     forever, so Server.New is happy but Serve never accepts. Tests build
//     sessions directly via newSession.

type silentTransport struct {
	close chan struct{}
	once  sync.Once
}

func newSilentTransport(t *testing.T) *silentTransport {
	t.Helper()
	return &silentTransport{close: make(chan struct{})}
}

func (l *silentTransport) Listen(context.Context) error { return nil }

func (l *silentTransport) Accept() (net.Conn, error) {
	<-l.close
	return nil, net.ErrClosed
}

func (l *silentTransport) Close() error {
	l.once.Do(func() { close(l.close) })
	return nil
}

func (l *silentTransport) Name() string { return "silent" }
func (l *silentTransport) Addr() string { return "silent" }

// mustNewDispatcher builds a real dispatcher with the package-local fake
// engine + sink so the session has a working downstream to enqueue
// against. The constructed testEngine is registered against the
// dispatcher pointer so tests that need to drive engine behaviour can
// fish it back out via getTestEngine.
func mustNewDispatcher(t *testing.T) *dispatch.Dispatcher {
	t.Helper()
	_, d := mustNewDispatcherR(t)
	return d
}

// mustNewDispatcherR builds a dispatcher over a fakeRouter (one engine "fake") +
// fake sink, returning both so a test can drive engine state (dead/error/gate).
func mustNewDispatcherR(t *testing.T) (*fakeRouter, *dispatch.Dispatcher) {
	t.Helper()
	router := newFakeRouter()
	plug := newTestPlugin()
	d, err := dispatch.New(
		router,
		map[string]apisink.Plugin{"rec": plug},
		map[string]apisink.Config{"rec": {Name: "rec"}},
		dispatch.Defaults{Engine: "fake", OutputModule: "rec"},
		dispatch.Config{QueueSize: 16, IdleTTL: time.Second},
		slog.New(slog.DiscardHandler),
	)
	if err != nil {
		t.Fatalf("dispatch.New: %v", err)
	}
	registerTestClient(d, router.client)
	return router, d
}

// --- the real tests ---

func defaultSettings() config.DefaultsSection {
	return config.DefaultsSection{
		Engine:       "fake",
		Language:     "en",
		Voice:        "default",
		OutputModule: "rec",
		Params: config.DefaultsParams{
			Rate:   0,
			Pitch:  0,
			Volume: 0,
		},
	}
}

// TestSession_Hello drives a single HELLO and expects 200 OK HELLO.
func TestSession_Hello(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine("HELLO")
	expectCode(t, frames, time.Second, 200)

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_HelpMultiLine asserts the HELP reply emits the documented
// multi-line shape: 3 continuation lines + the 248 terminator.
func TestSession_HelpMultiLine(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine("HELP")
	fr := expectCode(t, frames, time.Second, 248)
	if len(fr.body) < 3 {
		t.Fatalf("HELP frame body=%v want >=3 lines", fr.body)
	}

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_SetClamping covers DESIGN §13.6 clamp behaviour for the
// numeric SET parameters. Out-of-bound values clamp silently into
// [-100, 100] per SPEC §7.5 and emit the standard 2xx ack, NOT a 4xx
// error.
func TestSession_SetClamping(t *testing.T) {
	cases := []struct {
		name    string
		param   string
		value   string
		setCode int
		getCode int
		want    string // value returned by a subsequent GET
	}{
		{"rate-too-high", "RATE", "999", 203, 251, "100"},
		{"rate-too-low", "RATE", "-999", 203, 251, "-100"},
		{"rate-in-range", "RATE", "42", 203, 251, "42"},
		{"pitch-too-high", "PITCH", "200", 204, 251, "100"},
		{"pitch-too-low", "PITCH", "-200", 204, 251, "-100"},
		{"volume-too-high", "VOLUME", "1000", 218, 251, "100"},
		{"volume-too-low", "VOLUME", "-1000", 218, 251, "-100"},
		{"pitch-range-too-high", "PITCH_RANGE", "150", 263, 251, "100"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newSessionFixture(t, defaultSettings())
			done := f.startSessionLoop()
			frames := f.readFrames(t.Context())

			f.sendLine(fmt.Sprintf("SET self %s %s", tc.param, tc.value))
			expectCode(t, frames, time.Second, tc.setCode)

			f.sendLine(fmt.Sprintf("GET %s", tc.param))
			fr := expectCode(t, frames, time.Second, tc.getCode)
			if len(fr.body) < 1 || fr.body[0] != tc.want {
				t.Fatalf("GET %s body=%v want first line %q", tc.param, fr.body, tc.want)
			}

			f.sendLine("QUIT")
			expectCode(t, frames, time.Second, 231)
			waitClosed(t, done, time.Second)
		})
	}
}

// TestSession_SetNonInteger asserts SET numeric parameters with a
// non-integer value return canonical 511 ERR PARAMETER NOT A NUMBER (NOT a
// clamp); legacy profile returns the per-param COULDNT_SET 4xx code.
func TestSession_SetNonInteger(t *testing.T) {
	cases := []struct {
		name    string
		line    string
		errCode int
	}{
		{"rate-text", "SET self RATE not-a-number", 511},
		{"pitch-text", "SET self PITCH banana", 511},
		{"volume-text", "SET self VOLUME baz", 511},
		{"pitchrange-text", "SET self PITCH_RANGE foo", 511},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newSessionFixture(t, defaultSettings())
			done := f.startSessionLoop()
			frames := f.readFrames(t.Context())

			f.sendLine(tc.line)
			expectCode(t, frames, time.Second, tc.errCode)

			f.sendLine("QUIT")
			expectCode(t, frames, time.Second, 231)
			waitClosed(t, done, time.Second)
		})
	}
}

// TestSession_GetRoundTrip asserts every gettable parameter round-trips
// through a SET. This freezes the current parameter inventory the
// session exposes via SET/GET.
func TestSession_GetRoundTrip(t *testing.T) {
	cases := []struct {
		name    string
		setLine string
		setCode int
		getName string
		want    string
	}{
		{"rate", "SET self RATE 25", 203, "RATE", "25"},
		{"pitch", "SET self PITCH -50", 204, "PITCH", "-50"},
		{"volume", "SET self VOLUME 75", 218, "VOLUME", "75"},
		{"pitch-range", "SET self PITCH_RANGE 10", 263, "PITCH_RANGE", "10"},
		// v2.0.2: SET OUTPUT_MODULE rejects unknown names with 422 at SET
		// time; "fake" is the engine the fixture's fakeEngineDir reports.
		{"output-module", "SET self OUTPUT_MODULE fake", 216, "OUTPUT_MODULE", "fake"},
		{"language", "SET self LANGUAGE de-DE", 201, "LANGUAGE", "de-DE"},
		{"voice", "SET self VOICE somebody", 209, "VOICE", "somebody"},
		{"voice-type", "SET self VOICE_TYPE male1", 209, "VOICE_TYPE", "MALE1"},
		{"punct-most", "SET self PUNCTUATION most", 205, "PUNCTUATION", "most"},
		{"punct-none", "SET self PUNCTUATION none", 205, "PUNCTUATION", "none"},
		{"spelling-on", "SET self SPELLING on", 207, "SPELLING", "on"},
		{"spelling-off", "SET self SPELLING off", 207, "SPELLING", "off"},
		{"caplet", "SET self CAP_LET_RECOGN spell", 206, "CAP_LET_RECOGN", "spell"},
		{"ssml-on", "SET self SSML_MODE on", 219, "SSML_MODE", "on"},
		{"ssml-off", "SET self SSML_MODE off", 219, "SSML_MODE", "off"},
		{"priority-text", "SET self PRIORITY text", 202, "PRIORITY", "text"},
		{"priority-important", "SET self PRIORITY important", 202, "PRIORITY", "important"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newSessionFixture(t, defaultSettings())
			done := f.startSessionLoop()
			frames := f.readFrames(t.Context())

			f.sendLine(tc.setLine)
			expectCode(t, frames, time.Second, tc.setCode)

			f.sendLine("GET " + tc.getName)
			fr := expectCode(t, frames, time.Second, 251)
			if len(fr.body) < 1 || fr.body[0] != tc.want {
				t.Fatalf("GET %s body=%v want %q", tc.getName, fr.body, tc.want)
			}

			f.sendLine("QUIT")
			expectCode(t, frames, time.Second, 231)
			waitClosed(t, done, time.Second)
		})
	}
}

// TestSession_SetUnknownParameter asserts unknown SET parameters yield the
// canonical upstream 500 ERR INVALID COMMAND rather than a silent ack.
func TestSession_SetUnknownParameter(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine("SET self NOPE banana")
	expectCode(t, frames, time.Second, 500)

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_SetPriorityInvalid: bad priority yields canonical 408
// ERR UNKNOWN PRIORITY.
func TestSession_SetPriorityInvalid(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine("SET self PRIORITY garbage")
	expectCode(t, frames, time.Second, 408)

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_SetPunctuationInvalid: bad punctuation yields canonical 514
// ERR PARAMETER INVALID.
func TestSession_SetPunctuationInvalid(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine("SET self PUNCTUATION whatever")
	expectCode(t, frames, time.Second, 514)

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_SetBadSyntax: SET with <3 args yields canonical 510
// ERR MISSING PARAMETER.
func TestSession_SetBadSyntax(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine("SET")
	expectCode(t, frames, time.Second, 510)

	f.sendLine("SET self")
	expectCode(t, frames, time.Second, 510)

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_GetMissingParameter: GET without args yields canonical 510.
func TestSession_GetMissingParameter(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine("GET")
	expectCode(t, frames, time.Second, 510)

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_GetUnknownParameter: GET XYZ yields canonical 514.
func TestSession_GetUnknownParameter(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine("GET NOPE")
	expectCode(t, frames, time.Second, 514)

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_ListVerbsV2 asserts the Phase 4.4 LIST behaviour: OUTPUT_MODULES /
// MODULES → 250, LANGUAGES → 247, SYNTHESIS_VOICES → 249, all sourced from the
// engine directory's catalog. VOICES (the sd symbolic voice-type list) stays a
// 500 stub (voicego has no symbolic-voice mapping).
func TestSession_ListVerbsV2(t *testing.T) {
	cases := []struct {
		verb string
		code int
	}{
		{"LIST OUTPUT_MODULES", 250},
		{"LIST MODULES", 250},
		{"LIST LANGUAGES", 247},
		{"LIST SYNTHESIS_VOICES", 249},
		// LIST VOICES now returns the 8-entry symbolic voice type set
		// (MALE1..FEMALE3, CHILD_MALE, CHILD_FEMALE), wire-compatible with
		// upstream speech-dispatcher (verified 2026-06-05). Previously
		// returned 500 ERR NOT IMPLEMENTED, which Orca hid as a single
		// "male" placeholder in the Voice type dropdown.
		{"LIST VOICES", 249},
	}
	for _, tc := range cases {
		t.Run(tc.verb, func(t *testing.T) {
			f := newSessionFixture(t, defaultSettings())
			done := f.startSessionLoop()
			frames := f.readFrames(t.Context())

			f.sendLine(tc.verb)
			expectCode(t, frames, time.Second, tc.code)

			f.sendLine("QUIT")
			expectCode(t, frames, time.Second, 231)
			waitClosed(t, done, time.Second)
		})
	}
}

// TestSession_ListBadArg: unknown LIST argument yields canonical 514; bare
// LIST yields canonical 510.
func TestSession_ListBadArg(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine("LIST GARBAGE")
	expectCode(t, frames, time.Second, 514)
	f.sendLine("LIST")
	expectCode(t, frames, time.Second, 510)

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_BlockBeginEnd asserts BLOCK BEGIN/END emit the documented
// 260/261 acks.
func TestSession_BlockBeginEnd(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine("BLOCK BEGIN")
	expectCode(t, frames, time.Second, 260)
	f.sendLine("BLOCK END")
	expectCode(t, frames, time.Second, 261)
	f.sendLine("BLOCK")
	expectCode(t, frames, time.Second, 510)
	f.sendLine("BLOCK whatever")
	expectCode(t, frames, time.Second, 514)

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_PauseResumeAcks: PAUSE/RESUME acknowledge 211/212 immediately
// (the real pause-state, events and ordering tests live in pause_test.go).
func TestSession_PauseResumeAcks(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine("PAUSE self")
	expectCode(t, frames, time.Second, 211)
	f.sendLine("RESUME self")
	expectCode(t, frames, time.Second, 212)

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_HistoryStub: every HISTORY sub-form OTHER THAN GET CLIENT_ID
// answers canonical 380 ERR NOT YET IMPLEMENTED; malformed forms (bare verb /
// GET without sub-verb) answer 510 ERR MISSING PARAMETER.
func TestSession_HistoryStub(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine("HISTORY GET LAST")
	expectCode(t, frames, time.Second, 380)
	f.sendLine("HISTORY GET CLIENT_LIST")
	expectCode(t, frames, time.Second, 380)
	f.sendLine("HISTORY SORT ASC TIME")
	expectCode(t, frames, time.Second, 380)
	f.sendLine("HISTORY") // bare verb, no sub-form
	expectCode(t, frames, time.Second, 510)
	f.sendLine("HISTORY GET") // GET without sub-verb
	expectCode(t, frames, time.Second, 510)

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_HistoryGetClientIDWireFormat asserts the v2.0.1 HISTORY GET
// CLIENT_ID handler emits the upstream-byte-stable two-line reply:
//
//	245-<client_id>
//	245 OK CLIENT ID SENT
//
// This is the load-bearing handshake step the speech-dispatcher Python
// library (SSIPClient._initialize_connection) reads as int(data[0]). The
// continuation line MUST carry the decimal integer client_id, and the
// terminator MUST be the literal "OK CLIENT ID SENT" so libspeechd's
// regex-free parse path lands. The reply code MUST be 245 (matches sd's
// msg.h C_OK_CLIENT_ID — the FROZEN wire).
func TestSession_HistoryGetClientIDWireFormat(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	// Mirror the speechd Python init sequence: SET CLIENT_NAME first,
	// then HISTORY GET CLIENT_ID. The CLIENT_NAME ack is the 208 we
	// drain so the next 245 is unambiguous on the channel.
	f.sendLine("SET self CLIENT_NAME unknown:test:default")
	expectCode(t, frames, time.Second, 208)

	f.sendLine("HISTORY GET CLIENT_ID")
	fr := expectCode(t, frames, time.Second, 245)
	if len(fr.body) != 2 {
		t.Fatalf("HISTORY GET CLIENT_ID: want 2 body lines, got %d: %v", len(fr.body), fr.body)
	}
	if fr.body[1] != "OK CLIENT ID SENT" {
		t.Fatalf("HISTORY GET CLIENT_ID terminator: want %q, got %q", "OK CLIENT ID SENT", fr.body[1])
	}
	cid, err := strconv.Atoi(fr.body[0])
	if err != nil {
		t.Fatalf("HISTORY GET CLIENT_ID data line %q is not an integer: %v", fr.body[0], err)
	}
	if cid <= 0 {
		t.Fatalf("HISTORY GET CLIENT_ID: want positive client id, got %d", cid)
	}

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_HistoryGetClientIDIdempotent: two HISTORY GET CLIENT_ID
// calls within the SAME session MUST return the same client_id (the
// session's stable identity). Some speechd clients (notably gnome-orca
// 49+ when reconnecting) re-issue the call after a transient reconnect
// and would mis-route notifications if the id changed mid-session.
func TestSession_HistoryGetClientIDIdempotent(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine("HISTORY GET CLIENT_ID")
	fr1 := expectCode(t, frames, time.Second, 245)
	f.sendLine("HISTORY GET CLIENT_ID")
	fr2 := expectCode(t, frames, time.Second, 245)

	if len(fr1.body) < 1 || len(fr2.body) < 1 {
		t.Fatalf("HISTORY GET CLIENT_ID idempotence: short body fr1=%v fr2=%v", fr1.body, fr2.body)
	}
	if fr1.body[0] != fr2.body[0] {
		t.Fatalf("HISTORY GET CLIENT_ID idempotence: id changed between calls: %q vs %q",
			fr1.body[0], fr2.body[0])
	}

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_HistoryGetClientIDUniquePerSession: two DIFFERENT sessions
// MUST receive DIFFERENT client_ids. This is what makes the id usable
// as the dispatcher key in 7xx events. The fixture's Server uses one
// shared types.AtomicIDSource so the second session's id is strictly
// greater than the first.
func TestSession_HistoryGetClientIDUniquePerSession(t *testing.T) {
	// Two fixtures share no Server, so we instead build two sessions
	// against the SAME Server via the existing fixture helper, then
	// drive them in turn on the writer. Easier: just spin up the
	// fixture twice — the AtomicIDSource lives at process scope through
	// types.NewAtomicIDSource per Server, so we instead extract id from
	// two sessions under the SAME server.
	srvDefaults := defaultSettings()

	// First session.
	f1 := newSessionFixture(t, srvDefaults)
	d1 := f1.startSessionLoop()
	fr1ch := f1.readFrames(t.Context())
	f1.sendLine("HISTORY GET CLIENT_ID")
	fr1 := expectCode(t, fr1ch, time.Second, 245)

	// Second session against the SAME Server — reuse the dispatcher
	// + IDSource by routing through newSession against f1.srv.
	clientConn, serverConn := net.Pipe()
	sessCtx, sessCancel := context.WithCancel(t.Context())
	sess2 := newSession(sessCtx, sessCancel, transport.WrapConn(serverConn), f1.srv, 0)
	t.Cleanup(func() { _ = clientConn.Close() })
	d2 := make(chan struct{})
	go func() { defer close(d2); sess2.run() }()
	f2 := &sessionFixture{t: t, srv: f1.srv, sess: sess2, client: clientConn, cancel: sessCancel}
	fr2ch := f2.readFrames(t.Context())
	if _, err := io.WriteString(clientConn, "HISTORY GET CLIENT_ID\r\n"); err != nil {
		t.Fatalf("write sess2: %v", err)
	}
	fr2 := expectCode(t, fr2ch, time.Second, 245)

	if len(fr1.body) < 1 || len(fr2.body) < 1 {
		t.Fatalf("HISTORY GET CLIENT_ID per-session: short body fr1=%v fr2=%v", fr1.body, fr2.body)
	}
	if fr1.body[0] == fr2.body[0] {
		t.Fatalf("HISTORY GET CLIENT_ID per-session: ids collided %q == %q",
			fr1.body[0], fr2.body[0])
	}

	// Shut both sessions down cleanly.
	f1.sendLine("QUIT")
	expectCode(t, fr1ch, time.Second, 231)
	if _, err := io.WriteString(clientConn, "QUIT\r\n"); err != nil {
		t.Fatalf("write sess2 QUIT: %v", err)
	}
	expectCode(t, fr2ch, time.Second, 231)
	waitClosed(t, d1, time.Second)
	waitClosed(t, d2, time.Second)
}

// TestSession_UnknownVerb: any unknown verb returns canonical 500
// ERR INVALID COMMAND (legacy 420).
func TestSession_UnknownVerb(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine("FROBNICATE")
	expectCode(t, frames, time.Second, 500)

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_EmptyLineSkipped: an empty input line is ignored, not
// turned into a 4xx (matches session.run's len==0 fast path).
func TestSession_EmptyLineSkipped(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	// Two blank lines, then HELLO. Only HELLO's reply should arrive.
	if _, err := io.WriteString(f.client, "\r\n\r\nHELLO\r\n"); err != nil {
		t.Fatalf("write: %v", err)
	}
	expectCode(t, frames, time.Second, 200)

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_SpeakHappyPath: SPEAK gets a 230 ack, a 225 OK MESSAGE
// QUEUED with the message id on a continuation line, then a 701 BEGIN
// and 702 END event from the (no-op) fake engine.
func TestSession_SpeakHappyPath(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())
	f.subscribeAll(t, frames)

	f.sendSpeak("hello world")
	expectCode(t, frames, time.Second, 230)
	queued := expectCode(t, frames, time.Second, 225)
	if len(queued.body) < 2 {
		t.Fatalf("225 frame body=%v want id continuation + final", queued.body)
	}
	if _, err := strconv.Atoi(queued.body[0]); err != nil {
		t.Fatalf("225 id line=%q not numeric: %v", queued.body[0], err)
	}
	expectCode(t, frames, 2*time.Second, 701)
	expectCode(t, frames, 2*time.Second, 702)

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_CharVerbBadSyntax: CHAR/KEY/SOUND_ICON with no arg → canonical 510.
func TestSession_CharVerbBadSyntax(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	for _, verb := range []string{"CHAR", "KEY", "SOUND_ICON"} {
		f.sendLine(verb)
		expectCode(t, frames, time.Second, 510)
	}

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_CharVerbForcesPlainText asserts the SSML lane override for
// CHAR/KEY/SOUND_ICON (owner per-char silence fix, 2026-06-09). Voicego-orca
// sets SSML_MODE on for the whole session because SPEAK ships a real <speak>
// envelope; CHAR/KEY/SOUND_ICON each ship a SINGLE RAW token instead, which
// strict-SSML engines (RHVoice's RHVoice_new_message with message_type=ssml)
// reject as malformed → silent BEGIN/END. The session layer must therefore
// dispatch CHAR/KEY/SOUND_ICON with Ssml=false regardless of the session
// SSML_MODE so the engine always sees a synthesizable token. SPEAK in the same
// session must STILL honour SSML_MODE=on so a genuine SSML envelope reaches
// the engine intact.
func TestSession_CharVerbForcesPlainText(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())
	f.subscribeAll(t, frames)

	// HELLO + arm SSML_MODE on for the session, exactly as voicego-orca does
	// at connect time (factory.py: set_data_mode(speechd.DataMode.SSML)).
	f.sendLine("HELLO")
	expectCode(t, frames, time.Second, 200)
	f.sendLine("SET self SSML_MODE on")
	expectCode(t, frames, time.Second, 219)

	// Case 1: CHAR must dispatch with Ssml=false.
	f.sendLine("CHAR a")
	expectCode(t, frames, time.Second, 225)
	got := f.waitSynthSeen(t, 1, 2*time.Second)
	if got.GetSsml() {
		t.Fatalf("CHAR under SSML_MODE=on: SynthRequest.Ssml=true, want false (per-char silence fix)")
	}
	if got.GetText() != "a" {
		t.Fatalf("CHAR text=%q want %q", got.GetText(), "a")
	}
	// Drain the engine's 701/702 events so they don't bleed into the next
	// expectCode for the SPEAK assertion below.
	expectCode(t, frames, 2*time.Second, 701)
	expectCode(t, frames, 2*time.Second, 702)

	// Case 2: SPEAK in the same session MUST still honour SSML_MODE=on so a
	// genuine <speak> envelope reaches the engine intact.
	f.sendSpeak("<speak>hello</speak>")
	expectCode(t, frames, time.Second, 230)
	expectCode(t, frames, time.Second, 225)
	got = f.waitSynthSeen(t, 2, 2*time.Second)
	if !got.GetSsml() {
		t.Fatalf("SPEAK under SSML_MODE=on: SynthRequest.Ssml=false, want true (SSML mode must still apply to genuine SPEAK)")
	}
	expectCode(t, frames, 2*time.Second, 701)
	expectCode(t, frames, 2*time.Second, 702)

	// Case 3: KEY follows the same plain-text rule as CHAR (libspeechd's
	// key() also routes to the SSIP KEY verb).
	f.sendLine("KEY Return")
	expectCode(t, frames, time.Second, 225)
	got = f.waitSynthSeen(t, 3, 2*time.Second)
	if got.GetSsml() {
		t.Fatalf("KEY under SSML_MODE=on: SynthRequest.Ssml=true, want false")
	}
	expectCode(t, frames, 2*time.Second, 701)
	expectCode(t, frames, 2*time.Second, 702)

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_CancelNoOp: CANCEL self with no in-flight message — the
// session must still ack 213 and the dispatcher call must not deadlock.
func TestSession_CancelNoOp(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine("CANCEL self")
	expectCode(t, frames, time.Second, 213)
	f.sendLine("CANCEL all")
	expectCode(t, frames, time.Second, 213)
	f.sendLine("CANCEL")
	expectCode(t, frames, time.Second, 213)
	// ADR-0002 §2.3 follows upstream grammar: unknown tokens are a parameter
	// error and numeric <= 0 is id-not-exist (a numeric argument is a client
	// UID, never a message id).
	f.sendLine("CANCEL whatever")
	expectCode(t, frames, time.Second, 514)
	f.sendLine("CANCEL 0")
	expectCode(t, frames, time.Second, 406)
	f.sendLine("STOP whatever")
	expectCode(t, frames, time.Second, 514)
	f.sendLine("STOP 0")
	expectCode(t, frames, time.Second, 406)

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_StopAck: STOP self emits the standard 210 ack.
func TestSession_StopAck(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine("STOP self")
	expectCode(t, frames, time.Second, 210)

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_ConnectionCloseTriggersCancelClient asserts that when the
// client closes its half of the pipe (without a clean QUIT), the
// session goroutine runs cleanup which MUST call
// dispatcher.CancelClient. The recording happens via the engine fake's
// Synthesize cancellation signal — we enqueue a long-running SPEAK,
// then drop the client, and assert the engine's in-flight context fires.
func TestSession_ConnectionCloseTriggersCancelClient(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	// Pre-arm the plugin stream with a single chunk gated on release so the
	// SPEAK request is in-flight (parked inside the gRPC stream, before any
	// chunk) when the client closes. v2 emits 701 BEGIN on the first chunk
	// (§2.4), which never arrives because the gate is never released — so the
	// trace is 230/225 then the cancel after close.
	client := getTestClient(t, f.dispatcher)
	client.gate.gate(true)
	defer client.gate.releaseAll()

	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendSpeak("a")
	expectCode(t, frames, time.Second, 230)
	expectCode(t, frames, time.Second, 225)
	// Wait until the worker has actually called Synthesize (the stream is
	// in-flight, parked on the gate) so CancelClient cancels a LIVE stream
	// rather than a queued request.
	deadline := time.Now().Add(2 * time.Second)
	for client.synthCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	// Drop the client side. The session reader returns, cleanup runs and calls
	// dispatcher.CancelClient(s.id); the plugin stream's in-flight ctx fires.
	if err := f.client.Close(); err != nil {
		t.Fatalf("close client: %v", err)
	}
	waitClosed(t, done, 2*time.Second)

	if !client.waitForCancel(2 * time.Second) {
		t.Fatalf("plugin stream ctx did not cancel after client close")
	}
}

// TestSession_UnownedEventDropped: an event for a MessageID the session
// doesn't track must not produce a writer panic or an SSIP frame. We
// simulate by closing the writer, then invoking the EventSink methods
// directly — the enqueueWrite gate must drop silently.
func TestSession_UnownedEventDropped(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()

	// Send HELLO so the session is up and the writer is running.
	f.sendLine("HELLO")
	frames := f.readFrames(t.Context())
	expectCode(t, frames, time.Second, 200)

	// Close the client; cleanup will close the writer.
	if err := f.client.Close(); err != nil {
		t.Fatalf("close client: %v", err)
	}
	waitClosed(t, done, 2*time.Second)

	// Now fire EventSink methods. None should panic. None should hang.
	// takeActive returns false (activeMsgs is nil after cleanup), so
	// OnEnd / OnCancel / OnError early-out. OnBegin and OnIndexMark
	// bypass takeActive — they hit enqueueWrite which select-default
	// returns on the closed writeClose gate.
	f.sess.OnBegin(123)
	f.sess.OnEnd(123)
	f.sess.OnCancel(123)
	f.sess.OnIndexMark(123, "mark")
	f.sess.OnError(123, errors.New("ignored"))
}

// TestSession_WriterDrainsOnClose enqueues N replies, sends QUIT (which
// terminates the read loop), and asserts every reply reaches the wire
// before the conn closes. Validates the writer's drain-on-close pattern.
func TestSession_WriterDrainsOnClose(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()

	frames := f.readFrames(t.Context())

	const n = 8
	for i := 0; i < n; i++ {
		f.sendLine("HELLO")
	}
	for i := 0; i < n; i++ {
		expectCode(t, frames, time.Second, 200)
	}

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_QuotedClientName covers SSIP-style "double-quoted" SET
// values — the unquote helper strips a single surrounding pair.
func TestSession_QuotedClientName(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine(`SET self CLIENT_NAME "orca:main:reader"`)
	expectCode(t, frames, time.Second, 208)

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_OutputModuleUnknownIsRejected312: v2.0.2 BREAKING change. SET
// OUTPUT_MODULE on a name that the EngineDirectory does NOT list is refused
// AT SET TIME with canonical 312 ERR COULDN'T SET OUTPUT MODULE (legacy 422
// under reply_code_profile = "legacy"). Prior to
// v2.0.2 voicegod replied 216 INSTANTLY and surfaced the failure as 502 at
// SPEAK time — owner-friendly for "lazy engine warming up", but catastrophic
// for a blind operator who fat-fingered an obsolete name (e.g. legacy
// 'espeakng' after the v2.0.2 rename) because the misconfiguration hid until
// the very moment speech was needed. The session's engine selection is NOT
// updated and no SPEAK ever reaches the dispatcher.
func TestSession_OutputModuleUnknownIsRejected312(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine("SET self OUTPUT_MODULE notreal")
	fr := expectCode(t, frames, time.Second, 312)
	// The 312 reply MUST embed the offending name verbatim and the
	// comma-separated known-engines hint so a blind operator reading the
	// raw SSIP wire (or journald via spd-say) gets actionable diagnosis.
	if len(fr.body) == 0 {
		t.Fatalf("312 reply body empty; want it to embed the unknown name + hint")
	}
	body := fr.body[len(fr.body)-1]
	if !strings.Contains(body, `"notreal"`) {
		t.Errorf("312 reply must quote the unknown name; got %q", body)
	}
	if !strings.Contains(body, "fake") {
		t.Errorf("312 reply must include the known-engines hint (fake); got %q", body)
	}

	// The session's engine selection MUST NOT have been written: a follow-up
	// GET OUTPUT_MODULE reports the inherited default ("fake" via the
	// fixture defaults), not "notreal".
	f.sendLine("GET OUTPUT_MODULE")
	got := expectCode(t, frames, time.Second, 251)
	if len(got.body) < 1 || got.body[0] == "notreal" {
		t.Errorf("GET OUTPUT_MODULE leaked the rejected name; body=%v", got.body)
	}

	// The directory's KickSpawn MUST NOT have been called for an unknown
	// engine — surfacing the bad name at SET time means no background spawn
	// is ever scheduled for it.
	for _, k := range f.dir.kicks() {
		if k == "notreal" {
			t.Errorf("KickSpawn fired for an unknown engine; kicks=%v", f.dir.kicks())
		}
	}

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_SetOutputModuleKicksSpawn: SET OUTPUT_MODULE on a KNOWN engine
// replies 216 instantly AND kicks a background spawn for it (the #2 ruling /
// §3.1) so the cold start overlaps the gap before the first SPEAK. v2.0.2
// narrows this contract to KNOWN names only — see TestSession_OutputModule
// UnknownIsRejected422 for the rejection path.
func TestSession_SetOutputModuleKicksSpawn(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	// "fake" is the lone managed engine the fixture's fakeEngineDir reports.
	f.sendLine("SET self OUTPUT_MODULE fake")
	expectCode(t, frames, time.Second, 216)
	// The directory's KickSpawn was called for the selected engine.
	kicked := false
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		for _, k := range f.dir.kicks() {
			if k == "fake" {
				kicked = true
			}
		}
		if kicked {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !kicked {
		t.Fatalf("SET OUTPUT_MODULE did not KickSpawn the engine; kicks=%v", f.dir.kicks())
	}

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_SetOutputModuleDefaultAlias covers stock Orca 48.1 with
// --speech-system speechdispatcherfactory: speechServerInfo=['Default
// Synthesizer','default'] makes Orca send SET OUTPUT_MODULE default against
// any server whose GET OUTPUT_MODULE differs from "default". Upstream
// speech-dispatcher accepts the name and falls back to the configured default
// output module at SPEAK time; voicego maps the "default" sentinel to the
// deferred default lookup (clears the pin) unless a real engine is literally
// named "default". The unknown-module fail-fast path stays intact.
func TestSession_SetOutputModuleDefaultAlias(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.router.allowEngine("alt")
	f.dir.names = []string{"fake", "alt"}
	f.dir.cats["alt"] = EngineCatalogSnapshot{
		Languages:     []*enginev1.Language{{Code: "en", Name: "English"}},
		Voices:        []*enginev1.Voice{{Name: "altvoice", Language: "en", Gender: "female"}},
		ProtocolMinor: enginev1.ProtocolMinor,
		Caps:          fakeCapabilities(),
	}
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	// Pin a non-default engine first so the reset is observable.
	f.sendLine("SET self OUTPUT_MODULE alt")
	expectCode(t, frames, time.Second, 216)
	f.sendLine("GET OUTPUT_MODULE")
	fr := expectCode(t, frames, time.Second, 251)
	if len(fr.body) < 1 || fr.body[0] != "alt" {
		t.Fatalf("GET OUTPUT_MODULE after SET alt: body=%v; want [\"alt\"]", fr.body)
	}

	// Orca's default synthesizer sentinel succeeds and resets to the
	// configured default engine ("fake" via defaults).
	f.sendLine("SET self OUTPUT_MODULE default")
	expectCode(t, frames, time.Second, 216)
	f.sendLine("GET OUTPUT_MODULE")
	fr = expectCode(t, frames, time.Second, 251)
	if len(fr.body) < 1 || fr.body[0] != "fake" {
		t.Fatalf("GET OUTPUT_MODULE after SET default: body=%v; want [\"fake\"]", fr.body)
	}

	// The reset also warms the configured default engine (like an explicit
	// SET of that engine name), not the previously pinned one.
	kicked := false
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		for _, k := range f.dir.kicks() {
			if k == "fake" {
				kicked = true
			}
		}
		if kicked {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !kicked {
		t.Fatalf("SET OUTPUT_MODULE default did not KickSpawn the default engine; kicks=%v", f.dir.kicks())
	}

	// SPEAK after the reset routes to the configured default engine.
	f.sendSpeak("hello")
	expectCode(t, frames, time.Second, 230)
	expectCode(t, frames, time.Second, 225)
	f.waitSynthSeen(t, 1, 2*time.Second)
	if got := f.router.lastEngineSeen(); got != "fake" {
		t.Errorf("SPEAK after SET default routed to engine=%q; want configured default %q", got, "fake")
	}

	// Unknown module names remain fail-fast at SET time (312) and do not
	// disturb the reset selection.
	f.sendLine("SET self OUTPUT_MODULE notreal")
	fr = expectCode(t, frames, time.Second, 312)
	if len(fr.body) == 0 || !strings.Contains(fr.body[len(fr.body)-1], `"notreal"`) {
		t.Errorf("312 reply must quote the unknown module; body=%v", fr.body)
	}
	f.sendLine("GET OUTPUT_MODULE")
	fr = expectCode(t, frames, time.Second, 251)
	if len(fr.body) < 1 || fr.body[0] != "fake" {
		t.Errorf("rejected SET polluted selection after default reset; body=%v; want [\"fake\"]", fr.body)
	}

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_SetOutputModuleDefaultRealEngine preserves existing behavior
// when a real configured engine is literally named "default": the name
// selects that engine instead of acting as the default-module sentinel.
func TestSession_SetOutputModuleDefaultRealEngine(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.router.allowEngine("default")
	f.dir.names = []string{"fake", "default"}
	f.dir.cats["default"] = EngineCatalogSnapshot{
		Languages:     []*enginev1.Language{{Code: "en", Name: "English"}},
		Voices:        []*enginev1.Voice{{Name: "default", Language: "en", Gender: "male"}},
		ProtocolMinor: enginev1.ProtocolMinor,
		Caps:          fakeCapabilities(),
	}
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine("SET self OUTPUT_MODULE default")
	expectCode(t, frames, time.Second, 216)
	f.sendLine("GET OUTPUT_MODULE")
	fr := expectCode(t, frames, time.Second, 251)
	if len(fr.body) < 1 || fr.body[0] != "default" {
		t.Fatalf("GET OUTPUT_MODULE with real 'default' engine: body=%v; want [\"default\"]", fr.body)
	}

	f.sendSpeak("hello")
	expectCode(t, frames, time.Second, 230)
	expectCode(t, frames, time.Second, 225)
	f.waitSynthSeen(t, 1, 2*time.Second)
	if got := f.router.lastEngineSeen(); got != "default" {
		t.Errorf("SPEAK routed to engine=%q; want real engine %q", got, "default")
	}

	kicked := false
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		for _, k := range f.dir.kicks() {
			if k == "default" {
				kicked = true
			}
		}
		if kicked {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !kicked {
		t.Fatalf("SET OUTPUT_MODULE default did not KickSpawn the real 'default' engine; kicks=%v", f.dir.kicks())
	}

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// waitSynthSeen polls the fakeSynthClient until at least n Synthesize calls
// have landed (the dispatcher worker invokes Synthesize asynchronously). It
// returns the captured SynthRequest from the most recent call. Fatals the test
// on timeout — a missed Synthesize means the SET → SPEAK resolution chain
// broke and the engine name resolution under test never reached the router.
func (f *sessionFixture) waitSynthSeen(t *testing.T, want int, timeout time.Duration) *enginev1.SynthRequest {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if f.router.client.synthCount() >= want {
			return f.router.client.lastSynthReq()
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("waitSynthSeen: synthCount never reached %d (got %d)", want, f.router.client.synthCount())
	return nil
}

// TestSession_NoSetOutputModule_SpeakUsesDefaults — v2.0.2 amend Scenario 1.
// A session that never SETs OUTPUT_MODULE must still SPEAK; the enqueueSpeak
// fallback chain resolves an empty session.engineName to defaults.Engine (and
// the unset Language / Voice fall through to defaults.Language / defaults.Voice
// the same way). This verifies the "no SET before SPEAK" path is supported —
// the same enqueueSpeak fallback path that the empty-string deferred-lookup
// (Scenario 2) relies on after a SET OUTPUT_MODULE "".
func TestSession_NoSetOutputModule_SpeakUsesDefaults(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine(`SET self CLIENT_NAME "orca:main:reader"`)
	expectCode(t, frames, time.Second, 208)

	f.sendSpeak("hello")
	expectCode(t, frames, time.Second, 230)
	expectCode(t, frames, time.Second, 225)

	req := f.waitSynthSeen(t, 1, 2*time.Second)
	if got := f.router.lastEngineSeen(); got != "fake" {
		t.Errorf("router saw engine=%q; want defaults.Engine=%q", got, "fake")
	}
	if got := req.GetLanguage(); got != "en" {
		t.Errorf("SynthRequest.Language=%q; want defaults.Language=%q", got, "en")
	}
	if got := req.GetVoice(); got != "default" {
		t.Errorf("SynthRequest.Voice=%q; want defaults.Voice=%q", got, "default")
	}

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_SetOutputModuleEmpty_IsDeferredLookup — v2.0.2 amend Scenario 2,
// the bug the empty-string fix addresses. Pre-fix, SET OUTPUT_MODULE "" hit
// isKnownEngineName (which returns false on empty) and replied 422, breaking
// speech-dispatcher's deferred-lookup semantics that voicego-orca's "reset to
// default engine" path relies on. The fix re-introduces the empty-value bypass
// at the handler level so SET OUTPUT_MODULE "" replies 216, clears engineName,
// and the next SPEAK resolves through enqueueSpeak's defaults.Engine fallback.
func TestSession_SetOutputModuleEmpty_IsDeferredLookup(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine(`SET self CLIENT_NAME "orca:main:reader"`)
	expectCode(t, frames, time.Second, 208)

	// SET OUTPUT_MODULE with an empty value — speech-dispatcher's deferred
	// lookup. Must reply 216, NOT 312.
	f.sendLine(`SET self OUTPUT_MODULE ""`)
	expectCode(t, frames, time.Second, 216)

	// GET reports the EFFECTIVE engine (defaults.Engine = "fake"), never an
	// empty continuation (Orca cycle_synthesizer skips empty modules).
	f.sendLine("GET OUTPUT_MODULE")
	fr := expectCode(t, frames, time.Second, 251)
	if len(fr.body) < 1 || fr.body[0] != "fake" {
		t.Errorf("GET OUTPUT_MODULE after SET empty: body=%v; want [\"fake\"]", fr.body)
	}

	// SPEAK falls through the defaults chain (engineName == "" →
	// defaults.Engine == "fake").
	f.sendSpeak("hello")
	expectCode(t, frames, time.Second, 230)
	expectCode(t, frames, time.Second, 225)

	req := f.waitSynthSeen(t, 1, 2*time.Second)
	if got := f.router.lastEngineSeen(); got != "fake" {
		t.Errorf("router saw engine=%q after deferred lookup; want defaults.Engine=%q", got, "fake")
	}
	if got := req.GetLanguage(); got != "en" {
		t.Errorf("SynthRequest.Language=%q; want defaults.Language=%q", got, "en")
	}
	if got := req.GetVoice(); got != "default" {
		t.Errorf("SynthRequest.Voice=%q; want defaults.Voice=%q", got, "default")
	}

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_SetOutputModuleKnown_SpeakUsesEngineDefaults — v2.0.2 amend
// Scenario 3. A SET OUTPUT_MODULE to a KNOWN engine ("fake" in the fixture)
// pins the session's engineName; a subsequent SPEAK without LANGUAGE / VOICE
// resolves those from defaults at SPEAK time. The engine pin survives the
// enqueueSpeak path; only an empty engineName triggers the defaults.Engine
// fallback (which Scenarios 1+2 cover).
func TestSession_SetOutputModuleKnown_SpeakUsesEngineDefaults(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine(`SET self CLIENT_NAME "orca:main:reader"`)
	expectCode(t, frames, time.Second, 208)

	// "fake" is the lone managed engine in the fixture.
	f.sendLine("SET self OUTPUT_MODULE fake")
	expectCode(t, frames, time.Second, 216)

	f.sendLine("GET OUTPUT_MODULE")
	fr := expectCode(t, frames, time.Second, 251)
	if len(fr.body) < 1 || fr.body[0] != "fake" {
		t.Errorf("GET OUTPUT_MODULE after SET fake: body=%v; want [\"fake\"]", fr.body)
	}

	// SPEAK without setting LANGUAGE or VOICE — they fall through to defaults.
	f.sendSpeak("hello")
	expectCode(t, frames, time.Second, 230)
	expectCode(t, frames, time.Second, 225)

	req := f.waitSynthSeen(t, 1, 2*time.Second)
	if got := f.router.lastEngineSeen(); got != "fake" {
		t.Errorf("router saw engine=%q; want %q (the pinned engine)", got, "fake")
	}
	if got := req.GetLanguage(); got != "en" {
		t.Errorf("SynthRequest.Language=%q; want defaults.Language=%q", got, "en")
	}
	if got := req.GetVoice(); got != "default" {
		t.Errorf("SynthRequest.Voice=%q; want defaults.Voice=%q", got, "default")
	}

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_SetOutputModuleUnknown_SubsequentSpeakUsesPriorSelection —
// v2.0.2 amend Scenario 4. A rejected SET OUTPUT_MODULE MUST NOT pollute
// engineName: a prior KNOWN selection survives a 422 on the next SET, and
// the subsequent SPEAK reaches the dispatcher with the prior name (NOT the
// rejected one, NOT the defaults fallback). This is the load-bearing
// invariant the v2.0.2 narrowing depends on — "fail-fast on SET" without
// trampling session state means a blind operator who fat-fingered one bad
// name can recover by setting a good one, and the still-pinned good
// selection from before the typo continues to drive SPEAK.
func TestSession_SetOutputModuleUnknown_SubsequentSpeakUsesPriorSelection(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine(`SET self CLIENT_NAME "orca:main:reader"`)
	expectCode(t, frames, time.Second, 208)

	// Pin a known engine first.
	f.sendLine("SET self OUTPUT_MODULE fake")
	expectCode(t, frames, time.Second, 216)

	// Now try an unknown name — must be refused with canonical 312
	// ERR COULDN'T SET OUTPUT MODULE (legacy 422).
	f.sendLine("SET self OUTPUT_MODULE nonexistent")
	fr := expectCode(t, frames, time.Second, 312)
	if len(fr.body) == 0 {
		t.Fatalf("312 reply body empty; want it to embed the unknown name + hint")
	}
	body := fr.body[len(fr.body)-1]
	if !strings.Contains(body, `"nonexistent"`) {
		t.Errorf("312 reply must quote the rejected name; got %q", body)
	}
	if !strings.Contains(body, "fake") {
		t.Errorf("312 reply must include the known-engines hint (fake); got %q", body)
	}

	// The prior pin survives — GET must still report "fake", NOT
	// "nonexistent", NOT empty.
	f.sendLine("GET OUTPUT_MODULE")
	got := expectCode(t, frames, time.Second, 251)
	if len(got.body) < 1 || got.body[0] != "fake" {
		t.Errorf("rejected SET polluted engineName; GET OUTPUT_MODULE body=%v; want [\"fake\"]", got.body)
	}

	// SPEAK reaches the dispatcher with the prior selection.
	f.sendSpeak("hello")
	expectCode(t, frames, time.Second, 230)
	expectCode(t, frames, time.Second, 225)

	f.waitSynthSeen(t, 1, 2*time.Second)
	if seen := f.router.lastEngineSeen(); seen != "fake" {
		t.Errorf("router saw engine=%q; want %q (prior pin must survive rejected SET)", seen, "fake")
	}

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_V2_0_2_EspeakngRename is the v2.0.2 wire-level cut. With the
// engine directory exposing the canonical "espeak-ng" identifier (and NOT the
// pre-rename "espeakng"):
//
//  1. LIST OUTPUT_MODULES emits "espeak-ng" and MUST NOT emit "espeakng".
//  2. X-ENGINES emits "espeak-ng" (the §7.2 X- introspection family) and
//     MUST NOT emit "espeakng".
//  3. SET OUTPUT_MODULE espeak-ng succeeds with 216 OK.
//  4. SET OUTPUT_MODULE espeakng is refused at SET time with 422 — the
//     load-bearing change for blind-owner safety (a stale Orca config that
//     still says "espeakng" is surfaced immediately rather than at SPEAK).
//
// The directory is hand-built here (NOT the fixture default "fake") so the
// test is scoped to the rename's wire-visible surface.
func TestSession_V2_0_2_EspeakngRename(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	// Replace the fixture's "fake" directory with one whose sole engine is
	// the v2.0.2 canonical "espeak-ng". Anything matching the legacy
	// "espeakng" must be UNKNOWN.
	f.dir.names = []string{"espeak-ng"}
	f.dir.cats = map[string]EngineCatalogSnapshot{
		"espeak-ng": {
			Languages: []*enginev1.Language{{Code: "en", Name: "English"}},
			Voices:    []*enginev1.Voice{{Name: "default", Language: "en", Gender: "male"}},
		},
	}
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	// 1. LIST OUTPUT_MODULES emits the renamed identifier.
	f.sendLine("LIST OUTPUT_MODULES")
	fr := expectCode(t, frames, time.Second, 250)
	joined := strings.Join(fr.body, "\n")
	if !strings.Contains(joined, "espeak-ng") {
		t.Errorf("LIST OUTPUT_MODULES missing 'espeak-ng'; body=%v", fr.body)
	}
	// MUST NOT emit the pre-rename string. The naive substring check is
	// fine: "espeak-ng" contains hyphen so cannot be confused with "espeakng".
	for _, line := range fr.body {
		if strings.Contains(line, "espeakng") && !strings.Contains(line, "espeak-ng") {
			t.Errorf("LIST OUTPUT_MODULES leaked legacy 'espeakng' on line %q", line)
		}
	}

	// 2. X-ENGINES emits the renamed identifier.
	f.sendLine("X-ENGINES")
	fr = expectCode(t, frames, time.Second, 282)
	joined = strings.Join(fr.body, "\n")
	if !strings.Contains(joined, "espeak-ng") {
		t.Errorf("X-ENGINES missing 'espeak-ng'; body=%v", fr.body)
	}
	for _, line := range fr.body {
		if strings.Contains(line, "espeakng") && !strings.Contains(line, "espeak-ng") {
			t.Errorf("X-ENGINES leaked legacy 'espeakng' on line %q", line)
		}
	}

	// 3. SET OUTPUT_MODULE espeak-ng succeeds.
	f.sendLine("SET self OUTPUT_MODULE espeak-ng")
	expectCode(t, frames, time.Second, 216)

	// 4. SET OUTPUT_MODULE espeakng (legacy) is refused at SET time.
	f.sendLine("SET self OUTPUT_MODULE espeakng")
	fr = expectCode(t, frames, time.Second, 312)
	if len(fr.body) == 0 {
		t.Fatalf("312 reply body empty; want it to embed the unknown name + hint")
	}
	body := fr.body[len(fr.body)-1]
	if !strings.Contains(body, `"espeakng"`) {
		t.Errorf("312 reply must quote the legacy 'espeakng' name; got %q", body)
	}
	if !strings.Contains(body, "espeak-ng") {
		t.Errorf("312 reply must include 'espeak-ng' as a known-engines hint; got %q", body)
	}

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_SpeakDeadUsesCancelledEvent: a SPEAK routed to a DEAD engine
// surfaces the failure asynchronously after the 225 queue ack. On a text
// session the async failure is the 7xx-safe terminal 703 CANCELED event (a
// bare 5xx ERR reply would be mistaken for the next command's reply by
// libspeechd); binary sessions still receive the id-carrying 503
// ERR ENGINE_DEAD reply.
func TestSession_SpeakDeadUsesCancelledEvent(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	// Mark the engine DEAD so the worker's EnsureReady returns ErrEngineDead.
	f.router.dead = true

	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendSpeak("a")
	// Strict sequence: 230, then 225 BEFORE the worker's async 703 event.
	if fr := nextFrame(t, frames); fr.code != 230 {
		t.Fatalf("first frame = %d, want 230", fr.code)
	}
	if fr := nextFrame(t, frames); fr.code != 225 {
		t.Fatalf("frame after 230 = %d, want 225 before any event", fr.code)
	}
	event := nextFrame(t, frames)
	if event.code != 703 {
		t.Fatalf("frame after 225 = %d, want 703", event.code)
	}
	if len(event.body) < 3 || event.body[len(event.body)-1] != "CANCELED" {
		t.Fatalf("703 event body=%v, want CANCELED terminator", event.body)
	}

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_EnqueueShutdownSyncErrorNo225: when the dispatcher refuses a
// request (shutdown), SPEAK/CHAR get a synchronous 502 error reply with no 225
// queued and no async event.
func TestSession_EnqueueShutdownSyncErrorNo225(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer shutCancel()
	if err := f.dispatcher.Shutdown(shutCtx); err != nil {
		t.Fatalf("dispatcher.Shutdown: %v", err)
	}

	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendSpeak("a")
	if fr := nextFrame(t, frames); fr.code != 230 {
		t.Fatalf("SPEAK first frame = %d, want 230", fr.code)
	}
	fr := nextFrame(t, frames)
	if fr.code != 502 || !strings.Contains(strings.Join(fr.body, " "), "SERVER SHUTTING DOWN") {
		t.Fatalf("SPEAK reply = %d %v, want synchronous 502 ERR SERVER SHUTTING DOWN", fr.code, fr.body)
	}

	// CHAR shares the admission path: only the synchronous 502.
	f.sendLine("CHAR x")
	fr = nextFrame(t, frames)
	if fr.code != 502 || !strings.Contains(strings.Join(fr.body, " "), "SERVER SHUTTING DOWN") {
		t.Fatalf("CHAR reply = %d %v, want synchronous 502 ERR SERVER SHUTTING DOWN", fr.code, fr.body)
	}

	// No leftover 225/703 frame from either refusal.
	f.sendLine("HELLO")
	if fr := nextFrame(t, frames); fr.code != 200 {
		t.Fatalf("HELLO after refused enqueues = %d %v, want 200", fr.code, fr.body)
	}

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_NewValidation covers the constructor argument checks.
func TestSession_NewValidation(t *testing.T) {
	disp := mustNewDispatcher(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = disp.Shutdown(ctx)
	})

	okListeners := func() []Listener {
		return []Listener{NewListener(newSilentTransport(t), Policy{})}
	}

	cases := []struct {
		name       string
		transports []Listener
		disp       *dispatch.Dispatcher
		ids        types.IDSource
		wantErr    bool
	}{
		{"ok", okListeners(), disp, types.NewAtomicIDSource(), false},
		{"no-transports", nil, disp, types.NewAtomicIDSource(), true},
		{"nil-transport-elem", []Listener{{Plugin: nil}}, disp, types.NewAtomicIDSource(), true},
		{"nil-dispatcher", okListeners(), nil, types.NewAtomicIDSource(), true},
		{"nil-ids", okListeners(), disp, nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := New(t.Context(), tc.transports, tc.disp, tc.ids, nil, defaultSettings(), 0)
			if tc.wantErr && err == nil {
				t.Fatalf("want error, got nil")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

// waitClosed waits for ch to close within timeout.
func waitClosed(t *testing.T, ch <-chan struct{}, timeout time.Duration) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(timeout):
		t.Fatalf("waitClosed: timeout")
	}
}

// --- v2.0.3 catalog-aware fallback (Bug #5+#6) ---

// installFallbackCatalog rewrites the fixture's "fake" engine directory entry
// with a catalog that has multiple voices AND a plugin-reported DefaultVoice /
// DefaultLanguage, so the v2.0.3 catalog-aware fallback path has something to
// substitute. "alice" is the configured default; "bob" is another known voice;
// any other voice the client SETs is "unknown" and the fallback should rewrite
// it to "alice" before dispatch.
func (f *sessionFixture) installFallbackCatalog() {
	f.dir.cats["fake"] = EngineCatalogSnapshot{
		Languages: []*enginev1.Language{
			{Code: "en", Name: "English"},
			{Code: "ru", Name: "Russian"},
		},
		Voices: []*enginev1.Voice{
			{Name: "alice", Language: "en", Gender: "female"},
			{Name: "bob", Language: "en", Gender: "male"},
			{Name: "irina", Language: "ru", Gender: "female"},
		},
		DefaultVoice:    "alice",
		DefaultLanguage: "en",
	}
}

// TestSession_UnknownVoice_FallsBackToCatalogDefault verifies that a client
// SETting an unknown voice gets the plugin's catalog default substituted
// instead of being forwarded verbatim (which on a real rhvoice plugin would
// 502 — the real-Orca 2026-05-31 finding). The fake engine catalog has
// DefaultVoice="alice" and voices=[alice,bob,irina]; SET voice=charlie
// (not in catalog) → SPEAK reaches the dispatcher with voice="alice".
func TestSession_UnknownVoice_FallsBackToCatalogDefault(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.installFallbackCatalog()
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine(`SET self CLIENT_NAME "orca:main:reader"`)
	expectCode(t, frames, time.Second, 208)

	// SET an unknown voice — the SET itself succeeds (SSIP never validates
	// catalog at SET; SPEC_V2 §1.7 keeps engine-internal mapping plugin-side),
	// but the catalog-aware fallback at SPEAK time rewrites it to the plugin's
	// reported DefaultVoice.
	f.sendLine("SET self VOICE charlie")
	expectCode(t, frames, time.Second, 209)

	f.sendSpeak("hello")
	expectCode(t, frames, time.Second, 230)
	expectCode(t, frames, time.Second, 225)

	req := f.waitSynthSeen(t, 1, 2*time.Second)
	if got := req.GetVoice(); got != "alice" {
		t.Errorf("SynthRequest.Voice=%q; want %q (catalog default — Bug #5/#6 fallback)", got, "alice")
	}

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_UnknownLanguage_FallsBackToCatalogDefault is the language-axis
// counterpart: the plugin's catalog advertises DefaultLanguage="en", the client
// SETs LANGUAGE=de (not in catalog), and the fallback rewrites it to "en"
// before dispatch.
func TestSession_UnknownLanguage_FallsBackToCatalogDefault(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.installFallbackCatalog()
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine(`SET self CLIENT_NAME "orca:main:reader"`)
	expectCode(t, frames, time.Second, 208)

	// SET an unknown language. The SET succeeds; the catalog-aware fallback at
	// SPEAK time rewrites it to the plugin's reported DefaultLanguage.
	f.sendLine("SET self LANGUAGE de")
	expectCode(t, frames, time.Second, 201)

	f.sendSpeak("hello")
	expectCode(t, frames, time.Second, 230)
	expectCode(t, frames, time.Second, 225)

	req := f.waitSynthSeen(t, 1, 2*time.Second)
	if got := req.GetLanguage(); got != "en" {
		t.Errorf("SynthRequest.Language=%q; want %q (catalog default — Bug #6 fallback)", got, "en")
	}

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_KnownVoiceUnchanged is the sanity assertion that the fallback
// does NOT fire when the client's requested voice IS in the catalog — the
// fallback path must not rewrite legitimate selections. The catalog lists
// "alice" and "bob" with DefaultVoice="alice"; the client SETs voice="bob"
// (a valid pick that is NOT the default), and SPEAK must reach the
// dispatcher with voice="bob", NOT "alice".
func TestSession_KnownVoiceUnchanged(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.installFallbackCatalog()
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine(`SET self CLIENT_NAME "orca:main:reader"`)
	expectCode(t, frames, time.Second, 208)

	// SET a KNOWN-but-not-default voice. The fallback must leave it alone.
	f.sendLine("SET self VOICE bob")
	expectCode(t, frames, time.Second, 209)

	f.sendSpeak("hello")
	expectCode(t, frames, time.Second, 230)
	expectCode(t, frames, time.Second, 225)

	req := f.waitSynthSeen(t, 1, 2*time.Second)
	if got := req.GetVoice(); got != "bob" {
		t.Errorf("SynthRequest.Voice=%q; want %q (catalog-aware fallback must not rewrite a valid voice)", got, "bob")
	}

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// installPiperShapedCatalog mirrors the catalog shape that triggered the
// 2026-06 params-matrix bug on the piper plugin: the global DefaultVoice
// (en_US-amy-low) is in a DIFFERENT language than the secondary voice
// (ru_RU-denis-medium), and lang codes are the 5-letter "<lang>-<COUNTRY>"
// form piper synthesises from its .onnx.json sidecar (en-US / ru-RU). The
// SSIP client typically sends the bare 2-letter primary tag (LANGUAGE=ru),
// so this layout exercises every branch of the Fix #2 substitution tree.
func (f *sessionFixture) installPiperShapedCatalog() {
	voices := []*enginev1.Voice{
		{Name: "en_US-amy-low", Language: "en-US"},
		{Name: "ru_RU-denis-medium", Language: "ru-RU"},
	}
	f.dir.cats["fake"] = EngineCatalogSnapshot{
		Languages: []*enginev1.Language{
			{Code: "en-US", Name: "US"},
			{Code: "ru-RU", Name: "RU"},
		},
		Voices:             voices,
		DefaultVoice:       "en_US-amy-low",
		DefaultLanguage:    "en-US",
		DefaultVoiceByLang: testBuildDefaultVoiceByLang(voices),
	}
}

// installEspeakNgShapedCatalog mirrors the espeak-ng catalog shape that
// triggered the Fix #2 regression (the v2.0.4 hotfix, 2026-06-03). espeak-ng's
// voice catalogue uses display names like "Russian" / "English_(America)" and
// region-tagged lang codes like "ru" / "en-us" / "en-gb" — there is NO bare
// "en" code. With DefaultVoice="Russian" + DefaultLanguage="ru" (the owner's
// production config), a client request (voice="English", lang="en") would
// previously rewrite to (Russian, ru): the lang-stage saw hasLanguage("en")
// false and substituted "ru"; the voice-stage saw hasVoice("English",*) false
// AND defaultVoiceForLanguage("en") return "" (catalog has only "en-us"),
// dropping the SPEAK onto the global DefaultVoice.
//
// The hotfix populates DefaultVoiceByLang with BOTH the exact lang code AND
// its 2-letter primary tag so "en" hits the first English voice in catalogue
// order ("English_(America)").
func (f *sessionFixture) installEspeakNgShapedCatalog() {
	voices := []*enginev1.Voice{
		{Name: "Russian", Language: "ru", Gender: "male"},
		{Name: "English_(America)", Language: "en-us", Gender: "male"},
		{Name: "English_(Great_Britain)", Language: "en-gb", Gender: "male"},
	}
	f.dir.cats["fake"] = EngineCatalogSnapshot{
		Languages: []*enginev1.Language{
			{Code: "ru"},
			{Code: "en-us"},
			{Code: "en-gb"},
		},
		Voices:             voices,
		DefaultVoice:       "Russian",
		DefaultLanguage:    "ru",
		DefaultVoiceByLang: testBuildDefaultVoiceByLang(voices),
	}
}

// testBuildDefaultVoiceByLang mirrors the production buildDefaultVoiceByLang
// the supervisor runs at handshake (internal/plugin/catalog.go), so test
// fixtures get the same map a real plugin would (canonical normalized code
// keys plus normalized primary-tag keys).
func testBuildDefaultVoiceByLang(voices []*enginev1.Voice) map[string]string {
	out := make(map[string]string, len(voices)*2)
	for _, v := range voices {
		name := v.GetName()
		code := types.NormalizeLanguageTag(v.GetLanguage())
		if name == "" || code == "" {
			continue
		}
		if _, ok := out[code]; !ok {
			out[code] = name
		}
		if primary := types.PrimaryLanguageSubtag(code); primary != "" && primary != code {
			if _, ok := out[primary]; !ok {
				out[primary] = name
			}
		}
	}
	return out
}

// TestSession_NamedVoiceWithMismatchedLang_AdoptsVoiceLanguage is the regression
// pin for the params-matrix piper bug (Fix #2, 2026-06-03). The owner's run:
//
//   - client SETs LANGUAGE=ru + SYNTHESIS_VOICE=ru_RU-denis-medium
//   - catalog reports ru_RU-denis-medium under "ru-RU" (not "ru")
//   - v2.0.3 hasLanguage("ru")=false → lang rewritten to "en-US" (DefaultLanguage)
//   - v2.0.3 hasVoice(denis, "en-US")=false → voice rewritten to amy (DefaultVoice)
//   - dispatcher receives en_US-amy-low: blind owner hears English instead of Russian.
//
// New behaviour: when the client names a voice the catalog HAS, keep the named
// voice. Under canonical MatchLanguage, "ru" already matches the catalog's
// "ru-RU", so the requested language stays "ru" alongside the named voice.
func TestSession_NamedVoiceWithMismatchedLang_AdoptsVoiceLanguage(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.installPiperShapedCatalog()
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine(`SET self CLIENT_NAME "orca:main:reader"`)
	expectCode(t, frames, time.Second, 208)

	// Client SETs the bare 2-letter primary tag (typical SSIP shape).
	f.sendLine("SET self LANGUAGE ru")
	expectCode(t, frames, time.Second, 201)

	// Client SETs the catalog voice name. The v2.0.3 fallback would lose this.
	f.sendLine("SET self VOICE ru_RU-denis-medium")
	expectCode(t, frames, time.Second, 209)

	f.sendSpeak("привет")
	expectCode(t, frames, time.Second, 230)
	expectCode(t, frames, time.Second, 225)

	req := f.waitSynthSeen(t, 1, 2*time.Second)
	if got := req.GetVoice(); got != "ru_RU-denis-medium" {
		t.Errorf("SynthRequest.Voice=%q; want %q (Fix #2: named voice survives mismatched lang)",
			got, "ru_RU-denis-medium")
	}
	if got := req.GetLanguage(); got != "ru" {
		t.Errorf("SynthRequest.Language=%q; want %q (canonical MatchLanguage keeps requested primary tag)",
			got, "ru")
	}

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_EmptyVoiceWithRequestedLang_PrefersPerLangDefault covers the
// "voice empty + LANGUAGE=ru-RU" branch — the case where Orca SETs only a
// language (no specific voice). v2.0.3 left voice empty here and the plugin
// would substitute its single config defaultVoice (amy, English) regardless
// of the requested language. Fix #2 picks the catalog's per-language default
// (the first catalog voice whose lang matches the CLIENT-REQUESTED lang).
func TestSession_EmptyVoiceWithRequestedLang_PrefersPerLangDefault(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.installPiperShapedCatalog()
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine(`SET self CLIENT_NAME "orca:main:reader"`)
	expectCode(t, frames, time.Second, 208)

	// LANGUAGE=ru-RU with no voice.
	f.sendLine("SET self LANGUAGE ru-RU")
	expectCode(t, frames, time.Second, 201)

	f.sendSpeak("привет")
	expectCode(t, frames, time.Second, 230)
	expectCode(t, frames, time.Second, 225)

	req := f.waitSynthSeen(t, 1, 2*time.Second)
	if got := req.GetVoice(); got != "ru_RU-denis-medium" {
		t.Errorf("SynthRequest.Voice=%q; want %q (Fix #2: per-lang default beats global)",
			got, "ru_RU-denis-medium")
	}
	if got := req.GetLanguage(); got != "ru-RU" {
		t.Errorf("SynthRequest.Language=%q; want %q", got, "ru-RU")
	}

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_UnknownVoiceKnownLang_FallsBackToPerLangDefault covers the
// "voice unknown but lang has per-lang default" branch. Client SETs a voice
// the catalog has no record of AND a language the catalog DOES have a
// per-lang default for — the per-lang default wins over the global
// DefaultVoice (which is in the wrong language).
func TestSession_UnknownVoiceKnownLang_FallsBackToPerLangDefault(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.installPiperShapedCatalog()
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine(`SET self CLIENT_NAME "orca:main:reader"`)
	expectCode(t, frames, time.Second, 208)

	// LANGUAGE=ru-RU (the per-lang-default branch's input).
	f.sendLine("SET self LANGUAGE ru-RU")
	expectCode(t, frames, time.Second, 201)

	// Voice the catalog does NOT have. v2.0.3 would substitute amy; Fix #2
	// prefers the per-lang default (denis, the catalog's only ru-RU voice).
	f.sendLine("SET self VOICE ru_RU-typo-medium")
	expectCode(t, frames, time.Second, 209)

	f.sendSpeak("привет")
	expectCode(t, frames, time.Second, 230)
	expectCode(t, frames, time.Second, 225)

	req := f.waitSynthSeen(t, 1, 2*time.Second)
	if got := req.GetVoice(); got != "ru_RU-denis-medium" {
		t.Errorf("SynthRequest.Voice=%q; want %q (Fix #2: per-lang default beats global on unknown voice)",
			got, "ru_RU-denis-medium")
	}

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// --- Fix #2 hotfix (v2.0.4) — espeak-ng prefix-tag regression ---

// TestSession_EspeakNgPrefixTag_EnglishStaysEnglish is THE regression pin for
// the Fix #2 hotfix (2026-06-03). The previous Fix #2 (commit eadd39b)
// rescued the piper "denis lost to amy" case but introduced a regression on
// the espeak-ng catalog shape: a client request (voice="English", lang="en")
// was substituted to (Russian, ru) because:
//
//   - lang-stage: hasLanguage("en") false (catalog has en-us/en-gb only)
//     → lang := DefaultLanguage ("ru").
//   - voice-stage: hasVoice("English",*) false AND
//     defaultVoiceForLanguage("en") returned "" (catalog has only "en-us")
//     → voice := DefaultVoice ("Russian").
//
// Net effect: 5/40 SPEAKs in the owner's params-matrix shipped English
// requests as Russian. Hotfix: defaultVoiceForLanguage now consults the
// host-derived DefaultVoiceByLang map, which indexes BOTH the exact lang
// code AND its 2-letter primary tag. With that map present "en" hits the
// first English voice in catalogue order ("English_(America)") instead of
// falling through to the global DefaultVoice.
//
// The dispatcher must receive an English voice + an English lang code.
func TestSession_EspeakNgPrefixTag_EnglishStaysEnglish(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.installEspeakNgShapedCatalog()
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine(`SET self CLIENT_NAME "orca:main:reader"`)
	expectCode(t, frames, time.Second, 208)

	// Client SETs the bare 2-letter primary tag (typical SSIP shape).
	f.sendLine("SET self LANGUAGE en")
	expectCode(t, frames, time.Second, 201)

	// Voice name the catalog does NOT have verbatim ("English" — the catalog
	// has "English_(America)" / "English_(Great_Britain)"). Pre-hotfix this
	// fell through to DefaultVoice="Russian"; post-hotfix it lands on
	// English_(America) via the prefix-tag default.
	f.sendLine("SET self VOICE English")
	expectCode(t, frames, time.Second, 209)

	f.sendSpeak("hello")
	expectCode(t, frames, time.Second, 230)
	expectCode(t, frames, time.Second, 225)

	req := f.waitSynthSeen(t, 1, 2*time.Second)
	if got := req.GetVoice(); got != "English_(America)" {
		t.Errorf("SynthRequest.Voice=%q; want %q (hotfix: en prefix → first English voice, NOT Russian)",
			got, "English_(America)")
	}
	if got := req.GetLanguage(); got != "en-US" {
		t.Errorf("SynthRequest.Language=%q; want %q (canonical BCP-47; lang stays English, NOT ru)",
			got, "en-US")
	}

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_EspeakNgPrefixTag_RussianStaysRussian is the inverse direction
// pin: a client request (voice="Russian", lang="ru") must reach the
// dispatcher unchanged. Catalog hasVoice("Russian", "ru") is true, so the
// voice-stage fast-path fires and no substitution happens.
func TestSession_EspeakNgPrefixTag_RussianStaysRussian(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.installEspeakNgShapedCatalog()
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine(`SET self CLIENT_NAME "orca:main:reader"`)
	expectCode(t, frames, time.Second, 208)

	f.sendLine("SET self LANGUAGE ru")
	expectCode(t, frames, time.Second, 201)

	f.sendLine("SET self VOICE Russian")
	expectCode(t, frames, time.Second, 209)

	f.sendSpeak("привет")
	expectCode(t, frames, time.Second, 230)
	expectCode(t, frames, time.Second, 225)

	req := f.waitSynthSeen(t, 1, 2*time.Second)
	if got := req.GetVoice(); got != "Russian" {
		t.Errorf("SynthRequest.Voice=%q; want %q (Russian must pass through unchanged)", got, "Russian")
	}
	if got := req.GetLanguage(); got != "ru" {
		t.Errorf("SynthRequest.Language=%q; want %q", got, "ru")
	}

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_UnknownVoiceUnknownLang_FallsBackToGlobalDefaults covers step 3
// of the hotfix cascade shape: when BOTH the voice AND the requested lang
// are absent from the catalog (no exact code, no primary-tag prefix), the
// last-resort behaviour is to use the engine's global DefaultVoice +
// DefaultLanguage. Client sends (voice="ZZ", lang="xx") against the
// espeak-ng-shaped catalog → SPEAK reaches the dispatcher with voice=
// "Russian" + lang="ru" (the catalog's globals). This preserves the
// existing v2.0.3 "do not 502 the blind owner" rescue behaviour.
func TestSession_UnknownVoiceUnknownLang_FallsBackToGlobalDefaults(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.installEspeakNgShapedCatalog()
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	f.sendLine(`SET self CLIENT_NAME "orca:main:reader"`)
	expectCode(t, frames, time.Second, 208)

	// Unknown language with no primary-tag match either.
	f.sendLine("SET self LANGUAGE xx")
	expectCode(t, frames, time.Second, 201)
	f.sendLine("SET self VOICE ZZ")
	expectCode(t, frames, time.Second, 209)

	f.sendSpeak("hello")
	expectCode(t, frames, time.Second, 230)
	expectCode(t, frames, time.Second, 225)

	req := f.waitSynthSeen(t, 1, 2*time.Second)
	if got := req.GetVoice(); got != "Russian" {
		t.Errorf("SynthRequest.Voice=%q; want %q (both invalid → global default)", got, "Russian")
	}
	if got := req.GetLanguage(); got != "ru" {
		t.Errorf("SynthRequest.Language=%q; want %q (both invalid → global default lang)", got, "ru")
	}

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_QueueFullLogged pins the P3 (2026-06-09) observability
// requirement: when enqueueSpeak returns dispatch.ErrQueueFull, the
// session MUST emit a WARN log line carrying engine + voice + lang
// so an operator can correlate "owner stuttered" with "which triple
// is saturated under fast lang/voice nav". The wire reply is the synchronous
// 502 ERR QUEUE FULL (no 225 is emitted for a refused request) on every
// enqueue path, including CHAR/KEY/SOUND_ICON.
func TestSession_QueueFullLogged(t *testing.T) {
	// Build a dispatcher with QueueSize=1 so we can saturate the
	// triple worker's bounded pending queue with two pre-existing in-flight
	// SPEAKs: one parked inside Synthesize on the release gate (active), one
	// pending in the lane queue (capacity 1). The third SPEAK must hit
	// ErrQueueFull → synchronous 502 reply + the new WARN line.
	router := newFakeRouter()
	plug := newTestPlugin()
	disp, err := dispatch.New(
		router,
		map[string]apisink.Plugin{"rec": plug},
		map[string]apisink.Config{"rec": {Name: "rec"}},
		dispatch.Defaults{Engine: "fake", OutputModule: "rec"},
		dispatch.Config{QueueSize: 1, IdleTTL: time.Second},
		slog.New(slog.DiscardHandler),
	)
	if err != nil {
		t.Fatalf("dispatch.New: %v", err)
	}
	registerTestClient(disp, router.client)

	// Arm the gate BEFORE any SPEAK so the first one parks in Synthesize
	// (keeping the worker chan free for SPEAK #2 to occupy the only slot).
	router.client.gate.gate(true)
	defer router.client.gate.releaseAll()

	// Wire a capture-handler so we can assert the WARN line was emitted.
	cap := newCaptureLogHandler()
	logger := slog.New(cap)

	tr := newSilentTransport(t)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	srv, err := New(ctx, []Listener{NewListener(tr, Policy{})}, disp, types.NewAtomicIDSource(), logger, defaultSettings(), 0)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	srv.SetEngineDirectory(newFakeEngineDir())

	clientConn, serverConn := net.Pipe()
	sessCtx, sessCancel := context.WithCancel(ctx)
	sess := newSession(sessCtx, sessCancel, transport.WrapConn(serverConn), srv, 0)
	t.Cleanup(func() {
		_ = clientConn.Close()
		ctxShut, cancelShut := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancelShut()
		_ = srv.Shutdown(ctxShut)
		_ = disp.Shutdown(ctxShut)
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		sess.run()
	}()

	f := &sessionFixture{t: t, client: clientConn}
	frames := f.readFrames(t.Context())

	// First SPEAK: lands on the worker and runs into Synthesize, where the
	// armed gate parks it. Wire trace: 230 RECEIVING DATA → 225 OK MESSAGE QUEUED.
	f.sendSpeak("one")
	expectCode(t, frames, time.Second, 230)
	expectCode(t, frames, time.Second, 225)

	// Wait for the worker to actually be parked on the gate so subsequent
	// enqueues fill the chan buffer rather than racing this one out.
	deadline := time.Now().Add(2 * time.Second)
	for router.client.synthCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if router.client.synthCount() == 0 {
		t.Fatalf("first SPEAK never reached Synthesize gate")
	}

	// Second SPEAK: lands in the worker's chan (cap=1) — buffered, not
	// yet drained because the worker is parked on the gate.
	f.sendSpeak("two")
	expectCode(t, frames, time.Second, 230)
	expectCode(t, frames, time.Second, 225)

	// Third SPEAK: queue is full → 230 then the synchronous 502 ERR QUEUE
	// FULL. No 225 and no 703 are emitted for the refused request.
	f.sendSpeak("three")
	if fr := nextFrame(t, frames); fr.code != 230 {
		t.Fatalf("third SPEAK first frame = %d, want 230", fr.code)
	}
	fr := nextFrame(t, frames)
	if fr.code != 502 || !strings.Contains(strings.Join(fr.body, " "), "QUEUE FULL") {
		t.Fatalf("third SPEAK reply = %d %v, want synchronous 502 ERR QUEUE FULL", fr.code, fr.body)
	}

	// CHAR/KEY/SOUND_ICON share the same admission path: each is refused
	// synchronously with 502 ERR QUEUE FULL and no 225.
	for _, cmd := range []string{"CHAR x", "KEY Up", "SOUND_ICON bell"} {
		f.sendLine(cmd)
		got := nextFrame(t, frames)
		if got.code != 502 || !strings.Contains(strings.Join(got.body, " "), "QUEUE FULL") {
			t.Fatalf("%s reply = %d %v, want synchronous 502 ERR QUEUE FULL", cmd, got.code, got.body)
		}
	}

	// A normal command sees no leftover 225/703 frame from the refusals.
	f.sendLine("HELLO")
	if fr := nextFrame(t, frames); fr.code != 200 {
		t.Fatalf("HELLO after refused enqueues = %d %v, want 200", fr.code, fr.body)
	}

	// Pin the log surface: WARN level, expected message, and the three
	// observability fields (engine, voice, lang).
	rec, ok := cap.waitFor(2*time.Second, func(r captureRecord) bool {
		return r.level == slog.LevelWarn &&
			strings.Contains(r.msg, "triple queue full")
	})
	if !ok {
		t.Fatalf("queue-full WARN line never emitted; saw=%v", cap.snapshot())
	}
	if rec.attrs["engine"] != "fake" {
		t.Errorf("warn engine=%v; want %q", rec.attrs["engine"], "fake")
	}
	if rec.attrs["voice"] != "default" {
		t.Errorf("warn voice=%v; want %q", rec.attrs["voice"], "default")
	}
	if rec.attrs["lang"] != "en" {
		t.Errorf("warn lang=%v; want %q", rec.attrs["lang"], "en")
	}

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, 2*time.Second)
}
