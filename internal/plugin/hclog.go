package enginehost

import (
	"context"
	"log/slog"
	"strings"

	hclog "github.com/hashicorp/go-hclog"
)

// hclogFromSlog derives the hclog.Logger go-plugin's ClientConfig wants from the
// supervisor's slog.Logger. go-plugin uses it for its own client-side
// diagnostics (spawn, broker, stderr forwarding). All hclog output is routed
// back through the host slog.Logger (never raw os.Stderr) via a level-preserving
// writer, so the host's level filter, JSON/text format, log_file destination
// and size rotation all apply to go-plugin lines too. A nil logger becomes a
// null hclog logger. Engine telemetry proper goes through the supervisor's slog
// lines, not this adapter.
func hclogFromSlog(l *slog.Logger) hclog.Logger {
	if l == nil {
		return hclog.NewNullLogger()
	}
	return hclog.New(&hclog.LoggerOptions{
		Name:   "go-plugin",
		Level:  hclogLevelOf(l),
		Output: &slogHclogWriter{logger: l},
	})
}

// slogHclogWriter is the io.Writer/LevelWriter sink for hclog output. hclog
// serializes calls through its own mutex and flushes one complete log entry per
// call; LevelWrite receives the exact hclog level and Write (fallback) parses
// the line's level like the stderr relay. Forwarding calls the host logger
// synchronously (no goroutine, no internal queue), so there is no buffering or
// duplicate path and shutdown ordering matches go-plugin's calls.
type slogHclogWriter struct {
	logger *slog.Logger
}

var _ hclog.LevelWriter = (*slogHclogWriter)(nil)

func (w *slogHclogWriter) Write(p []byte) (int, error) {
	if w == nil || w.logger == nil {
		return len(p), nil
	}
	// Fallback path only; hclog calls LevelWrite because we implement
	// LevelWriter. Handle possible multi-line writes line by line.
	for _, raw := range strings.Split(strings.TrimRight(string(p), "\r\n"), "\n") {
		line := strings.TrimRight(raw, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		level, text, attrs := parseStderrLine(line)
		w.logger.Log(context.Background(), level, text, attrs...)
	}
	return len(p), nil
}

func (w *slogHclogWriter) LevelWrite(level hclog.Level, p []byte) (int, error) {
	if w == nil || w.logger == nil {
		return len(p), nil
	}
	msg := strings.TrimRight(string(p), "\r\n")
	if msg == "" {
		return len(p), nil
	}
	w.logger.Log(context.Background(), slogLevelOfHclog(level), msg)
	return len(p), nil
}

// slogLevelOfHclog maps an hclog level to slog. Trace has no slog equivalent
// and maps to Debug.
func slogLevelOfHclog(level hclog.Level) slog.Level {
	switch level {
	case hclog.Trace, hclog.Debug:
		return slog.LevelDebug
	case hclog.Warn:
		return slog.LevelWarn
	case hclog.Error:
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// hclogLevelOf maps an slog.Logger's enabled level to the nearest hclog level.
func hclogLevelOf(l *slog.Logger) hclog.Level {
	if l == nil {
		return hclog.Info
	}
	ctx := context.Background()
	switch {
	case l.Enabled(ctx, slog.LevelDebug):
		return hclog.Debug
	case l.Enabled(ctx, slog.LevelInfo):
		return hclog.Info
	case l.Enabled(ctx, slog.LevelWarn):
		return hclog.Warn
	default:
		return hclog.Error
	}
}
