package enginehost

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// TestHandshakeNameMismatchWarnExcluded: EngineInfo.name != engine id is an
// engine load failure; under validate=warn the mismatched engine is EXCLUDED
// with a WARN while a healthy sibling keeps the daemon up (ADR-0017 §8.1).
func TestHandshakeNameMismatchWarnExcluded(t *testing.T) {
	t.Parallel()
	dir := stubDirNamed(t, "good", "bad")
	goodCfg := writeStubConfig(t, `mode = "silence"`)
	badCfg := writeStubConfig(t, "name = \"impostor\"\nmode = \"silence\"\n")
	var logBuf bytes.Buffer
	cfg := Config{
		Logger:             slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})),
		HealthInterval:     20 * time.Millisecond,
		HealthPingTimeout:  150 * time.Millisecond,
		HandshakeTimeout:   10 * time.Second,
		DrainTimeout:       2 * time.Second,
		ShutdownRPCTimeout: 200 * time.Millisecond,
		KillTimeout:        500 * time.Millisecond,
		Backoff:            fastBackoff(),
		RuntimeBase:        shortRuntimeBase(t),
	}
	s, err := New(cfg, dir, []EngineSpec{
		{Name: "good", Load: LoadEager, ConfigPath: goodCfg, Validate: ValidatePolicyWarn},
		{Name: "bad", Load: LoadEager, ConfigPath: badCfg, Validate: ValidatePolicyWarn},
	})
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
		t.Fatalf("Boot with warn mismatch: %v", err)
	}
	if st, _ := s.State("bad"); st != StateExcluded {
		t.Fatalf("bad state = %s, want EXCLUDED", st)
	}
	if st, _ := s.State("good"); st != StateReady {
		t.Fatalf("good state = %s, want READY", st)
	}
	if _, err := s.EnsureReady(ctx, "bad"); !errors.Is(err, ErrEngineExcluded) {
		t.Fatalf("EnsureReady(bad) = %v, want ErrEngineExcluded", err)
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "name mismatch") ||
		!strings.Contains(logs, "EngineInfo.name") ||
		!strings.Contains(logs, "impostor") {
		t.Errorf("warning log missing mismatch detail:\n%s", logs)
	}
	if strings.Contains(logs, "validate=strict") {
		t.Errorf("warn mismatch logged as strict:\n%s", logs)
	}
}

// TestHandshakeNameMismatchStrictFailsBoot: under validate=strict a handshake
// name mismatch is a fatal boot error naming the engine (ADR-0017 §8.1).
func TestHandshakeNameMismatchStrictFailsBoot(t *testing.T) {
	t.Parallel()
	dir := stubDirNamed(t, "good", "bad")
	goodCfg := writeStubConfig(t, `mode = "silence"`)
	badCfg := writeStubConfig(t, "name = \"impostor\"\nmode = \"silence\"\n")
	var logBuf bytes.Buffer
	cfg := Config{
		Logger:             slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})),
		HealthInterval:     20 * time.Millisecond,
		HealthPingTimeout:  150 * time.Millisecond,
		HandshakeTimeout:   10 * time.Second,
		DrainTimeout:       2 * time.Second,
		ShutdownRPCTimeout: 200 * time.Millisecond,
		KillTimeout:        500 * time.Millisecond,
		Backoff:            fastBackoff(),
		RuntimeBase:        shortRuntimeBase(t),
	}
	s, err := New(cfg, dir, []EngineSpec{
		{Name: "good", Load: LoadEager, ConfigPath: goodCfg, Validate: ValidatePolicyWarn},
		{Name: "bad", Load: LoadEager, ConfigPath: badCfg, Validate: ValidatePolicyStrict},
	})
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
	err = s.Boot(ctx)
	if err == nil {
		t.Fatal("Boot succeeded under validate=strict with a handshake name mismatch")
	}
	if !strings.Contains(err.Error(), "validate=strict") || !strings.Contains(err.Error(), `"bad"`) {
		t.Fatalf("Boot error = %v, want validate=strict + engine name", err)
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "name mismatch") || !strings.Contains(logs, "validate=strict") {
		t.Errorf("strict mismatch logs missing detail:\n%s", logs)
	}
}

// TestHandshakeNameMismatchStrictLazy: a lazy strict engine with a mismatch
// excludes itself and logs ERROR without taking down the daemon.
func TestHandshakeNameMismatchStrictLazy(t *testing.T) {
	t.Parallel()
	dir := stubDirNamed(t, "good", "lazybad")
	goodCfg := writeStubConfig(t, `mode = "silence"`)
	badCfg := writeStubConfig(t, "name = \"impostor\"\nmode = \"silence\"\n")
	var logBuf bytes.Buffer
	cfg := Config{
		Logger:             slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})),
		HealthInterval:     20 * time.Millisecond,
		HealthPingTimeout:  150 * time.Millisecond,
		HandshakeTimeout:   10 * time.Second,
		DrainTimeout:       2 * time.Second,
		ShutdownRPCTimeout: 200 * time.Millisecond,
		KillTimeout:        500 * time.Millisecond,
		Backoff:            fastBackoff(),
		RuntimeBase:        shortRuntimeBase(t),
	}
	s, err := New(cfg, dir, []EngineSpec{
		{Name: "good", Load: LoadEager, ConfigPath: goodCfg},
		{Name: "lazybad", Load: LoadLazy, ConfigPath: badCfg, Validate: ValidatePolicyStrict},
	})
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
	if _, err := s.EnsureReady(ctx, "lazybad"); !errors.Is(err, ErrEngineExcluded) {
		t.Fatalf("EnsureReady(lazybad) = %v, want ErrEngineExcluded", err)
	}
	if st, _ := s.State("lazybad"); st != StateExcluded {
		t.Fatalf("lazybad state = %s, want EXCLUDED", st)
	}
	if !strings.Contains(logBuf.String(), "validate=strict") {
		t.Errorf("strict lazy mismatch not logged at ERROR:\n%s", logBuf.String())
	}
	if st, _ := s.State("good"); st != StateReady {
		t.Errorf("good state = %s, want READY after lazy mismatch", st)
	}
}
