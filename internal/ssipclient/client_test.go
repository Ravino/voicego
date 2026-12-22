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

type fakeServer struct {
	t       *testing.T
	dir     string
	ln      net.Listener
	mu      sync.Mutex
	cmds    []string
	handler func(cmd string) ([]string, bool) // reply lines; false = stall
	wg      sync.WaitGroup
}

func newFakeServer(t *testing.T, handler func(cmd string) ([]string, bool)) *fakeServer {
	t.Helper()
	// Keep the socket path short even when TMPDIR is deep.
	dir, err := os.MkdirTemp("", "vs-")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	ln, err := net.Listen("unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	fs := &fakeServer{t: t, dir: dir, ln: ln, handler: handler}
	fs.wg.Add(1)
	go fs.serve()
	t.Cleanup(fs.close)
	return fs
}

func (f *fakeServer) close() {
	_ = f.ln.Close()
	f.wg.Wait()
}

func (f *fakeServer) path() string { return filepath.Join(f.dir, "s") }

func (f *fakeServer) serve() {
	defer f.wg.Done()
	for {
		conn, err := f.ln.Accept()
		if err != nil {
			return
		}
		f.wg.Add(1)
		go func(c net.Conn) {
			defer f.wg.Done()
			defer c.Close()
			sc := bufio.NewScanner(c)
			for sc.Scan() {
				cmd := sc.Text()
				f.mu.Lock()
				f.cmds = append(f.cmds, cmd)
				h := f.handler
				f.mu.Unlock()
				lines, ok := h(cmd)
				if !ok {
					// Stall until the client gives up and closes.
					time.Sleep(500 * time.Millisecond)
					return
				}
				for _, l := range lines {
					if _, err := c.Write([]byte(l + "\n")); err != nil {
						return
					}
				}
				if strings.HasPrefix(cmd, "QUIT") {
					return
				}
			}
		}(conn)
	}
}

func (f *fakeServer) commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.cmds...)
}

func ok(lines ...string) []string {
	out := make([]string, 0, len(lines)+1)
	for _, l := range lines {
		out = append(out, "250-"+l)
	}
	return append(out, "250 OK")
}

func fullHandler() func(string) ([]string, bool) {
	return func(cmd string) ([]string, bool) {
		if strings.HasPrefix(cmd, "X-LANGUAGES") {
			return ok("en English", "ru Russian"), true
		}
		if strings.HasPrefix(cmd, "X-VOICES") {
			return ok("en male", "en-us female lazy"), true
		}
		switch cmd {
		case "HELLO":
			return ok("voicego 2.7"), true
		case "X-CAPABILITIES":
			return ok(
				"version: 2.7",
				"framing: text",
				"framing: binary; format=1; max_frame_size=1048576",
				"transport: unix; tls=false",
				"transport: tcp; tls=true",
				"mtls: false",
				"engine: espeak-ng",
				"extension: x-test",
			), true
		case "X-ENGINES":
			return ok("espeak-ng enabled default", "null disabled"), true
		case "LIST OUTPUT_MODULES":
			return ok("null", "alsa"), true
		case "LIST SYNTHESIS_VOICES":
			return ok("en\tEnglish\tm1", "de\tnone\tnone"), true
		case "QUIT", "BYE":
			return []string{"250 OK"}, true
		}
		if strings.HasPrefix(cmd, "GET ") {
			return ok("value-" + strings.TrimPrefix(cmd, "GET ")), true
		}
		return []string{"403 ERR not allowed"}, true
	}
}

func TestAllowlistRefusesNonReadOnlyCommands(t *testing.T) {
	cases := []struct {
		verb string
		args []string
	}{
		{"SET", []string{"rate", "100"}},
		{"SPEAK", nil},
		{"STOP", []string{"all"}},
		{"CANCEL", nil},
		{"PAUSE", nil},
		{"SET", []string{"self", "rate"}},
		{"BLOCK", nil},
		{"DEBUG", []string{"on"}},
		{"", nil},
		{"HELLO x", nil},
		{"LIST", nil},
		{"LIST", []string{"CLIENTS"}},
		{"LIST", []string{"OUTPUT_MODULES", "extra"}},
		{"LIST", []string{"SYNTHESIS_VOICES", "en", "m1", "extra"}},
		{"GET", nil},
		{"GET", []string{"RATE", "extra"}},
		{"GET", []string{"SOMETHING"}},
		{"X-ENGINES", []string{"extra"}},
		{"X-LANGUAGES", []string{"a", "b"}},
		{"X-VOICES", []string{"a", "b", "c"}},
		{"X-CAPABILITIES", []string{"x"}},
		{"GET", []string{"RATE\nSPEAK"}},
		{"GET", []string{"RATE;SPEAK"}},
	}
	for _, tc := range cases {
		if _, err := formatCommand(tc.verb, tc.args...); err == nil {
			t.Errorf("formatCommand(%q, %q) succeeded, want refusal", tc.verb, tc.args)
		} else if !errors.Is(err, ErrNotAllowed) {
			t.Errorf("formatCommand(%q, %q) = %v, want ErrNotAllowed", tc.verb, tc.args, err)
		}
	}
}

func TestAllowlistAcceptsReadOnlyCommands(t *testing.T) {
	cases := []struct {
		verb string
		args []string
		want string
	}{
		{"HELLO", nil, "HELLO"},
		{"X-CAPABILITIES", nil, "X-CAPABILITIES"},
		{"X-ENGINES", nil, "X-ENGINES"},
		{"X-LANGUAGES", nil, "X-LANGUAGES"},
		{"X-LANGUAGES", []string{"espeak-ng"}, "X-LANGUAGES espeak-ng"},
		{"X-VOICES", []string{"espeak-ng", "en"}, "X-VOICES espeak-ng en"},
		{"LIST", []string{"MODULES"}, "LIST MODULES"},
		{"LIST", []string{"OUTPUT_MODULES"}, "LIST OUTPUT_MODULES"},
		{"LIST", []string{"SYNTHESIS_VOICES", "en", "m1"}, "LIST SYNTHESIS_VOICES en m1"},
		{"GET", []string{"OUTPUT_MODULE"}, "GET OUTPUT_MODULE"},
		{"GET", []string{"LANGUAGE"}, "GET LANGUAGE"},
		{"GET", []string{"VOICE"}, "GET VOICE"},
		{"GET", []string{"RATE"}, "GET RATE"},
		{"GET", []string{"PITCH"}, "GET PITCH"},
		{"GET", []string{"VOLUME"}, "GET VOLUME"},
		{"GET", []string{"PUNCTUATION"}, "GET PUNCTUATION"},
		{"QUIT", nil, "QUIT"},
		{"BYE", nil, "BYE"},
	}
	for _, tc := range cases {
		got, err := formatCommand(tc.verb, tc.args...)
		if err != nil {
			t.Errorf("formatCommand(%q, %q): %v", tc.verb, tc.args, err)
			continue
		}
		if got != tc.want {
			t.Errorf("formatCommand(%q, %q) = %q, want %q", tc.verb, tc.args, got, tc.want)
		}
	}
}

func TestSnapshotTranscriptParsingAndAllowlist(t *testing.T) {
	fs := newFakeServer(t, fullHandler())
	c := New(fs.path())
	c.DialTimeout = 500 * time.Millisecond
	c.Timeout = 2 * time.Second
	snap, err := c.Snapshot(context.Background(), Options{})
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if len(snap.Errors) != 0 {
		t.Fatalf("Snapshot.Errors = %v", snap.Errors)
	}
	if snap.Capabilities.Version != "2.7" {
		t.Errorf("version = %q", snap.Capabilities.Version)
	}
	if !snap.Capabilities.BinaryFramingSupported || snap.Capabilities.BinaryFormatVersion != 1 || snap.Capabilities.MaxFrameSize != 1048576 {
		t.Errorf("binary caps = %+v", snap.Capabilities)
	}
	if len(snap.Capabilities.Framings) != 2 || len(snap.Capabilities.Transports) != 2 || snap.Capabilities.Transports[1].Name != "tcp" || !snap.Capabilities.Transports[1].TLS {
		t.Errorf("framings/transports = %+v %+v", snap.Capabilities.Framings, snap.Capabilities.Transports)
	}
	if len(snap.Engines) != 2 || snap.Engines[0].Name != "espeak-ng" || !snap.Engines[0].Enabled || !snap.Engines[0].Default || snap.Engines[1].Enabled {
		t.Errorf("engines = %+v", snap.Engines)
	}
	if len(snap.OutputModules) != 2 || snap.OutputModules[0] != "null" {
		t.Errorf("modules = %+v", snap.OutputModules)
	}
	if len(snap.Languages) != 2 || snap.Languages[1].Code != "ru" || snap.Languages[1].Name != "Russian" {
		t.Errorf("languages = %+v", snap.Languages)
	}
	if len(snap.Voices) != 2 || snap.Voices[1].Name != "en-us" || snap.Voices[1].Gender != "female" || !snap.Voices[1].Lazy {
		t.Errorf("voices = %+v", snap.Voices)
	}
	if len(snap.SynthesisVoices) != 2 || snap.SynthesisVoices[0].Language != "English" || snap.SynthesisVoices[0].Variant != "m1" || snap.SynthesisVoices[1].Language != "" || snap.SynthesisVoices[1].Variant != "" {
		t.Errorf("synthesis voices = %+v", snap.SynthesisVoices)
	}
	for _, p := range DefaultGETParams {
		if got, want := snap.Defaults[p], "value-"+p; got != want {
			t.Errorf("Defaults[%s] = %q, want %q", p, got, want)
		}
	}
	cmds := fs.commands()
	if len(cmds) == 0 {
		t.Fatal("no commands recorded")
	}
	for _, cmd := range cmds {
		verb := cmd
		if i := strings.IndexByte(cmd, ' '); i >= 0 {
			verb = cmd[:i]
		}
		if err := validateCommand(verb, strings.Fields(strings.TrimPrefix(cmd, verb))); err != nil {
			t.Errorf("server received non-allowlisted command %q: %v", cmd, err)
		}
	}
	if cmds[0] != "HELLO" {
		t.Errorf("first command = %q, want HELLO", cmds[0])
	}
	if last := cmds[len(cmds)-1]; last != "QUIT" {
		t.Errorf("last command = %q, want QUIT", last)
	}
	for _, forbidden := range []string{"SET", "SPEAK", "STOP", "CANCEL"} {
		for _, cmd := range cmds {
			if strings.HasPrefix(cmd, forbidden+" ") || cmd == forbidden {
				t.Errorf("forbidden command reached wire: %q", cmd)
			}
		}
	}
}

func TestSnapshotEngineOptionAndNoDefaults(t *testing.T) {
	fs := newFakeServer(t, fullHandler())
	c := New(fs.path())
	snap, err := c.Snapshot(context.Background(), Options{Engine: "espeak-ng", NoDefaults: true})
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if snap.RequestedEngine != "espeak-ng" {
		t.Errorf("RequestedEngine = %q", snap.RequestedEngine)
	}
	if len(snap.Defaults) != 0 {
		t.Errorf("Defaults = %v, want empty with NoDefaults", snap.Defaults)
	}
	var sawLang, sawVoice bool
	for _, cmd := range fs.commands() {
		if strings.HasPrefix(cmd, "GET ") {
			t.Errorf("unexpected GET with NoDefaults: %q", cmd)
		}
		if cmd == "X-LANGUAGES espeak-ng" {
			sawLang = true
		}
		if cmd == "X-VOICES espeak-ng" {
			sawVoice = true
		}
	}
	if !sawLang || !sawVoice {
		t.Errorf("engine argument not passed to X-LANGUAGES/X-VOICES; cmds=%v", fs.commands())
	}
}

func TestSnapshotFallbackListModulesAndPerVerbErrors(t *testing.T) {
	fs := newFakeServer(t, func(cmd string) ([]string, bool) {
		switch cmd {
		case "HELLO", "QUIT":
			return []string{"250 OK"}, true
		case "X-CAPABILITIES":
			return []string{"404 ERR no capabilities"}, true
		case "X-ENGINES":
			return ok("null enabled"), true
		case "LIST OUTPUT_MODULES":
			return []string{"404 ERR unknown list"}, true
		case "LIST MODULES":
			return ok("null"), true
		case "X-VOICES":
			return []string{"401 ERR no voice"}, true
		case "LIST SYNTHESIS_VOICES":
			return []string{"401 ERR disabled"}, true
		case "X-LANGUAGES":
			return ok("en English"), true
		}
		if strings.HasPrefix(cmd, "GET RATE") {
			return []string{"401 ERR not set"}, true
		}
		if strings.HasPrefix(cmd, "GET ") {
			return ok("x"), true
		}
		return []string{"500 ERR"}, true
	})
	c := New(fs.path())
	snap, err := c.Snapshot(context.Background(), Options{})
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if len(snap.OutputModules) != 1 || snap.OutputModules[0] != "null" {
		t.Errorf("fallback LIST MODULES failed: %+v", snap.OutputModules)
	}
	if _, bad := snap.Errors["LIST OUTPUT_MODULES"]; bad {
		t.Errorf("fallback success left LIST OUTPUT_MODULES error: %v", snap.Errors)
	}
	for _, key := range []string{"X-CAPABILITIES", "X-VOICES", "LIST SYNTHESIS_VOICES", "GET RATE"} {
		msg, ok := snap.Errors[key]
		if !ok {
			t.Errorf("missing per-verb error for %s: %v", key, snap.Errors)
		} else if msg == "" || strings.ContainsAny(msg, "\r\n") {
			t.Errorf("unsafe error message %q for %s", msg, key)
		}
	}
	if _, ok := snap.Errors["X-ENGINES"]; ok {
		t.Errorf("unexpected error for X-ENGINES: %v", snap.Errors)
	}
	if snap.Defaults["LANGUAGE"] != "x" {
		t.Errorf("Defaults[LANGUAGE] = %q", snap.Defaults["LANGUAGE"])
	}
}

func TestSnapshotSkipsAsyncEvents(t *testing.T) {
	fs := newFakeServer(t, func(cmd string) ([]string, bool) {
		switch cmd {
		case "X-ENGINES":
			return []string{
				"701 BEGIN",
				"701-voicego event",
				"701 END",
				"250-espeak enabled",
				"250 OK",
			}, true
		}
		if lines, ok := fullHandler()(cmd); ok {
			return lines, true
		}
		return []string{"250 OK"}, true
	})
	c := New(fs.path())
	snap, err := c.Snapshot(context.Background(), Options{NoDefaults: true})
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if len(snap.Engines) != 1 || snap.Engines[0].Name != "espeak" {
		t.Errorf("engines after async event = %+v", snap.Engines)
	}
}

func TestVoicesTranscript(t *testing.T) {
	fs := newFakeServer(t, fullHandler())
	c := New(fs.path())
	snap, err := c.Voices(context.Background(), "espeak-ng")
	if err != nil {
		t.Fatalf("Voices: %v", err)
	}
	if len(snap.Languages) != 2 || len(snap.Voices) != 2 || len(snap.SynthesisVoices) != 2 {
		t.Errorf("Voices snapshot = %+v", snap)
	}
	var cmds []string
	for _, cmd := range fs.commands() {
		if strings.HasPrefix(cmd, "GET ") || strings.HasPrefix(cmd, "LIST OUTPUT") || cmd == "X-ENGINES" {
			t.Errorf("Voices sent unnecessary command %q", cmd)
		}
		cmds = append(cmds, cmd)
	}
	wantPrefix := []string{"HELLO", "X-LANGUAGES espeak-ng", "X-VOICES espeak-ng", "LIST SYNTHESIS_VOICES"}
	if len(cmds) < len(wantPrefix) {
		t.Fatalf("commands = %v", cmds)
	}
	for i, want := range wantPrefix {
		if cmds[i] != want {
			t.Errorf("command[%d] = %q, want %q", i, cmds[i], want)
		}
	}
	if cmds[len(cmds)-1] != "QUIT" {
		t.Errorf("last command = %q, want QUIT", cmds[len(cmds)-1])
	}
}

func TestSnapshotUnavailableSocket(t *testing.T) {
	dir, err := os.MkdirTemp("", "vs-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	c := New(filepath.Join(dir, "missing.sock"))
	c.DialTimeout = 200 * time.Millisecond
	_, err = c.Snapshot(context.Background(), Options{})
	if err == nil {
		t.Fatal("Snapshot succeeded on missing socket")
	}
	if !errors.Is(err, ErrUnavailable) {
		t.Errorf("err = %v, want ErrUnavailable", err)
	}
	if _, err := New("").Snapshot(context.Background(), Options{}); !errors.Is(err, ErrUnavailable) {
		t.Errorf("empty socket err = %v, want ErrUnavailable", err)
	}
}

func TestSnapshotTimeoutAndContextCancel(t *testing.T) {
	fs := newFakeServer(t, func(cmd string) ([]string, bool) {
		if cmd == "HELLO" {
			return []string{"250 OK"}, true
		}
		return nil, false // stall
	})
	c := New(fs.path())
	c.Timeout = 120 * time.Millisecond
	start := time.Now()
	_, err := c.Snapshot(context.Background(), Options{})
	if err == nil || !errors.Is(err, ErrTimeout) {
		t.Fatalf("err = %v, want ErrTimeout", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("timeout took %s, want bounded", elapsed)
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	c.Timeout = 5 * time.Second
	start = time.Now()
	_, err = c.Snapshot(ctx, Options{})
	if err == nil {
		t.Fatal("cancelled Snapshot succeeded")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("cancelled call took %s, want prompt return", elapsed)
	}
}

func TestSnapshotProtocolErrorsAndLimits(t *testing.T) {
	fs := newFakeServer(t, func(cmd string) ([]string, bool) {
		if cmd == "HELLO" {
			return []string{"250 OK"}, true
		}
		return []string{"not a status line"}, true
	})
	c := New(fs.path())
	_, err := c.Snapshot(context.Background(), Options{})
	if !errors.Is(err, ErrProtocol) {
		t.Fatalf("malformed line err = %v, want ErrProtocol", err)
	}

	big := "250-" + strings.Repeat("a", MaxLineBytes+10)
	fs2 := newFakeServer(t, func(cmd string) ([]string, bool) {
		if cmd == "HELLO" {
			return []string{"250 OK"}, true
		}
		return []string{big}, true
	})
	c2 := New(fs2.path())
	_, err = c2.Snapshot(context.Background(), Options{})
	if !errors.Is(err, ErrProtocol) {
		t.Fatalf("oversized line err = %v, want ErrProtocol", err)
	}
}

func TestSanitizeAndSplitStatusLine(t *testing.T) {
	code, sep, text, ok := splitStatusLine("250 OK")
	if !ok || code != 250 || sep != ' ' || text != "OK" {
		t.Errorf("splitStatusLine = %d %c %q %v", code, sep, text, ok)
	}
	for _, bad := range []string{"", "25", "25x-ok", "250xok", "abc ok"} {
		if _, _, _, ok := splitStatusLine(bad); ok {
			t.Errorf("splitStatusLine(%q) accepted", bad)
		}
	}
	if got := sanitizeMessage("bad\r\nline\x00"); strings.ContainsAny(got, "\r\n\x00") {
		t.Errorf("sanitizeMessage left control bytes: %q", got)
	}
	long := sanitizeMessage(strings.Repeat("z", maxSanitizedMessage+50))
	if len(long) > maxSanitizedMessage+3 {
		t.Errorf("long message not capped: len=%d", len(long))
	}
}

// TestSnapshotLargeVoiceCatalog: a real X-VOICES reply with more than the old
// 10000-line ceiling must be read, parsed and bounded by MaxResponseBytes.
func TestSnapshotLargeVoiceCatalog(t *testing.T) {
	const voiceCount = 12000
	voiceLines := make([]string, 0, voiceCount+1)
	for i := 0; i < voiceCount; i++ {
		voiceLines = append(voiceLines, fmt.Sprintf("284-voice-%05d male lazy", i))
	}
	voiceLines = append(voiceLines, "284 OK VOICE LIST SENT")
	base := fullHandler()
	fs := newFakeServer(t, func(cmd string) ([]string, bool) {
		if strings.HasPrefix(cmd, "X-VOICES") {
			return voiceLines, true
		}
		return base(cmd)
	})
	c := New(fs.path())
	snap, err := c.Snapshot(context.Background(), Options{Engine: "espeak-ng", NoDefaults: true})
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if len(snap.Voices) != voiceCount {
		t.Fatalf("voices = %d, want %d", len(snap.Voices), voiceCount)
	}
	if got := snap.Voices[voiceCount-1].Name; got != fmt.Sprintf("voice-%05d", voiceCount-1) {
		t.Errorf("last voice = %q", got)
	}
	if msg, ok := snap.Errors["X-VOICES espeak-ng"]; ok {
		t.Errorf("X-VOICES error = %q", msg)
	}
}

// TestReadReplyLimitedBounds: both the line cap and the payload byte cap fail
// with ErrProtocol before unbounded buffering.
func TestReadReplyLimitedBounds(t *testing.T) {
	t.Parallel()
	payload := "284-a\n284-b\n284 OK\n"
	cases := []struct {
		name     string
		maxLines int
		maxBytes int
		wantSub  string
	}{
		{name: "line cap", maxLines: 2, maxBytes: 1 << 20, wantSub: "response exceeds 2 lines"},
		{name: "byte cap", maxLines: 100, maxBytes: 8, wantSub: "response exceeds 8 bytes"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rep, err := readReplyLimited(bufio.NewReader(strings.NewReader(payload)), "X-VOICES", tc.maxLines, tc.maxBytes)
			if rep != nil {
				t.Fatalf("reply = %+v, want nil", rep)
			}
			if !errors.Is(err, ErrProtocol) {
				t.Fatalf("err = %v, want ErrProtocol", err)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("err = %v, want substring %q", err, tc.wantSub)
			}
		})
	}
}

func TestReadReplyLargeCatalogOverOldLimit(t *testing.T) {
	t.Parallel()
	const n = 12001
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "284-voice-%05d female lazy\n", i)
	}
	b.WriteString("284 OK VOICE LIST SENT\n")
	rep, err := readReply(bufio.NewReader(strings.NewReader(b.String())), "X-VOICES")
	if err != nil {
		t.Fatalf("readReply: %v", err)
	}
	if rep.Code != 284 || len(rep.Continuations) != n || rep.Lines != n+1 {
		t.Fatalf("reply code=%d continuations=%d lines=%d, want 284/%d/%d",
			rep.Code, len(rep.Continuations), rep.Lines, n, n+1)
	}
}
