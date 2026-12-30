// Command voicegod is the Phase 1 spine of the voicego TTS server.
//
// The binary owns the entire process tree:
//
//   - Parses CLI flags + the root TOML config.
//   - Constructs the slog logger, the engine and sink plugin maps from
//     the compile-time registries, the dispatcher, the SSIP listener, and
//     the optional pprof HTTP server.
//   - Wires SIGINT/SIGTERM into a cancellable root context, then runs
//     Server.Serve in a goroutine.
//   - On shutdown: stops the listener, drains live sessions, shuts the
//     dispatcher (which drains triple workers and closes cached sinks),
//     calls Close on every engine, then exits.
//
// Phase 1D plugin set: plugins/speech/null + plugins/output/null. Real
// engines (espeak via CGO) and sinks (ALSA, JACK) land in Phase 2 by
// adding their import here.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	runtimepprof "runtime/pprof"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"voicego/internal/config"
	"voicego/internal/dispatch"
	"voicego/internal/metrics"
	enginehost "voicego/internal/plugin"
	goruntime "voicego/internal/runtime"
	"voicego/internal/safego"
	"voicego/internal/sdnotify"
	"voicego/internal/server"
	sinkfactory "voicego/internal/sink/factory"
	"voicego/internal/transport"
	"voicego/internal/types"
	enginev1 "voicego/pkg/api/engine/v1"
	apisink "voicego/pkg/api/sink"
	apitransport "voicego/pkg/api/transport"
	apitypes "voicego/pkg/api/types"
)

// shutdownGrace is the default deadline used for the post-Serve drain
// (server.Shutdown + dispatcher.Shutdown). The operator can extend it via
// the -shutdown-grace flag.
const shutdownGrace = 5 * time.Second

// Sink prewarm skip reasons returned by sinkPrewarmPlan.
const (
	prewarmSkipDisabled              = "disabled"
	prewarmSkipNoModule              = "no-default-module"
	prewarmSkipUnknownModule         = "unknown-module"
	prewarmSkipNotStreamConfigurable = "not-stream-configurable"
	prewarmSkipUnknownEngineFormat   = "unknown-engine-format"
	prewarmSkipEngineFormat          = "engine-not-mono"
)

// applyEngineRecoveryConfig maps the global [engines] recovery policy onto the
// supervisor config (ADR-0014 §2.1). An explicit recovery_cooldown = "0s"
// disables automatic recovery (v2.3 terminal DEAD); unset keys keep the
// enginehost defaults (10s base / 5m cap / 5 attempts).
func applyEngineRecoveryConfig(cfg enginehost.Config, eng config.EnginesSection) enginehost.Config {
	if eng.RecoveryCooldownSet {
		if eng.RecoveryCooldown == 0 {
			cfg.DisableRecovery = true
		} else {
			cfg.RecoveryCooldown = eng.RecoveryCooldown
		}
	}
	if eng.RecoveryCooldownMaxSet {
		cfg.RecoveryCooldownMax = eng.RecoveryCooldownMax
	}
	if eng.RecoveryMaxAttemptsSet {
		cfg.RecoveryMaxAttempts = eng.RecoveryMaxAttempts
	}
	return cfg
}

// engineOutputOverrides collects the enabled [[engines.engine]].output_module
// overrides for the dispatcher route table. Disabled entries are inert and not
// forwarded (config.Validate still checks their values).
func engineOutputOverrides(root config.Root) map[string]string {
	var out map[string]string
	for _, e := range root.Engines.Engine {
		if !e.Enabled || e.OutputModule == "" {
			continue
		}
		if out == nil {
			out = make(map[string]string)
		}
		out[e.Name] = e.OutputModule
	}
	return out
}

// prewarmEngineFormat is what voicegod knows about the default engine's
// output PCM format when deciding whether startup prewarm is safe. Both sinks
// accept mono S16LE and mono F32LE (ADR-0007 §2.5), so the prewarmed device
// handle is opened at the engine's advertised DefaultFormat when it is a
// known format and mono; formatCompatible pins channel count and sample
// encoding, and the arbiter's discard-and-reopen defense still covers an
// actual chunk mismatch. A lazy engine that has never spawned has no handshake
// catalog yet; it is prewarmed at the static mono S16LE format shared by every
// in-tree engine (and stream-configurable sinks retune input rates), so a
// lazy default engine no longer skips startup prewarm. Known=false means the
// engine is excluded/unknown or advertises an unknown format, so prewarm is
// skipped.
type prewarmEngineFormat struct {
	Name         string
	Known        bool
	Channels     int
	SampleFormat apitypes.SampleFormat
}

// engineInfoPrewarmFormat derives the prewarm format gate from an engine's
// handshake EngineInfo. EngineInfo advertises the default sample encoding
// (DefaultFormat: S16LE/F32LE) but no channel count; the v2 engine contract
// fixes current engine output at mono (AudioChunk.channels = 1), and the
// output arbiter additionally falls back to a lazy open if an engine's first
// chunk actually carries a different channel count or encoding.
func engineInfoPrewarmFormat(name string, info *enginev1.EngineInfo) prewarmEngineFormat {
	f := prewarmEngineFormat{Name: name}
	if info == nil {
		return f
	}
	f.Channels = 1
	sf, ok := apitypes.SampleFormatFromProto(info.GetDefaultFormat())
	if !ok {
		// Unknown wire enum: treat the format as unknown and skip prewarm.
		return f
	}
	f.Known = true
	f.SampleFormat = sf
	return f
}

// lazyPrewarmEngineFormat is the static device-open format assumed for a lazy
// engine that has not spawned yet. Every in-tree engine advertises mono S16LE;
// prewarmable sinks are stream-configurable so they retune input rates, and
// the arbiter's discard-and-reopen defense covers an actual encoding mismatch
// on the engine's first chunk. Prewarming the sink never spawns the engine, so
// lazy spawn semantics are preserved.
func lazyPrewarmEngineFormat(name string) prewarmEngineFormat {
	return prewarmEngineFormat{
		Name:         name,
		Known:        true,
		Channels:     1,
		SampleFormat: apitypes.FormatS16LE,
	}
}

// prewarmEngineFormatFor derives the default engine's prewarm format from its
// cached catalog when it has spawned. A lazy engine that is still REGISTERED
// has no catalog yet and uses the static mono S16LE format; an excluded or
// unknown engine stays Known=false so prewarm is skipped.
func prewarmEngineFormatFor(sup *enginehost.Supervisor, engine string) prewarmEngineFormat {
	f := prewarmEngineFormat{Name: engine}
	if sup == nil || engine == "" {
		return f
	}
	if cat, ok := sup.Catalog(engine); ok && cat != nil && cat.Info != nil {
		return engineInfoPrewarmFormat(engine, cat.Info)
	}
	if st, ok := sup.State(engine); ok && st == enginehost.StateRegistered {
		return lazyPrewarmEngineFormat(engine)
	}
	return f
}

// sinkPrewarmPlan decides whether the default output module should be
// prewarmed at startup and at which device-open PCM format (mono S16LE or
// mono F32LE, matching the default engine's DefaultFormat). It is a pure
// decision helper so the wiring policy is unit-testable without a daemon or
// audio device. Only an unknown engine format or a non-mono engine skips
// prewarm.
func sinkPrewarmPlan(root config.Root, sinks map[string]apisink.Plugin, engine prewarmEngineFormat) (module string, pcm apitypes.PCMFormat, ok bool, reason string) {
	if !root.Server.SinkPrewarm {
		return "", apitypes.PCMFormat{}, false, prewarmSkipDisabled
	}
	module = root.Defaults.OutputModule
	if module == "" {
		return "", apitypes.PCMFormat{}, false, prewarmSkipNoModule
	}
	// "auto" resolves through the dispatcher route (maybeStartSinkPrewarm with
	// a live dispatcher); the standalone helper has no candidate list.
	if module == config.OutputModuleAuto {
		return module, apitypes.PCMFormat{}, false, prewarmSkipUnknownModule
	}
	return sinkPrewarmPlanModule(root, sinks, engine, module)
}

// sinkPrewarmPlanModule applies the format/stream-configurable checks for one
// concrete module name (shared by the explicit and route-aware planners).
func sinkPrewarmPlanModule(root config.Root, sinks map[string]apisink.Plugin, engine prewarmEngineFormat, module string) (string, apitypes.PCMFormat, bool, string) {
	plugin, exists := sinks[module]
	if !exists || plugin == nil {
		return module, apitypes.PCMFormat{}, false, prewarmSkipUnknownModule
	}
	rate := root.Server.SinkPrewarmRateHz
	if rate == 0 {
		rate = config.DefaultSinkPrewarmRateHz
	}
	pcm := apitypes.PCMFormat{
		SampleRate:   rate,
		Channels:     1,
		SampleFormat: apitypes.FormatS16LE,
	}
	// The plugin method is authoritative (the arbiter records it at open as
	// the handle's stream_configurable flag); Info().Caps is static metadata
	// and must not override it.
	if !plugin.SupportsStreamConfigurable() {
		return module, pcm, false, prewarmSkipNotStreamConfigurable
	}
	if !engine.Known || !engine.SampleFormat.Valid() {
		return module, pcm, false, prewarmSkipUnknownEngineFormat
	}
	if engine.Channels != 1 {
		return module, pcm, false, prewarmSkipEngineFormat
	}
	pcm.SampleFormat = engine.SampleFormat
	return module, pcm, true, ""
}

// sinkPrewarmPlanForCandidates picks the first candidate of the route chain
// (sticky/auto or the engine override/default) and applies the same prewarm
// format checks as sinkPrewarmPlan.
func sinkPrewarmPlanForCandidates(root config.Root, sinks map[string]apisink.Plugin, engine prewarmEngineFormat, candidates []string) (module string, pcm apitypes.PCMFormat, ok bool, reason string) {
	if !root.Server.SinkPrewarm {
		return "", apitypes.PCMFormat{}, false, prewarmSkipDisabled
	}
	if len(candidates) == 0 {
		return "", apitypes.PCMFormat{}, false, prewarmSkipNoModule
	}
	return sinkPrewarmPlanModule(root, sinks, engine, candidates[0])
}

// maybeStartSinkPrewarm applies sinkPrewarmPlan and, when allowed, starts one
// panic-recovered prewarm goroutine owned by ctx. It never blocks and reports
// whether a goroutine was started.
func maybeStartSinkPrewarm(ctx context.Context, d *dispatch.Dispatcher, logger *slog.Logger, root config.Root, sinks map[string]apisink.Plugin, engine prewarmEngineFormat) bool {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	var module string
	var pcm apitypes.PCMFormat
	var ok bool
	var reason string
	if d == nil {
		module, pcm, ok, reason = sinkPrewarmPlan(root, sinks, engine)
	} else if !root.Server.SinkPrewarm {
		reason = prewarmSkipDisabled
	} else if candidates, err := d.OutputCandidates(engine.Name, ""); err != nil {
		module = root.Defaults.OutputModule
		if module == "" {
			reason = prewarmSkipNoModule
		} else {
			reason = prewarmSkipUnknownModule
		}
	} else {
		module, pcm, ok, reason = sinkPrewarmPlanForCandidates(root, sinks, engine, candidates)
	}
	if !ok {
		switch reason {
		case prewarmSkipNotStreamConfigurable:
			logger.Info("voicegod: sink prewarm skipped: module not stream-configurable",
				slog.String("module", module))
		case prewarmSkipUnknownModule:
			logger.Warn("voicegod: sink prewarm skipped: unknown output module",
				slog.String("module", module))
		case prewarmSkipUnknownEngineFormat:
			logger.Info("voicegod: sink prewarm skipped: default engine format unknown",
				slog.String("module", module),
				slog.String("engine", engine.Name))
		case prewarmSkipEngineFormat:
			logger.Info("voicegod: sink prewarm skipped: default engine is not mono",
				slog.String("module", module),
				slog.String("engine", engine.Name),
				slog.String("sample_format", engine.SampleFormat.String()),
				slog.Int("channels", engine.Channels))
		case prewarmSkipNoModule:
			logger.Debug("voicegod: sink prewarm skipped: no default output module")
		}
		return false
	}
	if d == nil {
		return false
	}
	go prewarmSinkForEngine(ctx, d, logger, engine.Name, module, pcm)
	return true
}

// prewarmSinkForEngine resolves the default engine's effective sink chain
// (auto fallback / engine override / defaults) and prewarms the first sink
// that opens. Each candidate attempt records sink_open/sink_opens metrics in
// the arbiter; fallback transitions log a WARN and update sticky on success.
func prewarmSinkForEngine(ctx context.Context, d *dispatch.Dispatcher, logger *slog.Logger, engine, fallbackModule string, pcm apitypes.PCMFormat) {
	defer safego.Recover(logger, "voicegod.sink_prewarm", nil)
	start := time.Now()
	selected, err := d.PrewarmSinkForEngine(ctx, engine, "", pcm)
	dur := float64(time.Since(start)) / float64(time.Millisecond)
	module := selected
	if module == "" {
		module = fallbackModule
	}
	if err != nil {
		if errors.Is(err, dispatch.ErrShutdown) || errors.Is(err, context.Canceled) {
			logger.Info("voicegod: sink prewarm stopped",
				slog.String("module", module),
				slog.Float64("duration_ms", dur),
				slog.String("err", err.Error()))
			return
		}
		logger.Warn("voicegod: sink prewarm failed",
			slog.String("module", module),
			slog.Float64("duration_ms", dur),
			slog.String("err", err.Error()))
		return
	}
	logger.Info("voicegod: sink prewarm complete",
		slog.String("module", module),
		slog.Float64("duration_ms", dur))
}

// prewarmSink opens and warms the configured default output module. Metrics
// are recorded inside the output arbiter (sink_open duration,
// sink_prewarm_total, sink_opens_total), so this goroutine only logs.
func prewarmSink(ctx context.Context, d *dispatch.Dispatcher, logger *slog.Logger, module string, pcm apitypes.PCMFormat) {
	defer safego.Recover(logger, "voicegod.sink_prewarm", nil)
	start := time.Now()
	err := d.PrewarmSink(ctx, module, pcm)
	dur := float64(time.Since(start)) / float64(time.Millisecond)
	if err != nil {
		if errors.Is(err, dispatch.ErrShutdown) || errors.Is(err, context.Canceled) {
			logger.Info("voicegod: sink prewarm stopped",
				slog.String("module", module),
				slog.Float64("duration_ms", dur),
				slog.String("err", err.Error()))
			return
		}
		logger.Warn("voicegod: sink prewarm failed",
			slog.String("module", module),
			slog.Float64("duration_ms", dur),
			slog.String("err", err.Error()))
		return
	}
	logger.Info("voicegod: sink prewarm complete",
		slog.String("module", module),
		slog.Float64("duration_ms", dur))
}

// CLI observability overrides populated from flags in main and applied inside
// run (non-empty overrides the corresponding [server] config key; "" keeps the
// config value). Package variables keep run's test-called signature stable.
var (
	cliMetricsAddr string
	cliPprofAddr   string
)

func main() {
	cfgPath := flag.String("config", defaultConfigPath(), "path to root TOML config file")
	graceFlag := flag.Duration("shutdown-grace", shutdownGrace, "maximum time for graceful shutdown before forcing exit")
	lintMode := flag.Bool("lint", false, "validate config + plugin catalogs and exit (0=valid, 1=errors). Boots the same supervisor as a normal start but does not bind any transport.")
	versionMode := flag.Bool("version", false, "print version and build information and exit")
	metricsAddrFlag := flag.String("metrics-addr", "", "override [server].metrics_addr (non-empty enables the dedicated /metrics listener)")
	pprofAddrFlag := flag.String("pprof-addr", "", "override [server].pprof_addr (non-empty enables the pprof listener)")
	flag.Parse()
	cliMetricsAddr = *metricsAddrFlag
	cliPprofAddr = *pprofAddrFlag

	if *versionMode {
		if err := printVersion(os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	if *lintMode {
		if err := lintConfig(*cfgPath); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("voicegod: config and plugin catalogs valid")
		return
	}

	if err := run(context.Background(), *cfgPath, *graceFlag); err != nil {
		// run logs errors through the configured slog logger once it exists
		// and wraps them in loggedError; raw stderr output is only the
		// pre-config/pre-logger failure window.
		var le *loggedError
		if !errors.As(err, &le) {
			fmt.Fprintln(os.Stderr, err)
		}
		os.Exit(1)
	}
}

// loggedError marks an error that run already emitted through the configured
// logger, so main must not print it to stderr a second time. Error/Unwrap keep
// the original text and errors.Is/As behavior for callers and tests.
type loggedError struct{ err error }

func (e *loggedError) Error() string { return e.err.Error() }
func (e *loggedError) Unwrap() error { return e.err }

// runSignalContext is the SIGINT/SIGTERM root-context factory. Overridden in
// tests so run's real startup/shutdown wiring can be exercised without sending
// process signals to the test binary itself.
var runSignalContext = func(ctx context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
}

// newSinkPlugin constructs an output sink plugin by module name. Overridden
// in tests to inject sink teardown failures through the real run() path.
var newSinkPlugin = sinkfactory.New

// startupBeforeReadyHook is a test seam invoked after the reload worker and
// accept loops are running, just before runtime.json is published and
// READY=1 is sent. It lets tests prove identity stays unpublished until the
// daemon can serve SIGHUP reloads.
var startupBeforeReadyHook = func() {}

// startSIGHUPHandler installs the SIGHUP handler for the daemon lifetime.
// SIGHUP is always caught: with reload non-nil (mTLS enabled) it triggers
// reload (cert + revoked set); with reload nil (mTLS disabled) it logs and
// ignores the signal instead of falling through to Go's default disposition,
// which terminates the process. Owner: started goroutine. Stop: the returned
// func cancels the goroutine's context and synchronously unregisters SIGHUP
// (signal.Stop); it does not block on an in-flight reload, so a stuck reload
// can never stretch shutdown past its grace.
func startSIGHUPHandler(ctx context.Context, logger *slog.Logger, reload func()) func() {
	if ctx == nil {
		ctx = context.Background()
	}
	hupCtx, cancel := context.WithCancel(ctx)
	hupCh := make(chan os.Signal, 1)
	signal.Notify(hupCh, syscall.SIGHUP)
	go func() {
		defer signal.Stop(hupCh)
		for {
			select {
			case <-hupCtx.Done():
				return
			case <-hupCh:
				if reload == nil {
					logger.Info("voicegod: SIGHUP ignored (mTLS disabled)")
					continue
				}
				logger.Info("voicegod: SIGHUP, reloading mTLS cert + revoked set")
				func() {
					defer safego.Recover(logger, "voicegod.sighup_reload", nil)
					reload()
				}()
			}
		}
	}()
	return func() {
		cancel()
		signal.Stop(hupCh)
	}
}

// run is the actual main body. Split out so we can return errors instead of
// calling os.Exit and lose the deferred cleanup chain. ctx is the caller's
// hard upper bound for shutdown (tests pass a short/deadline context); the
// signal-wired rootCtx cancels on SIGINT/SIGTERM.
func run(ctx context.Context, cfgPath string, grace time.Duration) (retErr error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// Root ctx wired to SIGINT/SIGTERM. signal.NotifyContext returns a
	// stop func that uninstalls the signal handlers; we call it from a
	// defer so signal delivery is restored if run returns early.
	rootCtx, stopSignals := runSignalContext(ctx)
	defer stopSignals()

	// Provisional pre-config logger: text handler at info. Replaced
	// immediately after config parses so the operator's configured level
	// takes effect.
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	loaded, err := config.Load(rootCtx, cfgPath)
	if err != nil {
		// v2.0.2 BREAKING: legacy "espeakng" engine identifier triggers a
		// FATAL with a copy-pasteable migration message. The block is
		// FROZEN-format (CHANGELOG.md v2.0.2): a blind owner reading this
		// through journald needs the lines to be predictable. Print the
		// migration hint verbatim — WITHOUT the "voicegod: load config <path>:"
		// wrapper that would push the "FATAL:" off the first line and break
		// the copy-paste discipline.
		if errors.Is(err, config.ErrLegacyEspeakngName) {
			return err
		}
		return fmt.Errorf("voicegod: load config %s: %w", cfgPath, err)
	}

	// CLI overrides for the optional observability endpoints ([server].
	// pprof_addr / metrics_addr); empty flag keeps the config value. Applied
	// before Validate so the effective addresses are validated with the rest of
	// the config.
	if cliPprofAddr != "" {
		loaded.Root.Server.PprofAddr = cliPprofAddr
	}
	if cliMetricsAddr != "" {
		loaded.Root.Server.MetricsAddr = cliMetricsAddr
	}

	// Replace the provisional logger with one keyed to the operator's chosen
	// level and format ([server].log_format = "text"|"json") and destination
	// ([server].log_file, rotated by size; empty => stderr/journald). Opening
	// the log file is a boot-side effect, so a failure is fatal and clear.
	logger, logCloser, err := newConfiguredLogger(os.Stderr, loaded.Root.Server)
	if err != nil {
		return fmt.Errorf("voicegod: open log file %q: %w", loaded.Root.Server.LogFile, err)
	}
	if logCloser != nil {
		defer func() {
			if cerr := logCloser.Close(); cerr != nil {
				fmt.Fprintf(os.Stderr, "voicegod: close log file: %v\n", cerr)
			}
		}()
	}
	// From here on the configured logger exists: emit every fatal startup or
	// runtime error through it (honouring level, format, log_file and
	// rotation) before returning it. Deferred after the closer so the fatal
	// line is written while the log file is still open.
	defer func() {
		if retErr == nil {
			return
		}
		logger.Error("voicegod: fatal error", slog.String("err", retErr.Error()))
		retErr = &loggedError{err: retErr}
	}()

	// Validate the loaded configuration before any further side effect
	// (spawning a plugin, binding a socket, opening a device); the log file
	// above is the only boot-time side effect allowed ahead of validation.
	// Load rejects unknown root keys; Validate aggregates the schema/semantic
	// failures (transports, limits, mTLS, [engines], defaults) into one
	// ConfigError. v2 configs resolve defaults against the loaded
	// [[include.output]] names and the enabled [[engines.engine]] entries (nil
	// legacy registries).
	if err := config.Validate(rootCtx, loaded, nil, nil, logger); err != nil {
		return fmt.Errorf("voicegod: validate config %s: %w", cfgPath, err)
	}

	// Socket activation MUST be parsed and claimed before any eager engine is
	// spawned (I-P4): claiming closes unselected inherited descriptors and
	// replaces the selected listener with a CLOEXEC duplicate, so engine
	// children never inherit the daemon's listening socket. Any early return
	// before server.New closes the claimed listener.
	activation, err := prepareSocketActivation(loaded.Root, logger)
	if err != nil {
		return fmt.Errorf("voicegod: socket activation: %w", err)
	}
	activationOwned := activation != nil
	defer func() {
		if activationOwned {
			closeActivationFDs(activation, logger)
		}
	}()

	// Process-local metrics registry (SPEC §10 / observability foundation).
	// Constructed here and injected into the router adapter, dispatcher, server
	// and /metrics endpoint; nil-safe everywhere so tests can omit it.
	metricsReg := metrics.New()
	metricsReg.SetBuildInfo(server.Version)

	// Observability HTTP endpoints (optional, disabled by default). Bind them
	// NOW, synchronously, before supervisor.New/Boot can spend seconds spawning
	// engines: a bind failure is fatal to startup (an explicitly enabled
	// endpoint is either listening or the daemon exits loudly), the actual
	// bound address is logged before engine boot, and pprof/metrics probes work
	// during a slow boot. The /debug/wedge handler stays 503 not ready until
	// the dispatcher is published below.
	metricsCache := metrics.NewExpositionCache(metricsReg, time.Duration(loaded.Root.Server.MetricsCacheMS)*time.Millisecond)
	metricsHandler := metrics.NewMetricsHandler(metricsCache)
	var wedgeCell atomic.Pointer[wedgeProvider]
	obs, err := startObservabilityEndpoints(rootCtx, loaded.Root.Server, logger, metricsHandler, wedgeHandler(&wedgeCell))
	if err != nil {
		return fmt.Errorf("voicegod: %w", err)
	}
	defer func() {
		// Early-exit safety net (also idempotent after the normal shutdown path
		// stops the endpoints in stopAux): release the listeners/log goroutines.
		sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = obs.Shutdown(sctx)
	}()

	// v2 (Phase 4.4): construct the engine-plugin supervisor from [engines] and
	// route SPEAK to gRPC engine plugins. The in-process engine.Engine path
	// (internal/engine, plugins/speech/*) is SUPERSEDED — main no longer builds
	// in-process engines or wires them into the dispatcher. The supervisor owns
	// discovery, the per-plugin lifecycle, crash/restart, and the cascade
	// validation at boot (D-V2-3). main requires [engines] to be configured.
	// Disabled entries are inert and never forwarded (Phase 4.11); enabled
	// entries whose plugin binary is missing are warn-excluded by
	// buildSupervisorSpecs provided at least one engine binary is installed
	// (portable all-engines-enabled configs). config.Validate already enforces
	// name uniqueness, the load/validate enum tokens, and the config-file
	// existence for enabled entries.
	specs, err := buildSupervisorSpecs(loaded, logger)
	if err != nil {
		return err
	}
	baseEngineConfig := enginehost.Config{
		Logger:          logger,
		Metrics:         metricsReg,
		PluginLogLevel:  loaded.Root.Server.LogLevel,
		PluginLogFormat: loaded.Root.Server.LogFormat,
	}
	supervisor, err := enginehost.New(applyEngineRecoveryConfig(baseEngineConfig, loaded.Root.Engines), loaded.Root.Engines.PluginDir, specs)
	if err != nil {
		return fmt.Errorf("voicegod: build engine supervisor: %w", err)
	}
	// Boot runs the cascade validation (handshake + GetInfo/ListVoices/Validate)
	// for each EAGER engine in parallel; a failing engine is warn-and-excluded
	// (D-V2-3) and Boot is FATAL only if ZERO engines end up available. Lazy
	// engines validate at first spawn (§7.7).
	if err := supervisor.Boot(rootCtx); err != nil {
		return fmt.Errorf("voicegod: boot engine supervisor: %w", err)
	}
	// SPEC_V2 §7.4: the effective [defaults].engine is resolved dynamically
	// from live engine state (see enginedefault.go). A configured engine in a
	// transient boot state (DISCOVERED/HANDSHAKING/RESTARTING/CRASHED) or lazy
	// REGISTERED keeps its role; only a terminal-unavailable configured engine
	// temporarily falls back, and the fallback reverts automatically once the
	// configured engine becomes usable again. loaded.Root.Defaults.Engine is
	// never overwritten with a fallback. The resolver is wired into the server
	// snapshot so X-ENGINES' default marker, GET OUTPUT_MODULE, SPEAK/voice
	// resolution and reload all use the same live effective default.
	configuredDefaultEngine := loaded.Root.Defaults.Engine
	defaultResolver := newEffectiveDefaultResolver(configuredDefaultEngine, supervisor, logger)
	_ = defaultResolver.Effective() // log the boot-time decision (if any)
	// Supervisor shutdown is sequenced in the drain phase below (after the
	// server stops accepting + the dispatcher drains in-flight SPEAK).
	excl := newExclusionTracker()
	for _, name := range supervisor.Engines() {
		if st, ok := supervisor.State(name); ok && st == enginehost.StateExcluded {
			if excl.note(name) {
				metricsReg.EngineExclusion()
			}
		}
	}
	router := routerAdapter{sup: supervisor, metrics: metricsReg, excl: excl, log: logger}

	// Build the sinks map. v2 (Phase 4.5): sinks stay IN-PROCESS (RT timing;
	// no subprocess jitter) but now sit behind pkg/api/sink.Plugin, obtained
	// from the in-process sink factory by name. Build-tag gating (alsa_real /
	// jack_real → real CGO backend vs pure-Go stub) is preserved INSIDE each
	// plugin package; the factory is tag-agnostic. Outputs hold the per-module
	// sink.Config the dispatcher's cache passes into Plugin.Open on first use.
	sinks := make(map[string]apisink.Plugin, len(loaded.Outputs))
	outputs := make(map[string]apisink.Config, len(loaded.Outputs))
	endpointKinds := make(map[string]string, len(loaded.Outputs))
	endpointOrder := make([]string, 0, len(loaded.Outputs))
	for _, oc := range loaded.Outputs {
		endpointID := oc.EndpointID()
		plugin, err := newSinkPlugin(oc.Name, logger)
		if err != nil {
			cleanupSupervisorBounded(grace, supervisor, logger)
			return fmt.Errorf("voicegod: build sink %q: %w (available: %v)",
				oc.Name, err, sinkfactory.Names())
		}
		sinks[endpointID] = plugin
		// Config.Name is the backend kind; Config.EndpointID is host metadata
		// naming this configured destination (ADR-0016). Extra carries the
		// operator's per-endpoint device settings (ALSA device string, JACK
		// client name, …). The open FORMAT is left zero here: the dispatcher
		// opens at the first stream's rate and StreamConfigurable endpoints
		// resample later streams.
		outputs[endpointID] = apisink.Config{Name: oc.Name, EndpointID: endpointID, Extra: oc.Extra}
		endpointKinds[endpointID] = oc.Name
		endpointOrder = append(endpointOrder, endpointID)
		logger.Debug("voicegod: configured output endpoint",
			slog.String("endpoint", endpointID), slog.String("backend", oc.Name))
	}

	// Defaults from the root config feed both the dispatcher (for engine/output
	// fallback) and the server (for fresh session seeds). v2: the dispatcher
	// forwards the SSIP wire params verbatim to the plugin, so Defaults carries
	// no Params.
	dispatchDefaults := dispatch.Defaults{
		Engine:              configuredDefaultEngine,
		Language:            loaded.Root.Defaults.Language,
		Voice:               loaded.Root.Defaults.Voice,
		OutputModule:        loaded.Root.Defaults.OutputModule,
		EngineOutputModules: engineOutputOverrides(loaded.Root),
	}

	disp, err := dispatch.New(router, sinks, outputs, dispatchDefaults, dispatch.Config{
		QueueSize:       loaded.Root.Server.QueueSize, // 0 → dispatch picks 64
		SinkOpenTimeout: time.Duration(loaded.Root.Server.SinkOpenTimeoutMS) * time.Millisecond,
		// An endpoint instance is single-use; reopening after a device loss
		// asks the factory for a fresh plugin of the endpoint's backend kind.
		SinkFactory: func(module string) (apisink.Plugin, error) {
			backend := endpointKinds[module]
			if backend == "" {
				backend = module
			}
			return newSinkPlugin(backend, logger)
		},
		EndpointKinds: endpointKinds,
		EndpointOrder: endpointOrder,
		Metrics:       metricsReg,
	}, logger)
	if err != nil {
		cleanupSupervisorBounded(grace, supervisor, logger)
		return fmt.Errorf("voicegod: build dispatcher: %w", err)
	}
	// Boot-probe every auto-configured sink source (defaults and enabled engine
	// overrides) once, side-effect-free, choosing each source's initial sticky
	// candidate without failing boot on a transient outage. Must run before
	// startup sink prewarm so prewarm starts at the selected sink.
	disp.ProbeAutoSinks(rootCtx)
	// Publish the dispatcher to /debug/wedge now that it exists; the endpoint
	// has been serving (503 not ready) since before engine boot.
	wedgeCell.Store(newWedgeProvider(disp))

	// Build the transports from config. The UNIX transport owns its own
	// socket-file housekeeping (mkdir / stale-socket removal / chmod /
	// unlink-on-close) inside internal/transport; server.New binds them.
	if loaded.ServerSocketIgnored {
		logger.Warn("voicegod: [server].socket ignored because [transports.*] is configured",
			slog.String("socket", loaded.Root.Server.Socket))
	}

	// mTLS: when any transport opts in, construct the process-wide TLSManager.
	// NewTLSManager loads + validates the cert/key/CA at startup (fatal on
	// failure, owner point 5); a missing/unreadable revoked file is a WARN. We
	// build it BEFORE the listeners so buildListeners can wrap the opted-in
	// transports, then Start the watchers AFTER the server binds.
	var tlsMgr *transport.TLSManager
	if mtlsAnyEnabled(loaded.Root) {
		tlsMgr, err = transport.NewTLSManager(transport.TLSManagerConfig{
			CertPath:      loaded.Root.MTLS.ServerCert,
			KeyPath:       loaded.Root.MTLS.ServerKey,
			CAPath:        loaded.Root.MTLS.CAPath,
			RevokedPath:   loaded.Root.MTLS.RevokedSerialsPath,
			AutoReload:    loaded.Root.MTLS.AutoReloadOnChange,
			CheckInterval: loaded.Root.MTLS.RevokedCheckIntervalDur,
			// MEDIUM-1: plumb the validated min_tls_version into the manager so
			// the knob is no longer cosmetic. Validation pins it to "1.3".
			MinVersion: tlsVersionFromConfig(loaded.Root.MTLS.MinTLSVersion),
		}, logger)
		if err != nil {
			cleanupSupervisorBounded(grace, supervisor, logger)
			return fmt.Errorf("voicegod: build TLS manager: %w", err)
		}
	}

	listeners, err := buildListenersWithActivation(loaded.Root, tlsMgr, activation, logger)
	if err != nil {
		closeActivationFDs(activation, logger)
		cleanupSupervisorBounded(grace, supervisor, logger)
		return fmt.Errorf("voicegod: build transports: %w", err)
	}

	ids := types.NewAtomicIDSource()
	srv, err := server.New(rootCtx, listeners, disp, ids, logger, loaded.Root.Defaults, loaded.Root.SSIP.Limits.MaxFrameSize)
	if err != nil {
		closeActivationFDs(activation, logger)
		cleanupSupervisorBounded(grace, supervisor, logger)
		return fmt.Errorf("voicegod: build server: %w", err)
	}
	// The transports now own any activated listener; do not close it from the
	// early-startup defer.
	activationOwned = false
	// Reap stale plugin-dir* left by a previous crashed/SIGKILLed process. This
	// only runs while this supervisor holds the runtime-dir ownership lock.
	supervisor.ReapStaleRuntimeDirs()
	// Wire the engine directory so the SSIP catalog verbs (X-/LIST) and SET
	// OUTPUT_MODULE read the supervisor's cached snapshots (§7.6). Set BEFORE
	// Serve so every session goroutine observes it (happens-before edge).
	srv.SetEngineDirectory(engineDirAdapter{sup: supervisor})
	srv.SetEffectiveDefaultEngine(defaultResolver.Effective)
	srv.SetMetrics(metricsReg)
	srv.SetReplyCodeProfile(loaded.Root.SSIP.ReplyCodeProfile)

	// Publish runtime.json (schema 1) for voicego-ctl and other operators,
	// including the bound UNIX socket path when the daemon listens on one.
	runtimeConfigPath := loaded.RootPath
	if runtimeConfigPath == "" {
		runtimeConfigPath = cfgPath
	}
	runtimeTransport := goruntime.Transport{UnixSocket: runtimeUnixSocket(srv.Transports())}
	status := newRuntimeStatus(logger, runtimeConfigPath, loaded, supervisor.EngineStatuses)
	if status != nil {
		// Hold runtime.json writes until SIGHUP handling is installed and the
		// daemon is actually ready to serve reloads (listeners/READY path).
		status.Hold()
		status.SetTransport(runtimeTransport)
		status.SetActive(runtimeStateForLoaded(loaded, 0, runtimeTransport, nil))
		defer status.Close()
	}

	// mTLS watchers + SIGHUP reconcile. Start the cert/revoked watchers now
	// that the server is bound. SIGHUP drives the serialized reload worker
	// (ADR-0017 §2.6/§7.7): mTLS cert/revoked reload first, then candidate
	// config validation and engine reconciliation. SIGHUP is installed
	// unconditionally, even when mTLS is disabled.
	if tlsMgr != nil {
		if err := tlsMgr.Start(rootCtx); err != nil {
			errCtx, errCancel := startupShutdownContext(grace)
			_ = srv.Shutdown(errCtx)
			_ = disp.Shutdown(errCtx)
			_ = disp.CloseSinks(errCtx)
			errCancel()
			cleanupSupervisorBounded(grace, supervisor, logger)
			return fmt.Errorf("voicegod: start TLS watchers: %w", err)
		}
		defer tlsMgr.Stop()
	}
	reload := newReloadWorker(reloadWorkerConfig{
		Logger:                  logger,
		ConfigPath:              runtimeConfigPath,
		Supervisor:              supervisor,
		Server:                  srv,
		Dispatcher:              disp,
		TLSManager:              tlsMgr,
		Status:                  status,
		BaseEngineConfig:        baseEngineConfig,
		Transport:               runtimeTransport,
		ActiveConfig:            loaded,
		ActiveConfiguredDefault: configuredDefaultEngine,
	})
	_ = reload.Start(rootCtx)
	// Do not leave an unbounded join in the deferred cleanup path: a worker
	// stuck in an uncancellable step must not hang process exit even after the
	// bounded shutdown phases. On the normal path StopWorkerContext has
	// already completed in phase 0; this is the early-exit cleanup.
	defer func() {
		sctx, cancel := context.WithTimeout(context.Background(), reloadStopTimeout)
		defer cancel()
		if err := reload.StopContext(sctx); err != nil {
			logger.Warn("voicegod: reload worker did not stop", "err", err)
		}
	}()

	// SIGUSR2 → on-disk pprof bundle. Owner-instructed file-based pprof for
	// the production daemon, where the HTTP pprof endpoint may be off or
	// unreachable. Each SIGUSR2 captures cpu+heap+mutex+block profiles plus a
	// metrics snapshot to $XDG_STATE_HOME/voicego/profiles (default
	// ~/.local/state/voicego/profiles; os.TempDir() only when unavailable) as
	// voicegod-<pid>-<ts>-*.{pprof,txt}. The CPU profile duration defaults to
	// 30s; VOICEGO_PPROF_SECONDS overrides it.
	// Owner: main. Stop: usr2Stop cancels the relay context (deferred) so the
	// goroutine returns. Observation point: the select over the signal channel.
	usr2Ctx, usr2Stop := context.WithCancel(context.Background())
	defer usr2Stop()
	installPprofOnSIGUSR2(usr2Ctx, logger, disp, supervisor)

	// Sink prewarm (default-on unless [server].sink_prewarm = false): open
	// and warm the configured [defaults].output_module sink asynchronously
	// before Serve, so the cold device open is not on the first SPEAK's
	// first-chunk path. Prewarm runs as one rootCtx-owned goroutine and does
	// not block readiness or Serve; failures are non-fatal and do not arm the
	// lazy-open backoff. Non-stream-configurable modules are skipped (logged)
	// and other output modules stay lazy. A SPEAK arriving during the
	// prewarm open shares that single open through the output arbiter. Prewarm
	// is skipped only when the default engine is excluded/unknown or advertises
	// an unknown/non-mono format; a known mono engine prewarms at its
	// DefaultFormat, and a lazy never-spawned default engine prewarms at the
	// static mono S16LE format without being spawned.
	engineFmt := prewarmEngineFormatFor(supervisor, defaultResolver.Effective())
	maybeStartSinkPrewarm(rootCtx, disp, logger, loaded.Root, sinks, engineFmt)

	// Periodic metrics summary reporter. Logs one INFO "metrics snapshot" line
	// per interval and a final snapshot when stopped in the drain phase.
	// Disabled when [server].metrics_interval = "0s" (zero duration).
	reporter := startMetricsReporter(metricsReg, logger, loaded.Root.Server.MetricsIntervalDur)
	defer func() {
		// Early-exit safety net; the main path below stops the reporter
		// under the shutdown grace context.
		ctx, cancel := context.WithTimeout(context.Background(), metricsReporterStopTimeout)
		defer cancel()
		reporter.stop(ctx)
	}()

	// sd_notify controller + watchdog predicate. Lint mode returns above and
	// never sends READY/STOPPING/WATCHDOG. When NOTIFY_SOCKET is unset every
	// send is a no-op (sent=false).
	wdInterval, wdEnabled := sdnotify.Watchdog()
	notify := newNotifyController(systemdNotifier{}, logger, daemonHealthy(srv, supervisor), wdInterval, wdEnabled)
	defer notify.stopWatchdog()

	// Server.Serve owns the accept loop. Owner: main. Stop:
	// StopAccepting (phase 0) closes listeners; ctx cancel also calls
	// StopAccepting from Serve's close-watcher. Observation point: serveErr.
	serveErr := startServe(logger, rootCtx, srv.Serve)

	// Wait for every accept loop to launch (READY gate) unless Serve exits
	// first (startup panic/error) or a shutdown signal arrives. Selecting on
	// serveErr prevents a pre-start panic from blocking main on Started().
	var serveFailure error
	serveReturned := false
	recordServeExit := func(err error, beforeShutdown bool) {
		serveReturned = true
		if err != nil {
			serveFailure = err
			logger.Warn("voicegod: serve exited with error", "err", err)
			return
		}
		if beforeShutdown && rootCtx.Err() == nil {
			serveFailure = errors.New("serve exited without shutdown")
			logger.Warn("voicegod: serve exited unexpectedly")
		}
	}
	started := false
	select {
	case <-srv.Started():
		started = true
	case err := <-serveErr:
		recordServeExit(err, true)
	case <-rootCtx.Done():
		logger.Info("voicegod: shutdown signal observed before server start")
	}

	if started && rootCtx.Err() == nil && !serveReturned {
		select {
		case err := <-serveErr:
			recordServeExit(err, true)
		default:
		}
	}
	if started {
		// Log every listening transport (name + bound address).
		for _, t := range srv.Transports() {
			logger.Info("voicegod: transport listening",
				slog.String("transport", t.Name),
				slog.String("addr", t.Addr))
		}
		logger.Info("voicegod: ready",
			slog.Int("pid", os.Getpid()),
			slog.String("version", server.Version),
			slog.Int("engines", len(supervisor.Engines())),
			slog.Int("sinks", len(sinks)))
		// Publish runtime.json only now, after the reload worker/SIGHUP
		// handling is installed and accept loops are running (ADR-0017).
		// READY only if shutdown was not already requested while starting.
		if rootCtx.Err() == nil && !serveReturned {
			startupBeforeReadyHook()
			status.Publish()
			notify.Ready(rootCtx)
		}
	}

	if !serveReturned {
		// Wait for either Serve to return (listener died, ctx cancelled and
		// Serve unwound) or rootCtx to cancel (SIGINT/SIGTERM observed).
		select {
		case err := <-serveErr:
			recordServeExit(err, true)
		case <-rootCtx.Done():
			logger.Info("voicegod: shutdown signal observed")
		}
	}

	// STOPPING=1 immediately on shutdown observation (before drain phases) and
	// disarm the watchdog keepalive.
	notify.Stopping()

	// Phased shutdown with per-phase budgets derived from grace; the caller's
	// ctx is a hard upper bound.
	actions := shutdownActions{
		stopAccepting: func(c context.Context) error {
			srv.StopAccepting()
			return reload.StopWorkerContext(c)
		},
		drainSessions:    srv.DrainSessions,
		shutdownSessions: srv.Shutdown,
		drainDispatcher:  disp.Drain,
		shutdownDispatcher: func(c context.Context) error {
			return disp.Shutdown(c)
		},
		shutdownEngines: func(c context.Context) error {
			supErr := supervisor.Shutdown(c)
			if supErr != nil {
				logger.Warn("voicegod: supervisor shutdown", "err", supErr)
			}
			return supErr
		},
		closeSinks: disp.CloseSinks,
		stopAux: func(c context.Context) error {
			reporter.stop(c)
			var errs []error
			if obs != nil {
				if obs.pprof != nil {
					logger.Info("voicegod: stopping pprof")
				}
				if obs.metrics != nil {
					logger.Info("voicegod: stopping metrics")
				}
				if err := obs.Shutdown(c); err != nil {
					logger.Warn("voicegod: observability shutdown", "err", err)
					errs = append(errs, err)
				}
			}
			if tlsMgr != nil {
				tlsMgr.Stop()
			}
			status.Close()
			if !serveReturned {
				select {
				case err := <-serveErr:
					recordServeExit(err, false)
				case <-c.Done():
					logger.Warn("voicegod: serve goroutine did not exit within grace")
				}
			}
			return errors.Join(errs...)
		},
	}
	ok := shutdownAll(ctx, grace, logger, actions)
	if serveFailure != nil {
		return fmt.Errorf("voicegod: server terminated unexpectedly: %w", serveFailure)
	}
	if !ok {
		return errors.New("voicegod: shutdown phases failed")
	}
	return nil
}

// startServe launches serve on a goroutine with panic containment. A Serve
// panic is converted into an error on the returned channel (so main can shut
// down and exit non-zero instead of hanging or exiting 0).
func startServe(logger *slog.Logger, ctx context.Context, serve func(context.Context) error) <-chan error {
	ch := make(chan error, 1)
	go func() {
		defer safego.Recover(logger, "voicegod.serve", func(v any) {
			ch <- fmt.Errorf("serve panic: %v", v)
		})
		ch <- serve(ctx)
	}()
	return ch
}

// reloadStopTimeout bounds the deferred final reload-worker stop (the normal
// shutdown path already stopped and joined it within phase 0).
const reloadStopTimeout = time.Second

// metricsReporterStopTimeout bounds the early-exit wait for the metrics
// reporter's final snapshot so a blocked slog writer cannot hang shutdown.
const metricsReporterStopTimeout = time.Second

// metricsReporter owns the optional periodic metrics reporter goroutine.
type metricsReporter struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// startMetricsReporter starts the periodic reporter for interval > 0 and
// returns nil when reporting is disabled.
func startMetricsReporter(reg *metrics.Registry, logger *slog.Logger, interval time.Duration) *metricsReporter {
	if interval <= 0 {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	reporter := &metrics.Reporter{Metrics: reg, Logger: logger, Interval: interval}
	go func() {
		defer close(done)
		defer safego.Recover(logger, "voicegod.metrics_reporter", nil)
		reporter.Run(ctx)
	}()
	logger.Info("voicegod: metrics reporter started", slog.Duration("interval", interval))
	return &metricsReporter{cancel: cancel, done: done}
}

// stop cancels the reporter and waits for its final snapshot to be logged,
// bounded by ctx. Safe to call on nil and more than once.
func (r *metricsReporter) stop(ctx context.Context) {
	if r == nil || r.cancel == nil {
		return
	}
	r.cancel()
	r.cancel = nil
	select {
	case <-r.done:
	case <-ctx.Done():
	}
}

// buildListeners turns the loaded config into the concrete server.Listener
// values server.New binds: a transport paired with its per-transport Policy
// (idle timeout + connection limits). Only enabled transports are
// constructed. config.Validate has already guaranteed at least one transport
// is enabled, that each enabled transport has the fields it needs, that the
// plain_allowed enum/subnets are valid, and that the limits are positive, so
// this is a straight translation plus the per-transport-type idle-default
// resolution.
//
// idle_timeout defaults (per the owner-confirmed backward-compat nuance):
//   - TCP, idle_timeout unset → 1h (DoS protection: an idle TCP connection
//     must not pin a session goroutine forever).
//   - UNIX, idle_timeout unset → infinite (preserve the long-lived idle
//     connections Orca/spd-say hold over the fs-perm-gated local socket).
//   - An explicit idle_timeout (incl. "0s" = infinite) is always honoured.
func buildListeners(root config.Root, tlsMgr *transport.TLSManager, logger *slog.Logger) ([]server.Listener, error) {
	return buildListenersWithActivation(root, tlsMgr, nil, logger)
}

// buildListenersWithActivation is buildListeners with optional systemd socket
// activation for the UNIX transport. When act is non-nil the inherited
// listener is claimed and adopted (the path is systemd-owned; it is never
// unlinked by the daemon). mTLS + activation is rejected explicitly.
func buildListenersWithActivation(root config.Root, tlsMgr *transport.TLSManager, act *socketActivation, logger *slog.Logger) ([]server.Listener, error) {
	limits := root.SSIP.Limits
	fc := transport.FactoryConfig{Logger: logger, TLSManager: tlsMgr}
	var out []server.Listener

	if root.Transports.Unix.Enabled {
		// UNIX: explicit value honoured; unset → infinite (0).
		idle := root.Transports.Unix.IdleTimeoutDur
		// Select the transport.Plugin kind: mTLS-wrapped UNIX or plain UNIX. The
		// base UNIX transport has no plaintext gate to bypass; the mTLS plugin
		// adds the cryptographic peer identity.
		var p apitransport.Plugin
		switch {
		case act != nil && root.Transports.Unix.MTLSEnabled:
			return nil, errors.New("socket activation: mTLS on an activated UNIX socket is not supported in this release")
		case act != nil:
			uln, err := act.claim(logger)
			if err != nil {
				return nil, err
			}
			p = transport.NewUnixActivatedPlugin(fc, uln)
		case root.Transports.Unix.MTLSEnabled:
			p = transport.NewUnixMTLSPlugin(fc)
		default:
			p = transport.NewUnixPlugin(fc)
		}
		policy := server.Policy{
			IdleTimeout:             idle,
			MaxConnections:          limits.MaxConnections,
			MaxConnectionsPerClient: limits.MaxConnectionsPerClient,
		}
		out = append(out, server.NewPluginListener(p, root.Transports.Unix.Path, unixOptions(root, limits), policy))
	} else if act != nil {
		return nil, errors.New("socket activation: inherited UNIX listener passed but transports.unix.enabled is false")
	}

	if root.Transports.TCP.Enabled {
		// TCP: explicit value honoured; unset → 1h default.
		idle := root.Transports.TCP.IdleTimeoutDur
		if !root.Transports.TCP.IdleTimeoutSet {
			idle = config.DefaultTCPIdleTimeout
		}

		var p apitransport.Plugin
		if root.Transports.TCP.MTLSEnabled {
			// TLS path: the mTLS plugin builds the base TCP listener WITHOUT a
			// plain-TCP gate (TLS is the authentication; the plaintext IP gate
			// must not also apply, per the 3.5 seam) and wraps it in mTLS.
			p = transport.NewTCPMTLSPlugin(fc)
		} else {
			// Plain path: the gated plain TCP plugin. config.Validate has
			// already accepted the plain_allowed enum/subnets; the plugin
			// re-parses them per-Listen from Options.
			p = transport.NewTCPPlugin(fc)
			// plain_allowed=always: a single, loud startup WARN so an operator
			// who opened the server to the world sees it once at boot.
			if root.Transports.TCP.PlainAllowed == config.PlainAllowedAlways {
				logger.Warn("tcp: plain_allowed=always — plaintext SSIP accepted from any source")
			}
		}

		policy := server.Policy{
			IdleTimeout:             idle,
			MaxConnections:          limits.MaxConnections,
			MaxConnectionsPerClient: limits.MaxConnectionsPerClient,
		}
		addr := net.JoinHostPort(root.Transports.TCP.Host, strconv.Itoa(root.Transports.TCP.Port))
		out = append(out, server.NewPluginListener(p, addr, tcpOptions(root, limits), policy))
	}

	return out, nil
}

// unixOptions builds the transport.Options for the UNIX plugin's Listen. The
// UNIX transport ignores keepalive/plain-policy; the only Options it/the mTLS
// wrapper consult are the mTLS signal (set when MTLSEnabled) and the frame cap.
func unixOptions(root config.Root, limits config.SSIPLimitsSection) apitransport.Options {
	o := apitransport.Options{MaxFrameSize: limits.MaxFrameSize}
	if root.Transports.Unix.MTLSEnabled {
		o.TLS = mtlsOptions(root)
	}
	return o
}

// tcpOptions builds the transport.Options for the TCP plugin's Listen: the
// plain-TCP admission policy + subnets (consulted only on the plain path; the
// mTLS path uses NewTCPNoPolicy and ignores them), keepalive, and the frame cap.
func tcpOptions(root config.Root, limits config.SSIPLimitsSection) apitransport.Options {
	o := apitransport.Options{
		PlainPolicy:         root.Transports.TCP.PlainAllowed,
		PlainAllowedSubnets: root.Transports.TCP.PlainAllowedSubnets,
		KeepAlive:           true,
		MaxFrameSize:        limits.MaxFrameSize,
	}
	if root.Transports.TCP.MTLSEnabled {
		o.TLS = mtlsOptions(root)
	}
	return o
}

// mtlsOptions mirrors the [mtls] config section into the transport.Options.TLS
// signal. The actual cert/key/CA/revoked material is loaded into the
// process-wide TLSManager (built in main); Options.TLS only signals "this is the
// mTLS path" and carries the paths for diagnostics/symmetry with the interface.
func mtlsOptions(root config.Root) *apitransport.TLSConfig {
	return &apitransport.TLSConfig{
		ServerCertPath:     root.MTLS.ServerCert,
		ServerKeyPath:      root.MTLS.ServerKey,
		CAPath:             root.MTLS.CAPath,
		RevokedSerialsPath: root.MTLS.RevokedSerialsPath,
	}
}

// tlsVersionFromConfig maps the [mtls].min_tls_version token to the crypto/tls
// version constant the TLSManager pins as MinVersion (MEDIUM-1). config.Validate
// already guarantees the only accepted token is "1.3"; an empty or unrecognised
// value falls back to TLS 1.3 so the floor can never regress below the owner's
// mandated minimum.
func tlsVersionFromConfig(s string) uint16 {
	switch s {
	case "1.3", "":
		return tls.VersionTLS13
	default:
		return tls.VersionTLS13
	}
}

// mtlsAnyEnabled reports whether any enabled transport opted into mTLS, so
// main knows whether to construct the process-wide TLSManager.
func mtlsAnyEnabled(root config.Root) bool {
	return (root.Transports.Unix.Enabled && root.Transports.Unix.MTLSEnabled) ||
		(root.Transports.TCP.Enabled && root.Transports.TCP.MTLSEnabled)
}

// shutdownSupervisor gracefully stops the engine-plugin supervisor (SPEC_V2 §3:
// per-plugin drain → Shutdown RPC → exit → kill), logging (not propagating)
// failures. Used on startup error paths after Boot and in the happy-path drain.
// A nil supervisor is a no-op (an error before construction).
func shutdownSupervisor(ctx context.Context, sup *enginehost.Supervisor, logger *slog.Logger) {
	if sup == nil {
		return
	}
	if err := sup.Shutdown(ctx); err != nil {
		logger.Warn("voicegod: supervisor shutdown", "err", err)
	}
}

// startupShutdownContext returns a FRESH bounded context for startup error
// cleanup. It never derives from a possibly-cancelled root ctx; grace <= 0
// falls back to the component default shutdownGrace.
func startupShutdownContext(grace time.Duration) (context.Context, context.CancelFunc) {
	if grace <= 0 {
		grace = shutdownGrace
	}
	return context.WithTimeout(context.Background(), grace)
}

// cleanupSupervisorBounded stops the supervisor on a startup error path with a
// fresh bounded context so an already-cancelled root ctx cannot let engine
// children outlive the process (contract §1.5).
func cleanupSupervisorBounded(grace time.Duration, sup *enginehost.Supervisor, logger *slog.Logger) {
	ctx, cancel := startupShutdownContext(grace)
	defer cancel()
	shutdownSupervisor(ctx, sup, logger)
}

// defaultConfigPath picks /etc/voicego/voicego.toml as the primary
// candidate. If the binary is run by a non-root user with
// XDG_CONFIG_HOME set, the secondary candidate inside the user's config
// home is also probed; the first existing file wins. With neither
// present the operator must pass -config explicitly.
func defaultConfigPath() string {
	const sysPath = "/etc/voicego/voicego.toml"
	xdg := os.Getenv("XDG_CONFIG_HOME")
	if xdg == "" {
		if home, err := os.UserHomeDir(); err == nil {
			xdg = filepath.Join(home, ".config")
		}
	}
	if xdg != "" {
		userPath := filepath.Join(xdg, "voicego", "voicego.toml")
		if _, err := os.Stat(userPath); err == nil {
			return userPath
		}
	}
	return sysPath
}

// installPprofOnSIGUSR2 wires SIGUSR2 to an on-disk pprof bundle capture.
//
// Each delivery writes five files under the durable state profile directory
// ($XDG_STATE_HOME/voicego/profiles, defaulting to
// ~/.local/state/voicego/profiles; /tmp is used only when that directory is
// unavailable):
//
//	<base>/voicegod-<pid>-<ts>-cpu.pprof
//	<base>/voicegod-<pid>-<ts>-heap.pprof
//	<base>/voicegod-<pid>-<ts>-mutex.pprof
//	<base>/voicegod-<pid>-<ts>-block.pprof
//	<base>/voicegod-<pid>-<ts>-metrics.txt
//
// where <ts> is unix epoch seconds. Multiple SIGUSR2 deliveries produce
// distinct timestamped bundles (idempotent in the sense the previous bundle
// is not overwritten). The CPU profile runs for VOICEGO_PPROF_SECONDS (default
// 30s); the other profiles are one-shot. Mutex / block profile rates are
// promoted to 1 for the capture window if they were disabled, then restored.
//
// Owner: the signal handler goroutine spawned here.
// Stop: ctx cancellation (deferred in run); signal.Stop releases the channel
// and the for-loop returns when the channel closes.
// Observation point: the select over c / ctx.Done.
//
// A single in-flight capture is enforced via inProgress: a SIGUSR2 received
// while a capture is running is logged-and-dropped (a 30s CPU profile can
// otherwise stack up if the operator spams the signal).
func installPprofOnSIGUSR2(ctx context.Context, logger *slog.Logger, disp *dispatch.Dispatcher, sup *enginehost.Supervisor) {
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGUSR2)

	// Use a 1-capacity channel as a non-blocking mutex so we can drop
	// concurrent SIGUSR2 deliveries without blocking the relay (a 30s CPU
	// profile capture must not stack up if the operator spams the signal).
	gate := make(chan struct{}, 1)

	go func() {
		defer signal.Stop(c)
		for {
			select {
			case <-ctx.Done():
				return
			case <-c:
				select {
				case gate <- struct{}{}:
				default:
					logger.Info("voicegod: SIGUSR2 received while previous capture in progress; dropping")
					continue
				}
				go func() {
					defer func() { <-gate }()
					defer safego.Recover(logger, "voicegod.pprof_bundle", nil)
					capturePprofBundle(ctx, logger, disp, sup)
				}()
			}
		}
	}()
}

// capturePprofBundle writes the five-file bundle described on
// installPprofOnSIGUSR2. Each file is opened O_EXCL+0600 inside a 0700
// owner-checked directory so a symlink planted at the predictable path cannot
// redirect the write. Errors on any single file are logged but do not abort the
// rest of the bundle.
func capturePprofBundle(ctx context.Context, logger *slog.Logger, disp *dispatch.Dispatcher, sup *enginehost.Supervisor) {
	pid := os.Getpid()
	ts := time.Now().Unix()
	prefix := filepath.Join(pprofBundleBase(logger), fmt.Sprintf("voicegod-%d-%d", pid, ts))

	cpuPath := prefix + "-cpu.pprof"
	heapPath := prefix + "-heap.pprof"
	mutexPath := prefix + "-mutex.pprof"
	blockPath := prefix + "-block.pprof"
	metricsPath := prefix + "-metrics.txt"

	secs := pprofSeconds()
	logger.Info("voicegod: SIGUSR2 pprof capture started",
		slog.Int("pid", pid),
		slog.Int64("ts", ts),
		slog.Duration("cpu_duration", secs))

	// CPU profile: must run for the configured window. We do this first so
	// the heap/mutex/block snapshots reflect roughly the same workload.
	if f, err := openPprofFile(cpuPath); err != nil {
		logger.Warn("voicegod: pprof cpu open failed", "path", cpuPath, "err", err)
	} else {
		if err := runtimepprof.StartCPUProfile(f); err != nil {
			logger.Warn("voicegod: pprof cpu start failed", "err", err)
			_ = f.Close()
			_ = os.Remove(cpuPath)
		} else {
			t := time.NewTimer(secs)
			select {
			case <-t.C:
			case <-ctx.Done():
				t.Stop()
			}
			runtimepprof.StopCPUProfile()
			_ = f.Close()
			logger.Info("voicegod: pprof snapshot written", slog.String("path", cpuPath))
		}
	}

	// Heap profile.
	if err := writeNamedProfile(heapPath, "heap"); err != nil {
		// "heap" is special: runtime/pprof.WriteHeapProfile is the canonical
		// API. Lookup("heap").WriteTo(...) works too but the dedicated API
		// flushes the mcache. Use it directly for parity with stdlib docs.
		logger.Warn("voicegod: pprof heap lookup write failed", "err", err)
	} else {
		logger.Info("voicegod: pprof snapshot written", slog.String("path", heapPath))
	}

	// Mutex profile. Enable for capture if currently disabled; restore on exit.
	prevMutex := runtime.SetMutexProfileFraction(-1) // -1 reads without changing
	if prevMutex <= 0 {
		runtime.SetMutexProfileFraction(1)
	}
	if err := writeNamedProfile(mutexPath, "mutex"); err != nil {
		logger.Warn("voicegod: pprof mutex write failed", "err", err)
	} else {
		logger.Info("voicegod: pprof snapshot written", slog.String("path", mutexPath))
	}
	if prevMutex <= 0 {
		runtime.SetMutexProfileFraction(prevMutex) // restore (0 = off)
	}

	// Block profile. SetBlockProfileRate has no read-without-change form, so
	// we can only know the prior rate is "whatever was set"; we conservatively
	// enable for the capture and restore to 0 afterwards if we changed it.
	// Risk: if the operator had block profiling already on at a different rate,
	// we clobber it back to 0. Acceptable for the diagnostic use case (the
	// operator who has block profiling enabled also has HTTP pprof up and
	// would not use SIGUSR2). Probe by reading the existing profile count:
	// if there is already data, leave alone; else enable.
	bp := runtimepprof.Lookup("block")
	prevBlockHadData := bp != nil && bp.Count() > 0
	if !prevBlockHadData {
		runtime.SetBlockProfileRate(1)
	}
	if err := writeNamedProfile(blockPath, "block"); err != nil {
		logger.Warn("voicegod: pprof block write failed", "err", err)
	} else {
		logger.Info("voicegod: pprof snapshot written", slog.String("path", blockPath))
	}
	if !prevBlockHadData {
		runtime.SetBlockProfileRate(0)
	}

	// Metrics dump (text). Owner-requested companion to the pprof bundle:
	// the minimum counters needed to correlate a profile against load.
	if f, err := openPprofFile(metricsPath); err != nil {
		logger.Warn("voicegod: pprof metrics open failed", "path", metricsPath, "err", err)
	} else {
		writeMetricsDump(f, disp, sup, pid, ts, secs)
		_ = f.Close()
		logger.Info("voicegod: pprof snapshot written", slog.String("path", metricsPath))
	}
}

// pprofSeconds returns the CPU-profile duration, honouring VOICEGO_PPROF_SECONDS
// (positive integer seconds). Defaults to 30s on unset / unparseable / non-positive.
func pprofSeconds() time.Duration {
	const def = 30 * time.Second
	raw := os.Getenv("VOICEGO_PPROF_SECONDS")
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return def
	}
	return time.Duration(n) * time.Second
}

// pprofBundleBase returns the directory for SIGUSR2 pprof bundles:
// $XDG_STATE_HOME/voicego/profiles (default ~/.local/state/voicego/profiles),
// created 0700 and verified to be owned by us, or os.TempDir() only when that
// durable state directory is unavailable (so the daemon still produces a
// diagnostic bundle).
func pprofBundleBase(logger *slog.Logger) string {
	if dir, ok := stateProfilesDir(); ok {
		return dir
	}
	if logger != nil {
		logger.Warn("voicegod: state profile dir unavailable; falling back to temp dir",
			slog.String("dir", os.TempDir()))
	}
	return os.TempDir()
}

func stateProfilesDir() (string, bool) {
	var stateHome string
	if v := os.Getenv("XDG_STATE_HOME"); v != "" {
		stateHome = v
	} else if home, err := os.UserHomeDir(); err == nil && home != "" {
		stateHome = filepath.Join(home, ".local", "state")
	} else {
		return "", false
	}
	if !filepath.IsAbs(stateHome) {
		return "", false
	}
	dir := filepath.Join(stateHome, "voicego", "profiles")
	if err := ensurePrivateDir(dir); err != nil {
		return "", false
	}
	return dir, true
}

// ensurePrivateDir creates dir (0700), rejecting symlinks/non-directories and
// directories owned by another uid, and tightening an existing owned
// directory to 0700.
func ensurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("%s: not a real directory", dir)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return fmt.Errorf("%s: owned by uid %d, want %d", dir, st.Uid, os.Getuid())
	}
	if fi.Mode().Perm() != 0o700 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return err
		}
	}
	return nil
}

// openPprofFile creates the target file with O_EXCL+0600 so a symlink planted
// at the predictable /tmp path cannot redirect the write. The path includes a
// unix-epoch-second timestamp, so collisions inside one second are rejected
// here (caller may retry with a fresh timestamp; the SIGUSR2 gate prevents
// concurrent captures within the same second anyway).
func openPprofFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
}

// writeNamedProfile looks up a runtime/pprof named profile and writes it to
// path. Debug=0 → binary pprof format (what `go tool pprof` expects). For the
// "heap" profile we use WriteHeapProfile so the mcache is flushed first.
func writeNamedProfile(path, name string) error {
	f, err := openPprofFile(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if name == "heap" {
		return runtimepprof.WriteHeapProfile(f)
	}
	p := runtimepprof.Lookup(name)
	if p == nil {
		return fmt.Errorf("pprof: profile %q not registered", name)
	}
	return p.WriteTo(f, 0)
}

// writeMetricsDump emits a tiny Prometheus-text-style snapshot of the
// dispatcher counters + the per-engine state cached by the supervisor.
// Best-effort: nil dispatcher or supervisor degrade to "<unknown>" so this
// stays useful in degraded boot paths.
func writeMetricsDump(w io.Writer, disp *dispatch.Dispatcher, sup *enginehost.Supervisor, pid int, ts int64, secs time.Duration) {
	fmt.Fprintf(w, "# voicegod metrics snapshot pid=%d ts=%d cpu_profile_seconds=%d\n", pid, ts, int(secs/time.Second))
	if disp != nil {
		fmt.Fprintf(w, "voicegod_streams_in_flight %d\n", disp.StreamsInFlight())
		fmt.Fprintf(w, "voicegod_active_triples %d\n", disp.ActiveTriplesPublic())
	} else {
		fmt.Fprintln(w, "voicegod_streams_in_flight <unknown>")
		fmt.Fprintln(w, "voicegod_active_triples <unknown>")
	}
	if sup != nil {
		names := sup.Engines()
		fmt.Fprintf(w, "voicegod_engines_count %d\n", len(names))
		for _, name := range names {
			st, ok := sup.State(name)
			if !ok {
				fmt.Fprintf(w, "voicegod_engine_state{name=%q} <unknown>\n", name)
				continue
			}
			fmt.Fprintf(w, "voicegod_engine_state{name=%q} %q\n", name, st.String())
		}
	} else {
		fmt.Fprintln(w, "voicegod_engines_count <unknown>")
	}
	fmt.Fprintf(w, "voicegod_goroutines %d\n", runtime.NumGoroutine())
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	fmt.Fprintf(w, "voicegod_mem_alloc_bytes %d\n", ms.Alloc)
	fmt.Fprintf(w, "voicegod_mem_heap_inuse_bytes %d\n", ms.HeapInuse)
	fmt.Fprintf(w, "voicegod_mem_heap_objects %d\n", ms.HeapObjects)
	fmt.Fprintf(w, "voicegod_gc_num %d\n", ms.NumGC)
}

// parseLogLevel maps the [server].log_level string to a slog.Level.
// Matching is case-insensitive and trims surrounding whitespace. Unknown
// values default to Info — operators who typo a level still get a working
// server with reasonable verbosity (the same fallback the plugin env uses).
func parseLogLevel(s string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	}
	return slog.LevelInfo
}
