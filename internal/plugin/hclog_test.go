package enginehost

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"voicego/internal/logfile"
)

func TestHclogFromSlogRoutesThroughHostJSONLogger(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	l := hclogFromSlog(logger)

	l.Debug("suppressed-debug", "k", "v")
	l.Info("captured-info", "key", "value")
	l.Warn("captured-warn")
	l.Error("captured-error")

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("JSON lines = %d (%q), want 3 (debug suppressed)", len(lines), buf.String())
	}
	want := []struct {
		level string
		msg   string
	}{
		{"INFO", "captured-info"},
		{"WARN", "captured-warn"},
		{"ERROR", "captured-error"},
	}
	for i, line := range lines {
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			t.Fatalf("line %d is not JSON: %v (%q)", i, err, line)
		}
		if obj["level"] != want[i].level {
			t.Errorf("line %d level = %v, want %v", i, obj["level"], want[i].level)
		}
		msg, _ := obj["msg"].(string)
		if !strings.Contains(msg, want[i].msg) || !strings.Contains(msg, "go-plugin") {
			t.Errorf("line %d msg = %q, want %q with go-plugin attribution", i, msg, want[i].msg)
		}
	}
	if strings.Contains(buf.String(), "suppressed-debug") {
		t.Errorf("debug line leaked at info level: %q", buf.String())
	}
}

func TestHclogFromSlogNilLoggerIsNull(t *testing.T) {
	l := hclogFromSlog(nil)
	if l == nil {
		t.Fatal("hclogFromSlog(nil) = nil")
	}
	l.Info("null-info")
	l.Error("null-error")
}

func TestHclogFromSlogWritesToHostFileSink(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "voicegod.log")
	w, err := logfile.New(path, 1<<20, 2)
	if err != nil {
		t.Fatalf("logfile.New: %v", err)
	}
	logger := slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug}))
	l := hclogFromSlog(logger)
	l.Debug("file-debug")
	l.Info("file-info", "n", 1)
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read log file: %v", err)
	}
	out := string(b)
	for _, marker := range []string{`"level":"DEBUG"`, "file-debug", `"level":"INFO"`, "file-info"} {
		if !strings.Contains(out, marker) {
			t.Errorf("log file missing %q: %q", marker, out)
		}
	}
}

func TestRelayedEngineLinesRotateInLogFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "voicegod.log")
	w, err := logfile.New(path, 256, 5)
	if err != nil {
		t.Fatalf("logfile.New: %v", err)
	}
	logger := slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: slog.LevelInfo}))

	const lines = 12
	var input strings.Builder
	for i := 0; i < lines; i++ {
		// hclog text lines exercise the relay's level-preserving path.
		input.WriteString("2026-01-01T00:00:00Z [INFO] engine-line-")
		input.WriteByte(byte('a' + i))
		input.WriteByte('\n')
	}
	relayStderr(strings.NewReader(input.String()), logger.With("engine", "fake"))
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Fatalf("expected rotated log %s.1: %v", path, err)
	}

	seen := map[string]int{}
	checkFile := func(p string) {
		b, err := os.ReadFile(p)
		if err != nil {
			if os.IsNotExist(err) {
				return
			}
			t.Fatalf("read %s: %v", p, err)
		}
		for _, raw := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			if raw == "" {
				continue
			}
			var obj map[string]any
			if err := json.Unmarshal([]byte(raw), &obj); err != nil {
				t.Fatalf("%s contains invalid JSON line %q: %v", p, raw, err)
			}
			if obj["engine"] != "fake" {
				t.Errorf("%s line missing engine=fake: %v", p, obj)
			}
			msg, _ := obj["msg"].(string)
			for i := 0; i < lines; i++ {
				marker := "engine-line-" + string(byte('a'+i))
				if strings.Contains(msg, marker) {
					seen[marker]++
				}
			}
		}
	}
	for _, p := range []string{path, path + ".1", path + ".2", path + ".3", path + ".4", path + ".5"} {
		checkFile(p)
	}
	for i := 0; i < lines; i++ {
		marker := "engine-line-" + string(byte('a'+i))
		if seen[marker] != 1 {
			t.Errorf("relayed line %s seen %d times across rotated files, want 1", marker, seen[marker])
		}
	}
}
