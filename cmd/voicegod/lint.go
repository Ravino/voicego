package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"voicego/internal/config"
	enginehost "voicego/internal/plugin"
	apitypes "voicego/pkg/api/types"
)

// catalogLanguageRE matches a canonicalised BCP-47-ish language tag accepted in
// plugin catalogs: a 2–3 letter primary language subtag followed by optional
// alphanumeric subtags of 1–8 characters (script/region/variant). Empty tags,
// non-alphabetic primaries and stray separators fail.
var catalogLanguageRE = regexp.MustCompile(`^[A-Za-z]{2,3}(-[A-Za-z0-9]{1,8})*$`)

// lintConfig validates the operator's config + the live plugin catalogs and
// returns a non-nil error if any ERROR-level check fails. It runs the same
// supervisor boot path the normal voicegod startup uses, forces validation of
// lazy engines too, and does NOT bind any transports (ADR-0007 §2.6).
//
// Diagnostics:
//
//   - config load/validation errors, duplicate discovery, unsafe permissions,
//     catalog contract ERRORS (plugin default_voice/default_language missing
//     from its own catalog) and global default errors are fatal (non-zero);
//   - under validate="strict" missing binaries and spawn/handshake/version/
//     Validate failures are fatal; under "warn" they are logged as warnings and
//     do not fail lint (portable all-engines-enabled configs still lint clean);
//   - discovered-but-unconfigured binaries, shadowed binaries and catalog
//     contract violations are logged as warnings.
//
// The legacy "espeakng" engine name still triggers the v2.0.2 FATAL path at
// config.Load — it bubbles up unchanged.
//
// Caller exits 0 on nil error, 1 on any returned error.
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

	if len(loaded.Root.Engines.Engine) == 0 {
		return errors.New("voicegod --lint: no [engines] configured (declare at least one [[engines.engine]])")
	}

	// Discovery + spec build. Under validate="strict" a missing binary fails
	// here (ERROR); under warn the missing engines are warn-excluded and
	// reported below without failing.
	specs, buildReport, err := buildSupervisorSpecsWithReport(loaded, logger)
	if err != nil {
		return fmt.Errorf("voicegod --lint: %w", err)
	}

	issues := lintReportDiscovery(buildReport, logger)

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

	// Force validation of every enabled engine including lazy ones (ADR-0007
	// §2.6): an excluded lazy engine must not hide until first SPEAK. Failures
	// are ERROR under strict and WARN under warn.
	strictByName := make(map[string]bool, len(loaded.Root.Engines.Engine))
	for _, ec := range loaded.Root.Engines.Engine {
		if ec.Enabled {
			strictByName[ec.Name] = ec.Validate == config.EngineValidateStrict
		}
	}
	for _, name := range supervisor.Engines() {
		if _, rerr := supervisor.EnsureReady(ctx, name); rerr != nil {
			if strictByName[name] {
				issues = append(issues, fmt.Sprintf("engine %q failed validate=strict: %v", name, rerr))
			} else {
				logger.Warn("voicegod --lint: engine unavailable (warn-excluded): %v",
					slog.String("engine", name), slog.String("err", rerr.Error()))
			}
		}
	}
	// Mirror the runtime default-engine fallback so --lint logs when the
	// configured [defaults].engine is unavailable and another engine will
	// serve instead (not an error: config.Validate already required the
	// configured name to be an enabled [[engines.engine]] entry).
	_ = resolveEffectiveDefaultEngine(loaded.Root.Defaults.Engine, supervisor, logger)

	lintReportAutoOutputModules(loaded, logger)
	issues = append(issues, lintCheckCatalogs(supervisor, logger)...)
	issues = append(issues, lintCheckGlobalDefaults(loaded)...)

	if len(issues) == 0 {
		return nil
	}
	sort.Strings(issues)
	return fmt.Errorf("voicegod --lint: %d issue(s):\n  - %s",
		len(issues), strings.Join(issues, "\n  - "))
}

// lintReportDiscovery turns the discovery report into lint diagnostics:
//
//   - permission rejections are ERRORs (ADR-0007 §2.9);
//   - missing binaries are WARNs here (strict missing already failed in
//     buildSupervisorSpecsWithReport);
//   - shadowed and discovered-but-unconfigured binaries are WARNs with details
//     and a copy-paste config snippet respectively.
func lintReportDiscovery(report *engineSpecBuildReport, logger *slog.Logger) []string {
	var issues []string
	if report == nil {
		return issues
	}
	for _, pe := range report.Discovery.PermissionErrors {
		issues = append(issues, fmt.Sprintf("discovery: %s", pe.Detail))
	}
	for _, m := range report.Missing {
		logger.Warn("voicegod --lint: enabled engine binary not found; warn-excluded",
			slog.String("engine", m.Name),
			slog.String("binary", "voicego-engine-"+m.Name),
			slog.String("detail", m.Detail))
	}
	names := make([]string, 0, len(report.Discovery.Shadowed))
	for name := range report.Discovery.Shadowed {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		winner := report.Discovery.Engines[name]
		for _, shadowed := range report.Discovery.Shadowed[name] {
			logger.Warn("voicegod --lint: engine binary shadowed by earlier search dir",
				slog.String("engine", name),
				slog.String("winner", winner.Path),
				slog.String("winner_dir", winner.Dir),
				slog.String("shadowed", shadowed))
		}
	}
	for _, d := range report.Unconfigured {
		logger.Warn("voicegod --lint: discovered engine binary is not configured/enabled; it is never executed automatically",
			slog.String("engine", d.Name),
			slog.String("path", d.Path),
			slog.String("snippet", engineConfigSnippet(d.Name)))
	}
	return issues
}

// lintCheckCatalogs validates each loaded engine's plugin-reported defaults
// against the engine's own cached catalogue and checks the v1.2 catalog
// contract (ADR-0007 §2.11):
//
//   - plugin default_voice / default_language missing from the catalog → ERROR;
//   - empty/duplicate voice names, empty/malformed language tags, duplicate
//     normalized language codes, voice languages not listed in ListLanguages →
//     warnings (contract violations; runtime tolerates them first-wins).
//
// EXCLUDED engines (warn-excluded spawn/cascade failure) are logged as WARN and
// not treated as config errors: release configs enable all four engines and
// rely on warn-and-exclude + default-engine fallback.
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
			// Should not happen after EnsureReady forced lazy engines; treat a
			// missing catalog as a warn rather than a panic.
			logger.Warn("voicegod --lint: engine has no catalog to lint",
				slog.String("engine", name))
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

		lintCatalogContract(name, cat, logger)
	}
	return issues
}

// lintCatalogContract logs WARN diagnostics for v1.2 catalog contract
// violations (ADR-0007 §2.11). Runtime tolerates these (first-wins indexes).
func lintCatalogContract(engineName string, cat *enginehost.Catalog, logger *slog.Logger) {
	langSeen := make(map[string]int, len(cat.Languages))
	listed := make(map[string]struct{}, len(cat.Languages))
	for _, l := range cat.Languages {
		code := l.GetCode()
		if strings.TrimSpace(code) == "" {
			logger.Warn("voicegod --lint: catalog language has empty code", slog.String("engine", engineName))
			continue
		}
		norm := apitypes.NormalizeLanguageTag(code)
		if !catalogLanguageRE.MatchString(norm) {
			logger.Warn("voicegod --lint: catalog language tag is malformed",
				slog.String("engine", engineName), slog.String("code", code))
		}
		if norm != "" {
			langSeen[norm]++
			if langSeen[norm] == 2 {
				logger.Warn("voicegod --lint: duplicate catalog language code after normalization",
					slog.String("engine", engineName), slog.String("code", code), slog.String("normalized", norm))
			}
			listed[norm] = struct{}{}
		}
	}

	voiceSeen := make(map[string]int, len(cat.Voices))
	missingLangWarned := make(map[string]bool)
	for _, v := range cat.Voices {
		vn := v.GetName()
		if strings.TrimSpace(vn) == "" {
			logger.Warn("voicegod --lint: catalog voice has empty name", slog.String("engine", engineName))
		} else {
			voiceSeen[vn]++
			if voiceSeen[vn] == 2 {
				logger.Warn("voicegod --lint: duplicate catalog voice name",
					slog.String("engine", engineName), slog.String("voice", vn))
			}
		}
		vl := v.GetLanguage()
		if strings.TrimSpace(vl) == "" {
			logger.Warn("voicegod --lint: catalog voice has empty language",
				slog.String("engine", engineName), slog.String("voice", vn))
			continue
		}
		norm := apitypes.NormalizeLanguageTag(vl)
		if !catalogLanguageRE.MatchString(norm) {
			logger.Warn("voicegod --lint: catalog voice language tag is malformed",
				slog.String("engine", engineName), slog.String("voice", vn), slog.String("language", vl))
		}
		if norm != "" {
			if _, ok := listed[norm]; !ok && !missingLangWarned[norm] {
				missingLangWarned[norm] = true
				logger.Warn("voicegod --lint: catalog voice language is not present in ListLanguages",
					slog.String("engine", engineName), slog.String("voice", vn), slog.String("language", vl))
			}
		}
	}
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
		if want == config.OutputModuleAuto {
			if len(loaded.Outputs) == 0 {
				issues = append(issues, "[defaults].output_module=\"auto\" requires at least one loaded [[include.output]] sink")
			}
		} else {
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
	}

	return issues
}

// lintReportAutoOutputModules logs the filtered auto candidate order for
// [defaults].output_module = "auto" and every enabled engine override "auto".
// Lint never probes audio (schema/name checks only).
func lintReportAutoOutputModules(loaded *config.Loaded, logger *slog.Logger) {
	if loaded == nil {
		return
	}
	loadedNames := make(map[string]struct{}, len(loaded.Outputs))
	for _, oc := range loaded.Outputs {
		if oc.Name != "" {
			loadedNames[oc.Name] = struct{}{}
		}
	}
	candidates := make([]string, 0, 4)
	for _, name := range []string{"pipewire", "alsa", "jack2", "null"} {
		if _, ok := loadedNames[name]; ok {
			candidates = append(candidates, name)
		}
	}
	logAuto := func(source, spec string) {
		if spec != config.OutputModuleAuto {
			return
		}
		logger.Info("voicegod --lint: output_module auto candidates",
			slog.String("source", source),
			slog.Any("candidates", candidates))
	}
	logAuto("defaults", loaded.Root.Defaults.OutputModule)
	for _, ec := range loaded.Root.Engines.Engine {
		if ec.Enabled {
			logAuto("engine:"+ec.Name, ec.OutputModule)
		}
	}
}
