package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"voicego/internal/safego"
	apisink "voicego/pkg/api/sink"
	apitypes "voicego/pkg/api/types"
)

// AutoOutputModule is the pseudo-sink accepted in [defaults].output_module,
// per-engine output_module overrides, and internal Request.OutputMod values.
// It resolves to the first available loaded sink in autoSinkOrder and falls
// back to the next candidate on sink open/acquire failures, sticking to the
// working sink for its source key until a SIGHUP re-probe resets the sticky
// selection. Explicit sink names never fall back.
const AutoOutputModule = "auto"

// autoSinkOrder is the fixed "auto" candidate preference order. Candidates
// absent from the dispatcher's loaded sinks map are filtered out.
var autoSinkOrder = [...]string{"pipewire", "alsa", "jack2", "null"}

// autoProbeTimeout bounds one Prober.Probe call at boot so a misbehaving
// backend cannot stall startup; the Prober contract targets <= 250 ms.
const autoProbeTimeout = 500 * time.Millisecond

// sinkRoute is the resolved sink-routing decision for one request or prewarm.
// source identifies the sticky-state owner ("defaults", "engine:<name>", or
// "request"); auto means the route resolves through the auto candidate chain.
type sinkRoute struct {
	source string
	auto   bool
	module string
}

// autoSkip records one candidate skipped by the boot probe for structured logs.
type autoSkip struct {
	Module string `json:"module"`
	Reason string `json:"reason"`
}

// buildAutoCandidates filters the fixed auto order to loaded sinks.
func buildAutoCandidates(sinks map[string]apisink.Plugin) []string {
	out := make([]string, 0, len(autoSinkOrder))
	for _, name := range autoSinkOrder {
		if _, ok := sinks[name]; ok {
			out = append(out, name)
		}
	}
	return out
}

// buildAutoCandidatesWithEndpoints expands "auto" by fixed backend-kind order
// (pipewire, alsa, jack2, null), then declaration order of configured endpoints
// within each kind (ADR-0016 §2.7). Legacy configs without endpoint metadata
// keep the old name-based order, which is identical when endpoint ID == kind.
func buildAutoCandidatesWithEndpoints(
	sinks map[string]apisink.Plugin,
	outputs map[string]apisink.Config,
	kinds map[string]string,
	order []string,
) []string {
	if len(kinds) == 0 && len(order) == 0 {
		return buildAutoCandidates(sinks)
	}
	kindOf := func(id string) string {
		if k, ok := kinds[id]; ok && k != "" {
			return k
		}
		if cfg, ok := outputs[id]; ok && cfg.Name != "" {
			return cfg.Name
		}
		return id
	}
	ordered := make([]string, 0, len(sinks))
	seen := make(map[string]struct{}, len(sinks))
	for _, id := range order {
		if _, ok := sinks[id]; !ok {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ordered = append(ordered, id)
	}
	// Any loaded endpoint absent from EndpointOrder (e.g. direct New callers)
	// is appended deterministically so it still participates in "auto".
	var rest []string
	for id := range sinks {
		if _, ok := seen[id]; !ok {
			rest = append(rest, id)
		}
	}
	sort.Strings(rest)
	ordered = append(ordered, rest...)
	out := make([]string, 0, len(ordered))
	for _, kind := range autoSinkOrder {
		for _, id := range ordered {
			if kindOf(id) == kind {
				out = append(out, id)
			}
		}
	}
	// Unknown backend kinds (not in the fixed order) are omitted, matching the
	// legacy filter-to-loaded-candidates behavior.
	return out
}

// resolveSinkRoute applies the normative precedence:
//
//	Request.OutputMod > engine override for the effective engine > [defaults]
//
// It returns an error when no module is configured or a referenced name is not
// loaded.
func (d *Dispatcher) resolveSinkRoute(engine, requestOverride string) (sinkRoute, error) {
	snap := d.snapshot()
	var spec, source string
	if requestOverride != "" {
		spec = requestOverride
		source = "request"
	} else {
		if engine != "" {
			if ov, ok := snap.engineOutputs[engine]; ok && ov != "" {
				spec = ov
				source = "engine:" + engine
			}
		}
		if spec == "" {
			spec = snap.defaults.OutputModule
			source = "defaults"
		}
	}
	if spec == "" {
		return sinkRoute{}, errors.New("dispatch: no output module configured")
	}
	if spec == AutoOutputModule {
		if len(d.autoCandidates) == 0 {
			return sinkRoute{}, errors.New("dispatch: output module \"auto\" has no loaded candidate sinks")
		}
		return sinkRoute{source: source, auto: true}, nil
	}
	if _, ok := d.sinks[spec]; !ok {
		return sinkRoute{}, fmt.Errorf("dispatch: unknown output module %q", spec)
	}
	return sinkRoute{source: source, module: spec}, nil
}

// routeChain returns the ordered candidate list for route. Explicit routes
// have exactly one candidate; auto routes start at the sticky choice for their
// source key (when set) followed by the remaining candidates in fixed order.
func (d *Dispatcher) routeChain(route sinkRoute) ([]string, error) {
	if !route.auto {
		if route.module == "" {
			return nil, errors.New("dispatch: empty output module")
		}
		return []string{route.module}, nil
	}
	if len(d.autoCandidates) == 0 {
		return nil, errors.New("dispatch: output module \"auto\" has no loaded candidate sinks")
	}
	d.stickyMu.Lock()
	sticky := d.sticky[route.source]
	d.stickyMu.Unlock()
	out := make([]string, 0, len(d.autoCandidates))
	if sticky != "" {
		for _, c := range d.autoCandidates {
			if c == sticky {
				out = append(out, c)
				break
			}
		}
	}
	for _, c := range d.autoCandidates {
		if c == sticky {
			continue
		}
		out = append(out, c)
	}
	return out, nil
}

func (d *Dispatcher) setSticky(source, module string) {
	if source == "" || module == "" {
		return
	}
	d.stickyMu.Lock()
	if d.sticky == nil {
		d.sticky = make(map[string]string)
	}
	d.sticky[source] = module
	d.stickyMu.Unlock()
}

// replaceSticky atomically replaces the sticky map with selections, dropping
// stale entries for sources that are no longer auto-configured. A nil or empty
// selections map clears all sticky choices.
func (d *Dispatcher) replaceSticky(selections map[string]string) {
	d.stickyMu.Lock()
	if len(selections) == 0 {
		d.sticky = make(map[string]string)
	} else {
		next := make(map[string]string, len(selections))
		for source, module := range selections {
			if source != "" && module != "" {
				next[source] = module
			}
		}
		d.sticky = next
	}
	d.stickyMu.Unlock()
}

// OutputCandidates returns the ordered sink candidate chain for engine and an
// optional internal request override ("" for normal requests). It is the
// shared route helper used by startup prewarm and tests.
func (d *Dispatcher) OutputCandidates(engine, requestOverride string) ([]string, error) {
	route, err := d.resolveSinkRoute(engine, requestOverride)
	if err != nil {
		return nil, err
	}
	return d.routeChain(route)
}

// autoSourceKeys returns the sorted source keys whose configured module is
// "auto": "defaults" and "engine:<name>" for every enabled engine override.
func (d *Dispatcher) autoSourceKeys() []string {
	snap := d.snapshot()
	var keys []string
	if snap.defaults.OutputModule == AutoOutputModule {
		keys = append(keys, "defaults")
	}
	engines := make([]string, 0, len(snap.engineOutputs))
	for name, mod := range snap.engineOutputs {
		if mod == AutoOutputModule {
			engines = append(engines, name)
		}
	}
	sort.Strings(engines)
	for _, name := range engines {
		keys = append(keys, "engine:"+name)
	}
	return keys
}

// ProbeAutoSinks runs the boot-time probe for every auto-configured source
// (defaults and enabled engine overrides). Candidates are probed at most once
// each across all sources. The first available candidate in auto order becomes
// that source's initial sticky choice; if every candidate fails, the first
// candidate is kept as the initial choice and a WARN is logged so boot never
// fails on a transient audio outage. Probe never opens a stream/device.
func (d *Dispatcher) ProbeAutoSinks(ctx context.Context) {
	d.probeAutoSinks(ctx, false)
}

// ReprobeAutoSinks re-evaluates auto candidate availability on SIGHUP. Every
// auto-configured source is probed from the fixed candidate order (ignoring
// the previous sticky choice, so a newly available preferred sink can win),
// and the sticky map is atomically replaced with the new selections. Only
// currently loaded candidates are probed; the output endpoint set itself
// remains restart-required. Active leases are untouched: the new selection
// applies to the next route resolution, never mid-utterance. Probe never opens
// a stream/device.
func (d *Dispatcher) ReprobeAutoSinks(ctx context.Context) {
	d.probeAutoSinks(ctx, true)
}

func (d *Dispatcher) probeAutoSinks(ctx context.Context, replaceSticky bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	sources := d.autoSourceKeys()
	candidates := d.autoCandidates
	if len(sources) == 0 || len(candidates) == 0 {
		if replaceSticky {
			d.replaceSticky(nil)
		}
		return
	}
	type probeResult struct {
		err error
	}
	cache := make(map[string]probeResult, len(candidates))
	selections := make(map[string]string, len(sources))
	for _, source := range sources {
		var selected string
		skipped := make([]autoSkip, 0, len(candidates))
		for _, module := range candidates {
			res, ok := cache[module]
			if !ok {
				res = probeResult{err: d.probeSink(ctx, module)}
				cache[module] = res
			}
			if res.err == nil {
				selected = module
				break
			}
			skipped = append(skipped, autoSkip{Module: module, Reason: res.err.Error()})
		}
		if selected == "" {
			selected = candidates[0]
			if replaceSticky {
				selections[source] = selected
			} else {
				d.setSticky(source, selected)
			}
			d.logger.Warn("voicegod: output module auto probe failed; using first candidate",
				slog.String("source", source),
				slog.String("selected", selected),
				slog.Any("skipped", skipped))
			continue
		}
		if replaceSticky {
			selections[source] = selected
		} else {
			d.setSticky(source, selected)
		}
		d.logger.Info("voicegod: output module auto resolved",
			slog.String("source", source),
			slog.String("selected", selected),
			slog.Any("skipped", skipped))
	}
	if replaceSticky {
		d.replaceSticky(selections)
	}
}

// probeSink asks an optional apisink.Prober whether module is available. A
// sink without Prober is treated as available; panics are contained as probe
// failures.
func (d *Dispatcher) probeSink(ctx context.Context, module string) (err error) {
	p := d.sinks[module]
	if p == nil {
		return errors.New("sink plugin missing")
	}
	prober, ok := p.(apisink.Prober)
	if !ok {
		return nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, autoProbeTimeout)
	defer cancel()
	defer safego.Recover(d.logger, "dispatch.sink_probe", func(v any) {
		err = fmt.Errorf("probe panic: %v", v)
	})
	return prober.Probe(probeCtx)
}

// recordFallback logs one auto fallback transition and increments the
// voicegod_sink_fallbacks_total{from,to} counter.
func (d *Dispatcher) recordFallback(log *slog.Logger, from, to string, err error) {
	if log == nil {
		log = d.logger
	}
	if d.metrics != nil {
		d.metrics.SinkFallback(from, to)
	}
	errStr := ""
	if err != nil {
		errStr = err.Error()
	}
	log.Warn("voicegod: output module fallback",
		slog.String("from", from),
		slog.String("to", to),
		slog.String("err", errStr))
}

// PrewarmSinkForEngine resolves the sink route for engine (with an optional
// internal request override) and tries the candidate chain in order, opening
// and retaining the first sink that succeeds. It records per-attempt
// sink_open/sink_opens metrics through the arbiter, logs one fallback WARN per
// transition, and sets the sticky choice on success. "auto" prewarm follows
// the same no-fallback rules as request-time acquisition (ADR-0010): context
// cancellation/deadline, ErrShutdown, ErrSinkStuck and format mismatch return
// immediately instead of trying a lower-priority device. Explicit named sinks
// behave exactly like PrewarmSink (single candidate, no fallback); PrewarmSink
// itself remains available for callers that name a module directly.
func (d *Dispatcher) PrewarmSinkForEngine(ctx context.Context, engine, requestOverride string, pcm apitypes.PCMFormat) (string, error) {
	if ctx == nil {
		return "", errors.New("dispatch: PrewarmSinkForEngine: nil ctx")
	}
	select {
	case <-d.shutdownCh:
		return "", ErrShutdown
	default:
	}
	route, err := d.resolveSinkRoute(engine, requestOverride)
	if err != nil {
		return "", err
	}
	chain, err := d.routeChain(route)
	if err != nil {
		return "", err
	}
	var candErrs []error
	for i, module := range chain {
		a, aerr := d.outputOwner(module)
		if aerr != nil {
			if !route.auto {
				return "", aerr
			}
			candErrs = append(candErrs, fmt.Errorf("%s: %w", module, aerr))
			if i+1 < len(chain) {
				d.recordFallback(d.logger, module, chain[i+1], aerr)
			}
			continue
		}
		err := a.Prewarm(ctx, module, pcm)
		if err == nil {
			if route.auto {
				d.setSticky(route.source, module)
			}
			return module, nil
		}
		if !route.auto {
			return "", err
		}
		if prewarmFallbackForbidden(ctx, err) {
			return "", err
		}
		candErrs = append(candErrs, fmt.Errorf("%s: %w", module, err))
		if i+1 < len(chain) {
			d.recordFallback(d.logger, module, chain[i+1], err)
		}
	}
	if len(candErrs) == 0 {
		return "", errors.New("dispatch: PrewarmSinkForEngine: no output candidates")
	}
	if len(candErrs) == 1 {
		return "", candErrs[0]
	}
	return "", errors.Join(candErrs...)
}

// prewarmFallbackForbidden mirrors the request-time acquireLease rules: an
// auto prewarm must not mask cancellation/deadline, shutdown, a stuck sink
// (wedge diagnostics), or an engine/sink format mismatch by silently moving
// to a lower-priority candidate.
func prewarmFallbackForbidden(ctx context.Context, err error) bool {
	if ctx != nil && ctx.Err() != nil {
		return true
	}
	return errors.Is(err, ErrShutdown) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, ErrSinkStuck) ||
		errors.Is(err, errFormatMismatchInternal) ||
		errors.Is(err, ErrFormatMismatch)
}
