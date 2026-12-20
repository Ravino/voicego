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

	plan = cfg.clientConfigFor(d, "/etc/voicego/engines/x.toml", nil, nil, "", nil, nil)
	env = plan.cmd.Env
	if got, ok := find(env, enginev1.PluginConfigEnv); !ok || got != enginev1.PluginConfigEnv+"=/etc/voicego/engines/x.toml" {
		t.Errorf("VOICEGO_PLUGIN_CONFIG = %q (ok=%v), want path", got, ok)
	}
}
