package main

import (
	"io"
	"log/slog"
	"strings"

	"voicego/internal/config"
	"voicego/internal/logfile"
)

// newLogger builds the configured slog logger. format == config.LogFormatJSON
// selects slog.NewJSONHandler (one JSON object per line); any other value
// (including the default "text") selects the human-readable text handler.
// Config validation has already restricted format to text|json.
func newLogger(w io.Writer, level slog.Level, format string) *slog.Logger {
	opts := &slog.HandlerOptions{Level: level}
	if format == config.LogFormatJSON {
		return slog.New(slog.NewJSONHandler(w, opts))
	}
	return slog.New(slog.NewTextHandler(w, opts))
}

// newConfiguredLogger builds the host logger from [server] logging settings.
// When log_file is empty the logger writes to stderr (no closer returned).
// When log_file is set the logger writes to a rotating file (+closer to call
// on shutdown); open/validation failures are returned for a fatal boot error.
// Log level and format apply identically to either destination.
func newConfiguredLogger(stderr io.Writer, srv config.ServerSection) (*slog.Logger, io.Closer, error) {
	level := parseLogLevel(srv.LogLevel)
	if strings.TrimSpace(srv.LogFile) == "" {
		return newLogger(stderr, level, srv.LogFormat), nil, nil
	}
	mb := srv.LogRotateMB
	if mb <= 0 {
		mb = config.DefaultLogRotateMB
	}
	keep := srv.LogRotateKeep
	if !srv.LogRotateKeepSet && keep == 0 {
		keep = config.DefaultLogRotateKeep
	}
	if keep < 0 {
		keep = 0
	}
	w, err := logfile.New(srv.LogFile, int64(mb)*(1<<20), keep)
	if err != nil {
		return nil, nil, err
	}
	return newLogger(w, level, srv.LogFormat), w, nil
}
