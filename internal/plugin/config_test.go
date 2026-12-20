package enginehost

import (
	"log/slog"
	"os/exec"
	"strings"
	"testing"

	enginev1 "voicego/pkg/api/engine/v1"
)

// TestClientConfigEnvironment checks ADR-0007 §2.6–2.9 env hygiene:
// VOICEGO_ENGINE_* host variables (including STANDALONE) are stripped, the
// magic cookie is re-added, and VOICEGO_PLUGIN_CONFIG is present only when the
// engine config path is non-empty.
func TestClientConfigEnvironment(t *testing.T) {
	t.Parallel()
	cfg := Config{Logger: slog.New(slog.DiscardHandler)}.withDefaults()
	d := Discovered{Name: "x", Path: "/bin/true"}
	runnerFor := func(Discovered, string) *exec.Cmd {
		cmd := exec.Command("/bin/true")
		cmd.Env = []string{
			"PATH=/usr/bin",
			"HOME=/home/u",
			"VOICEGO_ENGINE_STANDALONE=1",
			"VOICEGO_ENGINE_FUTURE_CONTROL=1",
			enginev1.MagicCookieKey + "=host-stale",
			"PLUGIN_MIN_PORT=1",
			PluginLogLevelEnv + "=debug",
			PluginLogFormatEnv + "=json",
		}
		return cmd
	}
	cfg.runnerFor = runnerFor

	find := func(env []string, key string) (string, bool) {
		prefix := key + "="
		for _, kv := range env {
			if strings.HasPrefix(kv, prefix) {
				return kv, true
			}
		}
		return "", false
	}
	count := func(env []string, key string) int {
		prefix := key + "="
		n := 0
		for _, kv := range env {
			if strings.HasPrefix(kv, prefix) {
				n++
			}
		}
		return n
	}

	plan := cfg.clientConfigFor(d, "", nil, nil, "", nil, nil)
	env := plan.cmd.Env
	if _, ok := find(env, "VOICEGO_ENGINE_STANDALONE"); ok {
		t.Errorf("VOICEGO_ENGINE_STANDALONE leaked to child: %v", env)
	}
	if _, ok := find(env, "VOICEGO_ENGINE_FUTURE_CONTROL"); ok {
		t.Errorf("VOICEGO_ENGINE_* control var leaked to child: %v", env)
	}
	if _, ok := find(env, "PLUGIN_MIN_PORT"); ok {
		t.Errorf("PLUGIN_* variable leaked to child: %v", env)
	}
	if got, ok := find(env, enginev1.MagicCookieKey); !ok || got != enginev1.MagicCookieKey+"="+enginev1.MagicCookieValue {
		t.Errorf("magic cookie = %q (ok=%v), want contract value", got, ok)
	}
	if got, ok := find(env, enginev1.PluginConfigEnv); ok {
		t.Errorf("VOICEGO_PLUGIN_CONFIG present for empty config: %q", got)
	}
	if got, ok := find(env, "HOME"); !ok || got != "HOME=/home/u" {
		t.Errorf("HOME not preserved: %q ok=%v", got, ok)
	}
	if got, ok := find(env, PluginLogLevelEnv); !ok || got != PluginLogLevelEnv+"=info" {
		t.Errorf("default %s = %q (ok=%v), want info", PluginLogLevelEnv, got, ok)
	}
	if got, ok := find(env, PluginLogFormatEnv); !ok || got != PluginLogFormatEnv+"=text" {
		t.Errorf("default %s = %q (ok=%v), want text", PluginLogFormatEnv, got, ok)
	}
	if got := count(env, PluginLogLevelEnv); got != 1 {
		t.Errorf("%s appears %d times, want 1 (ambient value stripped)", PluginLogLevelEnv, got)
	}
	if got := count(env, PluginLogFormatEnv); got != 1 {
		t.Errorf("%s appears %d times, want 1 (ambient value stripped)", PluginLogFormatEnv, got)
	}

	cfg.PluginLogLevel = " Debug "
	cfg.PluginLogFormat = "JSON"
	plan = cfg.clientConfigFor(d, "/etc/voicego/engines/x.toml", nil, nil, "", nil, nil)
	env = plan.cmd.Env
	if got, _ := find(env, PluginLogLevelEnv); got != PluginLogLevelEnv+"=debug" {
		t.Errorf("mixed-case %s = %q, want debug", PluginLogLevelEnv, got)
	}

	cfg.PluginLogLevel = "WARNING"
	cfg.PluginLogFormat = "JSON"
	plan = cfg.clientConfigFor(d, "/etc/voicego/engines/x.toml", nil, nil, "", nil, nil)
	env = plan.cmd.Env
	if got, ok := find(env, enginev1.PluginConfigEnv); !ok || got != enginev1.PluginConfigEnv+"=/etc/voicego/engines/x.toml" {
		t.Errorf("VOICEGO_PLUGIN_CONFIG = %q (ok=%v), want path", got, ok)
	}
	if got, _ := find(env, PluginLogLevelEnv); got != PluginLogLevelEnv+"=warn" {
		t.Errorf("explicit %s = %q, want warn", PluginLogLevelEnv, got)
	}
	if got, _ := find(env, PluginLogFormatEnv); got != PluginLogFormatEnv+"=json" {
		t.Errorf("explicit %s = %q, want json", PluginLogFormatEnv, got)
	}
}

func TestNormalizePluginLogEnv(t *testing.T) {
	for in, want := range map[string]string{
		"": "info", "debug": "debug", "Debug": "debug", "  debug  ": "debug", "INFO": "info", "warning": "warn",
		"warn": "warn", "error": "error", "trace": "info", "bogus": "info",
	} {
		if got := normalizePluginLogLevel(in); got != want {
			t.Errorf("normalizePluginLogLevel(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"": "text", "text": "text", "JSON": "json", "json": "json", "xml": "text",
	} {
		if got := normalizePluginLogFormat(in); got != want {
			t.Errorf("normalizePluginLogFormat(%q) = %q, want %q", in, got, want)
		}
	}
}
