package engine

import (
	"context"
	"log/slog"

	hclog "github.com/hashicorp/go-hclog"
)

// newHCLogAdapter builds the hclog.Logger go-plugin's ServeConfig wants from the
// SDK's slog.Logger. go-plugin uses this only for its OWN serve-side
// diagnostics (handshake, broker), not for the plugin's synth path. Rather than
// hand-implement hclog's wide interface, we point hclog at the slog handler's
// writer via a leveled bridge so plugin-internal lines still land in the same
// stream go-plugin forwards to the host over stderr (SPEC_V2 §4.2).
//
// We keep it minimal: a default hclog logger writing to stderr at the same
// nominal level. The slog.Logger is consulted only for its enabled level so the
// two stay roughly in sync; structured fields from go-plugin internals are not
// re-shaped (they are framework noise, not engine telemetry).
func newHCLogAdapter(l *slog.Logger) hclog.Logger {
	return hclog.New(&hclog.LoggerOptions{
		Name:  "voicego-engine",
		Level: hclogLevel(l),
	})
}

// hclogLevel maps an slog.Logger's enabled level to the nearest hclog level.
func hclogLevel(l *slog.Logger) hclog.Level {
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
