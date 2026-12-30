package lint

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
// build pass so both boot diagnostics and lint can report the full
// ADR-0007 §2.6 diagnostic set without discovering twice.
type engineSpecBuildReport struct {
	Specs        []enginehost.EngineSpec
	Discovery    enginehost.Discovery
	Missing      []missingEngine
	Unconfigured []enginehost.Discovered
}

// buildSupervisorSpecsWithReport translates the enabled [[engines.engine]]
// entries in loaded into the supervisor's EngineSpec list. resolveConfig,
// when non-nil, supplies the ConfigPath for each discovered enabled engine
// (lint points it at a 0600 staged copy of the candidate config bytes so the
// plugin never receives an operator-owned path while validating a candidate).
func buildSupervisorSpecsWithReport(
	loaded *config.Loaded,
	logger *slog.Logger,
	resolveConfig func(ec config.EngineV2Spec) (string, error),
) ([]enginehost.EngineSpec, *engineSpecBuildReport, error) {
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
		if _, ok := discReport.Engines[ec.Name]; !ok {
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
		cfgPath := ec.Config
		if resolveConfig != nil {
			cfgPath, err = resolveConfig(ec)
			if err != nil {
				return nil, report, fmt.Errorf("voicegod: stage engine config for %q: %w", ec.Name, err)
			}
		}
		specs = append(specs, enginehost.EngineSpec{
			Name:       ec.Name,
			Load:       enginehost.ParseLoad(ec.Load),
			ConfigPath: cfgPath,
			Validate:   ec.Validate,
		})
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

// engineKeepsConfiguredDefault reports whether an engine in state st keeps the
// configured [defaults].engine instead of triggering a fallback. READY/BUSY/
// REGISTERED can serve now or on first use; DISCOVERED/HANDSHAKING/CRASHED/
// RESTARTING are transient boot/recovery states that soon become READY. Only
// terminal/absent states (EXCLUDED, DEAD, not discovered/disabled) allow a
// temporary fallback. Kept in sync with cmd/voicegod/enginedefault.go.
func engineKeepsConfiguredDefault(st enginehost.State) bool {
	switch st {
	case enginehost.StateReady, enginehost.StateBusy, enginehost.StateRegistered,
		enginehost.StateDiscovered, enginehost.StateHandshaking,
		enginehost.StateCrashed, enginehost.StateRestarting:
		return true
	}
	return false
}

// resolveEffectiveDefaultEngine mirrors the daemon's effective-default
// resolution for --lint. Transient/registered configured engines keep the
// configured default; only a terminal/absent configured engine falls back:
// READY/BUSY win over lazy REGISTERED, with transient engines as a last
// resort, sorted by name for determinism. Returns configured unchanged when no
// fallback is available.
func resolveEffectiveDefaultEngine(configured string, sup *enginehost.Supervisor, logger *slog.Logger) string {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if sup == nil || configured == "" {
		return configured
	}
	st, ok := sup.State(configured)
	if ok && engineKeepsConfiguredDefault(st) {
		return configured
	}
	reason := "not-discovered"
	stateLabel := ""
	if ok {
		reason = "unavailable"
		stateLabel = st.String()
	}
	names := sup.Engines() // sorted
	tier := func(match func(enginehost.State) bool) string {
		for _, name := range names {
			if name == configured {
				continue
			}
			if nst, nok := sup.State(name); nok && match(nst) {
				return name
			}
		}
		return ""
	}
	fallback := tier(func(nst enginehost.State) bool {
		return nst == enginehost.StateReady || nst == enginehost.StateBusy
	})
	if fallback == "" {
		fallback = tier(func(nst enginehost.State) bool {
			return nst == enginehost.StateRegistered
		})
	}
	if fallback == "" {
		fallback = tier(func(nst enginehost.State) bool {
			switch nst {
			case enginehost.StateDiscovered, enginehost.StateHandshaking,
				enginehost.StateCrashed, enginehost.StateRestarting:
				return true
			}
			return false
		})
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
