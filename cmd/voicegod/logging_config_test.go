package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"voicego/internal/config"
)

func TestNewConfiguredLoggerCaseInsensitiveLogLevel(t *testing.T) {
	var buf strings.Builder
	logger, closer, err := newConfiguredLogger(&buf, config.ServerSection{
		LogLevel:  "Debug",
		LogFormat: config.LogFormatText,
	})
	if err != nil {
		t.Fatalf("newConfiguredLogger: %v", err)
	}
	if closer != nil {
		t.Fatal("closer non-nil for stderr logger")
	}
	logger.Debug("mixed-case-debug-line")
	if !strings.Contains(buf.String(), "level=DEBUG") || !strings.Contains(buf.String(), "mixed-case-debug-line") {
		t.Errorf("stderr output = %q, want DEBUG line for LogLevel %q", buf.String(), "Debug")
	}
}

func TestNewConfiguredLoggerStderr(t *testing.T) {
	var buf strings.Builder
	logger, closer, err := newConfiguredLogger(&buf, config.ServerSection{
		LogLevel:  "debug",
		LogFormat: config.LogFormatText,
	})
	if err != nil {
		t.Fatalf("newConfiguredLogger: %v", err)
	}
	if closer != nil {
		t.Fatal("closer non-nil for stderr logger")
	}
	logger.Debug("debug-line", "k", "v")
	if !strings.Contains(buf.String(), "level=DEBUG") || !strings.Contains(buf.String(), "debug-line") {
		t.Errorf("stderr output = %q", buf.String())
	}
}

func TestNewConfiguredLoggerFileFormatAndClose(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "voicegod.log")
	var stderr strings.Builder
	logger, closer, err := newConfiguredLogger(&stderr, config.ServerSection{
		LogFile:          path,
		LogLevel:         "debug",
		LogFormat:        config.LogFormatJSON,
		LogRotateMB:      1,
		LogRotateKeep:    2,
		LogRotateKeepSet: true,
	})
	if err != nil {
		t.Fatalf("newConfiguredLogger: %v", err)
	}
	if closer == nil {
		t.Fatal("closer nil for log_file logger")
	}
	logger.Debug("debug-json-line", "n", 1)
	logger.Info("info-json-line")
	if err := closer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if stderr.Len() != 0 {
		t.Errorf("stderr received output with log_file set: %q", stderr.String())
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read log file: %v", err)
	}
	out := string(b)
	if !strings.Contains(out, `"msg":"debug-json-line"`) || !strings.Contains(out, `"level":"DEBUG"`) {
		t.Errorf("log file missing debug JSON line: %q", out)
	}
	if !strings.Contains(out, `"msg":"info-json-line"`) {
		t.Errorf("log file missing info JSON line: %q", out)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat log file: %v", err)
	}
	if got := fi.Mode().Perm(); got != 0o600 {
		t.Errorf("log file mode = %o, want 0600", got)
	}
}

func TestNewConfiguredLoggerFileRotates(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "voicegod.log")
	logger, closer, err := newConfiguredLogger(&strings.Builder{}, config.ServerSection{
		LogFile:          path,
		LogLevel:         "info",
		LogFormat:        config.LogFormatText,
		LogRotateMB:      1,
		LogRotateKeep:    1,
		LogRotateKeepSet: true,
	})
	if err != nil {
		t.Fatalf("newConfiguredLogger: %v", err)
	}
	payload := strings.Repeat("a", 600*1024)
	logger.Info("first", "payload", payload)
	logger.Info("second", "payload", payload)
	if err := closer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Fatalf("expected rotated file %s.1: %v", path, err)
	}
	active, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat active: %v", err)
	}
	rotated, err := os.Stat(path + ".1")
	if err != nil {
		t.Fatalf("stat rotated: %v", err)
	}
	if active.Size() > 1<<20 || rotated.Size() > 1<<20 {
		t.Errorf("rotation sizes active=%d rotated=%d, want <= 1 MiB each", active.Size(), rotated.Size())
	}
}

func TestNewConfiguredLoggerOpenError(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.log")
	if err := os.WriteFile(target, []byte("x"), 0o600); err != nil {
		t.Fatalf("write target: %v", err)
	}
	link := filepath.Join(dir, "voicegod.log")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	logger, closer, err := newConfiguredLogger(&strings.Builder{}, config.ServerSection{LogFile: link})
	if err == nil {
		if closer != nil {
			_ = closer.Close()
		}
		t.Fatal("newConfiguredLogger succeeded on symlink log_file")
	}
	if logger != nil || closer != nil {
		t.Errorf("on error logger=%v closer=%v, want both nil", logger, closer)
	}
	if !strings.Contains(err.Error(), "symlink") {
		t.Errorf("error = %v, want mention of symlink", err)
	}
}
