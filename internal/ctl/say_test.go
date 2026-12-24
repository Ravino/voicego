package ctl

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"voicego/internal/configedit"
	"voicego/internal/runtime"
)

func wantRuntimeError(t *testing.T, err error, substr string) {
	t.Helper()
	if err == nil {
		t.Fatalf("err = nil, want runtime error %q", substr)
	}
	var ce *configedit.Error
	if !errors.As(err, &ce) {
		t.Fatalf("err = %v (%T), want *configedit.Error", err, err)
	}
	if ce.Code != configedit.ExitRuntime {
		t.Fatalf("code = %d, want %d (%v)", ce.Code, configedit.ExitRuntime, err)
	}
	if !strings.Contains(err.Error(), substr) {
		t.Fatalf("err = %q, want substring %q", err.Error(), substr)
	}
}

func TestResolveSaySocket(t *testing.T) {
	t.Run("config socket without runtime", func(t *testing.T) {
		f := newTestFixture(t)
		got, err := ResolveSaySocket(context.Background(), f.options())
		if err != nil {
			t.Fatalf("ResolveSaySocket: %v", err)
		}
		if got != f.sockPath {
			t.Fatalf("socket = %q, want %q", got, f.sockPath)
		}
	})

	t.Run("runtime socket wins when config matches", func(t *testing.T) {
		f := newTestFixture(t)
		alt := filepath.Join(f.paths.RuntimeBase, "alt.sock")
		rt := f.runtimeRT(1)
		rt.Transport.UnixSocket = alt
		if err := runtime.WriteRuntimeFile(f.paths.RuntimeFile(), rt); err != nil {
			t.Fatalf("WriteRuntimeFile: %v", err)
		}
		got, err := ResolveSaySocket(context.Background(), f.options())
		if err != nil {
			t.Fatalf("ResolveSaySocket: %v", err)
		}
		if got != alt {
			t.Fatalf("socket = %q, want runtime socket %q", got, alt)
		}
	})

	t.Run("runtime for another config falls back to config socket", func(t *testing.T) {
		f := newTestFixture(t)
		alt := filepath.Join(f.paths.RuntimeBase, "alt.sock")
		rt := f.runtimeRT(1)
		rt.ConfigPath = filepath.Join(f.base, "other.toml")
		rt.Transport.UnixSocket = alt
		if err := runtime.WriteRuntimeFile(f.paths.RuntimeFile(), rt); err != nil {
			t.Fatalf("WriteRuntimeFile: %v", err)
		}
		got, err := ResolveSaySocket(context.Background(), f.options())
		if err != nil {
			t.Fatalf("ResolveSaySocket: %v", err)
		}
		if got != f.sockPath {
			t.Fatalf("socket = %q, want config socket %q", got, f.sockPath)
		}
	})

	t.Run("disabled unix transport is runtime error", func(t *testing.T) {
		f := newTestFixture(t)
		old := "[transports.unix]\nenabled = true\n"
		if !strings.Contains(f.rootText, old) {
			t.Fatal("fixture root text missing expected unix block")
		}
		f.rootText = strings.Replace(f.rootText, old, "[transports.unix]\nenabled = false\n", 1)
		testWrite(t, f.rootPath, []byte(f.rootText), 0o600)
		_, err := ResolveSaySocket(context.Background(), f.options())
		wantRuntimeError(t, err, "disabled")
	})

	t.Run("unconfigured socket is runtime error", func(t *testing.T) {
		f := newTestFixture(t)
		old := "path = " + quoteTOML(f.sockPath)
		if !strings.Contains(f.rootText, old) {
			t.Fatal("fixture root text missing socket path")
		}
		f.rootText = strings.Replace(f.rootText, old, `path = ""`, 1)
		testWrite(t, f.rootPath, []byte(f.rootText), 0o600)
		_, err := ResolveSaySocket(context.Background(), f.options())
		wantRuntimeError(t, err, "not configured")
	})

	t.Run("config load error propagates", func(t *testing.T) {
		f := newTestFixture(t)
		testWrite(t, f.rootPath, []byte("[transports.unix\n"), 0o600)
		_, err := ResolveSaySocket(context.Background(), f.options())
		if err == nil {
			t.Fatal("err = nil, want config load error")
		}
		var ce *configedit.Error
		if !errors.As(err, &ce) {
			t.Fatalf("err = %v (%T), want *configedit.Error", err, err)
		}
	})
}
