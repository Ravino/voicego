package server

import (
	"context"
	"log/slog"
	"strings"

	"voicego/internal/ssip"
)

// redactCommandForLog extracts only the SSIP verb (and, for SET, the setting
// name) from a raw command line for DEBUG logging. It never returns argument
// values, so SPEAK/CHAR/KEY speech text, client names and other arguments
// never reach the journal. Unknown verbs collapse to "OTHER" to keep the log
// key space bounded.
func redactCommandForLog(line string) (verb, setting string, lineLen int) {
	lineLen = len(line)
	v, args := ssip.SplitCommand(line)
	switch v {
	case "HELLO", "SET", "GET", "SPEAK", "CHAR", "KEY", "SOUND_ICON",
		"STOP", "CANCEL", "PAUSE", "RESUME", "BLOCK", "HISTORY", "LIST",
		"HELP", "QUIT", "BYE",
		"X-PING", "X-CAPABILITIES", "X-ENGINES", "X-LANGUAGES", "X-VOICES":
		verb = v
	default:
		verb = "OTHER"
	}
	if verb == "SET" && len(args) > 0 {
		candidate := strings.ToUpper(args[0])
		if knownSettingName(candidate) {
			setting = candidate
		} else {
			setting = "OTHER"
		}
	}
	return verb, setting, lineLen
}

func knownSettingName(s string) bool {
	switch s {
	case "CLIENT_NAME", "PRIORITY", "OUTPUT_MODULE", "LANGUAGE",
		"VOICE", "SYNTHESIS_VOICE", "VOICE_TYPE", "RATE", "PITCH",
		"PITCH_RANGE", "VOLUME", "PUNCTUATION", "SPELLING",
		"CAP_LET_RECOGN", "SSML_MODE", "NOTIFICATION", "DEBUG",
		"PAUSE_CONTEXT", "HISTORY":
		return true
	}
	return false
}

// logDebugCommand emits the redacted per-command DEBUG breadcrumb, rate-limited
// per verb so repeated identical commands do not flood the journal. The raw
// line is never logged.
func (s *session) logDebugCommand(line string) {
	if s == nil || s.logger == nil {
		return
	}
	if !s.logger.Enabled(context.Background(), slog.LevelDebug) {
		return
	}
	verb, setting, lineLen := redactCommandForLog(line)
	attrs := make([]any, 0, 6)
	attrs = append(attrs, "verb", verb, "line_len", lineLen)
	if setting != "" {
		attrs = append(attrs, "setting", setting)
	}
	s.debugLimit("cmd:"+verb, "session: cmd", attrs...)
}

// debugLimit emits a DEBUG line through the server's shared log limiter when
// one is configured (server.New installs it); otherwise it falls back to a
// direct DEBUG log so manually constructed test servers still log.
func (s *session) debugLimit(key, msg string, args ...any) {
	if s == nil || s.logger == nil {
		return
	}
	if s.srv != nil && s.srv.logLimiter != nil {
		s.srv.logLimiter.Debug(s.logger, key, msg, args...)
		return
	}
	s.logger.Debug(msg, args...)
}
