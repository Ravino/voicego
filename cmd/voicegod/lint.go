package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"voicego/internal/config"
	"voicego/internal/lint"
	enginehost "voicego/internal/plugin"
)

// lintConfig validates the operator's config + the live plugin catalogs and
// is the entry point of the `voicegod --lint` CLI flag. It is a thin wrapper
// over internal/lint.Run so the same checks are reusable in-process by
// `voicego ctl validate --deep` (ADR-0017 §5.5).
func lintConfig(cfgPath string) error {
	return lintConfigWithLogger(cfgPath, newLintLogger(os.Stderr))
}

// newLintLogger builds the CLI lint logger. INFO is required because lint
// reports the filtered "auto" output sink candidate order per auto source at
// INFO (docs/CONFIG.md, docs/PLUGIN_CONTRACT.md); WARN and above stay as
// diagnostics.
func newLintLogger(w io.Writer) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
}

// lintConfigWithLogger is the testable lint entry point with an injectable
// logger (warnings are emitted through it).
func lintConfigWithLogger(cfgPath string, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	_, err := lint.Run(context.Background(), lint.Options{
		RootPath: cfgPath,
		Timeout:  30 * time.Second,
		Logger:   logger,
	})
	if err == nil {
		return nil
	}
	// The v2.0.2 FROZEN migration message must reach stderr on its first
	// line, exactly as for a normal start.
	if errors.Is(err, config.ErrLegacyEspeakngName) {
		return err
	}
	return fmt.Errorf("voicegod --lint: %w", err)
}

// lintEngineCatalog validates one engine's cached catalogue using the public
// catalog contract validator via enginehost.LintCatalog. Fatal issues are
// returned; warnings are logged through logger.
func lintEngineCatalog(name string, cat *enginehost.Catalog, logger *slog.Logger) []string {
	return lint.LintEngineCatalog(name, cat, logger)
}

// lintReportAutoOutputModules logs the filtered auto candidate order for
// [defaults].output_module = "auto" and every enabled engine override "auto".
// Lint never probes audio (schema/name checks only).
func lintReportAutoOutputModules(loaded *config.Loaded, logger *slog.Logger) {
	lint.ReportAutoOutputModules(loaded, logger)
}
