package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"voicego/internal/config"
	"voicego/internal/dispatch"
	enginehost "voicego/internal/plugin"
	goruntime "voicego/internal/runtime"
	"voicego/internal/safego"
	"voicego/internal/server"
	"voicego/internal/transport"
)

// tlsReloader is the independent mTLS reload seam used by the reload worker.
type tlsReloader interface {
	ReloadWithResult() transport.ReloadResult
}

// reloadWorker implements the ADR-0017 §2.6/§7.7 SIGHUP reconcile path. One
// serialized worker owns every config reload pass; SIGHUP notifications
// coalesce through a capacity-1 channel so a burst of signals results in at
// most one pending pass. mTLS cert/revoked reload runs first and independently
// of config reconciliation on every SIGHUP.
type reloadWorker struct {
	logger     *slog.Logger
	configPath string
	sup        *enginehost.Supervisor
	srv        *server.Server
	disp       *dispatch.Dispatcher
	tlsMgr     tlsReloader
	status     *runtimeStatus

	baseEngineCfg enginehost.Config
	transport     goruntime.Transport

	// active and activeConfiguredDefault are worker-owned (only the reload
	// goroutine touches them after Start). active is the currently applied
	// effective config; activeConfiguredDefault preserves the configured
	// [defaults].engine for diffing even when the effective default fell back
	// to another engine.
	active                  *config.Loaded
	activeConfiguredDefault string
	generation              uint64

	notify chan struct{}

	// beforeCommit is a test seam invoked after the last pre-commit
	// cancellation check and before CommitContext, letting tests cancel the
	// worker or close the supervisor deterministically at the commit boundary.
	beforeCommit func()

	ctx         context.Context
	cancel      context.CancelFunc
	relayCtx    context.Context
	relayCancel context.CancelFunc
	sigCh       chan os.Signal
	done        chan struct{}
	relayDone   chan struct{}
	stopOnce    sync.Once
}

type reloadWorkerConfig struct {
	Logger                  *slog.Logger
	ConfigPath              string
	Supervisor              *enginehost.Supervisor
	Server                  *server.Server
	Dispatcher              *dispatch.Dispatcher
	TLSManager              *transport.TLSManager
	tlsReloader             tlsReloader // test seam; overrides TLSManager
	Status                  *runtimeStatus
	BaseEngineConfig        enginehost.Config
	Transport               goruntime.Transport
	ActiveConfig            *config.Loaded
	ActiveConfiguredDefault string
	beforeCommit            func()
}

func newReloadWorker(cfg reloadWorkerConfig) *reloadWorker {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	var tls tlsReloader
	if cfg.tlsReloader != nil {
		tls = cfg.tlsReloader
	} else if cfg.TLSManager != nil {
		tls = cfg.TLSManager
	}
	return &reloadWorker{
		logger:                  logger,
		configPath:              cfg.ConfigPath,
		sup:                     cfg.Supervisor,
		srv:                     cfg.Server,
		disp:                    cfg.Dispatcher,
		tlsMgr:                  tls,
		status:                  cfg.Status,
		baseEngineCfg:           cfg.BaseEngineConfig,
		transport:               cfg.Transport,
		active:                  cfg.ActiveConfig,
		activeConfiguredDefault: cfg.ActiveConfiguredDefault,
		beforeCommit:            cfg.beforeCommit,
		notify:                  make(chan struct{}, 1),
	}
}

// Start installs the SIGHUP relay and worker goroutine. The returned stop
// function is idempotent, cancels an in-flight pass, unregisters SIGHUP and
// waits for the worker to exit.
func (w *reloadWorker) Start(parent context.Context) func() {
	if parent == nil {
		parent = context.Background()
	}
	w.ctx, w.cancel = context.WithCancel(parent)
	// The signal relay is intentionally not tied to parent: during shutdown
	// parent is cancelled immediately, and SIGHUP must keep being swallowed
	// (never delivered as the default terminating action) until the reload
	// worker's full Stop runs at the end of shutdown.
	w.relayCtx, w.relayCancel = context.WithCancel(context.Background())
	w.sigCh = make(chan os.Signal, 1)
	w.done = make(chan struct{})
	w.relayDone = make(chan struct{})
	signal.Notify(w.sigCh, syscall.SIGHUP)

	go func() {
		defer close(w.relayDone)
		defer signal.Stop(w.sigCh)
		for {
			select {
			case <-w.sigCh:
				w.trigger()
			case <-w.relayCtx.Done():
				return
			}
		}
	}()

	go func() {
		defer close(w.done)
		for {
			select {
			case <-w.ctx.Done():
				return
			case <-w.notify:
				if w.ctx.Err() != nil {
					return
				}
				func() {
					defer safego.Recover(w.logger, "reload.pass", nil)
					w.runPass(w.ctx)
				}()
			}
		}
	}()

	return func() {
		_ = w.StopContext(context.Background())
	}
}

// StopContext cancels the worker and relay, unregisters SIGHUP (once), and
// waits for both goroutines to exit bounded by ctx. Idempotent; a timed-out
// call leaves cancellation and signal unregistration in place, so a later call
// only waits again.
func (w *reloadWorker) StopContext(ctx context.Context) error {
	if w == nil || w.done == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	w.stopOnce.Do(func() {
		w.cancel()
		w.relayCancel()
		// Unblock the relay select even if a signal races with cancel.
		signal.Stop(w.sigCh)
	})
	if w.relayDone != nil {
		select {
		case <-w.relayDone:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	select {
	case <-w.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// StopWorkerContext cancels and joins the reload worker without unregistering
// SIGHUP, bounded by ctx. A blocked config read returns promptly because the
// pass's load is raced against worker cancellation.
func (w *reloadWorker) StopWorkerContext(ctx context.Context) error {
	if w == nil || w.done == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	w.cancel()
	select {
	case <-w.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// StopWorker cancels and joins the reload worker without unregistering SIGHUP.
// main calls StopWorkerContext before supervisor shutdown to ensure no
// in-flight pass can commit after shutdown starts; the relay keeps swallowing
// SIGHUP until the full Stop runs after shutdown completes.
func (w *reloadWorker) StopWorker() {
	_ = w.StopWorkerContext(context.Background())
}

func (w *reloadWorker) trigger() {
	select {
	case w.notify <- struct{}{}:
	default:
	}
}

// runPass executes one serialized reload attempt. Validation/preparation
// failures record a rejected outcome and leave all live snapshots untouched.
// Cancellation (shutdown) aborts before commit and records a rejected attempt
// with mTLS outcome skipped, as required by the reload/runtime.json contract.
func (w *reloadWorker) runPass(ctx context.Context) {
	requestedAt := time.Now().UTC()

	// Step (a): mTLS cert/revoked reload is independent and never vetoes the
	// config reconcile.
	mtls, mtlsWarnings := w.reloadMTLS(ctx)

	reject := func(errs []goruntime.Diagnostic, restartRequired, restartFiles []string, warnings []goruntime.Diagnostic) {
		w.reject(requestedAt, mtls, mtlsWarnings, errs, restartRequired, restartFiles, warnings)
	}
	cancel := func(restartRequired, restartFiles []string, warnings []goruntime.Diagnostic) {
		w.rejectCanceled(requestedAt, ctx, mtls, mtlsWarnings, restartRequired, restartFiles, warnings)
	}

	if ctx.Err() != nil {
		cancel(nil, nil, nil)
		return
	}

	// Step (b): load the candidate from the recorded config path and build the
	// effective candidate (non-reloadable active + reloadable candidate).
	// config.Load reads files with blocking I/O (a path may be a FIFO); race
	// it against ctx so shutdown/reload cancellation can join the worker
	// without waiting for the read to finish.
	rawCandidate, err := loadReloadConfig(ctx, w.configPath)
	if err != nil {
		if ctx.Err() != nil {
			cancel(nil, nil, nil)
			return
		}
		reject(diagnosticsForError(err, w.configPath), nil, nil, nil)
		return
	}
	eff := buildEffectiveLoaded(w.active, rawCandidate)

	// Step (c): classify restart-required differences. They are reported even
	// when effective validation later rejects a dependent reloadable change.
	restartRequired, restartFiles := classifyRestartRequired(w.active, rawCandidate, w.configPath)

	if ctx.Err() != nil {
		cancel(restartRequired, restartFiles, nil)
		return
	}
	if err := config.Validate(ctx, eff, nil, nil, w.logger); err != nil {
		if ctx.Err() != nil {
			cancel(restartRequired, restartFiles, nil)
			return
		}
		reject(diagnosticsForError(err, "config"), restartRequired, restartFiles, nil)
		return
	}

	// Discover and build the desired engine set from the effective candidate.
	desired, err := desiredEnginesForReload(eff, w.logger)
	if err != nil {
		if ctx.Err() != nil {
			cancel(restartRequired, restartFiles, nil)
			return
		}
		reject([]goruntime.Diagnostic{{Path: "engines", Message: err.Error()}}, restartRequired, restartFiles, nil)
		return
	}

	if ctx.Err() != nil {
		cancel(restartRequired, restartFiles, nil)
		return
	}

	// Step (d): plan, prepare (staged eager spawn/validation), then commit.
	oldListed := len(w.sup.Engines())
	plan, err := w.sup.PlanReconcile(desired)
	if err != nil {
		if ctx.Err() != nil {
			cancel(restartRequired, restartFiles, nil)
			return
		}
		reject([]goruntime.Diagnostic{{Path: "engines", Message: err.Error()}}, restartRequired, restartFiles, nil)
		return
	}
	if ctx.Err() != nil {
		cancel(restartRequired, restartFiles, nil)
		return
	}
	prep, prepErr := w.sup.Prepare(ctx, plan)
	if prep != nil {
		// Discard is a no-op after Commit; it cleans all staged processes on
		// every early return below.
		defer prep.Discard()
	}
	if prepErr != nil {
		if ctx.Err() != nil {
			cancel(restartRequired, restartFiles, warningsFromPrepared(prep))
			return
		}
		reject([]goruntime.Diagnostic{{Path: "engines", Message: prepErr.Error()}}, restartRequired, restartFiles, nil)
		return
	}
	if ctx.Err() != nil {
		cancel(restartRequired, restartFiles, warningsFromPrepared(prep))
		return
	}

	excludedSet := make(map[string]bool)
	for _, name := range prep.Excluded() {
		excludedSet[name] = true
	}
	if oldListed > 0 && countListedDesired(desired, excludedSet) == 0 {
		reject([]goruntime.Diagnostic{{Path: "engines", Message: "reload would leave no listed engines"}}, restartRequired, restartFiles, warningsFromPrepared(prep))
		return
	}

	// Pre-validate dispatcher routing defaults so the post-commit
	// UpdateDefaults cannot fail validation.
	candidateDefaults := eff.Root.Defaults
	if w.disp != nil {
		preDispatch := dispatcherDefaults(eff.Root, candidateDefaults.Engine)
		if err := w.disp.ValidateDefaults(preDispatch); err != nil {
			reject([]goruntime.Diagnostic{{Path: "defaults", Message: err.Error()}}, restartRequired, restartFiles, warningsFromPrepared(prep))
			return
		}
	}

	if ctx.Err() != nil {
		cancel(restartRequired, restartFiles, warningsFromPrepared(prep))
		return
	}
	if w.beforeCommit != nil {
		w.beforeCommit()
	}

	// Commit order (ADR-0017 §2.6 step 5): supervisor map/snapshot swap, server
	// RuntimeSnapshot swap, dispatcher defaults/routing update. CommitContext
	// re-checks cancellation and the supervisor's open state under its lock;
	// any failure leaves server/dispatcher snapshots and active config intact.
	// On cancellation prep stays uncommitted for the deferred Discard; on a
	// closed supervisor the returned Retired owns the leftover staged engines.
	retired, commitErr := w.sup.CommitContext(ctx, prep)
	if commitErr != nil {
		if retired != nil && retired.Len() > 0 {
			w.sup.Retire(ctx, retired)
		}
		if ctx.Err() != nil || errors.Is(commitErr, context.Canceled) || errors.Is(commitErr, context.DeadlineExceeded) {
			cancel(restartRequired, restartFiles, warningsFromPrepared(prep))
			return
		}
		reject([]goruntime.Diagnostic{{Path: "engines", Message: commitErr.Error()}}, restartRequired, restartFiles, warningsFromPrepared(prep))
		return
	}

	// Resolve the effective default dynamically from live engine state: the
	// configured [defaults].engine stays in Defaults.Engine, and the resolver
	// keeps it for transient states, falls back only while it is terminally
	// unavailable, and reverts automatically once it becomes usable again.
	defaultResolver := newEffectiveDefaultResolver(candidateDefaults.Engine, w.sup, w.logger)
	_ = defaultResolver.Effective() // log the reload-time decision (if any)
	snapshotDefaults := candidateDefaults
	dirSnap := w.sup.DirectorySnapshot()
	w.srv.SwapRuntimeSnapshot(server.RuntimeSnapshot{
		Defaults:               snapshotDefaults,
		DefaultEngine:          candidateDefaults.Engine,
		EffectiveDefaultEngine: defaultResolver.Effective,
		Engines:                snapshotDirAdapter{snap: dirSnap},
	})

	w.sup.UpdateRecoveryPolicy(applyEngineRecoveryConfig(w.baseEngineCfg, eff.Root.Engines))
	var dispatchErr error
	if w.disp != nil {
		dispatchErr = w.disp.UpdateDefaults(dispatcherDefaults(eff.Root, candidateDefaults.Engine))
		if dispatchErr != nil {
			w.logger.Warn("voicegod: reload dispatch defaults update failed",
				slog.String("err", dispatchErr.Error()))
		} else {
			// SIGHUP re-evaluates auto sink availability and resets sticky
			// selections for the next route resolution; active leases stay on
			// their current sink (no mid-utterance switch). The loaded output
			// endpoint set itself remains restart-required.
			w.disp.ReprobeAutoSinks(ctx)
		}
	}

	w.sup.Retire(ctx, retired)

	// Step (e): record success and bump generation.
	w.generation++
	changed := computeReloadChanged(w.active, w.activeConfiguredDefault, eff, plan, excludedSet)
	warnings := make([]goruntime.Diagnostic, 0, len(mtlsWarnings)+2)
	warnings = append(warnings, mtlsWarnings...)
	warnings = append(warnings, warningsFromPrepared(prep)...)
	if dispatchErr != nil {
		warnings = append(warnings, goruntime.Diagnostic{Path: "defaults", Message: dispatchErr.Error()})
	}
	outcome := goruntime.OutcomeAccepted
	if len(warnings) > 0 || mtls.Outcome == goruntime.MTLSOutcomeFailed {
		outcome = goruntime.OutcomeAcceptedWithWarnings
	}
	rec := &goruntime.ReloadRecord{
		Generation:           w.generation,
		RequestedAt:          requestedAt,
		FinishedAt:           time.Now().UTC(),
		Outcome:              outcome,
		Changed:              nonNilStrings(changed),
		Errors:               []goruntime.Diagnostic{},
		Warnings:             nonNilDiagnostics(warnings),
		RestartRequired:      nonNilStrings(restartRequired),
		RestartRequiredFiles: nonNilStrings(restartFiles),
		MTLS:                 mtls,
	}
	w.active = eff
	w.activeConfiguredDefault = eff.Root.Defaults.Engine
	if w.status != nil {
		w.status.SetActive(runtimeStateForLoaded(eff, w.generation, w.transport, rec))
	}
	w.logger.Info("voicegod: reload complete",
		slog.Uint64("generation", w.generation),
		slog.String("outcome", outcome),
		slog.Int("changed", len(rec.Changed)),
		slog.Int("warnings", len(rec.Warnings)),
		slog.Int("restart_required", len(rec.RestartRequired)+len(rec.RestartRequiredFiles)),
		slog.String("mtls", mtls.Outcome))
}

type reloadConfigResult struct {
	loaded *config.Loaded
	err    error
}

// loadReloadConfig runs config.Load in a helper goroutine and races it against
// ctx. The helper channel is buffered so the goroutine exits once the blocking
// read finishes even if the pass already returned on cancellation.
func loadReloadConfig(ctx context.Context, path string) (*config.Loaded, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ch := make(chan reloadConfigResult, 1)
	go func() {
		loaded, err := config.Load(ctx, path)
		ch <- reloadConfigResult{loaded: loaded, err: err}
	}()
	select {
	case res := <-ch:
		return res.loaded, res.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// reloadMTLS reports the independent mTLS reload result for this SIGHUP. A
// partial success (one side changed, the other failed) stays outcome failed
// with the joined error and also returns an actionable warning naming which
// material changed. Any failure returns a warning diagnostic so an
// accepted_with_warnings record never carries warnings: [] solely because of
// an mTLS failure.
func (w *reloadWorker) reloadMTLS(ctx context.Context) (goruntime.MTLSReload, []goruntime.Diagnostic) {
	if ctx.Err() != nil {
		return goruntime.MTLSReload{Outcome: goruntime.MTLSOutcomeSkipped}, nil
	}
	if w.tlsMgr == nil {
		return goruntime.MTLSReload{Outcome: goruntime.MTLSOutcomeDisabled}, nil
	}
	res := w.tlsMgr.ReloadWithResult()
	if err := res.Err(); err != nil {
		out := goruntime.MTLSReload{Outcome: goruntime.MTLSOutcomeFailed, Error: err.Error()}
		msg := "mTLS reload failed: " + err.Error()
		if res.Changed() {
			parts := make([]string, 0, 2)
			if res.CertChanged {
				parts = append(parts, "server certificate/key")
			}
			if res.RevokedChanged {
				parts = append(parts, "revoked set")
			}
			msg = "mTLS reload partially applied (" + strings.Join(parts, ", ") + " changed) but failed: " + err.Error()
		}
		return out, []goruntime.Diagnostic{{Path: "mtls", Message: msg}}
	}
	if res.Changed() {
		return goruntime.MTLSReload{Outcome: goruntime.MTLSOutcomeReloaded}, nil
	}
	return goruntime.MTLSReload{Outcome: goruntime.MTLSOutcomeUnchanged}, nil
}

// rejectCanceled records a pass aborted by context cancellation: generation
// bumps, runtime.json is rewritten and the live snapshots stay untouched. The
// contract defines mtls.outcome=skipped for a cancelled pass; any mTLS result
// observed before cancellation is preserved as a warning diagnostic.
func (w *reloadWorker) rejectCanceled(
	requestedAt time.Time,
	ctx context.Context,
	mtls goruntime.MTLSReload,
	mtlsWarnings []goruntime.Diagnostic,
	restartRequired, restartFiles []string,
	warnings []goruntime.Diagnostic,
) {
	reason := "reload canceled"
	if err := ctx.Err(); err != nil {
		reason += ": " + err.Error()
	}
	combinedWarnings := make([]goruntime.Diagnostic, 0, len(mtlsWarnings)+len(warnings)+1)
	combinedWarnings = append(combinedWarnings, mtlsWarnings...)
	combinedWarnings = append(combinedWarnings, warnings...)
	switch mtls.Outcome {
	case goruntime.MTLSOutcomeReloaded:
		combinedWarnings = append(combinedWarnings, goruntime.Diagnostic{
			Path:    "mtls",
			Message: "mTLS reload completed before pass cancellation",
		})
	case goruntime.MTLSOutcomeFailed:
		msg := "mTLS reload failed before pass cancellation"
		if mtls.Error != "" {
			msg += ": " + mtls.Error
		}
		combinedWarnings = append(combinedWarnings, goruntime.Diagnostic{Path: "mtls", Message: msg})
	}
	w.reject(requestedAt,
		goruntime.MTLSReload{Outcome: goruntime.MTLSOutcomeSkipped},
		nil,
		[]goruntime.Diagnostic{{Path: "reload", Message: reason}},
		restartRequired,
		restartFiles,
		combinedWarnings)
}

// reject records a rejected reload attempt, bumps generation and rewrites
// runtime.json while leaving the active effective configuration untouched.
func (w *reloadWorker) reject(
	requestedAt time.Time,
	mtls goruntime.MTLSReload,
	mtlsWarnings []goruntime.Diagnostic,
	errs []goruntime.Diagnostic,
	restartRequired, restartFiles []string,
	warnings []goruntime.Diagnostic,
) {
	w.generation++
	mergedWarnings := make([]goruntime.Diagnostic, 0, len(mtlsWarnings)+len(warnings))
	mergedWarnings = append(mergedWarnings, mtlsWarnings...)
	mergedWarnings = append(mergedWarnings, warnings...)
	rec := &goruntime.ReloadRecord{
		Generation:           w.generation,
		RequestedAt:          requestedAt,
		FinishedAt:           time.Now().UTC(),
		Outcome:              goruntime.OutcomeRejected,
		Changed:              []string{},
		Errors:               nonNilDiagnostics(errs),
		Warnings:             nonNilDiagnostics(mergedWarnings),
		RestartRequired:      nonNilStrings(restartRequired),
		RestartRequiredFiles: nonNilStrings(restartFiles),
		MTLS:                 mtls,
	}
	if w.status != nil {
		w.status.SetActive(runtimeStateForLoaded(w.active, w.generation, w.transport, rec))
	}
	attrs := []any{
		slog.Uint64("generation", w.generation),
		slog.Int("errors", len(rec.Errors)),
		slog.String("mtls", mtls.Outcome),
	}
	if len(rec.Errors) > 0 {
		attrs = append(attrs, slog.String("first_error", rec.Errors[0].Path+": "+rec.Errors[0].Message))
	}
	w.logger.Warn("voicegod: reload rejected", attrs...)
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

func nonNilDiagnostics(in []goruntime.Diagnostic) []goruntime.Diagnostic {
	if in == nil {
		return []goruntime.Diagnostic{}
	}
	return in
}

func warningsFromPrepared(prep *enginehost.Prepared) []goruntime.Diagnostic {
	if prep == nil {
		return nil
	}
	raw := prep.Warnings()
	if len(raw) == 0 {
		return nil
	}
	out := make([]goruntime.Diagnostic, 0, len(raw))
	for _, item := range raw {
		out = append(out, goruntime.Diagnostic{Path: item.Path, Message: item.Message})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].Message < out[j].Message
	})
	return out
}

func diagnosticsForError(err error, fallbackPath string) []goruntime.Diagnostic {
	if err == nil {
		return nil
	}
	var cfgErr *config.ConfigError
	if errors.As(err, &cfgErr) && len(cfgErr.Fields) > 0 {
		out := make([]goruntime.Diagnostic, 0, len(cfgErr.Fields))
		for _, f := range cfgErr.Fields {
			path := f.Path
			if path == "" {
				path = fallbackPath
			}
			out = append(out, goruntime.Diagnostic{Path: path, Message: f.Msg})
		}
		return out
	}
	return []goruntime.Diagnostic{{Path: fallbackPath, Message: err.Error()}}
}

func countListedDesired(desired []enginehost.DesiredEngine, excluded map[string]bool) int {
	n := 0
	for _, d := range desired {
		if !excluded[d.Name] {
			n++
		}
	}
	return n
}

func dispatcherDefaults(root config.Root, engine string) dispatch.Defaults {
	return dispatch.Defaults{
		Engine:              engine,
		Language:            root.Defaults.Language,
		Voice:               root.Defaults.Voice,
		OutputModule:        root.Defaults.OutputModule,
		EngineOutputModules: engineOutputOverrides(root),
	}
}

// buildEffectiveLoaded constructs the effective candidate: non-reloadable
// sections/inputs come from active, reloadable sections come from candidate.
func buildEffectiveLoaded(active, candidate *config.Loaded) *config.Loaded {
	if candidate == nil {
		return active
	}
	if active == nil {
		return candidate
	}
	eff := *candidate
	root := candidate.Root
	root.Server = active.Root.Server
	root.SSIP = active.Root.SSIP
	root.MTLS = active.Root.MTLS
	root.Transports = active.Root.Transports
	root.Include.Output = append([]config.IncludeEntry(nil), active.Root.Include.Output...)
	root.Include.Speech = append([]config.IncludeEntry(nil), active.Root.Include.Speech...)
	root.Defaults = candidate.Root.Defaults
	root.Defaults.MaxDataBytes = active.Root.Defaults.MaxDataBytes
	root.Engines = candidate.Root.Engines
	eff.Root = root

	eff.Engines = active.Engines
	eff.EngineBytes = active.EngineBytes
	eff.Outputs = active.Outputs
	eff.OutputBytes = active.OutputBytes
	eff.EngineConfigBytes = candidate.EngineConfigBytes
	eff.EngineConfigPaths = candidate.EngineConfigPaths
	eff.DropInDirs = candidate.DropInDirs
	eff.ShadowedDropIns = candidate.ShadowedDropIns
	eff.RootPath = candidate.RootPath
	if eff.RootPath == "" {
		eff.RootPath = active.RootPath
	}
	eff.Inputs = mergeEffectiveInputs(candidate.Inputs, active.Inputs)
	return &eff
}

// mergeEffectiveInputs keeps candidate root/drop-in/engine-config inputs and
// pins output endpoint inputs to the active include set (restart-required).
func mergeEffectiveInputs(candidateInputs, activeInputs []config.InputFile) []config.InputFile {
	out := make([]config.InputFile, 0, len(candidateInputs)+len(activeInputs))
	for _, in := range candidateInputs {
		if in.Kind == config.InputOutput {
			continue
		}
		out = append(out, in)
	}
	for _, in := range activeInputs {
		if in.Kind == config.InputOutput {
			out = append(out, in)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// desiredEnginesForReload builds the DesiredEngine list for the effective
// candidate. Missing binaries are kept in the desired list (zero Binary) so
// Prepare applies strict rejection or warn EXCLUDED semantics.
func desiredEnginesForReload(loaded *config.Loaded, logger *slog.Logger) ([]enginehost.DesiredEngine, error) {
	if loaded == nil {
		return nil, errors.New("nil effective config")
	}
	if len(loaded.Root.Engines.Engine) == 0 {
		return nil, errors.New("no [engines] configured")
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	disc, err := enginehost.DiscoverWithReport(loaded.Root.Engines.PluginDir, logger)
	if err != nil {
		return nil, fmt.Errorf("engine discovery: %w", err)
	}
	desired := make([]enginehost.DesiredEngine, 0, len(loaded.Root.Engines.Engine))
	enabledCount := 0
	for _, ec := range loaded.Root.Engines.Engine {
		if ec.Name == "" {
			return nil, errors.New("[[engines.engine]] entry with empty name")
		}
		if !ec.Enabled {
			continue
		}
		enabledCount++
		var cfgBytes []byte
		if loaded.EngineConfigPaths != nil && loaded.EngineConfigPaths[ec.Name] == ec.Config {
			if b, ok := loaded.EngineConfigBytes[ec.Name]; ok {
				cfgBytes = append([]byte(nil), b...)
			}
		}
		load := enginehost.ParseLoad(ec.Load)
		d := enginehost.DesiredEngine{
			Name:         ec.Name,
			Load:         load,
			Validate:     enginehost.ValidateMode(ec.Validate),
			ConfigPath:   ec.Config,
			ConfigBytes:  cfgBytes,
			OutputModule: ec.OutputModule,
			Binary:       disc.Engines[ec.Name], // zero when missing; Prepare applies policy
		}
		d.Fingerprint = enginehost.ComputeEngineFingerprint(d)
		desired = append(desired, d)
	}
	if enabledCount == 0 {
		return nil, errors.New("[engines] configured but every [[engines.engine]] is disabled")
	}
	return desired, nil
}

// computeReloadChanged builds the stable changed[] token list. Kept-engine
// tokens are included only when this pass applied some reloadable change (or
// an engine's output_module route changed), so a no-op SIGHUP reports no
// changed items.
func computeReloadChanged(
	active *config.Loaded,
	activeConfiguredDefault string,
	candidate *config.Loaded,
	plan *enginehost.Plan,
	excluded map[string]bool,
) []string {
	if active == nil || candidate == nil || plan == nil {
		return nil
	}
	nonKept := make([]string, 0, 16)
	for _, d := range plan.Add {
		if excluded[d.Name] {
			nonKept = append(nonKept, goruntime.TokenEnginesExcluded(d.Name))
		} else {
			nonKept = append(nonKept, goruntime.TokenEnginesAdded(d.Name))
		}
	}
	for _, d := range plan.Replace {
		if excluded[d.Name] {
			nonKept = append(nonKept, goruntime.TokenEnginesExcluded(d.Name))
		} else {
			nonKept = append(nonKept, goruntime.TokenEnginesReplaced(d.Name))
		}
	}
	for _, d := range plan.Retry {
		if excluded[d.Name] {
			nonKept = append(nonKept, goruntime.TokenEnginesExcluded(d.Name))
		} else {
			nonKept = append(nonKept, goruntime.TokenEnginesAdded(d.Name))
		}
	}
	for _, name := range plan.Remove {
		nonKept = append(nonKept, goruntime.TokenEnginesRemoved(name))
	}

	if active.Root.Engines.PluginDir != candidate.Root.Engines.PluginDir {
		nonKept = append(nonKept, goruntime.TokenEnginesPluginDir())
	}
	aEng, cEng := active.Root.Engines, candidate.Root.Engines
	if aEng.RecoveryCooldown != cEng.RecoveryCooldown {
		nonKept = append(nonKept, goruntime.TokenEngines("recovery_cooldown"))
	}
	if aEng.RecoveryCooldownMax != cEng.RecoveryCooldownMax {
		nonKept = append(nonKept, goruntime.TokenEngines("recovery_cooldown_max"))
	}
	if aEng.RecoveryMaxAttempts != cEng.RecoveryMaxAttempts {
		nonKept = append(nonKept, goruntime.TokenEngines("recovery_max_attempts"))
	}
	nonKept = append(nonKept, dropInChangedTokens(active, candidate)...)

	// Defaults diff (compare configured default engine, not fallback).
	if activeConfiguredDefault != candidate.Root.Defaults.Engine {
		nonKept = append(nonKept, goruntime.TokenDefaults("engine"))
	}
	if active.Root.Defaults.Language != candidate.Root.Defaults.Language {
		nonKept = append(nonKept, goruntime.TokenDefaults("language"))
	}
	if active.Root.Defaults.Voice != candidate.Root.Defaults.Voice {
		nonKept = append(nonKept, goruntime.TokenDefaults("voice"))
	}
	if active.Root.Defaults.OutputModule != candidate.Root.Defaults.OutputModule {
		nonKept = append(nonKept, goruntime.TokenDefaults("output_module"))
	}
	if active.Root.Defaults.Params.Rate != candidate.Root.Defaults.Params.Rate {
		nonKept = append(nonKept, goruntime.TokenDefaults("params.rate"))
	}
	if active.Root.Defaults.Params.Pitch != candidate.Root.Defaults.Params.Pitch {
		nonKept = append(nonKept, goruntime.TokenDefaults("params.pitch"))
	}
	if active.Root.Defaults.Params.Volume != candidate.Root.Defaults.Params.Volume {
		nonKept = append(nonKept, goruntime.TokenDefaults("params.volume"))
	}

	oldOverrides := engineOutputOverrides(active.Root)
	newOverrides := engineOutputOverrides(candidate.Root)
	keptChanged := false
	for _, name := range plan.Keep {
		if oldOverrides[name] != newOverrides[name] {
			keptChanged = true
			break
		}
	}
	if len(nonKept) == 0 && !keptChanged {
		return nil
	}
	out := append([]string(nil), nonKept...)
	for _, name := range plan.Keep {
		out = append(out, goruntime.TokenEnginesKept(name))
	}
	sort.Strings(out)
	return out
}

func dropInChangedTokens(active, candidate *config.Loaded) []string {
	oldFiles := dropInInputMap(active)
	newFiles := dropInInputMap(candidate)
	var out []string
	for path, nf := range newFiles {
		of, ok := oldFiles[path]
		if !ok {
			out = append(out, goruntime.TokenEnginesDropinAdded(path))
			continue
		}
		if of.SHA256 != nf.SHA256 || of.Missing != nf.Missing {
			out = append(out, goruntime.TokenEnginesDropinChanged(path))
		}
	}
	for path := range oldFiles {
		if _, ok := newFiles[path]; !ok {
			out = append(out, goruntime.TokenEnginesDropinRemoved(path))
		}
	}
	sort.Strings(out)
	return out
}

func dropInInputMap(loaded *config.Loaded) map[string]config.InputFile {
	out := make(map[string]config.InputFile)
	if loaded == nil {
		return out
	}
	for _, in := range loaded.Inputs {
		if in.Kind == config.InputDropIn {
			out[in.Path] = in
		}
	}
	return out
}

// classifyRestartRequired compares active vs candidate restart-class settings
// and returns the changed key paths plus the config files that require a
// restart. Content changes to output endpoint files are restart-required even
// though only file paths can be reported for them.
func classifyRestartRequired(active, candidate *config.Loaded, rootPath string) (required, files []string) {
	if active == nil || candidate == nil {
		return nil, nil
	}
	rootChanged := false
	add := func(path string) {
		required = append(required, path)
		rootChanged = true
	}
	a, b := active.Root.Server, candidate.Root.Server
	if a.Socket != b.Socket {
		add("server.socket")
	}
	if a.LogLevel != b.LogLevel {
		add("server.log_level")
	}
	if a.LogFormat != b.LogFormat {
		add("server.log_format")
	}
	if a.LogFile != b.LogFile {
		add("server.log_file")
	}
	if a.LogRotateMB != b.LogRotateMB {
		add("server.log_rotate_mb")
	}
	if a.LogRotateKeep != b.LogRotateKeep {
		add("server.log_rotate_keep")
	}
	if a.PprofAddr != b.PprofAddr {
		add("server.pprof_addr")
	}
	if a.MetricsAddr != b.MetricsAddr {
		add("server.metrics_addr")
	}
	if a.MetricsCacheMS != b.MetricsCacheMS {
		add("server.metrics_cache_ms")
	}
	if a.MetricsIntervalDur != b.MetricsIntervalDur {
		add("server.metrics_interval")
	}
	if a.QueueSize != b.QueueSize {
		add("server.queue_size")
	}
	if a.SinkOpenTimeoutMS != b.SinkOpenTimeoutMS {
		add("server.sink_open_timeout_ms")
	}
	if a.SinkPrewarm != b.SinkPrewarm {
		add("server.sink_prewarm")
	}
	if a.SinkPrewarmRateHz != b.SinkPrewarmRateHz {
		add("server.sink_prewarm_rate_hz")
	}

	au, bu := active.Root.Transports.Unix, candidate.Root.Transports.Unix
	if au.Enabled != bu.Enabled {
		add("transports.unix.enabled")
	}
	if au.Path != bu.Path {
		add("transports.unix.path")
	}
	if au.IdleTimeoutDur != bu.IdleTimeoutDur || au.IdleTimeoutSet != bu.IdleTimeoutSet {
		add("transports.unix.idle_timeout")
	}
	if au.MTLSEnabled != bu.MTLSEnabled {
		add("transports.unix.mtls_enabled")
	}
	at, bt := active.Root.Transports.TCP, candidate.Root.Transports.TCP
	if at.Enabled != bt.Enabled {
		add("transports.tcp.enabled")
	}
	if at.Host != bt.Host {
		add("transports.tcp.host")
	}
	if at.Port != bt.Port {
		add("transports.tcp.port")
	}
	if at.IdleTimeoutDur != bt.IdleTimeoutDur || at.IdleTimeoutSet != bt.IdleTimeoutSet {
		add("transports.tcp.idle_timeout")
	}
	if at.PlainAllowed != bt.PlainAllowed {
		add("transports.tcp.plain_allowed")
	}
	if !slices.Equal(at.PlainAllowedSubnets, bt.PlainAllowedSubnets) {
		add("transports.tcp.plain_allowed_subnets")
	}
	if at.MTLSEnabled != bt.MTLSEnabled {
		add("transports.tcp.mtls_enabled")
	}

	as, bs := active.Root.SSIP, candidate.Root.SSIP
	if as.ReplyCodeProfile != bs.ReplyCodeProfile {
		add("ssip.reply_code_profile")
	}
	if as.Limits.MaxConnections != bs.Limits.MaxConnections {
		add("ssip.limits.max_connections")
	}
	if as.Limits.MaxConnectionsPerClient != bs.Limits.MaxConnectionsPerClient {
		add("ssip.limits.max_connections_per_client")
	}
	if as.Limits.MaxFrameSize != bs.Limits.MaxFrameSize {
		add("ssip.limits.max_frame_size")
	}
	if as.Limits.MaxDataBytes != bs.Limits.MaxDataBytes {
		add("ssip.limits.max_data_bytes")
	}

	am, bm := active.Root.MTLS, candidate.Root.MTLS
	if am.ServerCert != bm.ServerCert {
		add("mtls.server_cert")
	}
	if am.ServerKey != bm.ServerKey {
		add("mtls.server_key")
	}
	if am.CAPath != bm.CAPath {
		add("mtls.ca_path")
	}
	if am.RevokedSerialsPath != bm.RevokedSerialsPath {
		add("mtls.revoked_serials_path")
	}
	if am.RevokedCheckIntervalDur != bm.RevokedCheckIntervalDur {
		add("mtls.revoked_check_interval")
	}
	if am.MinTLSVersion != bm.MinTLSVersion {
		add("mtls.min_tls_version")
	}
	if am.AutoReloadOnChange != bm.AutoReloadOnChange {
		add("mtls.auto_reload_on_change")
	}

	oldOutPaths := includePaths(active.Root.Include.Output)
	newOutPaths := includePaths(candidate.Root.Include.Output)
	outSetChanged := !slices.Equal(oldOutPaths, newOutPaths)
	if outSetChanged {
		add("include.output.path")
	}
	oldSpeech := includePaths(active.Root.Include.Speech)
	newSpeech := includePaths(candidate.Root.Include.Speech)
	if !slices.Equal(oldSpeech, newSpeech) {
		add("include.speech.path")
	}

	fileSet := make(map[string]struct{})
	if rootChanged && rootPath != "" {
		fileSet[rootPath] = struct{}{}
	}
	// Output endpoint config content/set changes require a restart.
	oldOut := outputInputMap(active)
	newOut := outputInputMap(candidate)
	for path, nf := range newOut {
		of, ok := oldOut[path]
		if !ok || of.SHA256 != nf.SHA256 || of.Missing != nf.Missing {
			fileSet[path] = struct{}{}
		}
	}
	for path := range oldOut {
		if _, ok := newOut[path]; !ok {
			fileSet[path] = struct{}{}
		}
	}
	if outSetChanged {
		for _, p := range oldOutPaths {
			fileSet[p] = struct{}{}
		}
		for _, p := range newOutPaths {
			fileSet[p] = struct{}{}
		}
	}
	if !slices.Equal(oldSpeech, newSpeech) {
		for _, p := range oldSpeech {
			fileSet[p] = struct{}{}
		}
		for _, p := range newSpeech {
			fileSet[p] = struct{}{}
		}
	}
	sort.Strings(required)
	if len(fileSet) > 0 {
		files = make([]string, 0, len(fileSet))
		for p := range fileSet {
			files = append(files, p)
		}
		sort.Strings(files)
	}
	return required, files
}

func includePaths(entries []config.IncludeEntry) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Path)
	}
	return out
}

func outputInputMap(loaded *config.Loaded) map[string]config.InputFile {
	out := make(map[string]config.InputFile)
	if loaded == nil {
		return out
	}
	for _, in := range loaded.Inputs {
		if in.Kind == config.InputOutput {
			out[in.Path] = in
		}
	}
	return out
}
