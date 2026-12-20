package enginehost_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	enginehost "voicego/internal/plugin"
	enginev1 "voicego/pkg/api/engine/v1"
)

func buildBlackboxStub(t *testing.T) string {
	t.Helper()
	root, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(root, "go.mod")); err == nil {
			break
		}
		parent := filepath.Dir(root)
		if parent == root {
			t.Fatal("go.mod not found above internal/plugin")
		}
		root = parent
	}
	out := filepath.Join(t.TempDir(), "voicego-engine-stub")
	cmd := exec.Command("go", "build", "-o", out, "./cmd/voicego-engine-stub")
	cmd.Dir = root
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build stub: %v\n%s", err, b)
	}
	return out
}

func shortRuntimeBase(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "vgo-bb-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func parseEnvLines(raw string) (map[string][]string, []string) {
	m := map[string][]string{}
	lines := strings.Split(raw, "\n")
	for _, line := range lines {
		if line == "" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		m[k] = append(m[k], v)
	}
	return m, lines
}

func hasEnvPrefix(lines []string, prefix string) []string {
	var out []string
	for _, line := range lines {
		if strings.HasPrefix(line, prefix) {
			out = append(out, line)
		}
	}
	return out
}

// TestBlackboxPluginEnvConfigAndReadiness spawns a wrapper plugin binary that
// dumps its inherited environment and then execs the real stub. It proves via
// the public supervisor API that host control/activation variables never reach
// the child, the magic cookie is restored, and VOICEGO_PLUGIN_CONFIG is present
// only when the engine has a config path (optional config).
func TestBlackboxPluginEnvConfigAndReadiness(t *testing.T) {
	stub := buildBlackboxStub(t)
	const (
		dumpVar = "VGO_BB_DUMP"
		realVar = "VGO_BB_REAL_STUB"
	)
	t.Setenv(realVar, stub)

	run := func(t *testing.T, withConfig bool) (map[string][]string, []string, *enginehost.Supervisor) {
		t.Helper()
		pluginDir := t.TempDir()
		if err := os.Chmod(pluginDir, 0o755); err != nil {
			t.Fatalf("chmod plugin dir: %v", err)
		}
		wrapper := filepath.Join(pluginDir, "voicego-engine-stub")
		script := "#!/bin/sh\n/usr/bin/env > \"$" + dumpVar + "\"\nexec \"$" + realVar + "\" \"$@\"\n"
		if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
			t.Fatalf("write wrapper: %v", err)
		}
		if err := os.Chmod(wrapper, 0o755); err != nil {
			t.Fatalf("chmod wrapper: %v", err)
		}
		dump := filepath.Join(t.TempDir(), "child.env")
		customHome := t.TempDir()
		wantPath := os.Getenv("PATH")
		t.Setenv(dumpVar, dump)
		t.Setenv("HOME", customHome)
		t.Setenv("VGO_BB_KEEP", "keep-me")
		t.Setenv("VOICEGO_ENGINE_STANDALONE", "1")
		t.Setenv("VOICEGO_ENGINE_FUTURE_CONTROL", "1")
		t.Setenv(enginev1.MagicCookieKey, "stale-host-cookie")
		t.Setenv("PLUGIN_MIN_PORT", "60000")
		t.Setenv("PLUGIN_UNIX_SOCKET_DIR", "/nonexistent-plugin-dir")
		t.Setenv("PLUGIN_PROTOCOL_VERSIONS", "99")
		t.Setenv("LISTEN_FDS", "1")
		t.Setenv("NOTIFY_SOCKET", "/run/test-notify.sock")
		t.Setenv("WATCHDOG_USEC", "1000000")
		t.Setenv("VOICEGO_DAEMONIZED", "1")

		cfgPath := ""
		if withConfig {
			cfgPath = filepath.Join(t.TempDir(), "stub.toml")
			if err := os.WriteFile(cfgPath, []byte("mode = \"silence\"\nmin_duration = \"10ms\"\n"), 0o600); err != nil {
				t.Fatalf("write config: %v", err)
			}
		}
		runtimeBase := shortRuntimeBase(t)
		s, err := enginehost.New(enginehost.Config{
			Logger:           slog.New(slog.DiscardHandler),
			RuntimeBase:      runtimeBase,
			HealthInterval:   20 * time.Millisecond,
			HandshakeTimeout: 10 * time.Second,
			DrainTimeout:     2 * time.Second,
			Backoff:          []time.Duration{5 * time.Millisecond, 5 * time.Millisecond},
		}, pluginDir, []enginehost.EngineSpec{{
			Name: "stub", Load: enginehost.LoadEager, ConfigPath: cfgPath,
		}})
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
		if st, ok := s.State("stub"); !ok || st != enginehost.StateReady {
			t.Fatalf("state = %s (ok=%t), want READY", st, ok)
		}
		client, err := s.EnsureReady(ctx, "stub")
		if err != nil {
			t.Fatalf("EnsureReady: %v", err)
		}
		stream, err := client.Synthesize(ctx, &enginev1.SynthRequest{Text: "blackbox", UtteranceId: "u-bb-1"})
		if err != nil {
			t.Fatalf("Synthesize: %v", err)
		}
		pcmChunks := 0
		for {
			ch, err := stream.Recv()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("Recv: %v", err)
			}
			if len(ch.GetPcm()) > 0 {
				pcmChunks++
			}
		}
		if pcmChunks == 0 {
			t.Fatal("synthesis produced no PCM chunks")
		}

		raw, err := os.ReadFile(dump)
		if err != nil {
			t.Fatalf("read env dump: %v", err)
		}
		env, lines := parseEnvLines(string(raw))
		for _, key := range []string{
			"VOICEGO_ENGINE_STANDALONE", "VOICEGO_ENGINE_FUTURE_CONTROL",
			"LISTEN_FDS", "NOTIFY_SOCKET", "WATCHDOG_USEC", "VOICEGO_DAEMONIZED",
		} {
			if got := env[key]; len(got) != 0 {
				t.Errorf("child inherited stripped variable %s=%v", key, got)
			}
		}
		// go-plugin must supply its own synthetic PLUGIN_* handshake variables;
		// the host's stale values must not survive them.
		if got := strings.Join(env["PLUGIN_MIN_PORT"], ","); got == "60000" {
			t.Errorf("host PLUGIN_MIN_PORT leaked to child: %v", env["PLUGIN_MIN_PORT"])
		}
		if got := strings.Join(env["PLUGIN_UNIX_SOCKET_DIR"], ","); got == "/nonexistent-plugin-dir" {
			t.Errorf("host PLUGIN_UNIX_SOCKET_DIR leaked to child: %v", env["PLUGIN_UNIX_SOCKET_DIR"])
		}
		if got := strings.Join(env["PLUGIN_PROTOCOL_VERSIONS"], ","); got == "99" {
			t.Errorf("host PLUGIN_PROTOCOL_VERSIONS leaked to child: %v", env["PLUGIN_PROTOCOL_VERSIONS"])
		}
		for _, line := range hasEnvPrefix(lines, "PLUGIN_") {
			key, val, _ := strings.Cut(line, "=")
			if !strings.HasPrefix(val, runtimeBase+string(os.PathSeparator)) &&
				key != "PLUGIN_MIN_PORT" && key != "PLUGIN_MAX_PORT" && key != "PLUGIN_PROTOCOL_VERSIONS" {
				t.Errorf("unexpected PLUGIN_* variable in child: %s", line)
			}
		}
		if got := env[envMagicKey()]; len(got) != 1 || got[0] != envMagicValue() {
			t.Errorf("magic cookie in child = %v, want exactly [%s]", got, envMagicValue())
		}
		if got := env["HOME"]; len(got) != 1 || got[0] != customHome {
			t.Errorf("HOME in child = %v, want [%s]", got, customHome)
		}
		if got := env["VOICEGO_PLUGIN_LOG_LEVEL"]; len(got) != 1 || got[0] != "info" {
			t.Errorf("VOICEGO_PLUGIN_LOG_LEVEL in child = %v, want [info]", got)
		}
		if got := env["VOICEGO_PLUGIN_LOG_FORMAT"]; len(got) != 1 || got[0] != "text" {
			t.Errorf("VOICEGO_PLUGIN_LOG_FORMAT in child = %v, want [text]", got)
		}
		if got := env["PATH"]; len(got) != 1 || got[0] != wantPath {
			t.Errorf("PATH in child = %v, want host PATH preserved", got)
		}
		if got := env["VGO_BB_KEEP"]; len(got) != 1 || got[0] != "keep-me" {
			t.Errorf("unrelated host env VGO_BB_KEEP = %v, want [keep-me]", got)
		}
		if got := env[enginev1.PluginConfigEnv]; withConfig {
			if len(got) != 1 || got[0] != cfgPath {
				t.Errorf("%s in child = %v, want [%s]", enginev1.PluginConfigEnv, got, cfgPath)
			}
		} else if len(got) != 0 {
			t.Errorf("%s present without engine config: %v", enginev1.PluginConfigEnv, got)
		}
		if extra := hasEnvPrefix(lines, "VOICEGO_ENGINE_"); len(extra) != 1 || extra[0] != envMagicKey()+"="+envMagicValue() {
			t.Errorf("VOICEGO_ENGINE_* lines in child = %v, want only the magic cookie", extra)
		}
		return env, lines, s
	}

	t.Run("explicit config path", func(t *testing.T) {
		run(t, true)
	})
	t.Run("no config path", func(t *testing.T) {
		run(t, false)
	})
}

func envMagicKey() string   { return enginev1.MagicCookieKey }
func envMagicValue() string { return enginev1.MagicCookieValue }
