package engine

import (
	"io"
	"log/slog"
	"os"
	"strings"
)

// Environment contract for engine logging, passed by the host alongside
// VOICEGO_PLUGIN_CONFIG (mirrored in internal/plugin; keep the names in sync).
const (
	// PluginLogLevelEnv selects the engine logger level (debug|info|warn|error).
	PluginLogLevelEnv = "VOICEGO_PLUGIN_LOG_LEVEL"
	// PluginLogFormatEnv selects the engine logger format (text|json).
	PluginLogFormatEnv = "VOICEGO_PLUGIN_LOG_FORMAT"

	// PluginLogLevelDefault is the level used when the env var is unset or
	// invalid.
	PluginLogLevelDefault = "info"
	// PluginLogFormatDefault is the format used when the env var is unset or
	// invalid.
	PluginLogFormatDefault = "text"
)

// LoggerFromEnv builds the engine plugin's slog.Logger from the host-provided
// VOICEGO_PLUGIN_LOG_LEVEL / VOICEGO_PLUGIN_LOG_FORMAT environment variables.
// Unset or invalid values fall back safely to info / text. The returned logger
// writes to the current os.Stderr value captured at call time; plugin mains
// must call it BEFORE enginesdk.Serve (go-plugin redirects os.Stderr while
// serving, and we want the plugin's own log lines on its real stderr stream).
// If component is non-empty it is attached as a "component" attribute.
func LoggerFromEnv(component string) *slog.Logger {
	return newLoggerFromEnv(os.Stderr, component)
}

func newLoggerFromEnv(w io.Writer, component string) *slog.Logger {
	if w == nil {
		w = os.Stderr
	}
	level := parseEnvLogLevel(os.Getenv(PluginLogLevelEnv))
	format := parseEnvLogFormat(os.Getenv(PluginLogFormatEnv))
	opts := &slog.HandlerOptions{Level: level}
	var h slog.Handler
	if format == "json" {
		h = slog.NewJSONHandler(w, opts)
	} else {
		h = slog.NewTextHandler(w, opts)
	}
	logger := slog.New(h)
	if component != "" {
		logger = logger.With("component", component)
	}
	return logger
}

func parseEnvLogLevel(s string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug
	case "info":
		return slog.LevelInfo
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func parseEnvLogFormat(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "json":
		return "json"
	case "text":
		return "text"
	default:
		return PluginLogFormatDefault
	}
}
