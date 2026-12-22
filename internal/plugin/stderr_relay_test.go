package enginehost

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
)

type recordedLog struct {
	level slog.Level
	msg   string
	attrs map[string]any
}

type recordingState struct {
	mu      sync.Mutex
	records []recordedLog
}

type recordingHandler struct {
	state *recordingState
	level slog.Level
	attrs []slog.Attr
}

func (h *recordingHandler) Enabled(_ context.Context, l slog.Level) bool { return l >= h.level }

func (h *recordingHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]any, len(h.attrs)+r.NumAttrs())
	for _, a := range h.attrs {
		attrs[a.Key] = a.Value.Any()
	}
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.Any()
		return true
	})
	h.state.mu.Lock()
	h.state.records = append(h.state.records, recordedLog{level: r.Level, msg: r.Message, attrs: attrs})
	h.state.mu.Unlock()
	return nil
}

func (h *recordingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	cp := *h
	cp.attrs = append(append([]slog.Attr(nil), h.attrs...), attrs...)
	return &cp
}

func (h *recordingHandler) WithGroup(string) slog.Handler { return h }

func (h *recordingHandler) snapshot() []recordedLog {
	h.state.mu.Lock()
	defer h.state.mu.Unlock()
	out := make([]recordedLog, len(h.state.records))
	copy(out, h.state.records)
	return out
}

func newRecordingLogger(level slog.Level) (*slog.Logger, *recordingHandler) {
	h := &recordingHandler{state: &recordingState{}, level: level}
	return slog.New(h), h
}

func TestRelayStderrParsesLevelsAndAttribution(t *testing.T) {
	logger, h := newRecordingLogger(slog.LevelDebug)
	input := strings.Join([]string{
		`{"level":"DEBUG","msg":"json-debug","utterance_id":"u1","err":"x"}`,
		`{"level":"WARN","msg":"json-warn"}`,
		`level=INFO msg="text-info"`,
		`level=ERROR msg="text-error"`,
		`time=2026-01-01T00:00:00.000Z level=DEBUG msg="engine synthesize start" component=espeak-ng utterance_id=u1 text_len=42`,
		`2026-01-01T00:00:00Z [DEBUG] hclog-debug`,
		`2026-01-01T00:00:00Z [WARN] hclog-warn`,
		`plain ambiguous line`,
		`something fatal happened`,
		`a panic occurred`,
		`some error here`,
		``,
	}, "\n")
	relayStderr(strings.NewReader(input), logger.With("engine", "fake"))

	records := h.snapshot()
	byMsg := map[string]recordedLog{}
	for _, r := range records {
		byMsg[r.msg] = r
		if r.attrs["engine"] != "fake" {
			t.Errorf("record %q engine attr = %v, want fake", r.msg, r.attrs["engine"])
		}
	}
	check := func(msg string, want slog.Level) {
		t.Helper()
		r, ok := byMsg[msg]
		if !ok {
			t.Errorf("missing record for %q; got %v", msg, msgList(records))
			return
		}
		if r.level != want {
			t.Errorf("record %q level = %v, want %v", msg, r.level, want)
		}
	}
	check("json-debug", slog.LevelDebug)
	check("json-warn", slog.LevelWarn)
	check("text-info", slog.LevelInfo)
	check("text-error", slog.LevelError)
	check("engine synthesize start", slog.LevelDebug)
	check("2026-01-01T00:00:00Z [DEBUG] hclog-debug", slog.LevelDebug)
	check("2026-01-01T00:00:00Z [WARN] hclog-warn", slog.LevelWarn)
	check("plain ambiguous line", slog.LevelInfo)
	check("something fatal happened", slog.LevelError)
	check("a panic occurred", slog.LevelError)
	check("some error here", slog.LevelError)
	if r := byMsg["json-debug"]; r.attrs["utterance_id"] != "u1" || r.attrs["err"] != "x" {
		t.Errorf("JSON attrs not preserved: %v", r.attrs)
	}
	if r, ok := byMsg["engine synthesize start"]; !ok {
		t.Errorf("missing parsed slog text line; got %v", msgList(records))
	} else {
		if r.attrs["component"] != "espeak-ng" || r.attrs["utterance_id"] != "u1" || r.attrs["text_len"] != int64(42) {
			t.Errorf("slog text attrs = %v", r.attrs)
		}
		if _, hasTime := r.attrs["time"]; hasTime {
			t.Errorf("time leaked into attrs: %v", r.attrs)
		}
	}
	if len(records) != 11 {
		t.Errorf("records = %d, want 11 (blank line skipped): %v", len(records), msgList(records))
	}
}

func msgList(records []recordedLog) []string {
	out := make([]string, len(records))
	for i, r := range records {
		out[i] = r.msg
	}
	return out
}

func TestRelayStderrSuppressesDebugAtInfo(t *testing.T) {
	logger, h := newRecordingLogger(slog.LevelInfo)
	input := strings.Join([]string{
		`{"level":"DEBUG","msg":"json-debug"}`,
		`level=DEBUG msg="text-debug"`,
		`[DEBUG] hclog-debug`,
		`level=INFO msg="text-info"`,
		`level=WARN msg="text-warn"`,
		`level=ERROR msg="text-error"`,
	}, "\n")
	relayStderr(strings.NewReader(input), logger.With("engine", "fake"))
	records := h.snapshot()
	if len(records) != 3 {
		t.Fatalf("records = %v, want 3 non-debug", msgList(records))
	}
	for _, r := range records {
		if strings.Contains(r.msg, "debug") || r.level < slog.LevelInfo {
			t.Errorf("debug record leaked at info: %+v", r)
		}
	}
}

func TestRelayStderrLongMalformedPartialAndTruncation(t *testing.T) {
	logger, h := newRecordingLogger(slog.LevelDebug)
	long := "LONG" + strings.Repeat("x", 20000) + " error"
	input := strings.Join([]string{
		long,
		`{"level":"info", broken json`,
		`not json {"level":"WARN","msg":"trailing"}`,
		`last partial line`,
	}, "\n")
	input = strings.TrimSuffix(input, "\n")
	relayStderr(strings.NewReader(input), logger.With("engine", "fake"))
	records := h.snapshot()
	if len(records) != 4 {
		t.Fatalf("records = %v, want 4", msgList(records))
	}
	longRec := records[0]
	if len(longRec.msg) > maxStderrLineBytes {
		t.Errorf("truncated message length = %d, want <= %d", len(longRec.msg), maxStderrLineBytes)
	}
	if !strings.HasPrefix(longRec.msg, "LONG") || !strings.HasSuffix(longRec.msg, stderrTruncationSuffix) {
		t.Errorf("truncated message = %q...%q", longRec.msg[:10], longRec.msg[len(longRec.msg)-20:])
	}
	if records[1].level != slog.LevelInfo || !strings.Contains(records[1].msg, "broken json") {
		t.Errorf("malformed JSON record = %+v, want Info with raw line", records[1])
	}
	// A malformed JSON line whose compact form contains no recognized level is
	// forwarded verbatim; "trailing" JSON is not valid JSON as a whole line.
	if records[2].msg != `not json {"level":"WARN","msg":"trailing"}` {
		t.Errorf("trailing record msg = %q", records[2].msg)
	}
	// No newline before EOF: trailing partial line still flushed.
	if records[3].msg != "last partial line" {
		t.Errorf("partial record msg = %q", records[3].msg)
	}
}

func TestRelayStderrDrainsLongPipeWithoutDeadlock(t *testing.T) {
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	logger, h := newRecordingLogger(slog.LevelDebug)

	writeDone := make(chan error, 1)
	go func() {
		_, werr := pw.Write([]byte("LONG_MARKER" + strings.Repeat("X", 1<<20) + "\nafter-line\n"))
		if cerr := pw.Close(); werr == nil {
			werr = cerr
		}
		writeDone <- werr
	}()
	relayDone := make(chan struct{})
	go func() {
		relayStderr(pr, logger.With("engine", "fake"))
		_ = pr.Close()
		close(relayDone)
	}()

	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatalf("write: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("writer blocked: relay did not drain long stderr line")
	}
	select {
	case <-relayDone:
	case <-time.After(5 * time.Second):
		t.Fatal("relay did not finish after EOF")
	}
	records := h.snapshot()
	if len(records) != 2 {
		t.Fatalf("records = %d, want 2", len(records))
	}
	if !strings.HasPrefix(records[0].msg, "LONG_MARKER") || len(records[0].msg) > maxStderrLineBytes {
		t.Errorf("first record len=%d prefix=%q", len(records[0].msg), records[0].msg[:min(20, len(records[0].msg))])
	}
	if records[1].msg != "after-line" {
		t.Errorf("second record = %q, want after-line", records[1].msg)
	}
}

// syncBuffer is a goroutine-safe slog output sink for integration tests.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func writeExecutable(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatalf("write executable %s: %v", path, err)
	}
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatalf("chmod executable %s: %v", path, err)
	}
}

func mkPluginDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatalf("chmod plugin dir: %v", err)
	}
	return dir
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func runWrapperPlugin(t *testing.T, hostLevel slog.Level, envLevel string, wrapperBody string) *syncBuffer {
	t.Helper()
	stub := buildStub(t)
	pluginDir := mkPluginDir(t)
	wrapper := filepath.Join(pluginDir, "voicego-engine-stub")
	script := "#!/bin/sh\n" + wrapperBody + "\nexec " + shellSingleQuote(stub) + ` "$@"` + "\n"
	writeExecutable(t, wrapper, script)

	buf := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: hostLevel}))
	s, err := New(Config{
		Logger:           logger,
		PluginLogLevel:   envLevel,
		PluginLogFormat:  "text",
		RuntimeBase:      shortRuntimeBase(t),
		HealthInterval:   20 * time.Millisecond,
		HandshakeTimeout: 10 * time.Second,
		DrainTimeout:     2 * time.Second,
		Backoff:          []time.Duration{10 * time.Millisecond},
	}, pluginDir, []EngineSpec{{Name: "stub", Load: LoadEager}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	if st, ok := s.State("stub"); !ok || st != StateReady {
		t.Fatalf("state = %s (ok=%t), want READY", st, ok)
	}
	client, err := s.EnsureReady(ctx, "stub")
	if err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}
	stream, err := client.Synthesize(ctx, &enginev1.SynthRequest{Text: "hi", UtteranceId: "u-relay"})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	for {
		_, rerr := stream.Recv()
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			t.Fatalf("Recv: %v", rerr)
		}
	}
	return buf
}

// waitForOutput polls buf until every marker is present or timeout elapses.
// Engine stderr is relayed by a host goroutine asynchronously from the gRPC
// stream, so tests must wait for the last expected line instead of reading the
// buffer the instant the RPC ends. relayStderr processes the pipe sequentially,
// so seeing the last marker also guarantees all earlier lines were emitted.
func waitForOutput(t *testing.T, buf *syncBuffer, timeout time.Duration, markers ...string) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		out := buf.String()
		missing := false
		for _, m := range markers {
			if !strings.Contains(out, m) {
				missing = true
				break
			}
		}
		if !missing || !time.Now().Before(deadline) {
			return out
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestSupervisorRelaysEngineStderrWithAttributionDebug(t *testing.T) {
	body := `printf '%s\n' '{"level":"DEBUG","msg":"fake-json-debug","utterance_id":"u1"}' >&2
printf '%s\n' 'level=INFO msg="fake-text-info"' >&2
printf '%s\n' 'time=2026-01-01T00:00:00.000Z level=DEBUG msg="engine synthesize start fake" component=stub utterance_id=u1 text_len=12' >&2
printf '%s\n' '2026-01-01T00:00:00Z [WARN] fake-hclog-warn' >&2
printf '%s\n' '2026-01-01T00:00:00Z [DEBUG] fake-hclog-debug' >&2
printf '%s\n' 'fake fallback error line' >&2
printf '%s\n' 'fake malformed {json' >&2
printf '%s\n' 'level=ERROR msg="fake-text-error"' >&2
{ printf 'LONG_MARKER'; head -c 200000 /dev/zero | tr '\0' 'L'; printf '\n'; } >&2
printf '%s\n' 'after-long-line' >&2
true`
	buf := runWrapperPlugin(t, slog.LevelDebug, "debug", body)
	// The SDK emits its "engine synthesize start" debug line during Synthesize;
	// wait until the async stderr relay has forwarded it (and therefore every
	// wrapper line written before exec, including the long truncated one).
	out := waitForOutput(t, buf, 5*time.Second, `msg="engine synthesize start"`)

	markers := map[string]string{
		"fake-json-debug":              "level=DEBUG",
		"fake-text-info":               "level=INFO",
		"engine synthesize start fake": "level=DEBUG",
		"fake-hclog-warn":              "level=WARN",
		"fake-hclog-debug":             "level=DEBUG",
		"fake fallback error line":     "level=ERROR",
		"fake malformed":               "level=INFO",
		"fake-text-error":              "level=ERROR",
		"after-long-line":              "level=INFO",
	}
	lines := strings.Split(out, "\n")
	for marker, wantLevel := range markers {
		count := 0
		goodLevel := false
		goodEngine := false
		for _, line := range lines {
			if strings.Contains(line, marker) {
				count++
				if strings.Contains(line, wantLevel) {
					goodLevel = true
				}
				if strings.Contains(line, "engine=stub") {
					goodEngine = true
				}
			}
		}
		if count != 1 {
			t.Errorf("marker %q appears %d times, want exactly 1", marker, count)
		}
		if !goodLevel {
			t.Errorf("marker %q line missing %s", marker, wantLevel)
		}
		if !goodEngine {
			t.Errorf("marker %q line missing engine=stub", marker)
		}
	}
	if !strings.Contains(out, `msg="engine synthesize start"`) {
		t.Errorf("debug engine SDK log missing clean msg from host output")
	}
	if strings.Contains(out, `msg="time=`) {
		t.Errorf("relayed slog text line nested raw time/level into msg")
	}
	if !strings.Contains(out, "component=stub") || !strings.Contains(out, "text_len=12") {
		t.Errorf("relayed slog text attrs missing from host output")
	}
	if strings.Contains(out, "json-debug") && !strings.Contains(out, "fake-json-debug") {
		t.Errorf("unexpected debug leak")
	}
	// Long line truncated: no single host output line carries the full 200 KB.
	maxLine := 0
	for _, line := range lines {
		if len(line) > maxLine {
			maxLine = len(line)
		}
	}
	if maxLine > maxStderrLineBytes+512 {
		t.Errorf("longest host log line = %d bytes, want bounded (relay max %d)", maxLine, maxStderrLineBytes)
	}
	if !strings.Contains(out, "LONG_MARKER") || !strings.Contains(out, stderrTruncationSuffix) {
		t.Errorf("truncated long stderr line missing marker/suffix")
	}
}

func TestSupervisorSuppressesEngineDebugAtInfo(t *testing.T) {
	body := `printf '%s\n' '{"level":"DEBUG","msg":"fake-json-debug"}' >&2
printf '%s\n' 'level=DEBUG msg="fake-text-debug"' >&2
printf '%s\n' '[DEBUG] fake-hclog-debug' >&2
printf '%s\n' 'level=INFO msg="fake-info-visible"' >&2
printf '%s\n' 'level=WARN msg="fake-warn-visible"' >&2
true`
	buf := runWrapperPlugin(t, slog.LevelInfo, "info", body)
	out := waitForOutput(t, buf, 5*time.Second, "fake-warn-visible")
	for _, marker := range []string{"fake-json-debug", "fake-text-debug", "fake-hclog-debug", "engine synthesize start"} {
		if strings.Contains(out, marker) {
			t.Errorf("debug marker %q leaked at info level:\n%s", marker, out)
		}
	}
	for _, marker := range []string{"fake-info-visible", "fake-warn-visible"} {
		if c := strings.Count(out, marker); c != 1 {
			t.Errorf("marker %q count = %d, want 1", marker, c)
		}
	}
	if !strings.Contains(out, "engine=stub") {
		t.Errorf("engine attribution missing at info")
	}
}

func TestSupervisorCapturesCrashStderr(t *testing.T) {
	pluginDir := stubDir(t)
	cfgPath := writeStubConfig(t, "mode = \"crash_on_synth\"\ncrash_on_synth_n = 2\nmin_duration = \"10ms\"\n")
	buf := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	s, err := New(Config{
		Logger:           logger,
		PluginLogLevel:   "info",
		PluginLogFormat:  "text",
		RuntimeBase:      shortRuntimeBase(t),
		HealthInterval:   20 * time.Millisecond,
		HandshakeTimeout: 10 * time.Second,
		DrainTimeout:     2 * time.Second,
		Backoff:          []time.Duration{5 * time.Second},
	}, pluginDir, []EngineSpec{{Name: "stub", Load: LoadEager, ConfigPath: cfgPath}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	client, err := s.EnsureReady(ctx, "stub")
	if err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}
	stream, err := client.Synthesize(ctx, &enginev1.SynthRequest{Text: "crash", UtteranceId: "u-crash"})
	if err == nil {
		for {
			_, rerr := stream.Recv()
			if rerr != nil {
				break
			}
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		out := buf.String()
		if strings.Contains(out, "crash_on_synth aborting process") {
			if !strings.Contains(out, "engine=stub") {
				t.Errorf("crash stderr line missing engine=stub attribution: %s", out)
			}
			if c := strings.Count(out, "crash_on_synth aborting process"); c != 1 {
				t.Errorf("crash stderr line count = %d, want 1", c)
			}
			// The stub logs the crash line at ERROR through its pre-Serve
			// env-configured logger, so the host relays it at ERROR.
			for _, line := range strings.Split(out, "\n") {
				if strings.Contains(line, "crash_on_synth aborting process") &&
					!strings.Contains(line, "level=ERROR") {
					t.Errorf("crash line level = %q, want ERROR", line)
				}
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("crash stderr line not captured; output:\n%s", out)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestRunnerStderrReturnsEOF instantiates a runner to verify go-plugin's
// stderr reader is an immediate-EOF stream (the relay owns the real pipe).
func TestRunnerStderrReturnsEOF(t *testing.T) {
	cmd := exec.Command("/bin/true")
	r, err := newLauncherRunner(cmd, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("newLauncherRunner: %v", err)
	}
	r.closePipes()
	buf := make([]byte, 16)
	if n, err := r.Stderr().Read(buf); n != 0 || err != io.EOF {
		t.Errorf("Stderr().Read = (%d, %v), want (0, EOF)", n, err)
	}
}
