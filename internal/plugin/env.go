package enginehost

import (
	"strings"

	enginev1 "voicego/pkg/api/engine/v1"
)

// Logging environment contract passed by the host to every engine plugin
// alongside VOICEGO_PLUGIN_CONFIG. The names are mirrored in
// pkg/sdk/engine (LoggerFromEnv) and must stay identical.
const (
	PluginLogLevelEnv  = "VOICEGO_PLUGIN_LOG_LEVEL"
	PluginLogFormatEnv = "VOICEGO_PLUGIN_LOG_FORMAT"

	PluginLogLevelDefault  = "info"
	PluginLogFormatDefault = "text"
)

// sanitizedEnv returns base with systemd/activation variables, host
// go-plugin handshake overrides and VOICEGO_ENGINE_* control variables stripped,
// then appends extra (the plugin magic cookie and, when the engine config is
// non-empty, VOICEGO_PLUGIN_CONFIG). Everything else (HOME, PATH, TMPDIR,
// locale, XDG_*, audio env) is kept.
func sanitizedEnv(base []string, extra ...string) []string {
	out := make([]string, 0, len(base)+len(extra))
	for _, kv := range base {
		key := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			key = kv[:i]
		}
		if isStrippedEnvKey(key) {
			continue
		}
		out = append(out, kv)
	}
	out = append(out, extra...)
	return out
}

// strippedEnvKeys are the systemd activation/notify and host handshake
// variables engine children must never inherit or have shadowing their
// synthetic go-plugin handshake env (I-P4, SF-3).
var strippedEnvKeys = map[string]bool{
	"LISTEN_FDS":             true,
	"LISTEN_PID":             true,
	"LISTEN_FDNAMES":         true,
	"NOTIFY_SOCKET":          true,
	"WATCHDOG_USEC":          true,
	"WATCHDOG_PID":           true,
	"VOICEGO_DAEMONIZED":     true,
	enginev1.MagicCookieKey:  true,
	enginev1.PluginConfigEnv: true,
	PluginLogLevelEnv:        true,
	PluginLogFormatEnv:       true,
}

func isStrippedEnvKey(key string) bool {
	if strippedEnvKeys[key] {
		return true
	}
	// VOICEGO_ENGINE_* are host→plugin control variables. The magic cookie
	// (VOICEGO_ENGINE_PLUGIN) is stripped here and re-added with the contract
	// value by the caller; VOICEGO_ENGINE_STANDALONE (and any future control
	// variable) must never leak from the daemon's environment, otherwise a
	// child would skip the go-plugin handshake and bind 127.0.0.1:7700
	// (ADR-0007 §2.9).
	if strings.HasPrefix(key, "VOICEGO_ENGINE_") {
		return true
	}
	// go-plugin handshake variables (PLUGIN_UNIX_SOCKET_DIR, PLUGIN_MIN_PORT,
	// PLUGIN_PROTOCOL_VERSIONS, ...) are supplied synthetically per spawn by
	// go-plugin; a host value must never shadow them.
	return strings.HasPrefix(key, "PLUGIN_")
}
