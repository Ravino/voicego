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
	logger.Info("metrics snapshot",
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
		slog.Uint64("engine_exclusions_total", s.EngineExclusions),
		slog.Uint64("sink_opens_ok_total", s.SinkOpensOK),
		slog.Uint64("sink_opens_fail_total", s.SinkOpensFail),
		slog.Uint64("sink_residual_cancels_total", s.SinkResidualCancels),
		slog.Uint64("sink_stuck_events_total", s.SinkStuckEvents),
		slog.Uint64("preemptions_queued_total", s.PreemptionsQueued),
		slog.Uint64("preemptions_active_total", s.PreemptionsActive),
		slog.Uint64("audio_bytes_written_total", s.AudioBytesWritten),
		slog.Int64("queue_depth", s.QueueDepth),
		slog.Uint64("queue_rejections_total", s.QueueRejections),
		slog.Float64("queue_dwell_ms_p50", durationMillis(s.QueueDwell.Quantile(0.50))),
		slog.Float64("queue_dwell_ms_p90", durationMillis(s.QueueDwell.Quantile(0.90))),
		slog.Float64("queue_dwell_ms_p99", durationMillis(s.QueueDwell.Quantile(0.99))),
		slog.Float64("queue_dwell_ms_min", durationMillis(s.QueueDwell.Min)),
		slog.Float64("queue_dwell_ms_max", durationMillis(s.QueueDwell.Max)),
		slog.Uint64("queue_dwell_count", s.QueueDwell.Count),
		slog.Float64("first_chunk_ms_p50", durationMillis(s.FirstChunk.Quantile(0.50))),
		slog.Float64("first_chunk_ms_p90", durationMillis(s.FirstChunk.Quantile(0.90))),
		slog.Float64("first_chunk_ms_p99", durationMillis(s.FirstChunk.Quantile(0.99))),
		slog.Float64("first_chunk_ms_min", durationMillis(s.FirstChunk.Min)),
		slog.Float64("first_chunk_ms_max", durationMillis(s.FirstChunk.Max)),
		slog.Uint64("first_chunk_count", s.FirstChunk.Count),
		slog.Float64("total_ms_p50", durationMillis(s.Total.Quantile(0.50))),
		slog.Float64("total_ms_p90", durationMillis(s.Total.Quantile(0.90))),
		slog.Float64("total_ms_p99", durationMillis(s.Total.Quantile(0.99))),
		slog.Float64("total_ms_min", durationMillis(s.Total.Min)),
		slog.Float64("total_ms_max", durationMillis(s.Total.Max)),
		slog.Uint64("total_count", s.Total.Count),
	)
}

func durationMillis(d time.Duration) float64 {
	return float64(d) / float64(time.Millisecond)
}
