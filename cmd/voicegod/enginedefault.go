package main

import (
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"voicego/internal/config"
	enginehost "voicego/internal/plugin"
)

// missingEngine records an enabled [[engines.engine]] entry whose binary was
// not found on the search path, with its validate policy.
type missingEngine struct {
	Name   string
	Strict bool
	Detail string
}

// engineSpecBuildReport carries the side information from one discovery/spec
// build pass so both boot diagnostics and --lint can report the full
// ADR-0007 §2.6 diagnostic set without discovering twice.
type engineSpecBuildReport struct {
	Specs        []enginehost.EngineSpec
	Discovery    enginehost.Discovery
	Missing      []missingEngine
	Unconfigured []enginehost.Discovered
}

// buildSupervisorSpecs translates the enabled [[engines.engine]] entries in
// loaded into the supervisor's EngineSpec list. It DISCOVERS the plugin
// binaries first and warn-excludes an enabled engine whose binary is not
// installed: a release ships all four engines enabled so a host with a missing
// or partially installed plugin still starts on the available engines. Startup
// stays fatal when NO enabled engine has a discoverable binary (the zero-engine
// rule, SPEC_V2 §5.3 / D-V2-3). Duplicate-in-dir discovery errors propagate.
//
// Under validate="strict" an enabled engine whose binary is missing is fatal
// at boot (ADR-0007 §2.7). Discovered binaries that match no enabled entry are
// logged at INFO with a copy-paste config snippet and are never executed
// automatically (ADR-0007 §2.6).
func buildSupervisorSpecs(loaded *config.Loaded, logger *slog.Logger) ([]enginehost.EngineSpec, error) {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	specs, report, err := buildSupervisorSpecsWithReport(loaded, logger)
	if err != nil {
		return nil, err
	}
	for _, d := range report.Unconfigured {
		logger.Info("voicegod: engine binary discovered but not configured/enabled; not executed automatically",
			slog.String("engine", d.Name),
			slog.String("path", d.Path),
			slog.String("snippet", engineConfigSnippet(d.Name)))
	}
	return specs, nil
}

// buildSupervisorSpecsWithReport is buildSupervisorSpecs without the boot-only
// unconfigured INFO logging; it returns the discovery details for --lint.
func buildSupervisorSpecsWithReport(loaded *config.Loaded, logger *slog.Logger) ([]enginehost.EngineSpec, *engineSpecBuildReport, error) {
	if loaded == nil {
		return nil, nil, errors.New("voicegod: nil config")
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if len(loaded.Root.Engines.Engine) == 0 {
		return nil, nil, errors.New("voicegod: no [engines] configured: declare at least one [[engines.engine]] entry (v2 routes SPEAK to engine plugins)")
	}
	discReport, err := enginehost.DiscoverWithReport(loaded.Root.Engines.PluginDir, logger)
	if err != nil {
		return nil, nil, fmt.Errorf("voicegod: engine discovery: %w", err)
	}
	report := &engineSpecBuildReport{Discovery: discReport}

	specs := make([]enginehost.EngineSpec, 0, len(loaded.Root.Engines.Engine))
	enabled := 0
	enabledNames := make(map[string]struct{}, len(loaded.Root.Engines.Engine))
	for _, ec := range loaded.Root.Engines.Engine {
		if ec.Name == "" {
			return nil, nil, errors.New("voicegod: [[engines.engine]] entry with empty name")
		}
		if !ec.Enabled {
			logger.Info("voicegod: engine disabled by config; skipping",
				slog.String("engine", ec.Name))
			continue
		}
		enabled++
		enabledNames[ec.Name] = struct{}{}
		strict := ec.Validate == config.EngineValidateStrict
		disc, ok := discReport.Engines[ec.Name]
		if !ok {
			detail := missingBinaryDetail(discReport, ec.Name)
			report.Missing = append(report.Missing, missingEngine{Name: ec.Name, Strict: strict, Detail: detail})
			if strict {
				logger.Error("voicegod: engine binary not found on search path under validate=strict",
					slog.String("engine", ec.Name),
					slog.String("binary", "voicego-engine-"+ec.Name),
					slog.String("detail", detail))
			} else {
				logger.Warn("voicegod: engine binary not found on search path; excluding engine",
					slog.String("engine", ec.Name),
					slog.String("binary", "voicego-engine-"+ec.Name),
					slog.String("plugin_dir", loaded.Root.Engines.PluginDir),
					slog.String("detail", detail))
			}
			continue
		}
		var cfgBytes []byte
		if loaded.EngineConfigPaths != nil && loaded.EngineConfigPaths[ec.Name] == ec.Config {
			if b, ok := loaded.EngineConfigBytes[ec.Name]; ok {
				cfgBytes = append([]byte(nil), b...)
			}
		}
		load := enginehost.ParseLoad(ec.Load)
		spec := enginehost.EngineSpec{
			Name:         ec.Name,
			Load:         load,
			ConfigPath:   ec.Config,
			Validate:     ec.Validate,
			ConfigBytes:  cfgBytes,
			OutputModule: ec.OutputModule,
		}
		spec.Fingerprint = enginehost.ComputeEngineFingerprint(enginehost.DesiredEngine{
			Name:         ec.Name,
			Load:         load,
			Validate:     enginehost.ValidateMode(ec.Validate),
			ConfigPath:   ec.Config,
			ConfigBytes:  cfgBytes,
			OutputModule: ec.OutputModule,
			Binary:       disc,
		})
		specs = append(specs, spec)
	}
	if enabled == 0 {
		return nil, nil, errors.New("voicegod: [engines] configured but every [[engines.engine]] is disabled; voicegod cannot start with zero engines")
	}

	// Strict missing-binary failures are fatal at boot (ADR-0007 §2.7).
	var strictMissing []string
	for _, m := range report.Missing {
		if m.Strict {
			strictMissing = append(strictMissing, m.Name)
		}
	}
	if len(strictMissing) > 0 {
		sort.Strings(strictMissing)
		return nil, report, fmt.Errorf("voicegod: validate=strict: enabled engine(s) missing binary: %s",
			strings.Join(strictMissing, ", "))
	}

	if len(specs) == 0 {
		missing := make([]string, 0, len(report.Missing))
		missingDetail := make([]string, 0, len(report.Missing))
		for _, m := range report.Missing {
			missing = append(missing, m.Name)
			if m.Detail != "" {
				missingDetail = append(missingDetail, m.Detail)
			}
		}
		msg := fmt.Sprintf("voicegod: no engine binary found for any enabled [[engines.engine]] (plugin_dir=%q; missing: %s)",
			loaded.Root.Engines.PluginDir, strings.Join(missing, ", "))
		if len(missingDetail) > 0 {
			msg += " [" + strings.Join(missingDetail, "; ") + "]"
		}
		return nil, report, errors.New(msg)
	}

	// Discovered binaries that match no enabled entry: lint suggests a config
	// entry; boot logs one INFO line (see buildSupervisorSpecs). Never executed.
	names := make([]string, 0, len(discReport.Engines))
	for name := range discReport.Engines {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if _, ok := enabledNames[name]; ok {
			continue
		}
		report.Unconfigured = append(report.Unconfigured, discReport.Engines[name])
	}

	return specs, report, nil
}

// missingBinaryDetail explains why an engine candidate was not usable, using
// the discovery report's permission diagnostics when present.
func missingBinaryDetail(report enginehost.Discovery, name string) string {
	for _, pe := range report.PermissionErrors {
		if pe.Name == name {
			return pe.Detail
		}
	}
	return ""
}

// engineConfigSnippet returns a copy-paste [[engines.engine]] snippet for a
// discovered-but-unconfigured binary.
func engineConfigSnippet(name string) string {
	return fmt.Sprintf("[[engines.engine]]\nname = %q\nenabled = true", name)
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
