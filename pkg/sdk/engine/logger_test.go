package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"

	enginev1 "voicego/pkg/api/engine/v1"
)

func TestNewLoggerFromEnvLevelsFormatsAndComponent(t *testing.T) {
	t.Run("debug json with component", func(t *testing.T) {
		t.Setenv(PluginLogLevelEnv, "debug")
		t.Setenv(PluginLogFormatEnv, "json")
		var buf bytes.Buffer
		logger := newLoggerFromEnv(&buf, "voicego-engine-espeak")
		logger.Debug("debug-msg", "k", "v")
		var obj map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(buf.String())), &obj); err != nil {
			t.Fatalf("json line invalid: %v (%q)", err, buf.String())
		}
		if obj["level"] != "DEBUG" || obj["msg"] != "debug-msg" || obj["component"] != "voicego-engine-espeak" || obj["k"] != "v" {
			t.Errorf("log object = %v", obj)
		}
	})

	t.Run("text info default", func(t *testing.T) {
		t.Setenv(PluginLogLevelEnv, "")
		t.Setenv(PluginLogFormatEnv, "")
		var buf bytes.Buffer
		logger := newLoggerFromEnv(&buf, "comp")
		logger.Debug("hidden")
		logger.Info("shown")
		out := buf.String()
		if strings.Contains(out, "hidden") {
			t.Errorf("debug emitted at default info: %q", out)
		}
		if !strings.Contains(out, "msg=shown") || !strings.Contains(out, "component=comp") {
			t.Errorf("text output = %q", out)
		}
	})

	t.Run("invalid values fall back safely", func(t *testing.T) {
		t.Setenv(PluginLogLevelEnv, "bogus")
		t.Setenv(PluginLogFormatEnv, "xml")
		var buf bytes.Buffer
		logger := newLoggerFromEnv(&buf, "")
		logger.Debug("hidden")
		logger.Info("shown")
		out := buf.String()
		if strings.Contains(out, "hidden") || !strings.Contains(out, "msg=shown") {
			t.Errorf("fallback output = %q", out)
		}
		if strings.Contains(out, `"msg"`) {
			t.Errorf("invalid format produced JSON: %q", out)
		}
	})

	t.Run("warn suppresses info", func(t *testing.T) {
		t.Setenv(PluginLogLevelEnv, "WARNING")
		t.Setenv(PluginLogFormatEnv, "TEXT")
		var buf bytes.Buffer
		logger := newLoggerFromEnv(&buf, "")
		logger.Info("info-hidden")
		logger.Warn("warn-shown")
		logger.Error("error-shown")
		out := buf.String()
		if strings.Contains(out, "info-hidden") {
			t.Errorf("info emitted at warn: %q", out)
		}
		if !strings.Contains(out, "warn-shown") || !strings.Contains(out, "error-shown") {
			t.Errorf("warn/error missing: %q", out)
		}
	})
}

func TestLoggerFromEnvCapturesStderrBeforeServe(t *testing.T) {
	t.Setenv(PluginLogLevelEnv, "debug")
	t.Setenv(PluginLogFormatEnv, "json")

	oldStderr := os.Stderr
	captureR, captureW, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe 1: %v", err)
	}
	redirectR, redirectW, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe 2: %v", err)
	}
	defer func() {
		os.Stderr = oldStderr
		_ = captureR.Close()
		_ = captureW.Close()
		_ = redirectR.Close()
		_ = redirectW.Close()
	}()

	// Simulate pre-Serve creation: os.Stderr points at captureW.
	os.Stderr = captureW
	logger := LoggerFromEnv("voicego-engine-test")
	// Simulate go-plugin redirecting os.Stderr during Serve after the logger
	// was constructed.
	os.Stderr = redirectW
	logger.Debug("pre-serve-captured")
	_ = captureW.Close()
	_ = redirectW.Close()
	os.Stderr = oldStderr

	captured, err := io.ReadAll(captureR)
	if err != nil {
		t.Fatalf("read captured: %v", err)
	}
	redirected, err := io.ReadAll(redirectR)
	if err != nil {
		t.Fatalf("read redirected: %v", err)
	}
	if len(redirected) != 0 {
		t.Errorf("logger wrote to post-Serve redirected stderr: %q", redirected)
	}
	var obj map[string]any
	line := strings.TrimSpace(string(captured))
	if err := json.Unmarshal([]byte(line), &obj); err != nil {
		t.Fatalf("captured line invalid JSON: %v (%q)", err, line)
	}
	if obj["level"] != "DEBUG" || obj["msg"] != "pre-serve-captured" || obj["component"] != "voicego-engine-test" {
		t.Errorf("captured log = %v", obj)
	}
}

func TestDefaultLoggerHonorsEnv(t *testing.T) {
	t.Setenv(PluginLogLevelEnv, "debug")
	t.Setenv(PluginLogFormatEnv, "json")

	oldStderr := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stderr = w
	logger := defaultLogger()
	os.Stderr = oldStderr
	logger.Debug("default-debug")
	_ = w.Close()
	out, _ := io.ReadAll(r)
	_ = r.Close()
	var obj map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(out), &obj); err != nil {
		t.Fatalf("default logger output invalid JSON: %v (%q)", err, out)
	}
	if obj["level"] != "DEBUG" || obj["msg"] != "default-debug" {
		t.Errorf("default logger record = %v", obj)
	}
}

type sdkLogRecord struct {
	level slog.Level
	msg   string
	attrs map[string]any
}

type sdkLogCapture struct {
	mu      sync.Mutex
	level   slog.Level
	records []sdkLogRecord
}

func (h *sdkLogCapture) Enabled(_ context.Context, l slog.Level) bool { return l >= h.level }
func (h *sdkLogCapture) Handle(_ context.Context, r slog.Record) error {
	attrs := map[string]any{}
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.Any()
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, sdkLogRecord{level: r.Level, msg: r.Message, attrs: attrs})
	h.mu.Unlock()
	return nil
}
func (h *sdkLogCapture) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *sdkLogCapture) WithGroup(string) slog.Handler      { return h }
func (h *sdkLogCapture) snapshot() []sdkLogRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]sdkLogRecord(nil), h.records...)
}

func TestAdapterSynthesizeLogging(t *testing.T) {
	synthOK := func(_ context.Context, _ *enginev1.SynthRequest, sink Sink) error {
		return sink.WritePCM([]byte{1, 2}, 1000, 1, enginev1.PCMFormat_PCM_S16LE)
	}
	req := &enginev1.SynthRequest{
		UtteranceId: "u-1",
		Voice:       "voice-a",
		Language:    "en",
		Text:        "secret spoken text",
	}

	t.Run("complete at debug without raw text", func(t *testing.T) {
		fe := &fakeEngine{synthFn: synthOK}
		a := Adapt(fe).(*adapter)
		cap := &sdkLogCapture{level: slog.LevelDebug}
		a.logger = slog.New(cap)
		stream := &fakeSynthStream{ctx: context.Background()}
		if err := a.Synthesize(req, stream); err != nil {
			t.Fatalf("Synthesize: %v", err)
		}
		recs := cap.snapshot()
		if len(recs) != 2 {
			t.Fatalf("records = %d, want start+complete: %+v", len(recs), recs)
		}
		if recs[0].msg != "engine synthesize start" || recs[0].level != slog.LevelDebug {
			t.Errorf("start record = %+v", recs[0])
		}
		if recs[0].attrs["utterance_id"] != "u-1" || recs[0].attrs["text_len"] != int64(len(req.Text)) {
			t.Errorf("start attrs = %v", recs[0].attrs)
		}
		if recs[1].msg != "engine synthesize complete" || recs[1].level != slog.LevelDebug {
			t.Errorf("complete record = %+v", recs[1])
		}
		if recs[1].attrs["chunks"] != int64(1) || recs[1].attrs["bytes"] != int64(2) {
			t.Errorf("complete attrs = %v", recs[1].attrs)
		}
		for _, r := range recs {
			if strings.Contains(r.msg, req.Text) {
				t.Errorf("raw speech text logged in msg: %q", r.msg)
			}
			for k, v := range r.attrs {
				if strings.Contains(k, req.Text) || strings.Contains(stringify(v), req.Text) {
					t.Errorf("raw speech text logged in attr %s=%v", k, v)
				}
			}
		}
	})

	t.Run("failure logs error", func(t *testing.T) {
		fe := &fakeEngine{synthFn: func(context.Context, *enginev1.SynthRequest, Sink) error {
			return errors.New("synth boom")
		}}
		a := Adapt(fe).(*adapter)
		cap := &sdkLogCapture{level: slog.LevelDebug}
		a.logger = slog.New(cap)
		stream := &fakeSynthStream{ctx: context.Background()}
		if err := a.Synthesize(req, stream); err == nil {
			t.Fatal("Synthesize succeeded, want error")
		}
		var failed *sdkLogRecord
		for i := range cap.snapshot() {
			recs := cap.snapshot()
			if recs[i].msg == "engine synthesize failed" {
				failed = &recs[i]
			}
		}
		if failed == nil {
			t.Fatalf("missing synthesize failed record: %+v", cap.snapshot())
		}
		if failed.level != slog.LevelError {
			t.Errorf("failed level = %v, want ERROR", failed.level)
		}
		if s, _ := failed.attrs["err"].(string); !strings.Contains(s, "synth boom") {
			t.Errorf("failed err attr = %v", failed.attrs["err"])
		}
	})

	t.Run("cancel logs debug not error", func(t *testing.T) {
		fe := &fakeEngine{synthFn: func(context.Context, *enginev1.SynthRequest, Sink) error {
			return context.Canceled
		}}
		a := Adapt(fe).(*adapter)
		cap := &sdkLogCapture{level: slog.LevelDebug}
		a.logger = slog.New(cap)
		stream := &fakeSynthStream{ctx: context.Background()}
		if err := a.Synthesize(req, stream); err == nil {
			t.Fatal("Synthesize succeeded, want canceled")
		}
		var canceled *sdkLogRecord
		for i := range cap.snapshot() {
			recs := cap.snapshot()
			if recs[i].msg == "engine synthesize canceled" {
				canceled = &recs[i]
			}
			if recs[i].level == slog.LevelError {
				t.Errorf("cancel produced error record: %+v", recs[i])
			}
		}
		if canceled == nil || canceled.level != slog.LevelDebug {
			t.Fatalf("missing canceled debug record: %+v", cap.snapshot())
		}
	})

	t.Run("info suppresses debug", func(t *testing.T) {
		fe := &fakeEngine{synthFn: synthOK}
		a := Adapt(fe).(*adapter)
		cap := &sdkLogCapture{level: slog.LevelInfo}
		a.logger = slog.New(cap)
		stream := &fakeSynthStream{ctx: context.Background()}
		if err := a.Synthesize(req, stream); err != nil {
			t.Fatalf("Synthesize: %v", err)
		}
		if recs := cap.snapshot(); len(recs) != 0 {
			t.Errorf("debug records at info level: %+v", recs)
		}
	})
}

func TestAdapterCancelLogging(t *testing.T) {
	t.Run("handled at debug", func(t *testing.T) {
		fe := &fakeEngine{cancelRes: true}
		a := Adapt(fe).(*adapter)
		cap := &sdkLogCapture{level: slog.LevelDebug}
		a.logger = slog.New(cap)
		if _, err := a.Cancel(context.Background(), &enginev1.CancelRequest{UtteranceId: "u-c"}); err != nil {
			t.Fatalf("Cancel: %v", err)
		}
		recs := cap.snapshot()
		if len(recs) != 2 || recs[1].msg != "engine cancel handled" ||
			recs[1].attrs["utterance_id"] != "u-c" || recs[1].attrs["accepted"] != true {
			t.Errorf("cancel records = %+v", recs)
		}
	})

	t.Run("error logs warn", func(t *testing.T) {
		fe := &fakeEngine{cancelErr: errors.New("cancel nope")}
		a := Adapt(fe).(*adapter)
		cap := &sdkLogCapture{level: slog.LevelDebug}
		a.logger = slog.New(cap)
		if _, err := a.Cancel(context.Background(), &enginev1.CancelRequest{UtteranceId: "u-c"}); err == nil {
			t.Fatal("Cancel succeeded, want error")
		}
		var warn *sdkLogRecord
		for i := range cap.snapshot() {
			recs := cap.snapshot()
			if recs[i].msg == "engine cancel failed" {
				warn = &recs[i]
			}
		}
		if warn == nil || warn.level != slog.LevelWarn {
			t.Fatalf("missing warn record: %+v", cap.snapshot())
		}
	})
}

func stringify(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}
