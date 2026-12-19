package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"
	"time"

	"voicego/internal/config"
	enginehost "voicego/internal/plugin"
)

// lintConfig validates the operator's config + the live plugin catalogs and
// returns a non-nil error if any check fails. It runs the same supervisor
// boot path the normal `voicegod` startup uses, but does NOT bind any
// transports — the goal is to surface misconfiguration BEFORE the SSIP
// server starts accepting clients (CI gate / pre-deploy check).
//
// Validations (v2.0.3):
//
//   - Each loaded engine's plugin-reported default_voice (if non-empty)
//     must exist in that engine's own voice catalogue.
//   - Each loaded engine's plugin-reported default_language (if non-empty)
//     must exist in that engine's own language catalogue.
//   - The global [defaults].engine must match an enabled engine name (and
//     must not be in EXCLUDED state).
//   - The global [defaults].output_module must match a loaded sink name.
//
// The legacy "espeakng" engine name still triggers the v2.0.2 FATAL path
// at config.Load — it bubbles up unchanged so a blind operator running
// `voicegod --lint` after a partial upgrade gets the same copy-pasteable
// migration message they'd get from a normal start.
//
// Caller exits 0 on nil error, 1 on any returned error.
func lintConfig(cfgPath string) error {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: slog.LevelWarn,
	}))

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	loaded, err := config.Load(ctx, cfgPath)
	if err != nil {
		// The v2.0.2 FROZEN migration message must reach stderr on its
		// first line, exactly as for a normal start.
		if errors.Is(err, config.ErrLegacyEspeakngName) {
			return err
		}
		return fmt.Errorf("voicegod --lint: load config %s: %w", cfgPath, err)
	}
	// Run the same boot-time validation a normal start runs so -lint catches
	// schema/limit/transport/mTLS/engine-entry errors before deployment.
	if err := config.Validate(ctx, loaded, nil, nil, logger); err != nil {
		return fmt.Errorf("voicegod --lint: validate config %s: %w", cfgPath, err)
	}

	if loaded.Root.Engines.PluginDir == "" || len(loaded.Root.Engines.Engine) == 0 {
		return errors.New("voicegod --lint: no [engines] configured (set [engines].plugin_dir and at least one [[engines.engine]])")
	}

	// Build supervisor specs exactly like run(): disabled entries are skipped
	// and enabled entries whose binary is missing are warn-excluded when
	// another engine binary is installed.
	specs, err := buildSupervisorSpecs(loaded, logger)
	if err != nil {
		return fmt.Errorf("voicegod --lint: %w", err)
	}

	// Parse and claim socket activation BEFORE any eager engine can spawn
	// (I-P4), exactly like the normal run path: claiming closes unselected
	// inherited descriptors and replaces the selected listener with a CLOEXEC
	// duplicate so engine children never inherit the daemon's listening socket.
	// --lint binds no transports, so release the listener on return.
	activation, err := prepareSocketActivation(loaded.Root, logger)
	if err != nil {
		return fmt.Errorf("voicegod --lint: socket activation: %w", err)
	}
	defer closeActivationFDs(activation, logger)

	supervisor, err := enginehost.New(enginehost.Config{Logger: logger}, loaded.Root.Engines.PluginDir, specs)
	if err != nil {
		return fmt.Errorf("voicegod --lint: build engine supervisor: %w", err)
	}
	defer func() {
		// Best-effort shutdown — failures here would mask the actual
		// lint result the operator cares about.
		shutCtx, sCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer sCancel()
		_ = supervisor.Shutdown(shutCtx)
	}()

	if err := supervisor.Boot(ctx); err != nil {
		return fmt.Errorf("voicegod --lint: boot engine supervisor: %w", err)
	}
	// Mirror the runtime default-engine fallback so --lint logs when the
	// configured [defaults].engine is unavailable and another engine will
	// serve instead (not an error: config.Validate already required the
	// configured name to be an enabled [[engines.engine]] entry).
	_ = resolveEffectiveDefaultEngine(loaded.Root.Defaults.Engine, supervisor, logger)

	issues := lintCheckCatalogs(supervisor, logger)
	issues = append(issues, lintCheckGlobalDefaults(loaded)...)

	if len(issues) == 0 {
		return nil
	}
	sort.Strings(issues)
	return fmt.Errorf("voicegod --lint: %d issue(s):\n  - %s",
		len(issues), strings.Join(issues, "\n  - "))
}

// lintCheckCatalogs validates each loaded engine's plugin-reported defaults
// against the engine's own cached catalogue. Lazy engines that never spawned
// have a nil catalog (§7.7) — those are skipped (not a misconfig, just
// "no data yet"). EXCLUDED engines (cascade-validation / loader failure on
// boot) are logged as a WARN and not treated as config errors: release configs
// enable all four engines and rely on warn-and-exclude + default-engine
// fallback when an optional engine's library or voice data is unavailable.
func lintCheckCatalogs(supervisor *enginehost.Supervisor, logger *slog.Logger) []string {
	var issues []string
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	for _, name := range supervisor.Engines() {
		st, _ := supervisor.State(name)
		if st == enginehost.StateExcluded {
			logger.Warn("voicegod --lint: engine excluded at boot; unavailable at runtime",
				slog.String("engine", name))
			continue
		}
		cat, ok := supervisor.Catalog(name)
		if !ok || cat == nil {
			// Lazy engine that never spawned — no catalog to lint against.
			continue
		}
		info := cat.Info
		if info == nil {
			issues = append(issues, fmt.Sprintf("engine %q: no GetInfo response cached", name))
			continue
		}

		if dv := info.GetDefaultVoice(); dv != "" {
			found := false
			for _, v := range cat.Voices {
				if v.GetName() == dv {
					found = true
					break
				}
			}
			if !found {
				issues = append(issues, fmt.Sprintf(
					"engine %q: plugin default_voice=%q is not present in the engine's voice catalogue",
					name, dv))
			}
		}

		if dl := info.GetDefaultLanguage(); dl != "" {
			found := false
			for _, l := range cat.Languages {
				if l.GetCode() == dl {
					found = true
					break
				}
			}
			if !found {
				issues = append(issues, fmt.Sprintf(
					"engine %q: plugin default_language=%q is not present in the engine's language catalogue",
					name, dl))
			}
		}
	}
	return issues
}

// lintCheckGlobalDefaults validates the root [defaults] section references
// resources the configuration actually declares (matching config.Validate):
// defaults.engine must name an enabled [[engines.engine]] entry and
// defaults.output_module must be one of the loaded sinks. A declared engine
// whose binary or library is missing is warn-excluded separately and covered
// by the runtime effective-default fallback. defaults.voice / defaults.language
// are NOT checked against the default engine's catalogue here — the
// per-engine validation above plus the runtime catalog-aware fallback
// (enqueueSpeak, Bug #5/#6) give the operator a working voice even when the
// global defaults are mismatched.
func lintCheckGlobalDefaults(loaded *config.Loaded) []string {
	var issues []string

	if want := loaded.Root.Defaults.Engine; want != "" {
		found := false
		for _, ec := range loaded.Root.Engines.Engine {
			if ec.Enabled && ec.Name == want {
				found = true
				break
			}
		}
		if !found {
			issues = append(issues, fmt.Sprintf(
				"[defaults].engine=%q does not match any enabled [[engines.engine]] name",
				want))
		}
	}

	if want := loaded.Root.Defaults.OutputModule; want != "" {
		found := false
		for _, oc := range loaded.Outputs {
			if oc.Name == want {
				found = true
				break
			}
		}
		if !found {
			issues = append(issues, fmt.Sprintf(
				"[defaults].output_module=%q does not match any loaded [[include.output]] sink",
				want))
		}
	}

	return issues
}
