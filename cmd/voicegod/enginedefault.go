package main

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"voicego/internal/config"
	enginehost "voicego/internal/plugin"
)

// buildSupervisorSpecs translates the enabled [[engines.engine]] entries in
// loaded into the supervisor's EngineSpec list. It DISCOVERS the plugin
// binaries first and warn-excludes an enabled engine whose binary is not
// installed: a release ships all four engines enabled so a host with a missing
// or partially installed plugin still starts on the available engines. Startup
// stays fatal when NO enabled engine has a discoverable binary (the zero-engine
// rule, SPEC_V2 §5.3 / D-V2-3). Duplicate-in-dir discovery errors propagate.
func buildSupervisorSpecs(loaded *config.Loaded, logger *slog.Logger) ([]enginehost.EngineSpec, error) {
	if loaded == nil {
		return nil, errors.New("voicegod: nil config")
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if loaded.Root.Engines.PluginDir == "" || len(loaded.Root.Engines.Engine) == 0 {
		return nil, errors.New("voicegod: no [engines] configured: set [engines].plugin_dir and at least one [[engines.engine]] (v2 routes SPEAK to engine plugins)")
	}
	discovered, err := enginehost.Discover(loaded.Root.Engines.PluginDir, logger)
	if err != nil {
		return nil, fmt.Errorf("voicegod: engine discovery: %w", err)
	}
	specs := make([]enginehost.EngineSpec, 0, len(loaded.Root.Engines.Engine))
	enabled := 0
	var missing []string
	for _, ec := range loaded.Root.Engines.Engine {
		if ec.Name == "" {
			return nil, errors.New("voicegod: [[engines.engine]] entry with empty name")
		}
		if !ec.Enabled {
			logger.Info("voicegod: engine disabled by config; skipping",
				slog.String("engine", ec.Name))
			continue
		}
		enabled++
		if _, ok := discovered[ec.Name]; !ok {
			missing = append(missing, ec.Name)
			logger.Warn("voicegod: engine binary not found on search path; excluding engine",
				slog.String("engine", ec.Name),
				slog.String("binary", "voicego-engine-"+ec.Name),
				slog.String("plugin_dir", loaded.Root.Engines.PluginDir))
			continue
		}
		specs = append(specs, enginehost.EngineSpec{
			Name:       ec.Name,
			Load:       enginehost.ParseLoad(ec.Load),
			ConfigPath: ec.Config,
		})
	}
	if enabled == 0 {
		return nil, errors.New("voicegod: [engines] configured but every [[engines.engine]] is enabled=false; voicegod cannot start with zero engines")
	}
	if len(specs) == 0 {
		return nil, fmt.Errorf("voicegod: no engine binary found for any enabled [[engines.engine]] (plugin_dir=%q; missing: %s)",
			loaded.Root.Engines.PluginDir, strings.Join(missing, ", "))
	}
	return specs, nil
}

// engineAvailableForDefault reports whether an engine can serve requests now
// or on first use: READY/BUSY (spawned+validated) or REGISTERED (a lazy engine
// that spawns on first use). Terminal EXCLUDED/DEAD and in-flight transient
// states are not treated as available at post-boot selection time.
func engineAvailableForDefault(st enginehost.State) bool {
	switch st {
	case enginehost.StateReady, enginehost.StateBusy, enginehost.StateRegistered:
		return true
	}
	return false
}

// resolveEffectiveDefaultEngine resolves the daemon's effective [defaults]
// engine after supervisor.Boot. When the configured engine is available it is
// returned unchanged. If it is EXCLUDED/unavailable (e.g. its shared library or
// voice data failed at boot, or its binary was missing), the first available
// enabled engine is selected instead and a WARN is logged: READY/BUSY engines
// win over lazy REGISTERED ones, sorted by name for determinism. The caller
// substitutes the result into loaded.Root.Defaults.Engine BEFORE constructing
// the dispatcher and server so X-ENGINES' default marker, GET OUTPUT_MODULE,
// prewarm and SPEAK resolution all agree. It returns configured unchanged when
// no fallback is available (Boot normally rejects that case).
func resolveEffectiveDefaultEngine(configured string, sup *enginehost.Supervisor, logger *slog.Logger) string {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if sup == nil || configured == "" {
		return configured
	}
	st, ok := sup.State(configured)
	if ok && engineAvailableForDefault(st) {
		return configured
	}
	reason := "not-discovered"
	stateLabel := ""
	if ok {
		reason = "unavailable"
		stateLabel = st.String()
	}
	names := sup.Engines() // sorted
	fallback := ""
	// Prefer a spawned/ready engine over a lazy registered one: the ready
	// engine has already passed the boot cascade and needs no cold spawn.
	for _, name := range names {
		if name == configured {
			continue
		}
		if nst, nok := sup.State(name); nok && (nst == enginehost.StateReady || nst == enginehost.StateBusy) {
			fallback = name
			break
		}
	}
	if fallback == "" {
		for _, name := range names {
			if name == configured {
				continue
			}
			if nst, nok := sup.State(name); nok && nst == enginehost.StateRegistered {
				fallback = name
				break
			}
		}
	}
	if fallback == "" {
		logger.Warn("voicegod: configured default engine unavailable; no fallback engine available",
			slog.String("configured_default", configured),
			slog.String("state", stateLabel),
			slog.String("reason", reason))
		return configured
	}
	logger.Warn("voicegod: configured default engine unavailable; using fallback engine",
		slog.String("configured_default", configured),
		slog.String("effective_default", fallback),
		slog.String("state", stateLabel),
		slog.String("reason", reason))
	return fallback
}
