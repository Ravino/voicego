package ssipclient

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type speakServer struct {
	t            *testing.T
	dir          string
	ln           net.Listener
	handle       func(*speakSession)
	wg           sync.WaitGroup
	finishOnce   sync.Once
	mu           sync.Mutex
	commands     []string
	badEndings   []string
	dataWire     [][]string
	dataPayloads []string
}

func newSpeakServer(t *testing.T, handle func(*speakSession)) *speakServer {
	t.Helper()
	dir, err := os.MkdirTemp("", "vs-")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	ln, err := net.Listen("unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := &speakServer{t: t, dir: dir, ln: ln, handle: handle}
	s.wg.Add(1)
	go s.serve()
	t.Cleanup(s.close)
	return s
}

func (s *speakServer) path() string { return filepath.Join(s.dir, "s") }

func (s *speakServer) serve() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.wg.Add(1)
		go func(c net.Conn) {
			defer s.wg.Done()
			defer c.Close()
			ss := &speakSession{s: s, conn: c, r: bufio.NewReader(c)}
			s.handle(ss)
		}(conn)
	}
}

func (s *speakServer) close() {
	s.finishOnce.Do(func() {
		_ = s.ln.Close()
		s.wg.Wait()
	})
}

// finish stops accepting and waits for the current handler to observe the
// client's EOF/QUIT, so tests can inspect the complete transcript.
func (s *speakServer) finish() { s.close() }

func (s *speakServer) snapshot() (cmds []string, bad []string, wire [][]string, payloads []string) {
	s.close()
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.commands...), append([]string(nil), s.badEndings...),
		append([][]string(nil), s.dataWire...), append([]string(nil), s.dataPayloads...)
}

type speakSession struct {
	s    *speakServer
	conn net.Conn
	r    *bufio.Reader
}

func (ss *speakSession) readLine() (string, bool) {
	raw, err := ss.r.ReadString('\n')
	if err != nil {
		return "", false
	}
	if !strings.HasSuffix(raw, "\r\n") {
		ss.s.mu.Lock()
		ss.s.badEndings = append(ss.s.badEndings, raw)
		ss.s.mu.Unlock()
	}
	return strings.TrimSuffix(strings.TrimSuffix(raw, "\n"), "\r"), true
}

func (ss *speakSession) nextCommand() (string, bool) {
	line, ok := ss.readLine()
	if !ok {
		return "", false
	}
	ss.s.mu.Lock()
	ss.s.commands = append(ss.s.commands, line)
	ss.s.mu.Unlock()
	return line, true
}

func (ss *speakSession) reply(lines ...string) {
	for _, l := range lines {
		_, _ = ss.conn.Write([]byte(l + "\r\n"))
	}
}

func (ss *speakSession) writeEvent(code int, msgID, clientID uint64, indexMark, tag string) {
	ss.reply(fmt.Sprintf("%d-%d", code, msgID))
	if clientID != 0 {
		ss.reply(fmt.Sprintf("%d-%d", code, clientID))
	}
	if indexMark != "" {
		ss.reply(fmt.Sprintf("%d-%s", code, indexMark))
	}
	if tag == "" {
		switch code {
		case 700:
			tag = "INDEX MARK"
		case 701:
			tag = "BEGIN"
		case 702:
			tag = "END"
		case 703:
			tag = "CANCELED"
		case 704:
			tag = "PAUSED"
		case 705:
			tag = "RESUMED"
		}
	}
	ss.reply(fmt.Sprintf("%d %s", code, tag))
}

func setReplyFor(cmd string) string {
	fields := strings.Fields(cmd)
	if len(fields) >= 3 {
		switch fields[2] {
		case "OUTPUT_MODULE":
			return "216 OK OUTPUT MODULE SET"
		case "LANGUAGE":
			return "201 OK LANGUAGE SET"
		case "VOICE", "SYNTHESIS_VOICE":
			return "209 OK VOICE SET"
		case "RATE":
			return "203 OK RATE SET"
		case "PITCH":
			return "204 OK PITCH SET"
		case "VOLUME":
			return "218 OK VOLUME SET"
		case "PRIORITY":
			return "202 OK PRIORITY SET"
		}
	}
	return "200 OK SET"
}

// handshakeAndData serves HELLO/NOTIFICATION/SETs, then replies 230 to SPEAK
// and decodes the dot-terminated data block.
func (ss *speakSession) handshakeAndData() bool {
	for {
		cmd, ok := ss.nextCommand()
		if !ok {
			return false
		}
		switch {
		case cmd == "HELLO":
			ss.reply("200 OK HELLO")
		case strings.HasPrefix(cmd, "SET self NOTIFICATION "):
			ss.reply("220 OK NOTIFICATION SET")
		case strings.HasPrefix(cmd, "SET "):
			ss.reply(setReplyFor(cmd))
		case cmd == "SPEAK":
			ss.reply("230 OK RECEIVING DATA")
			var wire []string
			var decoded []string
			for {
				line, ok := ss.readLine()
				if !ok {
					return false
				}
				wire = append(wire, line)
				if line == "." {
					break
				}
				if strings.HasPrefix(line, ".") {
					line = line[1:]
				}
				decoded = append(decoded, line)
			}
			ss.s.mu.Lock()
			ss.s.dataWire = append(ss.s.dataWire, wire)
			ss.s.dataPayloads = append(ss.s.dataPayloads, strings.Join(decoded, "\n"))
			ss.s.mu.Unlock()
			return true
		case cmd == "QUIT":
			ss.reply("231 HAPPY HACKING")
			return false
		default:
			ss.reply("502 ERR INTERNAL")
			return false
		}
	}
}

func (ss *speakSession) drainUntilQuit(onCancel func()) {
	for {
		cmd, ok := ss.nextCommand()
		if !ok {
			return
		}
		switch cmd {
		case "CANCEL self":
			if onCancel != nil {
				onCancel()
			}
		case "QUIT":
			ss.reply("231 HAPPY HACKING")
			return
		}
	}
}

func intPtr(n int) *int { return &n }

func TestSpeakerTranscriptFramingAndEvents(t *testing.T) {
	srv := newSpeakServer(t, func(ss *speakSession) {
		if !ss.handshakeAndData() {
			return
		}
		ss.reply("225-42", "225 OK MESSAGE QUEUED")
		ss.writeEvent(701, 42, 9, "", "BEGIN")
		ss.writeEvent(700, 42, 9, "mark one", "INDEX MARK")
		ss.writeEvent(704, 42, 9, "", "PAUSED")
		ss.writeEvent(705, 42, 9, "", "RESUMED")
		ss.writeEvent(702, 42, 9, "", "END")
		ss.drainUntilQuit(nil)
	})
	req := Request{
		Text:     ".first\ntwo\n..three\nfinal",
		Engine:   "espeak",
		Language: "en-US",
		Voice:    "english",
		Rate:     intPtr(-20),
		Pitch:    intPtr(10),
		Volume:   intPtr(80),
		Priority: "important",
	}
	sp := NewSpeaker(srv.path())
	res, err := sp.Speak(context.Background(), req)
	if err != nil {
		t.Fatalf("Speak: %v", err)
	}
	if res.MessageID != 42 {
		t.Fatalf("MessageID = %d, want 42", res.MessageID)
	}
	if len(res.Events) != 5 {
		t.Fatalf("Events = %+v, want 5", res.Events)
	}
	wantCodes := []int{701, 700, 704, 705, 702}
	for i, code := range wantCodes {
		if res.Events[i].Code != code {
			t.Errorf("event[%d].Code = %d, want %d", i, res.Events[i].Code, code)
		}
	}
	if res.Events[1].IndexMark != "mark one" || res.Events[1].ClientID != 9 {
		t.Errorf("index event = %+v", res.Events[1])
	}
	if res.Events[4].Tag != "END" {
		t.Errorf("terminal tag = %q", res.Events[4].Tag)
	}

	cmds, bad, wire, payloads := srv.snapshot()
	wantCmds := []string{
		"HELLO",
		"SET self NOTIFICATION all on",
		"SET self OUTPUT_MODULE espeak",
		"SET self LANGUAGE en-US",
		"SET self SYNTHESIS_VOICE english",
		"SET self RATE -20",
		"SET self PITCH 10",
		"SET self VOLUME 80",
		"SET self PRIORITY important",
		"SPEAK",
		"QUIT",
	}
	if strings.Join(cmds, "|") != strings.Join(wantCmds, "|") {
		t.Fatalf("commands = %q\nwant = %q", cmds, wantCmds)
	}
	if len(bad) != 0 {
		t.Fatalf("lines without CRLF: %q", bad)
	}
	if len(wire) != 1 || len(payloads) != 1 {
		t.Fatalf("wire/payloads = %d/%d", len(wire), len(payloads))
	}
	wantWire := []string{"..first", "two", "...three", "final", "."}
	if strings.Join(wire[0], "|") != strings.Join(wantWire, "|") {
		t.Fatalf("data wire lines = %q, want %q", wire[0], wantWire)
	}
	if payloads[0] != req.Text {
		t.Fatalf("decoded payload = %q, want %q", payloads[0], req.Text)
	}
}

func TestSpeakerQuotedAndSpacedSettings(t *testing.T) {
	srv := newSpeakServer(t, func(ss *speakSession) {
		if !ss.handshakeAndData() {
			return
		}
		ss.reply("225-1", "225 OK MESSAGE QUEUED")
		ss.writeEvent(702, 1, 2, "", "END")
		ss.drainUntilQuit(nil)
	})
	req := Request{
		Text:     "hi",
		Engine:   "my engine",
		Voice:    `"quoted"`,
		Priority: "",
	}
	sp := NewSpeaker(srv.path())
	if _, err := sp.Speak(context.Background(), req); err != nil {
		t.Fatalf("Speak: %v", err)
	}
	cmds, _, _, _ := srv.snapshot()
	want := []string{
		"HELLO",
		"SET self NOTIFICATION all on",
		"SET self OUTPUT_MODULE my engine",
		`SET self SYNTHESIS_VOICE ""quoted""`,
		"SET self PRIORITY message",
		"SPEAK",
		"QUIT",
	}
	if strings.Join(cmds, "|") != strings.Join(want, "|") {
		t.Fatalf("commands = %q\nwant = %q", cmds, want)
	}
}

func TestSpeakerSetRejection(t *testing.T) {
	srv := newSpeakServer(t, func(ss *speakSession) {
		for {
			cmd, ok := ss.nextCommand()
			if !ok {
				return
			}
			if cmd == "HELLO" {
				ss.reply("200 OK HELLO")
				continue
			}
			if cmd == "SET self NOTIFICATION all on" {
				ss.reply("220 OK NOTIFICATION SET")
				continue
			}
			if strings.HasPrefix(cmd, "SET self OUTPUT_MODULE ") {
				ss.reply("312 ERR UNKNOWN ENGINE")
				continue
			}
			if cmd == "QUIT" {
				ss.reply("231 HAPPY HACKING")
				return
			}
			ss.reply("502 ERR INTERNAL")
			return
		}
	})
	sp := NewSpeaker(srv.path())
	_, err := sp.Speak(context.Background(), Request{Text: "hi", Engine: "missing"})
	if err == nil {
		t.Fatal("Speak succeeded, want rejection")
	}
	if !errors.Is(err, ErrRejected) {
		t.Fatalf("err = %v (%T), want ErrRejected", err, err)
	}
	if !strings.Contains(err.Error(), "UNKNOWN ENGINE") {
		t.Fatalf("err = %q, want reply text", err.Error())
	}
	cmds, _, _, _ := srv.snapshot()
	for _, c := range cmds {
		if c == "SPEAK" || strings.HasPrefix(c, "SPEAK ") {
			t.Fatalf("SPEAK sent after rejection: %q", cmds)
		}
	}
	if len(cmds) == 0 || cmds[len(cmds)-1] != "QUIT" {
		t.Fatalf("commands = %q, want final QUIT", cmds)
	}
}

func TestSpeakerCanceledEvent(t *testing.T) {
	srv := newSpeakServer(t, func(ss *speakSession) {
		if !ss.handshakeAndData() {
			return
		}
		ss.reply("225-5", "225 OK MESSAGE QUEUED")
		ss.writeEvent(701, 5, 1, "", "BEGIN")
		ss.writeEvent(703, 5, 1, "", "CANCELED")
		ss.drainUntilQuit(nil)
	})
	sp := NewSpeaker(srv.path())
	res, err := sp.Speak(context.Background(), Request{Text: "hi"})
	if !errors.Is(err, ErrCanceled) {
		t.Fatalf("err = %v, want ErrCanceled", err)
	}
	if res == nil || res.MessageID != 5 || len(res.Events) != 2 {
		t.Fatalf("result = %+v", res)
	}
	if res.Events[1].Code != 703 {
		t.Fatalf("terminal = %+v", res.Events[1])
	}
}

func TestSpeakerContextCancelSendsCancelAndDrains(t *testing.T) {
	started := make(chan struct{})
	srv := newSpeakServer(t, func(ss *speakSession) {
		if !ss.handshakeAndData() {
			return
		}
		ss.reply("225-7", "225 OK MESSAGE QUEUED")
		ss.writeEvent(701, 7, 3, "", "BEGIN")
		close(started)
		ss.drainUntilQuit(func() {
			ss.writeEvent(703, 7, 3, "", "CANCELED")
			ss.reply("213 OK CANCELED")
		})
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		sp := NewSpeaker(srv.path())
		_, err := sp.Speak(ctx, Request{Text: "long"})
		done <- err
	}()
	<-started
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Speak returned nil, want canceled error")
		}
		if errors.Is(err, ErrTimeout) {
			t.Fatalf("err = %v, want non-timeout cancel", err)
		}
		if !errors.Is(err, ErrOperational) || !strings.Contains(err.Error(), "canceled") {
			t.Fatalf("err = %v, want ErrOperational canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Speak did not return promptly after cancel")
	}
	cmds, _, _, _ := srv.snapshot()
	wantTail := []string{"SPEAK", "CANCEL self", "QUIT"}
	if len(cmds) < len(wantTail) {
		t.Fatalf("commands = %q", cmds)
	}
	gotTail := cmds[len(cmds)-len(wantTail):]
	if strings.Join(gotTail, "|") != strings.Join(wantTail, "|") {
		t.Fatalf("command tail = %q, want %q (all %q)", gotTail, wantTail, cmds)
	}
}

func TestSpeakerTimeoutSendsCancelAndReturnsTimeout(t *testing.T) {
	started := make(chan struct{})
	srv := newSpeakServer(t, func(ss *speakSession) {
		if !ss.handshakeAndData() {
			return
		}
		ss.reply("225-8", "225 OK MESSAGE QUEUED")
		ss.writeEvent(701, 8, 3, "", "BEGIN")
		close(started)
		ss.drainUntilQuit(func() {
			ss.reply("213 OK CANCELED")
			ss.writeEvent(703, 8, 3, "", "CANCELED")
		})
	})
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	sp := NewSpeaker(srv.path())
	start := time.Now()
	_, err := sp.Speak(ctx, Request{Text: "long"})
	elapsed := time.Since(start)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("err = %v, want ErrTimeout", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("timeout took %v, want bounded cleanup", elapsed)
	}
	<-started
	cmds, _, _, _ := srv.snapshot()
	foundCancel := false
	for _, c := range cmds {
		if c == "CANCEL self" {
			foundCancel = true
		}
	}
	if !foundCancel {
		t.Fatalf("commands = %q, want CANCEL self", cmds)
	}
}

func TestSpeakerTimeoutDrainIsBounded(t *testing.T) {
	srv := newSpeakServer(t, func(ss *speakSession) {
		if !ss.handshakeAndData() {
			return
		}
		ss.reply("225-9", "225 OK MESSAGE QUEUED")
		ss.writeEvent(701, 9, 3, "", "BEGIN")
		// Never answer CANCEL; client cleanup must still return promptly.
		for {
			if _, ok := ss.nextCommand(); !ok {
				return
			}
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	sp := NewSpeaker(srv.path())
	start := time.Now()
	_, err := sp.Speak(ctx, Request{Text: "long"})
	elapsed := time.Since(start)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("err = %v, want ErrTimeout", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("drain elapsed %v, want bounded", elapsed)
	}
	cmds, _, _, _ := srv.snapshot()
	foundCancel := false
	for _, c := range cmds {
		if c == "CANCEL self" {
			foundCancel = true
		}
	}
	if !foundCancel {
		t.Fatalf("commands = %q, want CANCEL self", cmds)
	}
}

func TestSpeakerProtocolErrors(t *testing.T) {
	t.Run("225 missing message id", func(t *testing.T) {
		srv := newSpeakServer(t, func(ss *speakSession) {
			if !ss.handshakeAndData() {
				return
			}
			ss.reply("225 OK MESSAGE QUEUED")
			ss.drainUntilQuit(nil)
		})
		sp := NewSpeaker(srv.path())
		_, err := sp.Speak(context.Background(), Request{Text: "hi"})
		if !errors.Is(err, ErrProtocol) {
			t.Fatalf("err = %v, want ErrProtocol", err)
		}
	})
	t.Run("unexpected reply code instead of 230", func(t *testing.T) {
		srv := newSpeakServer(t, func(ss *speakSession) {
			for {
				cmd, ok := ss.nextCommand()
				if !ok {
					return
				}
				switch {
				case cmd == "HELLO":
					ss.reply("200 OK HELLO")
				case strings.HasPrefix(cmd, "SET self NOTIFICATION "):
					ss.reply("220 OK NOTIFICATION SET")
				case strings.HasPrefix(cmd, "SET "):
					ss.reply(setReplyFor(cmd))
				case cmd == "SPEAK":
					ss.reply("230 OK RECEIVING DATA")
					for {
						l, ok := ss.readLine()
						if !ok || l == "." {
							break
						}
					}
					ss.reply("501 ERR INVALID ENCODING")
				default:
					return
				}
			}
		})
		sp := NewSpeaker(srv.path())
		_, err := sp.Speak(context.Background(), Request{Text: "hi"})
		if !errors.Is(err, ErrRejected) || !strings.Contains(err.Error(), "501") {
			t.Fatalf("err = %v, want ErrRejected 501", err)
		}
	})
	t.Run("non-event frame while waiting", func(t *testing.T) {
		srv := newSpeakServer(t, func(ss *speakSession) {
			if !ss.handshakeAndData() {
				return
			}
			ss.reply("225-1", "225 OK MESSAGE QUEUED")
			ss.reply("250 OK UNEXPECTED")
			ss.drainUntilQuit(nil)
		})
		sp := NewSpeaker(srv.path())
		_, err := sp.Speak(context.Background(), Request{Text: "hi"})
		if !errors.Is(err, ErrProtocol) {
			t.Fatalf("err = %v, want ErrProtocol", err)
		}
	})
	t.Run("single-line terminal accepted", func(t *testing.T) {
		srv := newSpeakServer(t, func(ss *speakSession) {
			if !ss.handshakeAndData() {
				return
			}
			ss.reply("225-1", "225 OK MESSAGE QUEUED")
			ss.reply("702 END")
			ss.drainUntilQuit(nil)
		})
		sp := NewSpeaker(srv.path())
		res, err := sp.Speak(context.Background(), Request{Text: "hi"})
		if err != nil {
			t.Fatalf("Speak: %v", err)
		}
		if len(res.Events) != 1 || res.Events[0].Code != 702 {
			t.Fatalf("events = %+v", res.Events)
		}
	})
}

func TestValidateRequest(t *testing.T) {
	if err := ValidateRequest(nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nil request err = %v", err)
	}
	cases := []struct {
		name string
		req  Request
	}{
		{"empty text", Request{Text: ""}},
		{"whitespace text", Request{Text: " \t\n"}},
		{"nul text", Request{Text: "a\x00b"}},
		{"invalid utf8", Request{Text: string([]byte{0xff, 0xfe})}},
		{"too large", Request{Text: strings.Repeat("a", MaxTextBytes+1)}},
		{"line over cap", Request{Text: strings.Repeat("a", MaxDataLineBytes+1)}},
		{"multi-line over cap", Request{Text: "short\n" + strings.Repeat("a", MaxDataLineBytes+1)}},
		{"dot line over cap", Request{Text: "." + strings.Repeat("a", MaxDataLineBytes)}},
		{"bad priority", Request{Text: "hi", Priority: "urgent"}},
		{"rate high", Request{Text: "hi", Rate: intPtr(101)}},
		{"pitch low", Request{Text: "hi", Pitch: intPtr(-101)}},
		{"volume high", Request{Text: "hi", Volume: intPtr(101)}},
		{"engine control", Request{Text: "hi", Engine: "bad\nengine"}},
		{"voice control", Request{Text: "hi", Voice: "bad\tvoice"}},
		{"whitespace engine", Request{Text: "hi", Engine: "   "}},
		{"whitespace voice", Request{Text: "hi", Voice: "\t\t"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateRequest(&tc.req)
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("err = %v, want ErrInvalid", err)
			}
		})
	}
	// Priority defaults to message and is normalized.
	req := Request{Text: "hi", Priority: " IMPORTANT "}
	if err := ValidateRequest(&req); err != nil {
		t.Fatalf("valid request: %v", err)
	}
	if req.Priority != "important" {
		t.Fatalf("priority = %q, want important", req.Priority)
	}
	// A full line is accepted, and a dot-leading line gets MaxDataLineBytes-1
	// bytes of content (one dot plus MaxDataLineBytes-2 more) because
	// dot-stuffing adds one wire byte.
	if err := ValidateRequest(&Request{Text: strings.Repeat("a", MaxDataLineBytes)}); err != nil {
		t.Fatalf("exact line cap: %v", err)
	}
	if err := ValidateRequest(&Request{Text: "." + strings.Repeat("b", MaxDataLineBytes-2)}); err != nil {
		t.Fatalf("exact dot line cap: %v", err)
	}
	// Three full lines plus separators leave room for the fourth line within
	// the total cap.
	lastLen := MaxTextBytes - 3*MaxDataLineBytes - 3
	multi := strings.Repeat(strings.Repeat("c", MaxDataLineBytes)+"\n", 3) + strings.Repeat("d", lastLen)
	if len(multi) != MaxTextBytes {
		t.Fatalf("multi length = %d, want %d", len(multi), MaxTextBytes)
	}
	if err := ValidateRequest(&Request{Text: multi}); err != nil {
		t.Fatalf("multi-line exact total cap: %v", err)
	}
	// Control characters are rejected before dialing.
	sp := NewSpeaker("/nonexistent/socket")
	_, err := sp.Speak(context.Background(), Request{Text: "hi", Engine: "x\ny"})
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid request before dial err = %v", err)
	}
	for _, text := range []string{
		strings.Repeat("a", MaxDataLineBytes+1),
		"." + strings.Repeat("a", MaxDataLineBytes),
	} {
		if _, err := sp.Speak(context.Background(), Request{Text: text}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("overlong line before dial err = %v, want ErrInvalid", err)
		}
	}
}

func TestSpeakerMaxLineRoundTrip(t *testing.T) {
	srv := newSpeakServer(t, func(ss *speakSession) {
		if !ss.handshakeAndData() {
			return
		}
		ss.reply("225-7", "225 OK MESSAGE QUEUED")
		ss.writeEvent(702, 7, 8, "", "END")
		ss.drainUntilQuit(nil)
	})
	line := strings.Repeat("x", MaxDataLineBytes)
	dot := "." + strings.Repeat("y", MaxDataLineBytes-2)
	req := Request{Text: line + "\n" + dot}
	res, err := NewSpeaker(srv.path()).Speak(context.Background(), req)
	if err != nil {
		t.Fatalf("Speak: %v", err)
	}
	if len(res.Events) != 1 || res.Events[0].Code != 702 {
		t.Fatalf("events = %+v", res.Events)
	}
	_, bad, wire, payloads := srv.snapshot()
	if len(bad) != 0 {
		t.Fatalf("lines without CRLF: %d", len(bad))
	}
	if len(wire) != 1 || len(wire[0]) != 3 {
		t.Fatalf("wire lines = %d", len(wire))
	}
	for i, got := range wire[0][:2] {
		if len(got) > MaxDataLineBytes {
			t.Errorf("wire line %d length = %d, want <= %d", i, len(got), MaxDataLineBytes)
		}
	}
	if wire[0][1][0] != '.' || wire[0][1][1] != '.' {
		t.Errorf("dot line not stuffed: %.4q", wire[0][1][:4])
	}
	if len(payloads) != 1 || payloads[0] != req.Text {
		t.Fatalf("payload length = %d, want %d", len(payloads[0]), len(req.Text))
	}
}

func TestSpeakerUnavailableAndDialTimeout(t *testing.T) {
	sp := NewSpeaker(filepath.Join(t.TempDir(), "missing"))
	sp.DialTimeout = 50 * time.Millisecond
	_, err := sp.Speak(context.Background(), Request{Text: "hi"})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
	if err := ValidateRequest(&Request{Text: "hi"}); err != nil {
		t.Fatalf("valid: %v", err)
	}
	if _, err := NewSpeaker(" ").Speak(context.Background(), Request{Text: "hi"}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("blank socket err = %v, want ErrUnavailable", err)
	}
}

func TestSpeakWriteTimeoutScalesWithPayload(t *testing.T) {
	base := DefaultCommandTimeout
	cases := []struct {
		name string
		size int
		want time.Duration
	}{
		{"empty", 0, base},
		{"small", 4096, base},
		{"one MiB", 1 << 20, base + speakWriteTimeoutPerMiB},
		{"four MiB", 4 << 20, base + 4*speakWriteTimeoutPerMiB},
	}
	for _, tc := range cases {
		if got := speakWriteTimeout(base, tc.size); got != tc.want {
			t.Errorf("%s: speakWriteTimeout(%v, %d) = %v, want %v", tc.name, base, tc.size, got, tc.want)
		}
	}
	if got := speakWriteTimeout(0, 1<<20); got != DefaultCommandTimeout+speakWriteTimeoutPerMiB {
		t.Errorf("zero base = %v, want default base scaled", got)
	}
}
