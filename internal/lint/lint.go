package lint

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

// Severity classifies a diagnostic produced by Run or engine-config schema
// validation.
type Severity string

const (
	SeverityError   Severity = "error"
	SeverityWarning Severity = "warning"
	SeverityInfo    Severity = "info"
)

// Diagnostic is one structured validation finding. Path is a TOML field path
// (or the root config path for file-level errors) and Message is the
// operator-facing description. Engine config diagnostics use the candidate
// config's logical path, never a staging path.
type Diagnostic struct {
	Severity Severity `json:"severity"`
	Path     string   `json:"path,omitempty"`
	Message  string   `json:"message"`
}

// Options configures Run.
type Options struct {
	// RootPath is the root voicegod.toml to validate.
	RootPath string
	// Overlay supplies candidate file bytes keyed by resolved absolute path
	// (root config, include files, engine configs). Nil validates the disk
	// config. The map form is assignable from config.Overlay once the W0
	// overlay loader type lands; lint materializes candidates into its
	// staging directory until then.
	Overlay map[string][]byte
	// Timeout bounds the whole validation run; zero defaults to 30s.
	Timeout time.Duration
	// Logger receives the same WARN/INFO diagnostics as voicegod --lint.
	// Nil discards logs.
	Logger *slog.Logger
	// WorkDir is the parent directory for the unique 0700 staging directory.
	// Empty selects $XDG_RUNTIME_DIR/voicego (or the state/temp fallback; see
	// NewConfigStaging).
	WorkDir string
}

// ResolvedDefaults summarizes the effective global defaults after engine boot
// and default-engine fallback resolution.
type ResolvedDefaults struct {
	ConfiguredEngine string   `json:"configured_engine,omitempty"`
	EffectiveEngine  string   `json:"effective_engine,omitempty"`
	Language         string   `json:"language,omitempty"`
	Voice            string   `json:"voice,omitempty"`
	OutputModule     string   `json:"output_module,omitempty"`
	OutputCandidates []string `json:"output_candidates,omitempty"`
}

// EngineReport summarizes one enabled engine after validation boot.
type EngineReport struct {
	Name         string `json:"name"`
	State        string `json:"state"`
	Excluded     bool   `json:"excluded,omitempty"`
	ResolvedPath string `json:"resolved_path,omitempty"`
	ConfigPath   string `json:"config_path,omitempty"`
	Voices       int    `json:"voices"`
	Languages    int    `json:"languages,omitempty"`
}

// Result is the outcome of Run. Result is returned alongside a non-nil error
// when validation fails so in-process callers (voicego ctl validate) can show
// structured diagnostics.
type Result struct {
	Loaded      *config.Loaded   `json:"-"`
	Diagnostics []Diagnostic     `json:"diagnostics,omitempty"`
	Defaults    ResolvedDefaults `json:"defaults"`
	Engines     []EngineReport   `json:"engines,omitempty"`
}

// IssuesError aggregates fatal lint issues. Its Error text preserves the
// historical voicegod --lint aggregate body (without the CLI prefix) and its
// issues are sorted for deterministic output.
type IssuesError struct {
	Issues []string
}

func (e *IssuesError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("%d issue(s):\n  - %s", len(e.Issues), strings.Join(e.Issues, "\n  - "))
}

// Run validates the operator's config and the live plugin catalogs, running
// the same supervisor boot path the normal voicegod startup uses, forcing
// validation of lazy engines too, and NOT binding any transports (ADR-0007
// §2.6, ADR-0017 §5.5).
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
func Run(ctx context.Context, opts Options) (*Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	result := &Result{}
	addDiag := func(sev Severity, path, msg string) {
		result.Diagnostics = append(result.Diagnostics, Diagnostic{Severity: sev, Path: path, Message: msg})
	}

	ov := newOverlayData(opts.Overlay)
	var staging *ConfigStaging
	var stagingErr error
	getStaging := func() (*ConfigStaging, error) {
		if staging != nil {
			return staging, nil
		}
		if stagingErr != nil {
			return nil, stagingErr
		}
		staging, stagingErr = NewConfigStaging(opts.WorkDir)
		if stagingErr != nil {
			return nil, stagingErr
		}
		return staging, nil
	}
	defer func() {
		if staging != nil {
			_ = staging.Close()
		}
	}()

	loadPath := opts.RootPath
	var prepared *preparedRoot
	if ov.len() > 0 {
		st, err := getStaging()
		if err != nil {
			addDiag(SeverityError, opts.RootPath, err.Error())
			return result, fmt.Errorf("prepare staging for overlay: %w", err)
		}
		prepared, err = prepareOverlayRoot(st, opts.RootPath, ov)
		if err != nil {
			addDiag(SeverityError, opts.RootPath, err.Error())
			if strings.HasPrefix(err.Error(), "config: ") {
				return result, fmt.Errorf("load config %s: %w", opts.RootPath, err)
			}
			return result, fmt.Errorf("prepare overlay: %w", err)
		}
		loadPath = prepared.loadPath
	}

	loaded, err := config.Load(runCtx, loadPath)
	if err != nil {
		if errors.Is(err, config.ErrLegacyEspeakngName) {
			addDiag(SeverityError, opts.RootPath, err.Error())
			return result, err
		}
		if prepared != nil {
			err = prepared.remapError(err)
		}
		addDiag(SeverityError, opts.RootPath, err.Error())
		return result, fmt.Errorf("load config %s: %w", opts.RootPath, err)
	}
	if prepared != nil {
		prepared.restoreLoaded(loaded)
	}
	result.Loaded = loaded
	result.Defaults.ConfiguredEngine = loaded.Root.Defaults.Engine
	result.Defaults.Language = loaded.Root.Defaults.Language
	result.Defaults.Voice = loaded.Root.Defaults.Voice
	result.Defaults.OutputModule = loaded.Root.Defaults.OutputModule

	// Run the same boot-time validation a normal start runs so lint catches
	// schema/limit/transport/mTLS/engine-entry errors before deployment.
	if err := config.Validate(runCtx, loaded, nil, nil, logger); err != nil {
		var ce *config.ConfigError
		if errors.As(err, &ce) {
			for _, f := range ce.Fields {
				addDiag(SeverityError, f.Path, f.Msg)
			}
		} else {
			addDiag(SeverityError, opts.RootPath, err.Error())
		}
		return result, fmt.Errorf("validate config %s: %w", opts.RootPath, err)
	}

	if len(loaded.Root.Engines.Engine) == 0 {
		msg := "no [engines] configured (declare at least one [[engines.engine]])"
		addDiag(SeverityError, "engines.engine", msg)
		return result, errors.New(msg)
	}

	// Stage every enabled, discovered engine config into a 0600 file under
	// the private 0700 staging directory so plugin processes never receive an
	// operator-owned path while a candidate config is being validated. The
	// logical path stays in Loaded and in diagnostics: staged paths are mapped
	// back before appearing in lint diagnostics/log attributes.
	stagedLogical := make(map[string]string)
	remapText := func(s string) string {
		if len(stagedLogical) == 0 {
			return s
		}
		staged := make([]string, 0, len(stagedLogical))
		for p := range stagedLogical {
			staged = append(staged, p)
		}
		sort.Slice(staged, func(i, j int) bool {
			if len(staged[i]) != len(staged[j]) {
				return len(staged[i]) > len(staged[j])
			}
			return staged[i] < staged[j]
		})
		for _, p := range staged {
			s = strings.ReplaceAll(s, p, stagedLogical[p])
		}
		return s
	}
	remapErr := func(err error) error {
		if err == nil {
			return nil
		}
		msg := remapText(err.Error())
		if msg == err.Error() {
			return err
		}
		return &remappedError{msg: msg, err: err}
	}
	resolveConfig := func(ec config.EngineV2Spec) (string, error) {
		if ec.Config == "" {
			return "", nil
		}
		var data []byte
		found := false
		if ov.len() > 0 {
			if e, ok := ov.lookup(ec.Config); ok {
				data = e.data
				found = true
			}
		}
		if !found {
			b, rerr := os.ReadFile(ec.Config)
			if rerr != nil {
				return "", fmt.Errorf("read engine config %s: %w", ec.Config, rerr)
			}
			data = b
		}
		st, serr := getStaging()
		if serr != nil {
			return "", serr
		}
		staged, serr := st.StageEngineConfig(ec.Name, data)
		if serr != nil {
			return "", serr
		}
		stagedLogical[staged] = ec.Config
		return staged, nil
	}

	// Discovery + spec build. Under validate="strict" a missing binary fails
	// here (ERROR); under warn the missing engines are warn-excluded and
	// reported below without failing.
	specs, buildReport, err := buildSupervisorSpecsWithReport(loaded, logger, resolveConfig)
	if err != nil {
		addDiag(SeverityError, "engines.engine", err.Error())
		return result, err
	}

	issues := reportDiscovery(buildReport, logger, addDiag)

	// Parse and claim socket activation BEFORE any eager engine can spawn
	// (I-P4), exactly like the normal run path: claiming closes unselected
	// inherited descriptors and replaces the selected listener with a CLOEXEC
	// duplicate so engine children never inherit the daemon's listening socket.
	// Lint binds no transports, so release the listener on return.
	activation, err := prepareSocketActivation(loaded.Root, logger)
	if err != nil {
		addDiag(SeverityError, "transports.unix", err.Error())
		return result, fmt.Errorf("socket activation: %w", err)
	}
	defer closeActivationFDs(activation, logger)

	supervisor, err := enginehost.New(enginehost.Config{Logger: logger}, loaded.Root.Engines.PluginDir, specs)
	if err != nil {
		addDiag(SeverityError, "engines.plugin_dir", err.Error())
		return result, fmt.Errorf("build engine supervisor: %w", err)
	}
	defer func() {
		// Best-effort shutdown — failures here would mask the actual
		// lint result the operator cares about.
		shutCtx, sCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer sCancel()
		_ = supervisor.Shutdown(shutCtx)
	}()

	if err := supervisor.Boot(runCtx); err != nil {
		err = remapErr(err)
		addDiag(SeverityError, "engines", err.Error())
		return result, fmt.Errorf("boot engine supervisor: %w", err)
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
		if _, rerr := supervisor.EnsureReady(runCtx, name); rerr != nil {
			rerrText := remapText(rerr.Error())
			if strictByName[name] {
				issue := fmt.Sprintf("engine %q failed validate=strict: %s", name, rerrText)
				issues = append(issues, issue)
				addDiag(SeverityError, "engines.engine["+name+"]", issue)
			} else {
				logger.Warn("voicegod --lint: engine unavailable (warn-excluded): %v",
					slog.String("engine", name), slog.String("err", rerrText))
				addDiag(SeverityWarning, "engines.engine["+name+"]",
					fmt.Sprintf("engine unavailable (warn-excluded): %s", rerrText))
			}
		}
	}
	// Mirror the runtime default-engine fallback so --lint logs when the
	// configured [defaults].engine is unavailable and another engine will
	// serve instead (not an error: config.Validate already required the
	// configured name to be an enabled [[engines.engine]] entry).
	effectiveEngine := resolveEffectiveDefaultEngine(loaded.Root.Defaults.Engine, supervisor, logger)
	result.Defaults.EffectiveEngine = effectiveEngine
	if configured := loaded.Root.Defaults.Engine; configured != "" {
		st, ok := supervisor.State(configured)
		if !ok || !engineKeepsConfiguredDefault(st) {
			if effectiveEngine != configured {
				addDiag(SeverityWarning, "defaults.engine",
					fmt.Sprintf("configured default engine %q unavailable; using fallback engine %q",
						configured, effectiveEngine))
			} else {
				addDiag(SeverityWarning, "defaults.engine",
					fmt.Sprintf("configured default engine %q unavailable; no fallback engine available", configured))
			}
		}
	}

	candidates := ReportAutoOutputModules(loaded, logger)
	result.Defaults.OutputCandidates = candidates
	for _, src := range autoOutputSources(loaded) {
		path := "defaults.output_module"
		if strings.HasPrefix(src, "engine:") {
			name := strings.TrimPrefix(src, "engine:")
			path = "engines.engine[" + name + "].output_module"
		}
		addDiag(SeverityInfo, path,
			fmt.Sprintf("output_module auto candidates: source=%s candidates=%v", src, candidates))
	}

	issues = append(issues, checkCatalogs(supervisor, logger, addDiag)...)
	issues = append(issues, checkGlobalDefaults(loaded, addDiag)...)
	result.Engines = buildEngineReports(loaded, supervisor, buildReport)

	if len(issues) == 0 {
		return result, nil
	}
	sort.Strings(issues)
	return result, &IssuesError{Issues: issues}
}

// reportDiscovery turns the discovery report into lint diagnostics:
//
//   - permission rejections are ERRORs (ADR-0007 §2.9);
//   - missing binaries are WARNs here (strict missing already failed in
//     buildSupervisorSpecsWithReport);
//   - shadowed and discovered-but-unconfigured binaries are WARNs with details
//     and a copy-paste config snippet respectively.
func reportDiscovery(report *engineSpecBuildReport, logger *slog.Logger, addDiag func(Severity, string, string)) []string {
	var issues []string
	if report == nil {
		return issues
	}
	for _, pe := range report.Discovery.PermissionErrors {
		issue := fmt.Sprintf("discovery: %s", pe.Detail)
		issues = append(issues, issue)
		addDiag(SeverityError, pe.Path, issue)
	}
	for _, m := range report.Missing {
		logger.Warn("voicegod --lint: enabled engine binary not found; warn-excluded",
			slog.String("engine", m.Name),
			slog.String("binary", "voicego-engine-"+m.Name),
			slog.String("detail", m.Detail))
		addDiag(SeverityWarning, "engines.engine["+m.Name+"]",
			fmt.Sprintf("enabled engine binary not found; warn-excluded (binary=voicego-engine-%s detail=%s)",
				m.Name, m.Detail))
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
			addDiag(SeverityWarning, shadowed,
				fmt.Sprintf("engine binary shadowed by earlier search dir (engine=%s winner=%s winner_dir=%s)",
					name, winner.Path, winner.Dir))
		}
	}
	for _, d := range report.Unconfigured {
		logger.Warn("voicegod --lint: discovered engine binary is not configured/enabled; it is never executed automatically",
			slog.String("engine", d.Name),
			slog.String("path", d.Path),
			slog.String("snippet", engineConfigSnippet(d.Name)))
		addDiag(SeverityWarning, d.Path,
			fmt.Sprintf("discovered engine binary is not configured/enabled; it is never executed automatically (engine=%s snippet=%q)",
				d.Name, engineConfigSnippet(d.Name)))
	}
	return issues
}

// LintEngineCatalog validates one engine's cached catalogue using the public
// catalog contract validator via enginehost.LintCatalog. Fatal issues are
// returned; warnings are logged through logger.
func LintEngineCatalog(name string, cat *enginehost.Catalog, logger *slog.Logger) []string {
	return enginehost.LintCatalog(name, cat, logger)
}

// checkCatalogs validates each loaded engine's plugin-reported defaults
// against the engine's own cached catalogue and checks the catalog contract
// (ADR-0007 §2.11, ADR-0014 §2.4) through the shared public validator
// pkg/sdk/engine.ValidateCatalog:
//
//   - missing GetInfo, or plugin default_voice / default_language missing from
//     the catalog → ERROR (enginehost.LintCatalog returns them as fatal);
//   - every other catalog contract violation → warning (runtime tolerates
//     them first-wins).
//
// EXCLUDED engines (warn-excluded spawn/cascade failure) are logged as WARN and
// not treated as config errors: release configs enable all four engines and
// rely on warn-and-exclude + default-engine fallback.
func checkCatalogs(supervisor *enginehost.Supervisor, logger *slog.Logger, addDiag func(Severity, string, string)) []string {
	var issues []string
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	for _, name := range supervisor.Engines() {
		st, _ := supervisor.State(name)
		if st == enginehost.StateExcluded {
			logger.Warn("voicegod --lint: engine excluded at boot; unavailable at runtime",
				slog.String("engine", name))
			addDiag(SeverityWarning, "engines.engine["+name+"]",
				"engine excluded at boot; unavailable at runtime")
			continue
		}
		cat, ok := supervisor.Catalog(name)
		if !ok || cat == nil {
			// Should not happen after EnsureReady forced lazy engines; treat a
			// missing catalog as a warn rather than a panic.
			logger.Warn("voicegod --lint: engine has no catalog to lint",
				slog.String("engine", name))
			addDiag(SeverityWarning, "engines.engine["+name+"]", "engine has no catalog to lint")
			continue
		}
		fatal := LintEngineCatalog(name, cat, logger)
		for _, issue := range fatal {
			addDiag(SeverityError, "engines.engine["+name+"].catalog", issue)
		}
		issues = append(issues, fatal...)
	}
	return issues
}

// checkGlobalDefaults validates the root [defaults] section references
// resources the configuration actually declares (matching config.Validate):
// defaults.engine must name an enabled [[engines.engine]] entry and
// defaults.output_module must be one of the loaded sinks. A declared engine
// whose binary or library is missing is warn-excluded separately and covered
// by the runtime effective-default fallback. defaults.voice / defaults.language
// are NOT checked against the default engine's catalogue here — the per-engine
// validation above plus the runtime catalog-aware fallback (enqueueSpeak,
// Bug #5/#6) give the operator a working voice even when the global defaults
// are mismatched.
func checkGlobalDefaults(loaded *config.Loaded, addDiag func(Severity, string, string)) []string {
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
			issue := fmt.Sprintf(
				"[defaults].engine=%q does not match any enabled [[engines.engine]] name",
				want)
			issues = append(issues, issue)
			addDiag(SeverityError, "defaults.engine", issue)
		}
	}

	if want := loaded.Root.Defaults.OutputModule; want != "" {
		if want == config.OutputModuleAuto {
			if len(loaded.Outputs) == 0 {
				issue := "[defaults].output_module=\"auto\" requires at least one loaded [[include.output]] sink"
				issues = append(issues, issue)
				addDiag(SeverityError, "defaults.output_module", issue)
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
				issue := fmt.Sprintf(
					"[defaults].output_module=%q does not match any loaded [[include.output]] sink",
					want)
				issues = append(issues, issue)
				addDiag(SeverityError, "defaults.output_module", issue)
			}
		}
	}

	return issues
}

// AutoOutputCandidates returns the filtered "auto" output sink candidate order
// for loaded config (ADR-0016): fixed backend-kind order, then
// [[include.output]] declaration order within each kind, using endpoint IDs.
func AutoOutputCandidates(loaded *config.Loaded) []string {
	if loaded == nil {
		return nil
	}
	candidates := make([]string, 0, len(loaded.Outputs))
	for _, kind := range []string{"pipewire", "alsa", "jack2", "null"} {
		seen := make(map[string]struct{})
		for _, oc := range loaded.Outputs {
			if oc.Name != kind {
				continue
			}
			id := oc.EndpointID()
			if id == "" {
				continue
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			candidates = append(candidates, id)
		}
	}
	return candidates
}

func autoOutputSources(loaded *config.Loaded) []string {
	if loaded == nil {
		return nil
	}
	var sources []string
	if loaded.Root.Defaults.OutputModule == config.OutputModuleAuto {
		sources = append(sources, "defaults")
	}
	for _, ec := range loaded.Root.Engines.Engine {
		if ec.Enabled && ec.OutputModule == config.OutputModuleAuto {
			sources = append(sources, "engine:"+ec.Name)
		}
	}
	return sources
}

// ReportAutoOutputModules logs the filtered auto candidate order for
// [defaults].output_module = "auto" and every enabled engine override "auto".
// Lint never probes audio (schema/name checks only). It returns the candidate
// list for callers that also expose structured results.
func ReportAutoOutputModules(loaded *config.Loaded, logger *slog.Logger) []string {
	if loaded == nil {
		return nil
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	candidates := AutoOutputCandidates(loaded)
	for _, source := range autoOutputSources(loaded) {
		logger.Info("voicegod --lint: output_module auto candidates",
			slog.String("source", source),
			slog.Any("candidates", candidates))
	}
	return candidates
}

func buildEngineReports(loaded *config.Loaded, supervisor *enginehost.Supervisor, report *engineSpecBuildReport) []EngineReport {
	if loaded == nil {
		return nil
	}
	missing := make(map[string]bool)
	if report != nil {
		for _, m := range report.Missing {
			missing[m.Name] = true
		}
	}
	out := make([]EngineReport, 0, len(loaded.Root.Engines.Engine))
	for _, ec := range loaded.Root.Engines.Engine {
		if !ec.Enabled {
			continue
		}
		er := EngineReport{Name: ec.Name, ConfigPath: ec.Config}
		if report != nil {
			if d, ok := report.Discovery.Engines[ec.Name]; ok {
				er.ResolvedPath = d.ExecPath()
			}
		}
		if missing[ec.Name] {
			er.State = "MISSING"
			er.Excluded = true
		} else if supervisor != nil {
			if st, ok := supervisor.State(ec.Name); ok {
				er.State = st.String()
				er.Excluded = st == enginehost.StateExcluded
			} else {
				er.State = "UNKNOWN"
			}
			if cat, ok := supervisor.Catalog(ec.Name); ok && cat != nil {
				er.Voices = len(cat.Voices)
				er.Languages = len(cat.Languages)
			}
		}
		out = append(out, er)
	}
	return out
}
