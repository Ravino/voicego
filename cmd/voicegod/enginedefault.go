package main

import (
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"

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

// defaultEngineStateView is the supervisor surface effective-default
// resolution reads. *enginehost.Supervisor implements it; tests can substitute
// a deterministic state machine.
type defaultEngineStateView interface {
	State(name string) (enginehost.State, bool)
	Engines() []string
}

// engineAvailableForDefault reports whether an engine can serve requests now
// or on first use without waiting: READY/BUSY (spawned+validated) or REGISTERED
// (a lazy engine that spawns on first use).
func engineAvailableForDefault(st enginehost.State) bool {
	switch st {
	case enginehost.StateReady, enginehost.StateBusy, enginehost.StateRegistered:
		return true
	}
	return false
}

// engineKeepsConfiguredDefault reports whether an engine in state st must keep
// the configured [defaults].engine instead of triggering a fallback.
//
// READY/BUSY/REGISTERED can serve now or on first use. DISCOVERED, HANDSHAKING,
// CRASHED and RESTARTING are transient boot/recovery states that soon resolve
// to READY (or a terminal state); treating them as unavailable at boot used to
// permanently replace a restarting default engine with a sibling. Only terminal
// or absent engines (EXCLUDED, DEAD, not discovered/disabled) allow a fallback.
func engineKeepsConfiguredDefault(st enginehost.State) bool {
	switch st {
	case enginehost.StateReady, enginehost.StateBusy, enginehost.StateRegistered,
		enginehost.StateDiscovered, enginehost.StateHandshaking,
		enginehost.StateCrashed, enginehost.StateRestarting:
		return true
	}
	return false
}

// chooseFallbackDefaultEngine selects a temporary fallback for a configured
// default that is genuinely unavailable. READY/BUSY engines win over lazy
// REGISTERED ones; a transient engine is the last resort. Sorted by name for
// determinism (view.Engines() is sorted).
func chooseFallbackDefaultEngine(configured string, view defaultEngineStateView) string {
	names := view.Engines()
	tier := func(match func(enginehost.State) bool) string {
		for _, name := range names {
			if name == configured {
				continue
			}
			if st, ok := view.State(name); ok && match(st) {
				return name
			}
		}
		return ""
	}
	if name := tier(func(st enginehost.State) bool {
		return st == enginehost.StateReady || st == enginehost.StateBusy
	}); name != "" {
		return name
	}
	if name := tier(func(st enginehost.State) bool {
		return st == enginehost.StateRegistered
	}); name != "" {
		return name
	}
	return tier(func(st enginehost.State) bool {
		switch st {
		case enginehost.StateDiscovered, enginehost.StateHandshaking,
			enginehost.StateCrashed, enginehost.StateRestarting:
			return true
		}
		return false
	})
}

// defaultEngineResolution is one effective-default decision.
type defaultEngineResolution struct {
	effective  string
	configured string
	stateLabel string
	reason     string
	fallback   bool // configured is terminal/absent and another engine was chosen
	noFallback bool // configured is terminal/absent and no fallback exists
	transient  bool // configured is kept but not ready yet (transient state)
}

// resolveDefaultEngine computes the effective default engine from the
// configured default and the live engine state. Transient states keep the
// configured default; only a terminal/absent configured engine falls back, and
// the decision is recomputed on every call so it reverts automatically once
// the configured engine becomes usable again.
func resolveDefaultEngine(configured string, view defaultEngineStateView) defaultEngineResolution {
	res := defaultEngineResolution{effective: configured, configured: configured}
	if view == nil || configured == "" {
		return res
	}
	st, ok := view.State(configured)
	if ok {
		res.stateLabel = st.String()
		if engineKeepsConfiguredDefault(st) {
			res.transient = !engineAvailableForDefault(st)
			return res
		}
		res.reason = "unavailable"
	} else {
		res.reason = "not-discovered"
	}
	fallback := chooseFallbackDefaultEngine(configured, view)
	if fallback == "" {
		res.noFallback = true
		return res
	}
	res.effective = fallback
	res.fallback = true
	return res
}

// logDefaultEngineResolution emits the decision log for a resolution. Fallback
// and no-fallback decisions are WARNs; a transient configured default is an
// INFO (no fallback). A kept+usable default logs nothing here.
func logDefaultEngineResolution(logger *slog.Logger, res defaultEngineResolution) {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	switch {
	case res.fallback:
		logger.Warn("voicegod: configured default engine unavailable; using fallback engine",
			slog.String("configured_default", res.configured),
			slog.String("effective_default", res.effective),
			slog.String("state", res.stateLabel),
			slog.String("reason", res.reason))
	case res.noFallback:
		logger.Warn("voicegod: configured default engine unavailable; no fallback engine available",
			slog.String("configured_default", res.configured),
			slog.String("state", res.stateLabel),
			slog.String("reason", res.reason))
	case res.transient:
		logger.Info("voicegod: configured default engine not ready; keeping configured default",
			slog.String("configured_default", res.configured),
			slog.String("state", res.stateLabel))
	}
}

// resolveEffectiveDefaultEngine resolves the daemon's effective [defaults]
// engine once and logs the decision. It is used by --lint and tests; the
// daemon uses effectiveDefaultResolver, which re-resolves on every call so a
// temporary fallback reverts when the configured engine recovers.
func resolveEffectiveDefaultEngine(configured string, sup defaultEngineStateView, logger *slog.Logger) string {
	res := resolveDefaultEngine(configured, sup)
	logDefaultEngineResolution(logger, res)
	return res.effective
}

// effectiveDefaultResolver resolves the effective default engine dynamically
// from live supervisor state. Transient boot/recovery states keep the
// configured default; a terminal-unavailable configured engine temporarily
// falls back and automatically returns to the configured default once it
// becomes usable again. Logging is deduplicated across repeated reads and
// reports only transitions.
type effectiveDefaultResolver struct {
	configured string
	view       defaultEngineStateView
	logger     *slog.Logger

	mu         sync.Mutex
	logged     bool
	lastKind   string
	lastEff    string
	lastState  string
	lastReason string
}

// newEffectiveDefaultResolver builds a resolver over view (usually
// *enginehost.Supervisor). logger may be nil (discard).
func newEffectiveDefaultResolver(configured string, view defaultEngineStateView, logger *slog.Logger) *effectiveDefaultResolver {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &effectiveDefaultResolver{configured: configured, view: view, logger: logger}
}

// Effective returns the live effective default engine. Safe for concurrent use.
func (r *effectiveDefaultResolver) Effective() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	res := resolveDefaultEngine(r.configured, r.view)
	r.logTransitionLocked(res)
	r.lastEff = res.effective
	r.lastState = res.stateLabel
	r.lastReason = res.reason
	r.logged = true
	return res.effective
}

func (r *effectiveDefaultResolver) logTransitionLocked(res defaultEngineResolution) {
	kind := "ok"
	switch {
	case res.fallback:
		kind = "fallback"
	case res.noFallback:
		kind = "no-fallback"
	case res.transient:
		kind = "transient"
	}
	if r.logged && r.lastKind == kind && r.lastEff == res.effective &&
		r.lastState == res.stateLabel && r.lastReason == res.reason {
		return
	}
	prevKind := r.lastKind
	r.lastKind = kind
	switch kind {
	case "fallback", "no-fallback", "transient":
		logDefaultEngineResolution(r.logger, res)
	case "ok":
		// Report restoration only when returning from a fallback / terminal
		// unavailability decision to the usable configured default.
		if r.logged && (prevKind == "fallback" || prevKind == "no-fallback") {
			r.logger.Info("voicegod: configured default engine available again; restoring effective default",
				slog.String("configured_default", res.configured),
				slog.String("previous_effective", r.lastEff),
				slog.String("state", res.stateLabel))
		}
	}
}
