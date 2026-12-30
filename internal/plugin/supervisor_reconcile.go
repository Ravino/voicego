package enginehost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"voicego/internal/safego"
)

// reloadDrainGrace bounds how long Retire waits for in-flight Synthesize
// streams on a retired generation before stopping its process (ADR-0017 §7.4).
const reloadDrainGrace = 5 * time.Second

// LoadMode is the desired engine load policy (eager | lazy). It is an alias of
// Load so existing callers can use LoadEager / LoadLazy interchangeably.
type LoadMode = Load

const (
	// LoadModeEager is the eager load policy (spawn + validate during Prepare).
	LoadModeEager = LoadEager
	// LoadModeLazy is the lazy load policy (register only, spawn on first use).
	LoadModeLazy = LoadLazy
)

// ValidateMode is the per-engine prepare failure policy (strict | warn).
// Empty is normalized to warn, matching Config validation defaults.
type ValidateMode string

const (
	// ValidateModeWarn excludes a failed engine with a warning.
	ValidateModeWarn ValidateMode = ValidatePolicyWarn
	// ValidateModeStrict aborts the whole reload on a failed engine.
	ValidateModeStrict ValidateMode = ValidatePolicyStrict
)

// DesiredEngine is one engine entry in the desired runtime configuration
// (ADR-0017 §7.4). ConfigBytes is the snapshot of the plugin's own config file
// read by the reload classifier; nil means the engine has no config file.
// Binary pins the resolved executable discovered for this reload.
type DesiredEngine struct {
	Name         string
	Load         LoadMode     // eager | lazy
	Validate     ValidateMode // strict | warn
	ConfigPath   string       // logical path as configured (diagnostics)
	ConfigBytes  []byte       // snapshot bytes to stage; nil if no config
	OutputModule string
	Binary       Discovered // resolved binary pinned; missing handled by Prepare
	Fingerprint  string     // path+stat identity + config sha + load + validate
}

// Plan is the classified difference between the supervisor's current engine
// set and a desired set. PlanReconcile fills it; Prepare executes it.
type Plan struct {
	Keep    []string
	Add     []DesiredEngine
	Replace []DesiredEngine // old exists with different fingerprint
	Remove  []string        // current listed/excluded names absent from desired
	Retry   []DesiredEngine // currently EXCLUDED names (re-attempt)

	// keepDesired records desired metadata for kept engines (audit updates).
	keepDesired map[string]DesiredEngine
}

// ReconcileWarning is one validate=warn preparation warning. Its JSON shape
// matches the runtime.json warnings[] diagnostic schema.
type ReconcileWarning struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

// Prepared holds the staged result of Prepare. All fallible work (staging
// configs, spawning eager engines, catalogs, warmup) has completed; Commit is
// a memory-only atomic swap.
type Prepared struct {
	mu          sync.Mutex
	owner       *Supervisor
	committed   bool
	staged      map[string]*enginePlugin // ready eager or registered lazy generations
	removed     []string
	keepDesired map[string]DesiredEngine
	warnings    []ReconcileWarning
	excluded    []string
}

// Warnings returns a copy of the validate=warn preparation warnings (hard
// exclusions and timeout-class failures kept for recovery) recorded by Prepare.
func (p *Prepared) Warnings() []ReconcileWarning {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]ReconcileWarning(nil), p.warnings...)
}

// Excluded returns the sorted names that will be EXCLUDED after Commit because
// their validate=warn preparation failed.
func (p *Prepared) Excluded() []string {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.excluded...)
}

// Discard stops and cleans every staged generation in an uncommitted Prepared
// result. It is safe to call after Commit (no-op) and on a nil receiver, so
// callers can defer it around validation/commit decisions.
func (p *Prepared) Discard() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if p.committed {
		p.mu.Unlock()
		return
	}
	p.committed = true
	staged := p.staged
	p.staged = nil
	owner := p.owner
	p.mu.Unlock()
	if owner == nil {
		return
	}
	for _, gen := range staged {
		if gen != nil && !gen.marker {
			owner.discardGeneration(gen)
		}
	}
}

// Retired is the set of generations that left the current map at Commit and
// must be drained/stopped by Retire. Retire is idempotent.
type Retired struct {
	once sync.Once
	gens []*enginePlugin
}

// Len reports how many generations are pending retirement.
func (r *Retired) Len() int {
	if r == nil {
		return 0
	}
	return len(r.gens)
}

// Names returns the retired engine names in retirement order.
func (r *Retired) Names() []string {
	if r == nil {
		return nil
	}
	seen := make(map[string]struct{}, len(r.gens))
	out := make([]string, 0, len(r.gens))
	for _, p := range r.gens {
		if p == nil {
			continue
		}
		if _, ok := seen[p.disc.Name]; ok {
			continue
		}
		seen[p.disc.Name] = struct{}{}
		out = append(out, p.disc.Name)
	}
	return out
}

// ComputeEngineFingerprint returns the deterministic sha256 fingerprint of an
// engine generation's identity (ADR-0017 §2.6): the pinned executable path and
// filesystem identity (device, inode, size, mtime_ns), the logical config path,
// the config content digest (or an explicit missing marker), the normalized
// load policy and the normalized validate policy. OutputModule is deliberately
// excluded: changing the output route alone must not restart the engine.
func ComputeEngineFingerprint(d DesiredEngine) string {
	h := sha256.New()
	_, _ = io.WriteString(h, "voicego-engine-fingerprint-v1\n")

	path := d.Binary.ExecPath()
	writeFingerprintField(h, "binary_path", path)
	writeFingerprintField(h, "binary_identity", binaryStatIdentity(path))
	writeFingerprintField(h, "config_path", d.ConfigPath)
	if d.ConfigBytes == nil {
		writeFingerprintField(h, "config_content", "absent")
	} else {
		sum := sha256.Sum256(d.ConfigBytes)
		writeFingerprintField(h, "config_content", "sha256:"+hex.EncodeToString(sum[:]))
	}
	writeFingerprintField(h, "load", desiredLoadString(d.Load))
	validate, ok := normalizeValidateMode(d.Validate)
	if !ok {
		validate = strings.ToLower(strings.TrimSpace(string(d.Validate)))
	}
	writeFingerprintField(h, "validate", validate)
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

func writeFingerprintField(w io.Writer, key, value string) {
	// Length-prefix values so field boundaries are unambiguous.
	_, _ = fmt.Fprintf(w, "%s=%d:%s\n", key, len(value), value)
}

func binaryStatIdentity(path string) string {
	if path == "" {
		return "missing:no-path"
	}
	fi, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "missing:not-exist"
		}
		return "missing:stat-error"
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Sprintf("size=%d mtime_ns=%d", fi.Size(), fi.ModTime().UnixNano())
	}
	return fmt.Sprintf("dev=%d ino=%d size=%d mtime_ns=%d",
		uint64(st.Dev), st.Ino, fi.Size(), fi.ModTime().UnixNano())
}

func desiredLoadString(l Load) string {
	switch l {
	case LoadEager:
		return "eager"
	case LoadLazy:
		return "lazy"
	default:
		return fmt.Sprintf("invalid-%d", int(l))
	}
}

func normalizeValidateMode(v ValidateMode) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(string(v))) {
	case "", ValidatePolicyWarn:
		return ValidatePolicyWarn, true
	case ValidatePolicyStrict:
		return ValidatePolicyStrict, true
	default:
		return "", false
	}
}

func normalizeDesiredEngine(d DesiredEngine) (DesiredEngine, error) {
	if !ValidEngineName(d.Name) {
		return DesiredEngine{}, fmt.Errorf("enginehost: invalid desired engine name %q", d.Name)
	}
	if d.Load != LoadEager && d.Load != LoadLazy {
		return DesiredEngine{}, fmt.Errorf("enginehost: engine %q: invalid load mode %d", d.Name, int(d.Load))
	}
	validate, ok := normalizeValidateMode(d.Validate)
	if !ok {
		return DesiredEngine{}, fmt.Errorf("enginehost: engine %q: invalid validate mode %q", d.Name, d.Validate)
	}
	d.Validate = ValidateMode(validate)
	// Normalize the binary identity name to the desired engine name; the
	// handshake still checks the plugin advertises this name.
	d.Binary.Name = d.Name
	if d.ConfigBytes != nil {
		b := make([]byte, len(d.ConfigBytes))
		copy(b, d.ConfigBytes)
		d.ConfigBytes = b
	}
	if d.Fingerprint == "" {
		d.Fingerprint = ComputeEngineFingerprint(d)
	}
	return d, nil
}

// currentGenerationLocked reports whether p is the supervisor's current
// published generation for its engine name. Caller holds s.mu at least RLock.
func (s *Supervisor) currentGenerationLocked(p *enginePlugin) bool {
	return p != nil && s.plugins[p.disc.Name] == p
}

// withCurrentPublication runs fn under the supervisor publish lock only when
// p is the current generation for its engine name. Standalone enginePlugin
// instances (owner == nil, used by unit tests) always publish. Lock order is
// publishMu -> mu; CommitContext holds publishMu across the map swap so an
// in-flight publication from a superseded generation can never land after the
// replacement's gauges.
func (p *enginePlugin) withCurrentPublication(fn func()) {
	s := p.owner
	if s == nil {
		fn()
		return
	}
	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	s.mu.RLock()
	current := s.currentGenerationLocked(p)
	s.mu.RUnlock()
	if !current {
		return
	}
	fn()
}

// PlanReconcile classifies desired against the supervisor's current engine
// map without spawning or mutating anything. EXCLUDED names are always Retry
// (even when their fingerprint is unchanged, ADR-0017 §2.6). A missing binary
// is not a PlanReconcile error; Prepare applies strict/warn policy.
func (s *Supervisor) PlanReconcile(desired []DesiredEngine) (*Plan, error) {
	if s == nil {
		return nil, errors.New("enginehost: nil supervisor")
	}
	seen := make(map[string]struct{}, len(desired))
	norm := make([]DesiredEngine, 0, len(desired))
	for _, d := range desired {
		if _, dup := seen[d.Name]; dup {
			return nil, fmt.Errorf("enginehost: duplicate desired engine %q", d.Name)
		}
		seen[d.Name] = struct{}{}
		nd, err := normalizeDesiredEngine(d)
		if err != nil {
			return nil, err
		}
		norm = append(norm, nd)
	}
	sort.Slice(norm, func(i, j int) bool { return norm[i].Name < norm[j].Name })

	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return nil, ErrSupervisorClosed
	}
	current := make(map[string]*enginePlugin, len(s.plugins))
	for name, p := range s.plugins {
		current[name] = p
	}
	s.mu.RUnlock()

	plan := &Plan{keepDesired: make(map[string]DesiredEngine)}
	for _, d := range norm {
		p, exists := current[d.Name]
		if !exists || p == nil {
			plan.Add = append(plan.Add, d)
			continue
		}
		if p.getState() == StateExcluded {
			plan.Retry = append(plan.Retry, d)
			continue
		}
		if p.fingerprint != d.Fingerprint {
			plan.Replace = append(plan.Replace, d)
			continue
		}
		plan.Keep = append(plan.Keep, d.Name)
		plan.keepDesired[d.Name] = d
	}
	for name := range current {
		if _, ok := seen[name]; !ok {
			plan.Remove = append(plan.Remove, name)
		}
	}
	sort.Strings(plan.Keep)
	sort.Strings(plan.Remove)
	return plan, nil
}

// prepareOutcome is the per-action result of the parallel Prepare pass.
type prepareOutcome struct {
	name       string
	desired    DesiredEngine
	gen        *enginePlugin
	loadErr    error // hard engine load failure (strict aborts; warn becomes EXCLUDED)
	timeoutErr error // timeout-class load failure (strict aborts; warn keeps gen recoverable)
	setupErr   error // host/resource/ctx failure (always aborts the whole pass)
}

// Prepare executes plan: eager Add/Replace/Retry generations are staged and
// brought to READY (handshake, name check, catalog, Validate, warmup) beside
// the old generation; lazy actions only build their staged generation. Keep
// entries are untouched. On any strict or setup failure all staged generations
// of this pass are stopped and cleaned and an error is returned. On validate=
// warn hard load failures the staged generation is discarded and a resource-
// free EXCLUDED marker with a warning is recorded in the Prepared result.
// Timeout-class failures (ADR-0022) keep the staged generation recoverable:
// a spawn/respawn handshake timeout keeps the armed timeout-quarantine timer
// (public DEAD, recoverable) and a warmup timeout keeps the READY generation;
// both record a warning and are never converted to EXCLUDED.
func (s *Supervisor) Prepare(ctx context.Context, plan *Plan) (*Prepared, error) {
	if s == nil {
		return nil, errors.New("enginehost: nil supervisor")
	}
	if plan == nil {
		return nil, errors.New("enginehost: nil reconcile plan")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.RLock()
	closed := s.closed
	runtimeDir := s.runtimePluginDir
	hasCtx := s.ctx != nil
	s.mu.RUnlock()
	if closed {
		return nil, ErrSupervisorClosed
	}
	if !hasCtx || s.socketDirs == nil {
		return nil, errors.New("enginehost: supervisor is not initialized")
	}
	if runtimeDir == "" {
		return nil, errors.New("enginehost: supervisor runtime dir is empty")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Validate plan actions and reject duplicate names across actions.
	actionNames := make(map[string]struct{})
	var work []DesiredEngine
	appendActions := func(label string, list []DesiredEngine) error {
		for _, raw := range list {
			nd, err := normalizeDesiredEngine(raw)
			if err != nil {
				return fmt.Errorf("%s: %w", label, err)
			}
			if _, dup := actionNames[nd.Name]; dup {
				return fmt.Errorf("enginehost: duplicate engine %q across reconcile actions", nd.Name)
			}
			actionNames[nd.Name] = struct{}{}
			work = append(work, nd)
		}
		return nil
	}
	if err := appendActions("add", plan.Add); err != nil {
		return nil, err
	}
	if err := appendActions("replace", plan.Replace); err != nil {
		return nil, err
	}
	if err := appendActions("retry", plan.Retry); err != nil {
		return nil, err
	}
	removeSeen := make(map[string]struct{}, len(plan.Remove))
	for _, name := range plan.Remove {
		if !ValidEngineName(name) {
			return nil, fmt.Errorf("enginehost: invalid remove engine name %q", name)
		}
		if _, dup := removeSeen[name]; dup {
			return nil, fmt.Errorf("enginehost: duplicate remove engine %q", name)
		}
		if _, overlap := actionNames[name]; overlap {
			return nil, fmt.Errorf("enginehost: engine %q is both removed and staged", name)
		}
		removeSeen[name] = struct{}{}
	}

	prep := &Prepared{
		owner:       s,
		staged:      make(map[string]*enginePlugin, len(work)),
		removed:     append([]string(nil), plan.Remove...),
		keepDesired: plan.keepDesired,
	}
	if len(work) == 0 {
		return prep, nil
	}

	passCtx, cancelPass := context.WithCancel(ctx)
	defer cancelPass()

	out := make([]prepareOutcome, len(work))
	var wg sync.WaitGroup
	for i := range work {
		wg.Add(1)
		go func(idx int, d DesiredEngine) {
			defer wg.Done()
			o := s.prepareOneSafe(passCtx, d)
			out[idx] = o
			strictFailure := (o.loadErr != nil || o.timeoutErr != nil) &&
				d.Validate == ValidateModeStrict
			if o.setupErr != nil || strictFailure {
				cancelPass()
			}
		}(i, work[i])
	}
	wg.Wait()

	// Any host/setup error or strict engine failure aborts the whole reload.
	var abortErrs []error
	for i := range out {
		o := &out[i]
		if o.setupErr != nil {
			abortErrs = append(abortErrs, fmt.Errorf("engine %q: %w", o.name, o.setupErr))
		}
		if o.loadErr != nil && o.desired.Validate == ValidateModeStrict {
			abortErrs = append(abortErrs, fmt.Errorf("engine %q (validate=strict): %w", o.name, o.loadErr))
		}
		if o.timeoutErr != nil && o.desired.Validate == ValidateModeStrict {
			abortErrs = append(abortErrs, fmt.Errorf("engine %q (validate=strict): %w", o.name, o.timeoutErr))
		}
	}
	if len(abortErrs) > 0 {
		// Stop/clean every staged generation, including ones that succeeded
		// before the pass was cancelled.
		for i := range out {
			if out[i].gen != nil {
				s.discardGeneration(out[i].gen)
				out[i].gen = nil
			}
		}
		return nil, errors.Join(abortErrs...)
	}

	// No abort: collect staged generations. Hard warn load errors become
	// resource-free EXCLUDED markers; timeout-class failures keep their staged
	// generation (recoverable quarantine or READY after warmup timeout) and
	// only record a warning (prepared result; old map untouched).
	for i := range out {
		o := &out[i]
		if o.timeoutErr != nil {
			if o.gen == nil {
				for j := range out {
					if out[j].gen != nil {
						s.discardGeneration(out[j].gen)
						out[j].gen = nil
					}
				}
				return nil, fmt.Errorf("enginehost: internal error: no staged generation for timeout engine %q", o.name)
			}
			prep.staged[o.name] = o.gen
			prep.warnings = append(prep.warnings, ReconcileWarning{
				Path:    fmt.Sprintf("engines.engine[%s]", o.name),
				Message: fmt.Sprintf("validate=warn: timeout-class load failure; kept recoverable: %v", o.timeoutErr),
			})
			continue
		}
		if o.loadErr != nil {
			// validate=warn hard failure: discard any staged generation
			// (prepareOne already cleaned it) and mark EXCLUDED.
			if o.gen != nil {
				s.discardGeneration(o.gen)
				o.gen = nil
			}
			marker := s.newExcludedMarker(o.desired, o.loadErr)
			prep.staged[o.name] = marker
			prep.excluded = append(prep.excluded, o.name)
			prep.warnings = append(prep.warnings, ReconcileWarning{
				Path:    fmt.Sprintf("engines.engine[%s]", o.name),
				Message: fmt.Sprintf("validate=warn: excluded: %v", o.loadErr),
			})
			continue
		}
		if o.gen == nil {
			// Defensive: a successful outcome must carry its generation.
			for j := range out {
				if out[j].gen != nil {
					s.discardGeneration(out[j].gen)
					out[j].gen = nil
				}
			}
			return nil, fmt.Errorf("enginehost: internal error: no staged generation for engine %q", o.name)
		}
		prep.staged[o.name] = o.gen
	}
	sort.Strings(prep.excluded)
	sort.Slice(prep.warnings, func(i, j int) bool {
		if prep.warnings[i].Path != prep.warnings[j].Path {
			return prep.warnings[i].Path < prep.warnings[j].Path
		}
		return prep.warnings[i].Message < prep.warnings[j].Message
	})
	return prep, nil
}

// prepareOneSafe is the panic-contained unit of Prepare for one desired
// engine. A panic cleans any partially staged generation and becomes setupErr.
func (s *Supervisor) prepareOneSafe(ctx context.Context, d DesiredEngine) (o prepareOutcome) {
	o.name = d.Name
	o.desired = d
	var p *enginePlugin
	defer func() {
		if r := recover(); r != nil {
			if p != nil {
				s.discardGeneration(p)
				o.gen = nil
			}
			o.setupErr = fmt.Errorf("panic during prepare: %v", r)
		}
	}()
	if err := validateEngineBinary(d); err != nil {
		o.loadErr = err
		return o
	}
	staged, err := s.newStagedGeneration(d)
	if err != nil {
		o.setupErr = err
		return o
	}
	p = staged
	if d.Load == LoadLazy {
		o.gen = p
		return o
	}

	client, err := s.ensureReadyOn(ctx, p)
	if err != nil {
		if ctxErr := prepareCancelCause(ctx, s.ctx); ctxErr != nil {
			s.discardGeneration(p)
			p = nil
			o.setupErr = fmt.Errorf("prepare canceled: %w", ctxErr)
			return o
		}
		if isLoadTimeout(err) || p.isTimeoutQuarantined() {
			// ADR-0022: do not discard the generation or its armed timeout-
			// quarantine recovery timer, and do not mark it EXCLUDED; Commit
			// publishes it as DEAD(recoverable) so probes can recover it.
			o.gen = p
			o.timeoutErr = err
			return o
		}
		s.discardGeneration(p)
		p = nil
		o.loadErr = err
		return o
	}
	if err := s.warmupChecked(ctx, p, client); err != nil {
		if ctxErr := prepareCancelCause(ctx, s.ctx); ctxErr != nil {
			s.discardGeneration(p)
			p = nil
			o.setupErr = fmt.Errorf("prepare canceled: %w", ctxErr)
			return o
		}
		if isLoadTimeout(err) {
			// Timeout-class warmup failure (host load): keep the READY
			// generation (boot warmup is warn-only) instead of excluding it.
			o.gen = p
			o.timeoutErr = fmt.Errorf("warmup: %w", err)
			return o
		}
		s.discardGeneration(p)
		p = nil
		o.loadErr = fmt.Errorf("warmup: %w", err)
		return o
	}
	if ctxErr := prepareCancelCause(ctx, s.ctx); ctxErr != nil {
		s.discardGeneration(p)
		p = nil
		o.setupErr = fmt.Errorf("prepare canceled: %w", ctxErr)
		return o
	}
	o.gen = p
	return o
}

func prepareCancelCause(ctx, supCtx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if supCtx != nil {
		if err := supCtx.Err(); err != nil {
			return ErrSupervisorClosed
		}
	}
	return nil
}

func validateEngineBinary(d DesiredEngine) error {
	path := d.Binary.ExecPath()
	if path == "" {
		return fmt.Errorf("no binary found for engine %q", d.Name)
	}
	fi, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("binary %q for engine %q: %w", path, d.Name, err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("binary %q for engine %q is not a regular file", path, d.Name)
	}
	if fi.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("binary %q for engine %q is not executable", path, d.Name)
	}
	return nil
}

// newStagedGeneration allocates the per-generation 0700 runtime directory,
// stages ConfigBytes as a 0600 file, constructs the generation and starts its
// manager. It registers the generation for shutdown kill coverage and shared
// runtime cleanup. The manager is started under the supervisor lifetime ctx;
// Retire/discard cancels it independently.
func (s *Supervisor) newStagedGeneration(d DesiredEngine) (*enginePlugin, error) {
	genDir, err := os.MkdirTemp(s.runtimePluginDir, "g-")
	if err != nil {
		return nil, fmt.Errorf("engine %q: create generation dir: %w", d.Name, err)
	}
	if err := mkdirPrivate(genDir); err != nil {
		_ = os.RemoveAll(genDir)
		return nil, fmt.Errorf("engine %q: generation dir %s: %w", d.Name, genDir, err)
	}
	s.socketDirs.add(genDir)
	cleanupDir := func() {
		s.socketDirs.removePrefix(genDir)
		_ = os.RemoveAll(genDir)
	}

	effectiveConfigPath := ""
	if d.ConfigBytes != nil {
		effectiveConfigPath = filepath.Join(genDir, "engine.toml")
		if err := writeStagedConfig(effectiveConfigPath, d.ConfigBytes); err != nil {
			cleanupDir()
			return nil, fmt.Errorf("engine %q: stage config: %w", d.Name, err)
		}
	}

	p := newEnginePlugin(d.Binary, d.Load, effectiveConfigPath, s.cfg, &s.wg)
	p.owner = s
	s.applyCurrentRecoveryPolicy(p)
	p.logicalConfigPath = d.ConfigPath
	p.strict = d.Validate == ValidateModeStrict
	p.fingerprint = d.Fingerprint
	p.outputModule = d.OutputModule
	p.genDir = genDir
	p.runtimePluginDir = genDir
	p.socketDirs = s.socketDirs
	p.shutdownInfo = s.shutdownInfo
	p.launcher = s.launcher

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		cleanupDir()
		return nil, ErrSupervisorClosed
	}
	if s.generations == nil {
		s.generations = make(map[*enginePlugin]struct{})
	}
	s.generations[p] = struct{}{}
	s.mu.Unlock()

	if err := s.startManager(p, s.ctx); err != nil {
		s.mu.Lock()
		delete(s.generations, p)
		s.mu.Unlock()
		cleanupDir()
		return nil, err
	}
	return p, nil
}

func writeStagedConfig(path string, data []byte) error {
	f, err := os.OpenFile(path,
		os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return err
	}
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(path)
	}
	if err := f.Chmod(0o600); err != nil {
		cleanup()
		return err
	}
	if _, err := f.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

// newExcludedMarker creates a resource-free EXCLUDED placeholder for a
// validate=warn hard prepare failure. It has no manager, no process, no sockets and
// no staged config; Commit swaps it into the current map so the name is hidden
// from Engines() and reported EXCLUDED in status until the next retry.
func (s *Supervisor) newExcludedMarker(d DesiredEngine, cause error) *enginePlugin {
	p := newEnginePlugin(d.Binary, d.Load, "", s.cfg, nil)
	p.owner = s
	s.applyCurrentRecoveryPolicy(p)
	p.logicalConfigPath = d.ConfigPath
	p.strict = d.Validate == ValidateModeStrict
	p.fingerprint = d.Fingerprint
	p.outputModule = d.OutputModule
	p.marker = true
	p.mu.Lock()
	p.state = StateExcluded
	p.lastErr = cause
	p.mu.Unlock()
	return p
}

// Commit atomically swaps the current engine map and immutable directory
// snapshot with the prepared result. It performs no fallible I/O: all staging
// is done. Kept generations remain untouched (state, catalog, recovery timers
// preserved); removed/replaced old generations are marked retiring and moved to
// the returned Retired set. If the supervisor has begun shutdown, nothing is
// committed and the staged generations are returned for cleanup.
//
// Commit is the background-context convenience wrapper around CommitContext.
// Callers that perform multi-component swaps or must distinguish a closed
// supervisor from a successful commit should use CommitContext.
func (s *Supervisor) Commit(prep *Prepared) *Retired {
	retired, _ := s.CommitContext(context.Background(), prep)
	return retired
}

// CommitContext atomically publishes a prepared reconcile if the supervisor is
// open and ctx is still live. Cancellation before the swap returns ctx.Err()
// without marking prep committed, so the caller's deferred Prepared.Discard
// cleans up every staged generation and no live snapshot changes. A supervisor
// that has begun shutdown returns ErrSupervisorClosed together with the staged
// generations in Retired for cleanup; nothing is published and the caller must
// treat the commit as failed and leave its own snapshots unchanged.
func (s *Supervisor) CommitContext(ctx context.Context, prep *Prepared) (*Retired, error) {
	if s == nil || prep == nil {
		return &Retired{}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return &Retired{}, err
	}
	prep.mu.Lock()
	if prep.committed {
		prep.mu.Unlock()
		return &Retired{}, nil
	}
	if prep.owner != nil && prep.owner != s {
		prep.mu.Unlock()
		return &Retired{}, errors.New("enginehost: prepared result belongs to another supervisor")
	}
	staged := prep.staged
	removed := prep.removed
	keepDesired := prep.keepDesired

	s.publishMu.Lock()
	s.mu.Lock()
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		s.publishMu.Unlock()
		prep.mu.Unlock()
		return &Retired{}, err
	}
	if s.closed {
		prep.committed = true
		// Do not publish staged generations after shutdown began; hand them to
		// the caller as Retired so it can clean them up (managers are already
		// cancelled through s.ctx).
		var leftover []*enginePlugin
		for _, p := range staged {
			if p != nil && !p.marker {
				leftover = append(leftover, p)
			}
		}
		s.mu.Unlock()
		s.publishMu.Unlock()
		prep.mu.Unlock()
		return &Retired{gens: leftover}, ErrSupervisorClosed
	}
	prep.committed = true

	next := make(map[string]*enginePlugin, len(s.plugins)+len(staged))
	for name, p := range s.plugins {
		next[name] = p
	}
	seenOld := make(map[*enginePlugin]struct{})
	var retiring []*enginePlugin
	collectOld := func(name string) {
		old := next[name]
		if old == nil {
			return
		}
		delete(next, name)
		if old.marker {
			return
		}
		if _, dup := seenOld[old]; dup {
			return
		}
		seenOld[old] = struct{}{}
		old.markRetiring()
		if s.retired == nil {
			s.retired = make(map[*enginePlugin]struct{})
		}
		s.retired[old] = struct{}{}
		retiring = append(retiring, old)
	}
	for _, name := range removed {
		collectOld(name)
	}
	for name := range staged {
		collectOld(name)
	}
	for name, p := range staged {
		if p == nil {
			continue
		}
		next[name] = p
	}
	for name, d := range keepDesired {
		if p := next[name]; p != nil && !p.marker {
			p.setOutputModule(d.OutputModule)
		}
	}

	s.plugins = next
	s.snapshot = newDirectorySnapshot(s, next)
	s.mu.Unlock()
	// Staged generations became current at the swap; publish their state
	// gauges now that they are no longer suppressed. The publish lock stays
	// held across swap + publication so no superseded generation's in-flight
	// state update can land between them.
	for _, p := range staged {
		if p != nil {
			p.publishCurrentStateSnapshot()
		}
	}
	s.publishMu.Unlock()
	prep.mu.Unlock()

	return &Retired{gens: retiring}, nil
}

// Retire drains and stops retired generations in the background under the
// supervisor WaitGroup. For each generation it marks it retiring (new
// acquisitions fail with ErrEngineRetired), waits for active Synthesize
// streams to reach zero or reloadDrainGrace (5s), then cancels the generation
// manager (bounded Shutdown RPC + kill owned process group), removes its
// per-generation socket dirs and staged config/temp dir, and drops retirement
// tracking. Daemon shutdown cancels the drain wait and is joined by Shutdown.
//
// Race note: a dispatcher worker may hold the old *Client obtained from
// EnsureReady just before Commit but not have called Synthesize yet. Tracking
// starts at Synthesize; Retire may therefore stop the process first and that
// first RPC fails with a normal engine/stream error (never a daemon crash).
func (s *Supervisor) Retire(ctx context.Context, r *Retired) {
	if s == nil || r == nil || len(r.gens) == 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	r.once.Do(func() {
		for _, p := range r.gens {
			if p == nil || p.marker {
				continue
			}
			p.markRetiring()
			s.mu.Lock()
			closed := s.closed
			if !closed {
				s.wg.Add(1)
			}
			s.mu.Unlock()
			if closed {
				// Shutdown already returned or is joining managers: do the
				// bounded cleanup synchronously without adding to the closed
				// WaitGroup.
				s.retireGeneration(ctx, p)
				continue
			}
			safego.Go(p.log, "plugin.retire", func() {
				defer s.wg.Done()
				s.retireGeneration(ctx, p)
			})
		}
	})
}

func (s *Supervisor) retireGeneration(ctx context.Context, p *enginePlugin) {
	p.markRetiring()
	drained := p.tracker.waitZero(ctx, s.ctx, reloadDrainGrace)
	if !drained && ctx.Err() == nil && (s.ctx == nil || s.ctx.Err() == nil) {
		p.log.Warn("retired engine drain grace expired with active streams; stopping generation",
			"grace", reloadDrainGrace, "active", p.tracker.activeCount())
	}
	p.cancelManager()
	if !waitManagerDone(p, s.teardownBudget()) {
		p.log.Warn("retired engine manager did not stop within budget; forcing process group kill",
			"budget", s.teardownBudget())
	}
	// Defensive: the manager teardown normally kills the owned process group;
	// force it if teardown timed out or no manager was running.
	p.killAndClearPID()
	s.releaseGenerationResources(p)
}

// discardGeneration stops an uncommitted staged generation (prepare failure,
// warn exclusion, strict abort) and waits boundedly for its manager to exit
// before removing its resources.
func (s *Supervisor) discardGeneration(p *enginePlugin) {
	if p == nil {
		return
	}
	p.markRetiring()
	p.cancelManager()
	if !waitManagerDone(p, s.teardownBudget()) {
		p.log.Warn("staged engine manager did not stop within budget; forcing process group kill",
			"budget", s.teardownBudget())
	}
	p.killAndClearPID()
	s.releaseGenerationResources(p)
}

func (s *Supervisor) teardownBudget() time.Duration {
	// A manager teardown is bounded by one Shutdown RPC and one bounded Kill,
	// plus a small margin for goroutine scheduling and launcher cleanup.
	rpc := s.cfg.ShutdownRPCTimeout
	if rpc <= 0 {
		rpc = 3 * time.Second
	}
	kill := s.cfg.KillTimeout
	if kill <= 0 {
		kill = 3 * time.Second
	}
	return rpc + kill + 2*time.Second
}

func waitManagerDone(p *enginePlugin, budget time.Duration) bool {
	started, done := p.managerInfo()
	if !started || done == nil {
		return true
	}
	if budget <= 0 {
		select {
		case <-done:
			return true
		default:
			return false
		}
	}
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// releaseGenerationResources removes a generation's socket dirs, staged
// config/temp generation dir, and shutdown/retirement tracking. Idempotent.
func (s *Supervisor) releaseGenerationResources(p *enginePlugin) {
	if p == nil {
		return
	}
	if p.genDir != "" {
		if p.socketDirs != nil {
			p.socketDirs.removePrefix(p.genDir)
		}
		if p.ownSocketDirs != nil {
			_ = p.ownSocketDirs.take() // all nested under genDir; drain tracker
		}
		_ = os.RemoveAll(p.genDir)
	} else if p.ownSocketDirs != nil {
		dirs := p.ownSocketDirs.take()
		for _, dir := range dirs {
			if p.socketDirs != nil {
				p.socketDirs.remove(dir)
			}
			_ = os.RemoveAll(dir)
		}
	}
	s.mu.Lock()
	delete(s.retired, p)
	delete(s.generations, p)
	s.mu.Unlock()
}

// DirectorySnapshot is an immutable engine directory view pinned to the set of
// current generations at a Commit (or supervisor construction). Method results
// read each pinned generation's live cached state/catalog, so lazy spawn and
// DEAD/EXCLUDED transitions update the view without changing its membership.
// It is the plugin-side counterpart of server.EngineDirectory and the
// directory half of W5b's RuntimeSnapshot.
type DirectorySnapshot struct {
	sup     *Supervisor
	plugins map[string]*enginePlugin
}

func newDirectorySnapshot(s *Supervisor, plugins map[string]*enginePlugin) *DirectorySnapshot {
	cp := make(map[string]*enginePlugin, len(plugins))
	for name, p := range plugins {
		cp[name] = p
	}
	return &DirectorySnapshot{sup: s, plugins: cp}
}

// DirectorySnapshot returns the immutable directory view for the last Commit,
// or a fresh view over the current map for supervisors that have not
// reconciled yet (legacy Boot path). W5b stores this in its RuntimeSnapshot.
func (s *Supervisor) DirectorySnapshot() *DirectorySnapshot {
	if s == nil {
		return &DirectorySnapshot{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.snapshot != nil {
		return s.snapshot
	}
	s.snapshot = newDirectorySnapshot(s, s.plugins)
	return s.snapshot
}

// Engines returns the sorted listed engine names (current generations excluding
// EXCLUDED), matching server.EngineDirectory.Engines.
func (d *DirectorySnapshot) Engines() []string {
	if d == nil {
		return nil
	}
	names := make([]string, 0, len(d.plugins))
	for name, p := range d.plugins {
		if p == nil || p.getState() == StateExcluded {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// AllEngines returns every generation name including EXCLUDED markers, sorted.
func (d *DirectorySnapshot) AllEngines() []string {
	if d == nil {
		return nil
	}
	names := make([]string, 0, len(d.plugins))
	for name := range d.plugins {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Catalog returns the cached catalog for a pinned generation. It returns
// (nil, true) for a never-spawned lazy engine or EXCLUDED marker; ok=false for
// an unknown name.
func (d *DirectorySnapshot) Catalog(name string) (*Catalog, bool) {
	if d == nil {
		return nil, false
	}
	p, ok := d.plugins[name]
	if !ok || p == nil {
		return nil, false
	}
	return p.getCatalog(), true
}

// State returns the public lifecycle state of a pinned generation.
func (d *DirectorySnapshot) State(name string) (State, bool) {
	if d == nil {
		return 0, false
	}
	p, ok := d.plugins[name]
	if !ok || p == nil {
		return 0, false
	}
	return p.getState(), true
}

// IsExcluded reports whether the pinned generation is EXCLUDED. Unknown names
// are not excluded.
func (d *DirectorySnapshot) IsExcluded(name string) bool {
	st, ok := d.State(name)
	return ok && st == StateExcluded
}

// KickSpawn triggers a non-blocking spawn of a pinned lazy generation. A
// retiring generation returns ErrEngineRetired; an unknown name returns
// ErrUnknownEngine; DEAD/EXCLUDED are no-ops.
func (d *DirectorySnapshot) KickSpawn(name string) error {
	if d == nil || d.sup == nil {
		return fmt.Errorf("%w: %q", ErrUnknownEngine, name)
	}
	p, ok := d.plugins[name]
	if !ok || p == nil {
		return fmt.Errorf("%w: %q", ErrUnknownEngine, name)
	}
	return d.sup.kickSpawnOn(p)
}

// ClientAlive reports whether client is still the live client of the pinned
// generation for name.
func (d *DirectorySnapshot) ClientAlive(name string, client *Client) bool {
	if d == nil || client == nil {
		return false
	}
	p, ok := d.plugins[name]
	if !ok || p == nil {
		return false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return isLiveState(p.state) && p.liveEpoch != nil && p.liveEpoch.client == client
}

// EngineStatus is the status projection of one current generation for the W5b
// runtime.json writer. State uses the public State.String() vocabulary.
type EngineStatus struct {
	Name              string
	State             string
	PID               int
	ResolvedPath      string
	Load              string
	OutputModule      string
	Fingerprint       string
	LogicalConfigPath string
	StagedConfigPath  string
}

// EngineStatuses returns statuses for all current generations (including
// EXCLUDED markers), sorted by name.
func (s *Supervisor) EngineStatuses() []EngineStatus {
	if s == nil {
		return nil
	}
	return s.DirectorySnapshot().EngineStatuses()
}

// EngineStatuses returns statuses for the pinned directory view, sorted.
func (d *DirectorySnapshot) EngineStatuses() []EngineStatus {
	if d == nil {
		return nil
	}
	names := d.AllEngines()
	out := make([]EngineStatus, 0, len(names))
	for _, name := range names {
		p := d.plugins[name]
		if p == nil {
			continue
		}
		p.mu.RLock()
		st := p.state
		p.mu.RUnlock()
		out = append(out, EngineStatus{
			Name:              name,
			State:             st.String(),
			PID:               int(p.pid.Load()),
			ResolvedPath:      p.disc.ExecPath(),
			Load:              desiredLoadString(p.load),
			OutputModule:      p.getOutputModule(),
			Fingerprint:       p.fingerprint,
			LogicalConfigPath: p.logicalConfigPath,
			StagedConfigPath:  p.configPath,
		})
	}
	return out
}

// IsExcluded reports whether the named current engine is EXCLUDED. It is an
// additive convenience for callers sharing server.EngineDirectory semantics.
func (s *Supervisor) IsExcluded(name string) bool {
	if s == nil {
		return false
	}
	p, err := s.lookup(name)
	if err != nil || p == nil {
		return false
	}
	return p.getState() == StateExcluded
}
