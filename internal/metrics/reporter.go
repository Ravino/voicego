package metrics

import (
	"context"
	"log/slog"
	"time"
)

// Reporter periodically emits a structured INFO log line with a metrics
// snapshot, and logs one final snapshot when its context is cancelled.
//
// Interval <= 0 disables the reporter entirely (Run returns immediately and
// logs nothing), matching the [server].metrics_interval = "0s" config knob.
type Reporter struct {
	// Metrics is the registry to snapshot. A nil registry disables reporting.
	Metrics *Registry
	// Logger receives the "metrics snapshot" INFO lines. nil discards.
	Logger *slog.Logger
	// Interval is the periodic snapshot cadence; <= 0 disables reporting.
	Interval time.Duration
}

// Run blocks until ctx is cancelled, logging one snapshot per Interval and a
// final snapshot on cancellation. Run owns a single time.Ticker and returns on
// ctx.Done, so cancelling ctx and joining Run leaks no goroutines. Periodic
// and final snapshots are emitted as one INFO line each with msg="metrics
// snapshot".
func (r *Reporter) Run(ctx context.Context) {
	if r == nil || r.Metrics == nil || r.Interval <= 0 {
		return
	}
	logger := r.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	ticker := time.NewTicker(r.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			r.Metrics.LogSnapshot(logger)
			return
		case <-ticker.C:
			r.Metrics.LogSnapshot(logger)
		}
	}
}

// LogSnapshot writes one structured INFO line (msg="metrics snapshot") with
// the registry's counters, active gauges and latency percentiles/min/max/counts
// (durations in milliseconds). A nil registry or nil logger is a no-op /
// discards respectively.
func (r *Registry) LogSnapshot(logger *slog.Logger) {
	if r == nil {
		return
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	s := r.Snapshot()
	attrs := []slog.Attr{
		slog.Uint64("sessions_connected_total", s.SessionsConnected),
		slog.Int64("sessions_active", s.SessionsActive),
		slog.Uint64("requests_accepted_speak", s.RequestsAccepted.Speak),
		slog.Uint64("requests_accepted_char", s.RequestsAccepted.Char),
		slog.Uint64("requests_accepted_key", s.RequestsAccepted.Key),
		slog.Uint64("requests_accepted_sound_icon", s.RequestsAccepted.SoundIcon),
		slog.Uint64("requests_completed_total", s.RequestsCompleted),
		slog.Uint64("requests_cancelled_total", s.RequestsCancelled),
		slog.Uint64("requests_failed_total", s.RequestsFailed.Total()),
		slog.Uint64("requests_failed_internal_total", s.RequestsFailed.Internal),
		slog.Uint64("requests_failed_engine_dead_total", s.RequestsFailed.EngineDead),
		slog.Uint64("requests_failed_engine_excluded_total", s.RequestsFailed.EngineExcluded),
		slog.Uint64("requests_failed_engine_wedge_total", s.RequestsFailed.EngineWedge),
		slog.Uint64("requests_failed_synthesize_total", s.RequestsFailed.Synthesize),
		slog.Uint64("requests_failed_sink_total", s.RequestsFailed.Sink),
		slog.Uint64("requests_failed_format_mismatch_total", s.RequestsFailed.FormatMismatch),
		slog.Uint64("engine_restarts_total", s.EngineRestarts),
		slog.Uint64("engine_restarts_ok_total", sumEngineCounts(s.EngineRestartsOK)),
		slog.Uint64("engine_restart_triggers_total", s.EngineRestartTriggers),
		slog.Uint64("engine_restart_attempts_total", sumEngineCounts(s.EngineRestartAttempts)),
		slog.Uint64("engine_crashes_total", sumEngineReasonCounts(s.EngineCrashes)),
		slog.Int64("engine_dead_count", countEngineDead(s.EngineDead)),
		slog.Uint64("engine_recovery_attempts", sumEngineCounts(s.EngineRecoveryAttempts)),
		slog.Uint64("engine_recovery_failures", sumEngineCounts(s.EngineRecoveryFailures)),
		slog.Uint64("engine_recoveries", sumEngineCounts(s.EngineRecoveries)),
		slog.Int64("engine_recovery_pending", countEnginePending(s.EngineRecoveryPending)),
		slog.Uint64("engine_kill_abandoned_total", sumEngineCounts(s.EngineKillAbandoned)),
		slog.Uint64("engine_health_starved_total", sumEngineCounts(s.EngineHealthStarved)),
		slog.Uint64("engine_health_unresponsive_total", sumEngineCounts(s.EngineHealthUnresponsive)),
		slog.Uint64("engine_timeout_failures_total", sumEngineKindCounts(s.EngineTimeoutFailures)),
		slog.String("engine_states", s.EngineStatesString()),
		slog.Uint64("engine_exclusions_total", s.EngineExclusions),
		slog.Uint64("sink_opens_ok_total", s.SinkOpensOK),
		slog.Uint64("sink_opens_fail_total", s.SinkOpensFail),
		slog.Uint64("sink_prewarm_ok_total", s.SinkPrewarmsOK),
		slog.Uint64("sink_prewarm_fail_total", s.SinkPrewarmsFail),
		slog.Uint64("sink_underruns_total", s.SinkUnderruns),
		slog.Uint64("sink_residual_cancels_total", s.SinkResidualCancels),
		slog.Uint64("sink_stuck_events_total", s.SinkStuckEvents),
		slog.Uint64("sink_device_loss_total", sumSinkDeviceLoss(s.SinkDeviceLoss)),
		slog.Uint64("preemptions_queued_total", s.PreemptionsQueued),
		slog.Uint64("preemptions_active_total", s.PreemptionsActive),
		slog.Uint64("audio_bytes_written_total", s.AudioBytesWritten),
		slog.Int64("queue_depth", s.QueueDepth),
		slog.Uint64("queue_rejections_total", s.QueueRejections),
	}
	histograms := []struct {
		prefix string
		h      HistogramSnapshot
	}{
		{"queue_dwell", s.QueueDwell},
		{"synth_start", s.SynthStart},
		{"synth_rpc", s.SynthRPC},
		{"sink_open", s.SinkOpen},
		{"sink_handoff", s.SinkHandoff},
		{"first_chunk", s.FirstChunk},
		{"total", s.Total},
		{"engine_restart_backoff", s.EngineRestartBackoff},
		{"engine_recovery_cooldown", s.EngineRecoveryCooldown},
	}
	for _, item := range histograms {
		attrs = appendLatencyAttrs(attrs, item.prefix, item.h)
	}
	logger.LogAttrs(context.Background(), slog.LevelInfo, "metrics snapshot", attrs...)
}

// appendLatencyAttrs appends the standard latency log fields for one
// histogram: p50/p90/p99/min/max/sum (milliseconds; bucket estimates for the
// quantiles), overflow observation count and total count.
func appendLatencyAttrs(attrs []slog.Attr, prefix string, h HistogramSnapshot) []slog.Attr {
	return append(attrs,
		slog.Float64(prefix+"_ms_p50", durationMillis(h.Quantile(0.50))),
		slog.Float64(prefix+"_ms_p90", durationMillis(h.Quantile(0.90))),
		slog.Float64(prefix+"_ms_p99", durationMillis(h.Quantile(0.99))),
		slog.Float64(prefix+"_ms_min", durationMillis(h.Min)),
		slog.Float64(prefix+"_ms_max", durationMillis(h.Max)),
		slog.Float64(prefix+"_ms_sum", durationMillis(h.Sum)),
		slog.Uint64(prefix+"_ms_overflow", h.Overflow),
		slog.Uint64(prefix+"_count", h.Count),
	)
}

func durationMillis(d time.Duration) float64 {
	return float64(d) / float64(time.Millisecond)
}

func sumEngineCounts(in []EngineCount) uint64 {
	var n uint64
	for _, e := range in {
		n += e.Count
	}
	return n
}

func sumEngineReasonCounts(in []EngineReasonCount) uint64 {
	var n uint64
	for _, e := range in {
		n += e.Count
	}
	return n
}

func sumEngineKindCounts(in []EngineKindCount) uint64 {
	var n uint64
	for _, e := range in {
		n += e.Count
	}
	return n
}

func countEngineDead(in []EngineDeadSample) int64 {
	var n int64
	for _, e := range in {
		if e.Dead {
			n++
		}
	}
	return n
}

func countEnginePending(in []EnginePendingSample) int64 {
	var n int64
	for _, e := range in {
		if e.Pending {
			n++
		}
	}
	return n
}

func sumSinkDeviceLoss(in []SinkDeviceLossCount) uint64 {
	var n uint64
	for _, e := range in {
		n += e.Count
	}
	return n
}
