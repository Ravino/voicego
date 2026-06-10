package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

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
// Concurrency: the entries map is guarded by mu. The first opener for a key
// takes a sync.Once-style barrier so concurrent first-time openers race only on
// map access; once an entry exists, getOrOpen is lock-light. The pkg/api/sink
// methods are not safe for concurrent callers, but the dispatcher drives each
// opened sink from a single triple worker at a time (per-(module) serialised by
// the one open handle), matching the contract.
type sinkCache struct {
	plugins map[string]apisink.Plugin
	configs map[string]apisink.Config

	// logger logs the achieved-params line at INFO (and the rate-mismatch
	// warning at WARN) on first open per module. See DESIGN_PHASE2.md §1.3.
	logger *slog.Logger

	mu      sync.Mutex
	entries map[string]*sinkEntry
	closed  bool
}

type sinkEntry struct {
	once     sync.Once
	format   types.PCMFormat
	achieved apisink.AchievedParams
	s        apisink.Plugin
	err      error

	// streamConfigurable caches whether the opened sink accepts a per-stream
	// input rate, resolved once inside once.Do via SupportsStreamConfigurable.
	// When true the cache accepts a different INPUT sample rate on subsequent
	// requests (the sink resamples per stream); when false the rate stays
	// Open-pinned and a differing rate yields errFormatMismatchInternal.
	streamConfigurable bool
}

// errFormatMismatchInternal flags a cache hit where the requested PCMFormat is
// incompatible with the format the sink was first opened with. Channel count
// and sample encoding must always match. The sample RATE must match too UNLESS
// the opened sink is StreamConfigurable (Variant C: such a sink resamples per
// stream, so a differing input rate is accepted). Wrapped into ErrFormatMismatch
// at the worker.
var errFormatMismatchInternal = errors.New("dispatch: sink cache format pinned")

func newSinkCache(plugins map[string]apisink.Plugin, configs map[string]apisink.Config, logger *slog.Logger) *sinkCache {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &sinkCache{
		plugins: plugins,
		configs: configs,
		logger:  logger,
		entries: make(map[string]*sinkEntry),
	}
}

// getOrOpen returns the cached opened sink for module, opening it with pcm on
// the first call. Subsequent calls with the same module return the same sink
// when pcm is COMPATIBLE with the format the sink was first opened with: the
// channel count and sample encoding must always match, and the sample rate must
// match too UNLESS the opened sink is StreamConfigurable (Variant C — it
// resamples per stream, so a differing input rate is accepted). An incompatible
// format returns errFormatMismatchInternal.
//
// Returns ErrShutdown if closeAll has already been called.
func (c *sinkCache) getOrOpen(ctx context.Context, module string, pcm types.PCMFormat) (apisink.Plugin, error) {
	if module == "" {
		return nil, errors.New("dispatch: empty output module")
	}
	plugin, ok := c.plugins[module]
	if !ok {
		return nil, fmt.Errorf("dispatch: unknown output module %q", module)
	}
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

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, ErrShutdown
	}
	entry, ok := c.entries[module]
	if !ok {
		entry = &sinkEntry{format: pcm}
		c.entries[module] = entry
	}
	c.mu.Unlock()

	entry.once.Do(func() {
		if err := plugin.Open(ctx, openCfg); err != nil {
			entry.err = fmt.Errorf("dispatch: open sink %q: %w", module, err)
			return
		}
		entry.s = plugin
		entry.streamConfigurable = plugin.SupportsStreamConfigurable()
		achieved := plugin.Info().Achieved
		entry.achieved = achieved
		// Per DESIGN_PHASE2.md §1.3: log the achieved-params line at INFO; warn
		// if the backend negotiated a different sample rate than requested.
		c.logger.Info("sink opened",
			slog.String("module", module),
			slog.Int("requested_rate", openCfg.Format.SampleRate),
			slog.Int("rate", achieved.SampleRate),
			slog.Int("period_frames", achieved.PeriodFrames),
			slog.Int("buffer_frames", achieved.BufferFrames),
			slog.Int("channels", achieved.Channels),
			slog.Bool("stream_configurable", entry.streamConfigurable),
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
	})
	if entry.err != nil {
		return nil, entry.err
	}
	// Channel count and sample encoding are pinned for the sink's life and must
	// always match. The sample rate must also match UNLESS the sink is
	// StreamConfigurable, in which case it resamples per stream and the
	// differing rate is accepted (the sink reads it off each AudioChunk.Format).
	rateCompatible := entry.format.SampleRate == pcm.SampleRate || entry.streamConfigurable
	if entry.format.Channels != pcm.Channels ||
		entry.format.SampleFormat != pcm.SampleFormat ||
		!rateCompatible {
		return nil, fmt.Errorf("%w: %q opened as %+v, requested %+v (stream_configurable=%t)",
			errFormatMismatchInternal, module, entry.format, pcm, entry.streamConfigurable)
	}
	return entry.s, nil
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
		if e.s == nil {
			continue
		}
		if err := e.s.Close(); err != nil {
			errs = append(errs, fmt.Errorf("dispatch: close sink %q: %w", module, err))
		}
	}
	return errors.Join(errs...)
}
