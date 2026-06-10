package enginehost

import (
	"context"
	"log/slog"

	hclog "github.com/hashicorp/go-hclog"
)

// hclogFromSlog derives the hclog.Logger go-plugin's ClientConfig wants from the
// supervisor's slog.Logger. go-plugin uses it for its own client-side
// diagnostics (spawn, broker, stderr forwarding). We map the slog level across
// and let hclog format; engine telemetry proper goes through the supervisor's
// slog lines, not this adapter.
func hclogFromSlog(l *slog.Logger) hclog.Logger {
	return hclog.New(&hclog.LoggerOptions{Name: "go-plugin", Level: hclogLevelOf(l)})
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
