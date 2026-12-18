package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"voicego/internal/metrics"
	"voicego/internal/safego"
	apisink "voicego/pkg/api/sink"
	"voicego/pkg/api/types"
)

// sinkCache holds at most one OPENED pkg/api/sink.Plugin per output module
// name. Output modules are a process-wide resource (libasound, libjack each
// expect one open handle per backend per process); the cache opens the module
// ONCE, at the first opener's PCM format (which fixes the device handle's
// channel count + sample encoding, and — for a sink that is NOT
// StreamConfigurable — its sample rate too).
//
// Variant C rate handling (4.5): the channel count and sample encoding are
// pinned per module (all current engines are mono S16LE). The INPUT SAMPLE
// RATE is NOT pinned when the opened sink reports SupportsStreamConfigurable():
// such a sink resamples each utterance from the per-stream input rate (carried
// on each AudioChunk.Format) to its fixed device/output rate, so a
// heterogeneous-rate engine reuses the same open handle — no reopen. When the
// sink is NOT StreamConfigurable, the rate stays Open-pinned and a subsequent
// different-rate request is rejected via errFormatMismatchInternal (the Phase 2
// behaviour, preserved for any backend that cannot retune its input rate).
//
// Lifecycle: each module is closed, opening or open. An Open runs on
// its own goroutine under the server-lifetime context and its failure is
// remembered only until a short exponential backoff elapses, so a device that
// is missing or busy at first use (PipeWire not up yet) is retried instead of
// failing every SPEAK until restart. A sink that fails at runtime is dropped
// with invalidate and reopened by the next getOrOpen.
//
// Concurrency: all entry state is guarded by mu. The pkg/api/sink methods are
// not safe for concurrent callers, but the dispatcher drives each opened sink
// from a single triple worker at a time (per-(module) serialised by the one
// open handle), matching the contract.
type sinkCache struct {
	plugins map[string]apisink.Plugin
	configs map[string]apisink.Config

	// factory builds a fresh unopened sink for a module. pkg/api/sink.Plugin is
	// a single-use handle (Open -> Write* -> Close), so reopening after a
	// device loss needs a new instance. nil means "reuse the configured
	// instance" (Close, then Open again), which only works for plugins that
	// tolerate it, and after an Open timeout would reuse an instance the abandoned
	// Open still holds, so it is for test fakes only; production wires the real factory.
	factory func(module string) (apisink.Plugin, error)

	// ctx is the server-lifetime context (the dispatcher's rootCtx) every
	// Open runs under. It must never be a per-request context: a STOP during
	// the first open would otherwise cancel the open and poison the cache.
	ctx context.Context

	// backoff returns how long after the nth consecutive failed open (n >= 1)
	// the next open attempt is allowed. openTimeout bounds one Open call.
	backoff     func(failures int) time.Duration
	openTimeout time.Duration
	lateGrace   time.Duration // see lateOpenGrace

	// logger logs the achieved-params line at INFO (and the rate-mismatch
	// warning at WARN) on first open per module. See DESIGN_PHASE2.md §1.3.
	logger *slog.Logger

	// metrics records open outcomes; nil-safe.
	metrics *metrics.Registry

	mu      sync.Mutex
	entries map[string]*sinkEntry
	closed  bool
}

// sinkEntry is the lifecycle state of one output module: closed (s == nil),
// opening (attempt != nil) or open (s != nil). A failed open is NOT cached
// forever: it records lastErr and a nextTry deadline and a later call retries.
// All fields are guarded by sinkCache.mu.
type sinkEntry struct {
	s                  apisink.Plugin
	format             types.PCMFormat
	achieved           apisink.AchievedParams
	streamConfigurable bool // the opened sink resamples per stream (Variant C)

	attempt   *openAttempt  // non-nil while an open is in flight
	lateOpens int           // timed-out Opens still running in the background
	lateAt    time.Time     // when the newest was abandoned; after lateOpenGrace one more attempt is allowed
	closing   chan struct{} // closed when the most recently dropped handle has finished Close
	used      bool          // the configured plugin instance has been handed to Open
	failures  int           // consecutive failed opens
	nextTry   time.Time     // no new open before this instant
	lastErr   error
}

// openAttempt is one in-flight Open. Waiters block on done and then read err.
type openAttempt struct {
	done chan struct{}
	err  error
}

const (
	defaultSinkOpenTimeout = 1500 * time.Millisecond // see Config.SinkOpenTimeout
	sinkBackoffBase        = 100 * time.Millisecond
	sinkBackoffMax         = 2 * time.Second
	maxLateOpens           = 2                      // cap on abandoned Opens in flight per module
	lateOpenGrace          = 30 * time.Second       // max time an abandoned Open blocks new attempts
	sinkCloseWait          = 500 * time.Millisecond // max wait for a dropped handle to close before reopening
)

// defaultSinkBackoff doubles from 100 ms up to 2 s.
func defaultSinkBackoff(failures int) time.Duration {
	d := sinkBackoffBase
	for i := 1; i < failures && d < sinkBackoffMax; i++ {
		d *= 2
	}
	return min(d, sinkBackoffMax)
}

// errFormatMismatchInternal flags a cache hit where the requested PCMFormat is
// incompatible with the format the sink was first opened with. Channel count
// and sample encoding must always match. The sample RATE must match too UNLESS
// the opened sink is StreamConfigurable (Variant C: such a sink resamples per
// stream, so a differing input rate is accepted). Wrapped into ErrFormatMismatch
// at the worker.
var errFormatMismatchInternal = errors.New("dispatch: sink cache format pinned")

func newSinkCache(ctx context.Context, plugins map[string]apisink.Plugin, configs map[string]apisink.Config, logger *slog.Logger) *sinkCache {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &sinkCache{
		plugins:     plugins,
		configs:     configs,
		ctx:         ctx,
		backoff:     defaultSinkBackoff,
		openTimeout: defaultSinkOpenTimeout,
		lateGrace:   lateOpenGrace,
		logger:      logger,
		entries:     make(map[string]*sinkEntry),
	}
}

// getOrOpen returns the cached opened sink for module, opening it with pcm when
// there is none. Subsequent calls with the same module return the same sink
// when pcm is COMPATIBLE with the format the sink was first opened with: the
// channel count and sample encoding must always match, and the sample rate must
// match too UNLESS the opened sink is StreamConfigurable (Variant C — it
// resamples per stream, so a differing input rate is accepted). An incompatible
// format returns errFormatMismatchInternal.
//
// The Open itself runs on its own goroutine under the server-lifetime context,
// so cancelling ctx (a STOP) only abandons the wait, never the open. A failed
// open is remembered only until its backoff elapses; calls inside the backoff
// window fail fast with the last error, later calls retry.
//
// Returns ErrShutdown if closeAll has already been called.
func (c *sinkCache) getOrOpen(ctx context.Context, module string, pcm types.PCMFormat) (apisink.Plugin, error) {
	if module == "" {
		return nil, errors.New("dispatch: empty output module")
	}
	if _, ok := c.plugins[module]; !ok {
		return nil, fmt.Errorf("dispatch: unknown output module %q", module)
	}
	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return nil, ErrShutdown
		}
		e, ok := c.entries[module]
		if !ok {
			e = &sinkEntry{}
			c.entries[module] = e
		}
		switch {
		case e.s != nil:
			s, format, sc := e.s, e.format, e.streamConfigurable
			c.mu.Unlock()
			// Channel count and sample encoding are pinned for the sink's life
			// and must always match. The sample rate must also match UNLESS the
			// sink is StreamConfigurable, in which case it resamples per stream
			// and the differing rate is accepted (the sink reads it off each
			// AudioChunk.Format).
			if format.Channels != pcm.Channels ||
				format.SampleFormat != pcm.SampleFormat ||
				!(format.SampleRate == pcm.SampleRate || sc) {
				return nil, fmt.Errorf("%w: %q opened as %+v, requested %+v (stream_configurable=%t)",
					errFormatMismatchInternal, module, format, pcm, sc)
			}
			return s, nil
		case e.attempt != nil:
			a := e.attempt
			c.mu.Unlock()
			select {
			case <-a.done:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if a.err != nil {
				return nil, a.err
			}
			// Opened: loop to take the normal path (and format check).
		default:
			if e.lateOpens >= maxLateOpens || (e.lateOpens > 0 && time.Since(e.lateAt) < c.lateGrace) {
				// Abandoned Opens have not returned yet (the device is still
				// down and the backend is blocked in them). Each one pins a
				// goroutine and an OS thread, so do not start another until
				// one returns (hard cap maxLateOpens, one more after the grace).
				var err error
				if e.lastErr != nil {
					err = fmt.Errorf("%w (previous open attempt still pending)", e.lastErr)
				} else {
					err = fmt.Errorf("dispatch: open sink %q: previous open attempt still pending", module)
				}
				c.mu.Unlock()
				return nil, err
			}
			if wait := time.Until(e.nextTry); wait > 0 {
				err := fmt.Errorf("%w (next open attempt in %s)", e.lastErr, wait.Round(time.Millisecond))
				c.mu.Unlock()
				return nil, err
			}
			a := &openAttempt{done: make(chan struct{})}
			e.attempt = a
			plugin, err := c.pluginForAttempt(module, e)
			closing := e.closing
			e.closing = nil
			c.mu.Unlock()
			if err != nil {
				c.finishAttempt(module, e, a, nil, pcm, apisink.Config{}, err)
				continue
			}
			go c.runOpen(module, e, a, plugin, pcm, closing)
		}
	}
}

// pluginForAttempt picks the plugin instance for the next Open. The configured
// instance serves the first attempt; later attempts use the factory (a fresh
// instance) or, without one, the same instance again. Called with c.mu held.
func (c *sinkCache) pluginForAttempt(module string, e *sinkEntry) (apisink.Plugin, error) {
	if !e.used || c.factory == nil {
		e.used = true
		return c.plugins[module], nil
	}
	p, err := c.factory(module)
	if err != nil {
		return nil, fmt.Errorf("dispatch: rebuild sink %q: %w", module, err)
	}
	return p, nil
}

// runOpen performs one Open attempt on its own goroutine.
func (c *sinkCache) runOpen(module string, e *sinkEntry, a *openAttempt, plugin apisink.Plugin, pcm types.PCMFormat, closing <-chan struct{}) {
	cfg, hasCfg := c.configs[module]
	if !hasCfg {
		cfg = apisink.Config{Name: module}
	}
	// The chunk's per-stream format is what the sink resamples FROM; the
	// device-open format is the configured device rate (cfg.Format). When the
	// config carries no explicit device format (the common case — the operator
	// configures only the device string), open the device at the FIRST chunk's
	// rate, exactly as Phase 2 did. A StreamConfigurable sink then resamples
	// later utterances at other rates to that same device rate.
	openCfg := cfg
	if openCfg.Format.SampleRate <= 0 {
		openCfg.Format = pcm
	}
	if openCfg.Name == "" {
		openCfg.Name = module
	}

	// Let a handle that was just dropped finish closing first (bounded), so an
	// exclusive device is not still busy when the new open starts.
	if closing != nil {
		select {
		case <-closing:
		case <-time.After(sinkCloseWait):
		case <-c.ctx.Done():
		}
	}

	// The attempt timeout is enforced here, not left to the plugin: some
	// backends (ALSA) ignore the context passed to Open. A timed-out Open is
	// abandoned and, if it ever succeeds, its handle is closed.
	ctx, cancel := context.WithTimeout(c.ctx, c.openTimeout)
	defer cancel()
	res := make(chan error, 1)
	go func() {
		defer safego.Recover(c.logger, "dispatch.sink_open", func(v any) {
			res <- fmt.Errorf("panic: %v", v)
		})
		res <- plugin.Open(ctx, openCfg)
	}()
	// owned is the handle finishAttempt may close on failure. After a timeout
	// the abandoned Open goroutine still uses the instance, so ownership moves
	// to the late-result goroutine below; closing it here would race with Open.
	owned := plugin
	var err error
	select {
	case err = <-res:
	case <-ctx.Done():
		select { // prefer a result that arrived at the same moment
		case err = <-res:
		default:
			err = fmt.Errorf("open timed out after %s: %w", c.openTimeout, ctx.Err())
			owned = nil
			c.mu.Lock()
			e.lateOpens++
			e.lateAt = time.Now()
			c.mu.Unlock()
			go func() {
				lateErr := <-res
				c.mu.Lock()
				e.lateOpens--
				c.mu.Unlock()
				if lateErr == nil {
					closeQuietly(c.logger, module, plugin)
				}
			}()
		}
	}
	c.finishAttempt(module, e, a, owned, pcm, openCfg, err)
}

// finishAttempt publishes the outcome of an Open attempt and wakes waiters.
func (c *sinkCache) finishAttempt(module string, e *sinkEntry, a *openAttempt, plugin apisink.Plugin, pcm types.PCMFormat, openCfg apisink.Config, err error) {
	var discard apisink.Plugin
	c.mu.Lock()
	e.attempt = nil
	switch {
	case err != nil:
		c.metrics.SinkOpenFail()
		e.failures++
		wait := c.backoff(e.failures)
		e.nextTry = time.Now().Add(wait)
		e.lastErr = fmt.Errorf("dispatch: open sink %q: %w", module, err)
		a.err = e.lastErr
		if c.factory != nil { // the failed instance is never reused: release it
			discard = plugin
		}
		c.logger.Warn("sink open failed",
			slog.String("module", module),
			slog.Int("failures", e.failures),
			slog.Duration("retry_in", wait),
			slog.String("err", err.Error()))
	case c.closed:
		a.err = ErrShutdown
		discard = plugin
	default:
		c.metrics.SinkOpenOK()
		e.s = plugin
		e.format = pcm
		e.failures = 0
		e.nextTry = time.Time{}
		e.lastErr = nil
		e.streamConfigurable = plugin.SupportsStreamConfigurable()
		e.achieved = plugin.Info().Achieved
	}
	achieved, sc := e.achieved, e.streamConfigurable
	c.mu.Unlock()
	// Wake waiters only after the outcome is logged, so a caller that returns
	// from getOrOpen can rely on the "sink opened" line being written.
	defer close(a.done)

	if discard != nil {
		go closeQuietly(c.logger, module, discard)
	}
	if err != nil || a.err != nil {
		return
	}
	// Per DESIGN_PHASE2.md §1.3: log the achieved-params line at INFO; warn
	// if the backend negotiated a different sample rate than requested.
	c.logger.Info("sink opened",
		slog.String("module", module),
		slog.Int("requested_rate", openCfg.Format.SampleRate),
		slog.Int("rate", achieved.SampleRate),
		slog.Int("period_frames", achieved.PeriodFrames),
		slog.Int("buffer_frames", achieved.BufferFrames),
		slog.Int("channels", achieved.Channels),
		slog.Bool("stream_configurable", sc),
		slog.Bool("backend_resample", achieved.BackendResample),
	)
	if achieved.SampleRate != 0 && achieved.SampleRate != openCfg.Format.SampleRate {
		c.logger.Warn("sink achieved rate differs from requested; backend or sink resampling",
			slog.String("module", module),
			slog.Int("requested_rate", openCfg.Format.SampleRate),
			slog.Int("achieved_rate", achieved.SampleRate),
			slog.Bool("backend_resample", achieved.BackendResample),
		)
	}
}

// invalidate drops the opened sink s of module after it failed at runtime (a
// Write/Drain error such as a device lost to a PipeWire restart or an unplug).
// The next getOrOpen reopens the device. Only the instance that failed is
// dropped: if another worker already replaced it, this is a no-op. The old
// handle is closed in the background so a wedged Close cannot stall the worker.
func (c *sinkCache) invalidate(module string, s apisink.Plugin, cause error) {
	c.mu.Lock()
	e, ok := c.entries[module]
	if c.closed || !ok || e.s != s {
		c.mu.Unlock()
		return
	}
	e.s = nil
	e.failures = 0
	e.nextTry = time.Time{} // reopen on the next SPEAK; backoff starts if that fails
	closed := make(chan struct{})
	e.closing = closed
	c.mu.Unlock()
	c.logger.Warn("sink failed; will reopen on next use",
		slog.String("module", module), slog.String("err", cause.Error()))
	go func() {
		defer close(closed)
		closeQuietly(c.logger, module, s)
	}()
}

// closeQuietly closes a discarded sink, containing panics and logging errors.
func closeQuietly(logger *slog.Logger, module string, s apisink.Plugin) {
	defer safego.Recover(logger, "dispatch.sink_close", nil)
	if err := s.Close(); err != nil {
		logger.Debug("discarded sink close", slog.String("module", module), slog.String("err", err.Error()))
	}
}

// prewarm opens (or no-ops if already cached) the sink for module at the given
// pcm format, populating the same cache getOrOpen uses on the hot path. Returns
// the wrapped open error on failure. Idempotent: a second prewarm — or a
// subsequent getOrOpen — for the same module reuses the entry's sync.Once and
// does NOT re-open the backend.
func (c *sinkCache) prewarm(ctx context.Context, module string, pcm types.PCMFormat) error {
	_, err := c.getOrOpen(ctx, module, pcm)
	return err
}

// closeAll closes every cached opened sink. Errors are joined and returned.
// Idempotent — second call returns nil.
func (c *sinkCache) closeAll() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	entries := c.entries
	c.entries = nil
	c.mu.Unlock()

	var errs []error
	for module, e := range entries {
		if e.s == nil { // never opened, or dropped after a failure
			continue
		}
		if err := e.s.Close(); err != nil {
			errs = append(errs, fmt.Errorf("dispatch: close sink %q: %w", module, err))
		}
	}
	return errors.Join(errs...)
}
