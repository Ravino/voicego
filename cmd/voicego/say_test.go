package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"voicego/internal/ctl"
	"voicego/internal/ssipclient"
)

type sayFake struct {
	t      *testing.T
	dir    string
	path   string
	ln     net.Listener
	handle func(*saySession)
	wg     sync.WaitGroup
	once   sync.Once

	mu       sync.Mutex
	cmds     []string
	payloads []string
}

func newSayFake(t *testing.T, handle func(*saySession)) *sayFake {
	t.Helper()
	dir, err := os.MkdirTemp("", "vsay-")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "s")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := &sayFake{t: t, dir: dir, path: path, ln: ln, handle: handle}
	s.wg.Add(1)
	go s.serve()
	t.Cleanup(s.close)
	return s
}

func (s *sayFake) serve() {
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
			s.handle(&saySession{s: s, conn: c, r: bufio.NewReader(c)})
		}(conn)
	}
}

func (s *sayFake) close() {
	s.once.Do(func() {
		_ = s.ln.Close()
		s.wg.Wait()
	})
}

func (s *sayFake) snapshot() (cmds, payloads []string) {
	s.close()
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.cmds...), append([]string(nil), s.payloads...)
}

type saySession struct {
	s    *sayFake
	conn net.Conn
	r    *bufio.Reader
}

func (ss *saySession) readLine() (string, bool) {
	line, err := ss.r.ReadString('\n')
	if err != nil {
		return "", false
	}
	return strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r"), true
}

func (ss *saySession) nextCommand() (string, bool) {
	line, ok := ss.readLine()
	if !ok {
		return "", false
	}
	ss.s.mu.Lock()
	ss.s.cmds = append(ss.s.cmds, line)
	ss.s.mu.Unlock()
	return line, true
}

func (ss *saySession) reply(lines ...string) {
	for _, l := range lines {
		_, _ = ss.conn.Write([]byte(l + "\r\n"))
	}
}

func (ss *saySession) writeEvent(code int, msgID uint64, tag string) {
	ss.reply(fmt.Sprintf("%d-%d", code, msgID), fmt.Sprintf("%d-%d", code, 9), fmt.Sprintf("%d %s", code, tag))
}

func saySetReply(cmd string) string {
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

func (ss *saySession) handshakeAndData() bool {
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
			ss.reply(saySetReply(cmd))
		case cmd == "SPEAK":
			ss.reply("230 OK RECEIVING DATA")
			var decoded []string
			for {
				line, ok := ss.readLine()
				if !ok {
					return false
				}
				if line == "." {
					break
				}
				if strings.HasPrefix(line, ".") {
					line = line[1:]
				}
				decoded = append(decoded, line)
			}
			ss.s.mu.Lock()
			ss.s.payloads = append(ss.s.payloads, strings.Join(decoded, "\n"))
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

func (ss *saySession) drainQuit() {
	for {
		cmd, ok := ss.nextCommand()
		if !ok {
			return
		}
		if cmd == "QUIT" {
			ss.reply("231 HAPPY HACKING")
			return
		}
	}
}

func (ss *saySession) finishMessage(msgID uint64) {
	ss.reply(fmt.Sprintf("225-%d", msgID), "225 OK MESSAGE QUEUED")
	ss.writeEvent(701, msgID, "BEGIN")
	ss.writeEvent(702, msgID, "END")
	ss.drainQuit()
}

func standardSayHandler(ss *saySession) {
	if !ss.handshakeAndData() {
		return
	}
	ss.finishMessage(42)
}

func runSay(t *testing.T, stdin string, mod func(*ctl.Options), args ...string) (int, string, string) {
	t.Helper()
	opts, out, errBuf := testMainOptions()
	opts.In = strings.NewReader(stdin)
	if mod != nil {
		mod(&opts)
	}
	code := runMain(context.Background(), append([]string{"say"}, args...), opts)
	return code, out.String(), errBuf.String()
}

func TestSayHelpAndUsage(t *testing.T) {
	code, out, errOut := runSay(t, "", nil, "--help")
	if code != 0 || !strings.Contains(out, "Usage: voicego say") || !strings.Contains(out, "--priority") || errOut != "" {
		t.Fatalf("say --help = code %d out %q err %q", code, out, errOut)
	}
	code, out, errOut = runMainTest("help", "say")
	if code != 0 || !strings.Contains(out, "Usage: voicego say") || errOut != "" {
		t.Fatalf("help say = code %d out %q err %q", code, out, errOut)
	}
	code, out, errOut = runMainTest("--help")
	if code != 0 || !strings.Contains(out, "say [options]") {
		t.Fatalf("--help missing say command: code %d out %q", code, out)
	}

	code, out, errOut = runSay(t, "", nil, "--bogus", "hi")
	if code != 2 || out != "" || !strings.Contains(errOut, "unknown flag --bogus") {
		t.Fatalf("unknown flag = code %d out %q err %q", code, out, errOut)
	}
	code, out, errOut = runSay(t, "", nil, "-x", "hi")
	if code != 2 || out != "" || !strings.Contains(errOut, "unknown flag -x") {
		t.Fatalf("unknown short = code %d out %q err %q", code, out, errOut)
	}
	code, out, errOut = runSay(t, "", nil, "--engine")
	if code != 2 || out != "" || !strings.Contains(errOut, "requires a value") {
		t.Fatalf("missing value = code %d out %q err %q", code, out, errOut)
	}

	// No args with a TTY stdin is a usage error.
	code, out, errOut = runSay(t, "", func(o *ctl.Options) { o.StdinTTY = true })
	if code != 2 || out != "" || !strings.Contains(errOut, "terminal") {
		t.Fatalf("tty no args = code %d out %q err %q", code, out, errOut)
	}
	// Non-TTY empty stdin is invalid input.
	code, out, errOut = runSay(t, "", nil)
	if code != 2 || out != "" || !strings.Contains(errOut, "whitespace-only") {
		t.Fatalf("empty stdin = code %d out %q err %q", code, out, errOut)
	}
}

func TestSayTranscriptFlagsAndJSON(t *testing.T) {
	srv := newSayFake(t, standardSayHandler)
	args := []string{
		"--socket", srv.path,
		"--engine", "espeak",
		"--language", "en-US",
		"--voice", "english",
		"--rate", "-20",
		"--pitch=10",
		"--volume", "80",
		"--priority", "important",
		"--json",
		"hello", "world",
	}
	code, out, errOut := runSay(t, "ignored stdin", nil, args...)
	if code != 0 || errOut != "" {
		t.Fatalf("say = code %d out %q err %q", code, out, errOut)
	}
	var payload struct {
		OK        bool   `json:"ok"`
		Status    string `json:"status"`
		Engine    string `json:"engine"`
		Language  string `json:"language"`
		Voice     string `json:"voice"`
		Rate      *int   `json:"rate"`
		Pitch     *int   `json:"pitch"`
		Volume    *int   `json:"volume"`
		Priority  string `json:"priority"`
		MessageID uint64 `json:"message_id"`
		Events    []struct {
			Code int    `json:"code"`
			Tag  string `json:"tag"`
		} `json:"events"`
	}
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("JSON %q: %v", out, err)
	}
	if !payload.OK || payload.Status != "ok" || payload.MessageID != 42 {
		t.Fatalf("JSON result = %+v", payload)
	}
	if payload.Engine != "espeak" || payload.Language != "en-US" || payload.Voice != "english" ||
		payload.Priority != "important" {
		t.Fatalf("JSON settings = %+v", payload)
	}
	if payload.Rate == nil || *payload.Rate != -20 || payload.Pitch == nil || *payload.Pitch != 10 ||
		payload.Volume == nil || *payload.Volume != 80 {
		t.Fatalf("JSON numeric settings = %+v", payload)
	}
	if len(payload.Events) != 2 || payload.Events[0].Code != 701 || payload.Events[1].Code != 702 {
		t.Fatalf("JSON events = %+v", payload.Events)
	}
	if payload.Events[0].Tag != "BEGIN" || payload.Events[1].Tag != "END" {
		t.Fatalf("JSON event tags = %+v", payload.Events)
	}

	cmds, payloads := srv.snapshot()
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
	if len(payloads) != 1 || payloads[0] != "hello world" {
		t.Fatalf("payloads = %q", payloads)
	}

	// Silent success without --json, and --quiet still emits JSON.
	srv2 := newSayFake(t, standardSayHandler)
	code, out, errOut = runSay(t, "", nil, "--socket", srv2.path, "hello")
	if code != 0 || out != "" || errOut != "" {
		t.Fatalf("silent say = code %d out %q err %q", code, out, errOut)
	}
	// Boundary flag values and progress priority.
	srv3 := newSayFake(t, standardSayHandler)
	code, out, errOut = runSay(t, "", nil,
		"--socket", srv3.path, "--engine", "espeak", "--language", "en", "--voice", "v",
		"--rate", "-100", "--pitch", "100", "--volume", "0", "--priority", "progress",
		"--json", "--quiet", "go")
	if code != 0 || errOut != "" || !strings.Contains(out, `"ok": true`) {
		t.Fatalf("boundary say = code %d out %q err %q", code, out, errOut)
	}
	cmds3, _ := srv3.snapshot()
	if !strings.Contains(strings.Join(cmds3, "|"), "SET self RATE -100|SET self PITCH 100|SET self VOLUME 0|SET self PRIORITY progress|SPEAK") {
		t.Fatalf("boundary commands = %q", cmds3)
	}
}

func TestSayDefaultPriorityMessage(t *testing.T) {
	srv := newSayFake(t, standardSayHandler)
	code, out, errOut := runSay(t, "", nil, "--socket", srv.path, "--json", "hello")
	if code != 0 || errOut != "" {
		t.Fatalf("default say = code %d out %q err %q", code, out, errOut)
	}
	var payload struct {
		Priority string `json:"priority"`
	}
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("JSON %q: %v", out, err)
	}
	if payload.Priority != "message" {
		t.Fatalf("default priority = %q, want message", payload.Priority)
	}
	cmds, _ := srv.snapshot()
	if got := strings.Join(cmds, "|"); !strings.Contains(got, "SET self PRIORITY message|SPEAK") {
		t.Fatalf("default commands = %q, want SET self PRIORITY message before SPEAK", cmds)
	}
}

func TestSayTextSources(t *testing.T) {
	cases := []struct {
		name     string
		stdin    string
		args     []string
		wantText string
	}{
		{"stdin newline stripped", "line one\n", nil, "line one"},
		{"stdin CRLF stripped", "line\r\n", nil, "line"},
		{"stdin only one newline stripped", "line\n\n", nil, "line\n"},
		{"stdin multiline", "a\nb\n", nil, "a\nb"},
		{"dash forces stdin", "from stdin\n", []string{"-"}, "from stdin"},
		{"double dash dash is literal", "ignored", []string{"--", "-"}, "-"},
		{"positionals join and win", "ignored", []string{"hello", "world"}, "hello world"},
		{"literal flags after double dash", "", []string{"--", "--json", "--engine"}, "--json --engine"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newSayFake(t, standardSayHandler)
			args := append([]string{"--socket", srv.path}, tc.args...)
			code, out, errOut := runSay(t, tc.stdin, nil, args...)
			if code != 0 || out != "" || errOut != "" {
				t.Fatalf("say = code %d out %q err %q", code, out, errOut)
			}
			_, payloads := srv.snapshot()
			if len(payloads) != 1 || payloads[0] != tc.wantText {
				t.Fatalf("payloads = %q, want %q", payloads, tc.wantText)
			}
		})
	}

	t.Run("exact maximum multiline text accepted", func(t *testing.T) {
		// The total cap can be reached only across lines that each fit the
		// 1 MiB per-line cap.
		text := sayMaxText()
		srv := newSayFake(t, standardSayHandler)
		code, _, errOut := runSay(t, text, nil, "--socket", srv.path)
		if code != 0 || errOut != "" {
			t.Fatalf("max text = code %d err %q", code, errOut)
		}
		_, payloads := srv.snapshot()
		if len(payloads) != 1 || len(payloads[0]) != ssipclient.MaxTextBytes {
			t.Fatalf("payload lengths = %d", len(payloads))
		}
	})

	t.Run("stdin with trailing CRLF at exact limit accepted", func(t *testing.T) {
		// 4 MiB + CRLF is accepted because one trailing newline is stripped.
		srv := newSayFake(t, standardSayHandler)
		code, _, errOut := runSay(t, sayMaxText()+"\r\n", nil, "--socket", srv.path)
		if code != 0 || errOut != "" {
			t.Fatalf("max CRLF text = code %d err %q", code, errOut)
		}
	})

	t.Run("oversized stdin rejected before dial", func(t *testing.T) {
		srv := newSayFake(t, standardSayHandler)
		code, out, errOut := runSay(t, sayMaxText()+"c", nil, "--socket", srv.path)
		if code != 2 || out != "" || !strings.Contains(errOut, "exceeds") {
			t.Fatalf("oversized = code %d out %q err %q", code, out, errOut)
		}
		cmds, _ := srv.snapshot()
		if len(cmds) != 0 {
			t.Fatalf("commands after oversized input = %q", cmds)
		}
	})

	t.Run("single line over per-line cap rejected before dial", func(t *testing.T) {
		srv := newSayFake(t, standardSayHandler)
		line := strings.Repeat("d", ssipclient.MaxDataLineBytes+1)
		code, out, errOut := runSay(t, line, nil, "--socket", srv.path)
		if code != 2 || out != "" || !strings.Contains(errOut, "line exceeds") {
			t.Fatalf("overlong line = code %d out %q err %q", code, out, errOut)
		}
		cmds, _ := srv.snapshot()
		if len(cmds) != 0 {
			t.Fatalf("commands after overlong line = %q", cmds)
		}
	})
}

// sayMaxText returns 4 MiB of text split across four lines that each fit the
// daemon default 1 MiB frame limit.
func sayMaxText() string {
	lastLen := ssipclient.MaxTextBytes - 3*ssipclient.MaxDataLineBytes - 3
	return strings.Repeat(strings.Repeat("a", ssipclient.MaxDataLineBytes)+"\n", 3) + strings.Repeat("a", lastLen)
}

func TestSayInputValidation(t *testing.T) {
	cases := []struct {
		name  string
		args  []string
		stdin string
		want  string
	}{
		{"whitespace positional", []string{"   "}, "", "whitespace-only"},
		{"nul positional", []string{"a\x00b"}, "", "NUL"},
		{"invalid utf8 positional", []string{string([]byte{0xff, 0xfe})}, "", "UTF-8"},
		{"invalid utf8 stdin", nil, string([]byte{0xff}), "UTF-8"},
		{"priority invalid", []string{"--priority", "urgent", "hi"}, "", "invalid --priority"},
		{"rate high", []string{"--rate", "101", "hi"}, "", "out of range"},
		{"rate low", []string{"--rate=-101", "hi"}, "", "out of range"},
		{"rate non-numeric", []string{"--rate", "fast", "hi"}, "", "invalid --rate"},
		{"pitch bad", []string{"--pitch", "x", "hi"}, "", "invalid --pitch"},
		{"volume high", []string{"--volume", "101", "hi"}, "", "out of range"},
		{"empty engine", []string{"--engine", "  ", "hi"}, "", "non-empty"},
		{"control engine", []string{"--engine", "a\nb", "hi"}, "", "control character"},
		{"timeout negative", []string{"--timeout", "-1s", "hi"}, "", "must not be negative"},
		{"timeout garbage", []string{"--timeout", "soon", "hi"}, "", "invalid --timeout"},
		{"empty socket", []string{"--socket", "", "hi"}, "", "non-empty"},
		{"bad color", []string{"--color", "rainbow", "hi"}, "", "invalid --color"},
		{"bool inline value", []string{"--json=maybe", "hi"}, "", "does not take value"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"--socket", "/nonexistent/say-test.sock"}, tc.args...)
			code, out, errOut := runSay(t, tc.stdin, nil, args...)
			if code != 2 || out != "" || !strings.Contains(errOut, tc.want) {
				t.Fatalf("code = %d out = %q err = %q, want exit 2 containing %q", code, out, errOut, tc.want)
			}
		})
	}
}

func TestSayErrorExitCodes(t *testing.T) {
	t.Run("set rejection exit 1", func(t *testing.T) {
		srv := newSayFake(t, func(ss *saySession) {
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
				case strings.HasPrefix(cmd, "SET self OUTPUT_MODULE "):
					ss.reply("312 ERR UNKNOWN ENGINE")
				case cmd == "QUIT":
					ss.reply("231 HAPPY HACKING")
					return
				default:
					ss.reply("502 ERR INTERNAL")
					return
				}
			}
		})
		code, out, errOut := runSay(t, "", nil, "--socket", srv.path, "--engine", "missing", "hi")
		if code != 1 || out != "" || !strings.Contains(errOut, "UNKNOWN ENGINE") {
			t.Fatalf("rejection = code %d out %q err %q", code, out, errOut)
		}
		srv.snapshot()
	})

	t.Run("703 canceled exit 1", func(t *testing.T) {
		srv := newSayFake(t, func(ss *saySession) {
			if !ss.handshakeAndData() {
				return
			}
			ss.reply("225-42", "225 OK MESSAGE QUEUED")
			ss.writeEvent(701, 42, "BEGIN")
			ss.writeEvent(703, 42, "CANCELED")
			ss.drainQuit()
		})
		code, out, errOut := runSay(t, "", nil, "--socket", srv.path, "hi")
		if code != 1 || out != "" || !strings.Contains(errOut, "canceled") {
			t.Fatalf("canceled = code %d out %q err %q", code, out, errOut)
		}
		srv.snapshot()
	})

	t.Run("protocol error exit 1", func(t *testing.T) {
		srv := newSayFake(t, func(ss *saySession) {
			if !ss.handshakeAndData() {
				return
			}
			ss.reply("225 OK MESSAGE QUEUED")
			ss.drainQuit()
		})
		code, out, errOut := runSay(t, "", nil, "--socket", srv.path, "hi")
		if code != 1 || out != "" || !strings.Contains(errOut, "protocol error") {
			t.Fatalf("protocol = code %d out %q err %q", code, out, errOut)
		}
	})

	t.Run("unavailable daemon exit 4", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "missing.sock")
		code, out, errOut := runSay(t, "", nil, "--socket", missing, "hi")
		if code != 4 || out != "" || !strings.Contains(errOut, "error:") {
			t.Fatalf("unavailable = code %d out %q err %q", code, out, errOut)
		}
	})

	t.Run("wait timeout exit 4 and sends CANCEL", func(t *testing.T) {
		started := make(chan struct{})
		srv := newSayFake(t, func(ss *saySession) {
			if !ss.handshakeAndData() {
				return
			}
			ss.reply("225-42", "225 OK MESSAGE QUEUED")
			ss.writeEvent(701, 42, "BEGIN")
			close(started)
			for {
				cmd, ok := ss.nextCommand()
				if !ok {
					return
				}
				if cmd == "CANCEL self" {
					ss.reply("213 OK CANCELED")
					ss.writeEvent(703, 42, "CANCELED")
				}
				if cmd == "QUIT" {
					ss.reply("231 HAPPY HACKING")
					return
				}
			}
		})
		start := time.Now()
		code, out, errOut := runSay(t, "", nil, "--socket", srv.path, "--timeout", "40ms", "hi")
		elapsed := time.Since(start)
		if code != 4 || out != "" || !strings.Contains(errOut, "timed out") {
			t.Fatalf("timeout = code %d out %q err %q", code, out, errOut)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("timeout took %v", elapsed)
		}
		<-started
		cmds, _ := srv.snapshot()
		if !strings.Contains(strings.Join(cmds, "|"), "SPEAK|CANCEL self|QUIT") {
			t.Fatalf("timeout commands = %q", cmds)
		}
	})

	t.Run("context cancel exit 1 and sends CANCEL", func(t *testing.T) {
		started := make(chan struct{})
		srv := newSayFake(t, func(ss *saySession) {
			if !ss.handshakeAndData() {
				return
			}
			ss.reply("225-42", "225 OK MESSAGE QUEUED")
			ss.writeEvent(701, 42, "BEGIN")
			close(started)
			for {
				cmd, ok := ss.nextCommand()
				if !ok {
					return
				}
				if cmd == "CANCEL self" {
					ss.reply("213 OK CANCELED")
					ss.writeEvent(703, 42, "CANCELED")
				}
				if cmd == "QUIT" {
					ss.reply("231 HAPPY HACKING")
					return
				}
			}
		})
		ctx, cancel := context.WithCancel(context.Background())
		opts, out, errBuf := testMainOptions()
		opts.In = strings.NewReader("")
		type result struct {
			code int
			out  string
			err  string
		}
		done := make(chan result, 1)
		go func() {
			code := runMain(ctx, []string{"say", "--socket", srv.path, "hi"}, opts)
			done <- result{code: code, out: out.String(), err: errBuf.String()}
		}()
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("server did not reach wait state")
		}
		cancel()
		var res result
		select {
		case res = <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("say did not return after context cancel")
		}
		if res.code != 1 || res.out != "" || !strings.Contains(res.err, "canceled") {
			t.Fatalf("cancel = code %d out %q err %q", res.code, res.out, res.err)
		}
		cmds, _ := srv.snapshot()
		if !strings.Contains(strings.Join(cmds, "|"), "SPEAK|CANCEL self|QUIT") {
			t.Fatalf("cancel commands = %q", cmds)
		}
	})

	t.Run("quiet suppresses error text", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "missing.sock")
		code, out, errOut := runSay(t, "", nil, "--quiet", "--socket", missing, "hi")
		if code != 4 || out != "" || errOut != "" {
			t.Fatalf("quiet error = code %d out %q err %q", code, out, errOut)
		}
	})
}

func sayHomeEnv(t *testing.T, base string) func(*ctl.Options) {
	t.Helper()
	dirs := map[string]string{
		"HOME":            base,
		"XDG_CONFIG_HOME": filepath.Join(base, "config"),
		"XDG_DATA_HOME":   filepath.Join(base, "data"),
		"XDG_STATE_HOME":  filepath.Join(base, "state"),
		"XDG_CACHE_HOME":  filepath.Join(base, "cache"),
		"XDG_RUNTIME_DIR": filepath.Join(base, "run"),
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	return func(o *ctl.Options) {
		o.Getenv = func(k string) string { return dirs[k] }
	}
}

func TestSaySocketResolution(t *testing.T) {
	t.Run("socket bypasses config resolution", func(t *testing.T) {
		srv := newSayFake(t, standardSayHandler)
		code, out, errOut := runSay(t, "", nil,
			"--config", "/nonexistent/does-not-exist.toml", "--socket", srv.path, "hi")
		if code != 0 || out != "" || errOut != "" {
			t.Fatalf("bypass = code %d out %q err %q", code, out, errOut)
		}
		_, payloads := srv.snapshot()
		if len(payloads) != 1 || payloads[0] != "hi" {
			t.Fatalf("payloads = %q", payloads)
		}
	})

	t.Run("config unix transport resolves without runtime", func(t *testing.T) {
		srv := newSayFake(t, standardSayHandler)
		dir := t.TempDir()
		cfg := filepath.Join(dir, "voicego.toml")
		body := "[transports.unix]\nenabled = true\npath = " + fmt.Sprintf("%q", srv.path) + "\n"
		if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		code, out, errOut := runSay(t, "", sayHomeEnv(t, dir), "--config", cfg, "from config")
		if code != 0 || out != "" || errOut != "" {
			t.Fatalf("config resolution = code %d out %q err %q", code, out, errOut)
		}
		_, payloads := srv.snapshot()
		if len(payloads) != 1 || payloads[0] != "from config" {
			t.Fatalf("payloads = %q", payloads)
		}
	})

	t.Run("disabled transport exit 4", func(t *testing.T) {
		srv := newSayFake(t, standardSayHandler)
		dir := t.TempDir()
		cfg := filepath.Join(dir, "voicego.toml")
		body := "[transports.unix]\nenabled = false\npath = " + fmt.Sprintf("%q", srv.path) + "\n"
		if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		code, out, errOut := runSay(t, "", sayHomeEnv(t, dir), "--config", cfg, "hi")
		if code != 4 || out != "" || !strings.Contains(errOut, "disabled") {
			t.Fatalf("disabled = code %d out %q err %q", code, out, errOut)
		}
		srv.snapshot()
	})
}

// sayStallReader blocks in Read until Close releases it, mimicking a stalled
// stdin pipe without needing a real pipe or process.
type sayStallReader struct {
	started   chan struct{}
	release   chan struct{}
	startOnce sync.Once
	closeOnce sync.Once
}

func newSayStallReader() *sayStallReader {
	return &sayStallReader{started: make(chan struct{}), release: make(chan struct{})}
}

func (r *sayStallReader) Read([]byte) (int, error) {
	r.startOnce.Do(func() { close(r.started) })
	<-r.release
	return 0, io.ErrClosedPipe
}

func (r *sayStallReader) Close() error {
	r.closeOnce.Do(func() { close(r.release) })
	return nil
}

func TestSayStdinCancelAndTimeout(t *testing.T) {
	t.Run("stalled stdin timeout exit 4", func(t *testing.T) {
		r := newSayStallReader()
		opts, out, errBuf := testMainOptions()
		opts.In = r
		done := make(chan int, 1)
		go func() {
			done <- runMain(context.Background(),
				[]string{"say", "--socket", "/nonexistent/say-test.sock", "--timeout", "50ms"}, opts)
		}()
		select {
		case <-r.started:
		case <-time.After(3 * time.Second):
			t.Fatal("stdin read did not start")
		}
		select {
		case code := <-done:
			if code != 4 || out.String() != "" || !strings.Contains(errBuf.String(), "timed out") {
				t.Fatalf("timeout = code %d out %q err %q", code, out.String(), errBuf.String())
			}
		case <-time.After(3 * time.Second):
			t.Fatal("say did not return after stdin timeout")
		}
	})

	t.Run("context cancel while reading stdin exit 1", func(t *testing.T) {
		r := newSayStallReader()
		ctx, cancel := context.WithCancel(context.Background())
		opts, out, errBuf := testMainOptions()
		opts.In = r
		done := make(chan int, 1)
		go func() {
			done <- runMain(ctx, []string{"say", "--socket", "/nonexistent/say-test.sock"}, opts)
		}()
		select {
		case <-r.started:
		case <-time.After(3 * time.Second):
			t.Fatal("stdin read did not start")
		}
		cancel()
		select {
		case code := <-done:
			if code != 1 || out.String() != "" || !strings.Contains(errBuf.String(), "canceled") {
				t.Fatalf("cancel = code %d out %q err %q", code, out.String(), errBuf.String())
			}
		case <-time.After(3 * time.Second):
			t.Fatal("say did not return after stdin cancel")
		}
	})
}

func TestSayConfigResolutionExitCodes(t *testing.T) {
	t.Run("missing config exit 2", func(t *testing.T) {
		dir := t.TempDir()
		code, out, errOut := runSay(t, "", sayHomeEnv(t, dir),
			"--config", filepath.Join(dir, "missing.toml"), "hi")
		if code != 2 || out != "" || !strings.Contains(errOut, "does not exist") {
			t.Fatalf("missing config = code %d out %q err %q", code, out, errOut)
		}
	})

	t.Run("invalid config exit 3", func(t *testing.T) {
		dir := t.TempDir()
		cfg := filepath.Join(dir, "voicego.toml")
		if err := os.WriteFile(cfg, []byte("[transports.unix\n"), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		code, out, errOut := runSay(t, "", sayHomeEnv(t, dir), "--config", cfg, "hi")
		if code != 3 || out != "" || errOut == "" {
			t.Fatalf("invalid config = code %d out %q err %q", code, out, errOut)
		}
	})

	t.Run("expired deadline during config resolution exit 4", func(t *testing.T) {
		dir := t.TempDir()
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		opts, out, errBuf := testMainOptions()
		opts.In = strings.NewReader("")
		sayHomeEnv(t, dir)(&opts)
		code := runMain(ctx, []string{"say", "--config", filepath.Join(dir, "missing.toml"), "hi"}, opts)
		if code != 4 || out.String() != "" || !strings.Contains(errBuf.String(), "timed out") {
			t.Fatalf("deadline = code %d out %q err %q", code, out.String(), errBuf.String())
		}
	})

	t.Run("canceled context during config resolution exit 1", func(t *testing.T) {
		dir := t.TempDir()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		opts, out, errBuf := testMainOptions()
		opts.In = strings.NewReader("")
		sayHomeEnv(t, dir)(&opts)
		code := runMain(ctx, []string{"say", "--config", filepath.Join(dir, "missing.toml"), "hi"}, opts)
		if code != 1 || out.String() != "" || !strings.Contains(errBuf.String(), "canceled") {
			t.Fatalf("cancel = code %d out %q err %q", code, out.String(), errBuf.String())
		}
	})
}

func TestSayColorFlagOrder(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.sock")
	cases := []struct {
		name     string
		flags    []string
		wantCode int
		wantESC  bool
	}{
		{"color always", []string{"--color", "always"}, 4, true},
		{"last no-color wins", []string{"--color", "always", "--no-color"}, 4, false},
		{"last color wins", []string{"--no-color", "--color", "always"}, 4, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"--socket", missing}, tc.flags...)
			args = append(args, "hi")
			code, out, errOut := runSay(t, "", nil, args...)
			if code != tc.wantCode || out != "" || errOut == "" {
				t.Fatalf("say = code %d out %q err %q", code, out, errOut)
			}
			if got := strings.Contains(errOut, "\x1b["); got != tc.wantESC {
				t.Fatalf("color escape = %v, want %v (err %q)", got, tc.wantESC, errOut)
			}
		})
	}
	// An invalid --color value is rejected even when --no-color follows.
	code, out, errOut := runSay(t, "", nil,
		"--color", "rainbow", "--no-color", "--socket", missing, "hi")
	if code != 2 || out != "" || !strings.Contains(errOut, "invalid --color") {
		t.Fatalf("invalid color = code %d out %q err %q", code, out, errOut)
	}
}

// sayReadyReader closes ready when Read starts and then blocks on f, letting
// the signal test know the stdin read is in progress before signaling.
type sayReadyReader struct {
	f     *os.File
	ready chan struct{}
	once  sync.Once
}

func (r *sayReadyReader) Read(p []byte) (int, error) {
	r.once.Do(func() { close(r.ready) })
	return r.f.Read(p)
}

func (r *sayReadyReader) Close() error { return r.f.Close() }

// TestSaySignalHelper is re-executed as a child by TestSaySignalCancelsStdinRead.
func TestSaySignalHelper(t *testing.T) {
	if os.Getenv("VOICEGO_SAY_SIGNAL_HELPER") != "1" {
		t.Skip("helper for TestSaySignalCancelsStdinRead")
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	defer pw.Close()
	r := &sayReadyReader{f: pr, ready: make(chan struct{})}
	opts, _, _ := testMainOptions()
	opts.In = r
	opts.Out = os.Stdout
	opts.Err = os.Stderr
	opts.Getenv = func(string) string { return "" }
	done := make(chan int, 1)
	go func() {
		done <- runMain(context.Background(),
			[]string{"say", "--socket", "/nonexistent/say-signal-test.sock"}, opts)
	}()
	select {
	case <-r.ready:
	case <-time.After(5 * time.Second):
		t.Fatal("stdin read did not start")
	}
	fmt.Fprintln(os.Stdout, "READY")
	code := <-done
	fmt.Fprintf(os.Stdout, "EXIT %d\n", code)
	if code != 1 {
		t.Fatalf("code = %d, want 1", code)
	}
}

func TestSaySignalCancelsStdinRead(t *testing.T) {
	signals := []struct {
		name string
		sig  os.Signal
	}{
		{"SIGINT", os.Interrupt},
		{"SIGTERM", syscall.SIGTERM},
	}
	for _, tc := range signals {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSaySignalHelper$")
			cmd.Env = append(os.Environ(), "VOICEGO_SAY_SIGNAL_HELPER=1")
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatalf("stdout pipe: %v", err)
			}
			var stderr strings.Builder
			cmd.Stderr = &stderr
			if err := cmd.Start(); err != nil {
				t.Fatalf("start helper: %v", err)
			}
			scan := bufio.NewScanner(stdout)
			if !scan.Scan() || scan.Text() != "READY" {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
				t.Fatalf("helper ready = %q scan err = %v stderr = %q", scan.Text(), scan.Err(), stderr.String())
			}
			if err := cmd.Process.Signal(tc.sig); err != nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
				t.Fatalf("signal: %v", err)
			}
			var exitLine string
			for scan.Scan() {
				if strings.HasPrefix(scan.Text(), "EXIT ") {
					exitLine = scan.Text()
					break
				}
			}
			if err := cmd.Wait(); err != nil {
				t.Fatalf("helper wait: %v stderr = %q", err, stderr.String())
			}
			if exitLine != "EXIT 1" {
				t.Fatalf("helper %q, stderr = %q", exitLine, stderr.String())
			}
			if !strings.Contains(stderr.String(), "canceled") {
				t.Fatalf("helper stderr = %q", stderr.String())
			}
		})
	}
}

func TestSayCompletionNodeRegistered(t *testing.T) {
	node := sayCompletionNode(ctl.Options{})
	if node == nil || node.Name != "say" {
		t.Fatalf("node = %+v", node)
	}
	seen := map[string]bool{}
	for _, f := range node.Flags {
		seen[f.Name] = true
		if f.Description == "" {
			t.Errorf("flag %q missing completion description", f.Name)
		}
	}
	for name := range sayFlagSpec {
		if !seen[name] {
			t.Errorf("completion missing flag %q", name)
		}
	}
	if !seen["priority"] || !seen["socket"] || !seen["timeout"] {
		t.Fatalf("flags = %+v", node.Flags)
	}
}
