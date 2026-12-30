package metrics

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// prometheusContentType is the Prometheus text exposition content type served
// by Registry.ServeHTTP.
const prometheusContentType = "text/plain; version=0.0.4; charset=utf-8"

// ServeHTTP exposes the registry in Prometheus text format at /metrics.
// Non-GET/HEAD methods receive 405; HEAD mirrors GET without a body.
func (r *Registry) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", prometheusContentType)
	if req.Method == http.MethodHead {
		return
	}
	_ = r.WritePrometheus(w)
}

// WritePrometheus writes the registry in Prometheus text exposition format.
// Counters and gauges keep their values; latency durations are exposed in
// seconds as histograms with fixed buckets.
func (r *Registry) WritePrometheus(w io.Writer) error {
	var b strings.Builder
	if r != nil {
		r.writePrometheus(&b)
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func (r *Registry) writePrometheus(b *strings.Builder) {
	s := r.Snapshot()

	writeHelpType(b, "voicegod_build_info", "gauge",
		"Build information for the running voicegod process.")
	if s.Build.VCSRevision != "" {
		fmt.Fprintf(b, "voicegod_build_info{version=%q,go_version=%q,goos=%q,goarch=%q,vcs_revision=%q,vcs_modified=%q} 1\n",
			s.Build.Version, s.Build.GoVersion, s.Build.GoOS, s.Build.GoArch, s.Build.VCSRevision, s.Build.VCSModified)
	} else {
		fmt.Fprintf(b, "voicegod_build_info{version=%q,go_version=%q,goos=%q,goarch=%q} 1\n",
			s.Build.Version, s.Build.GoVersion, s.Build.GoOS, s.Build.GoArch)
	}

	writeHelpType(b, "voicegod_go_goroutines", "gauge",
		"Current number of goroutines.")
	writeInt(b, "voicegod_go_goroutines", s.GoGoroutines)
	writeHelpType(b, "voicegod_go_memstats_heap_alloc_bytes", "gauge",
		"Bytes of allocated heap objects.")
	writeUint(b, "voicegod_go_memstats_heap_alloc_bytes", s.GoHeapAllocBytes)
	writeHelpType(b, "voicegod_go_gc_cycles_total", "counter",
		"Total completed garbage-collection cycles.")
	writeUint(b, "voicegod_go_gc_cycles_total", s.GoGCCyclesTotal)
	writeHelpType(b, "voicegod_process_resident_memory_bytes", "gauge",
		"Resident set size in bytes (Linux /proc/self/statm; 0 when unavailable).")
	writeUint(b, "voicegod_process_resident_memory_bytes", s.ProcessResidentMemoryBytes)

	writeHelpType(b, "voicegod_sessions_connected_total", "counter",
		"Total client sessions admitted since start.")
	writeUint(b, "voicegod_sessions_connected_total", s.SessionsConnected)

	writeHelpType(b, "voicegod_sessions_active", "gauge",
		"Currently active client sessions.")
	writeInt(b, "voicegod_sessions_active", s.SessionsActive)

	writeHelpType(b, "voicegod_requests_accepted_total", "counter",
		"Requests admitted to the dispatcher by SSIP verb.")
	fmt.Fprintf(b, "voicegod_requests_accepted_total{verb=%q} %d\n", VerbSpeak.String(), s.RequestsAccepted.Speak)
	fmt.Fprintf(b, "voicegod_requests_accepted_total{verb=%q} %d\n", VerbChar.String(), s.RequestsAccepted.Char)
	fmt.Fprintf(b, "voicegod_requests_accepted_total{verb=%q} %d\n", VerbKey.String(), s.RequestsAccepted.Key)
	fmt.Fprintf(b, "voicegod_requests_accepted_total{verb=%q} %d\n", VerbSoundIcon.String(), s.RequestsAccepted.SoundIcon)

	writeHelpType(b, "voicegod_requests_completed_total", "counter",
		"Requests that reached END.")
	writeUint(b, "voicegod_requests_completed_total", s.RequestsCompleted)

	writeHelpType(b, "voicegod_requests_cancelled_total", "counter",
		"Requests that ended cancelled (including session teardown).")
	writeUint(b, "voicegod_requests_cancelled_total", s.RequestsCancelled)

	writeHelpType(b, "voicegod_requests_failed_total", "counter",
		"Requests that ended in an error, by error class.")
	fmt.Fprintf(b, "voicegod_requests_failed_total{class=%q} %d\n", ErrorInternal.String(), s.RequestsFailed.Internal)
	fmt.Fprintf(b, "voicegod_requests_failed_total{class=%q} %d\n", ErrorEngineDead.String(), s.RequestsFailed.EngineDead)
	fmt.Fprintf(b, "voicegod_requests_failed_total{class=%q} %d\n", ErrorEngineExcluded.String(), s.RequestsFailed.EngineExcluded)
	fmt.Fprintf(b, "voicegod_requests_failed_total{class=%q} %d\n", ErrorEngineWedge.String(), s.RequestsFailed.EngineWedge)
	fmt.Fprintf(b, "voicegod_requests_failed_total{class=%q} %d\n", ErrorSynthesize.String(), s.RequestsFailed.Synthesize)
	fmt.Fprintf(b, "voicegod_requests_failed_total{class=%q} %d\n", ErrorSink.String(), s.RequestsFailed.Sink)
	fmt.Fprintf(b, "voicegod_requests_failed_total{class=%q} %d\n", ErrorFormatMismatch.String(), s.RequestsFailed.FormatMismatch)

	writeHelpType(b, "voicegod_engine_state", "gauge",
		"Engine lifecycle state (one-hot per engine; previous states set to 0).")
	for _, e := range s.EngineStates {
		v := 0
		if e.Active {
			v = 1
		}
		fmt.Fprintf(b, "voicegod_engine_state{engine=%q,state=%q} %d\n", e.Engine, e.State, v)
	}

	writeHelpType(b, "voicegod_engine_crashes_total", "counter",
		"Engine crashes by engine and bounded reason (exit|health|wedge|spawn).")
	for _, c := range s.EngineCrashes {
		fmt.Fprintf(b, "voicegod_engine_crashes_total{engine=%q,reason=%q} %d\n", c.Engine, c.Reason, c.Count)
	}

	writeHelpType(b, "voicegod_engine_restart_attempts_total", "counter",
		"Engine restart attempts scheduled after a crash, by engine.")
	for _, c := range s.EngineRestartAttempts {
		fmt.Fprintf(b, "voicegod_engine_restart_attempts_total{engine=%q} %d\n", c.Engine, c.Count)
	}

	writeHelpType(b, "voicegod_engine_restarts_total", "counter",
		"Engine restarts reaching READY after a crash, by engine; the unlabeled series is the sum.")
	writeUint(b, "voicegod_engine_restarts_total", s.EngineRestarts)
	for _, c := range s.EngineRestartsOK {
		fmt.Fprintf(b, "voicegod_engine_restarts_total{engine=%q} %d\n", c.Engine, c.Count)
	}
	writeHelpType(b, "voicegod_engine_restart_triggers_total", "counter",
		"Dispatcher wedge signals requesting an engine restart (may coalesce; not a successful restart count).")
	writeUint(b, "voicegod_engine_restart_triggers_total", s.EngineRestartTriggers)

	writeHelpType(b, "voicegod_engine_dead", "gauge",
		"1 when an engine is DEAD (recoverable or terminal); see voicegod_engine_recovery_pending. 0 otherwise.")
	for _, e := range s.EngineDead {
		v := 0
		if e.Dead {
			v = 1
		}
		fmt.Fprintf(b, "voicegod_engine_dead{engine=%q} %d\n", e.Engine, v)
	}

	writeHelpType(b, "voicegod_engine_recovery_attempts_total", "counter",
		"Engine recovery probes started, by engine.")
	for _, c := range s.EngineRecoveryAttempts {
		fmt.Fprintf(b, "voicegod_engine_recovery_attempts_total{engine=%q} %d\n", c.Engine, c.Count)
	}

	writeHelpType(b, "voicegod_engine_recovery_failures_total", "counter",
		"Engine recovery probes that failed handshake/validate/start, by engine.")
	for _, c := range s.EngineRecoveryFailures {
		fmt.Fprintf(b, "voicegod_engine_recovery_failures_total{engine=%q} %d\n", c.Engine, c.Count)
	}

	writeHelpType(b, "voicegod_engine_recoveries_total", "counter",
		"Engine recovery probes that reached READY, by engine.")
	for _, c := range s.EngineRecoveries {
		fmt.Fprintf(b, "voicegod_engine_recoveries_total{engine=%q} %d\n", c.Engine, c.Count)
	}

	writeHelpType(b, "voicegod_engine_recovery_pending", "gauge",
		"1 while an engine is DEAD and recovery is pending (quarantined or probing); 0 otherwise.")
	for _, e := range s.EngineRecoveryPending {
		v := 0
		if e.Pending {
			v = 1
		}
		fmt.Fprintf(b, "voicegod_engine_recovery_pending{engine=%q} %d\n", e.Engine, v)
	}

	writeHistogram(b, "voicegod_engine_recovery_cooldown_seconds",
		"Cooldown duration armed before each recovery probe in seconds.",
		s.EngineRecoveryCooldown)

	writeHelpType(b, "voicegod_engine_kill_abandoned_total", "counter",
		"Engine kills that exceeded the bounded timeout and escalated to process-group SIGKILL.")
	for _, c := range s.EngineKillAbandoned {
		fmt.Fprintf(b, "voicegod_engine_kill_abandoned_total{engine=%q} %d\n", c.Engine, c.Count)
	}

	writeHistogram(b, "voicegod_engine_restart_backoff_seconds",
		"Backoff duration observed before each engine respawn attempt in seconds.",
		s.EngineRestartBackoff)

	writeHelpType(b, "voicegod_engine_health_starved_total", "counter",
		"Health probe deadlines skipped because the daemon itself was scheduling-starved, by engine.")
	for _, c := range s.EngineHealthStarved {
		fmt.Fprintf(b, "voicegod_engine_health_starved_total{engine=%q} %d\n", c.Engine, c.Count)
	}

	writeHelpType(b, "voicegod_engine_health_unresponsive_total", "counter",
		"Confirmed non-starved unresponsive health events that triggered timeout quarantine, by engine.")
	for _, c := range s.EngineHealthUnresponsive {
		fmt.Fprintf(b, "voicegod_engine_health_unresponsive_total{engine=%q} %d\n", c.Engine, c.Count)
	}

	writeHelpType(b, "voicegod_engine_timeout_failures_total", "counter",
		"Timeout-class spawn/probe failures (never consuming hard budgets), by engine and kind (spawn|probe).")
	for _, c := range s.EngineTimeoutFailures {
		fmt.Fprintf(b, "voicegod_engine_timeout_failures_total{engine=%q,kind=%q} %d\n", c.Engine, c.Kind, c.Count)
	}

	writeHelpType(b, "voicegod_engine_exclusions_total", "counter",
		"Engine exclusions observed (boot or first-use validation failures).")
	writeUint(b, "voicegod_engine_exclusions_total", s.EngineExclusions)

	writeHelpType(b, "voicegod_sink_opens_total", "counter",
		"Audio sink open attempts by outcome.")
	fmt.Fprintf(b, "voicegod_sink_opens_total{result=\"ok\"} %d\n", s.SinkOpensOK)
	fmt.Fprintf(b, "voicegod_sink_opens_total{result=\"fail\"} %d\n", s.SinkOpensFail)

	writeHelpType(b, "voicegod_sink_prewarm_total", "counter",
		"Sink prewarm outcomes by result.")
	fmt.Fprintf(b, "voicegod_sink_prewarm_total{result=\"ok\"} %d\n", s.SinkPrewarmsOK)
	fmt.Fprintf(b, "voicegod_sink_prewarm_total{result=\"fail\"} %d\n", s.SinkPrewarmsFail)

	writeHelpType(b, "voicegod_sink_underruns_total", "counter",
		"Cumulative device buffer underruns/xruns reported by the active sink, by output module and backend kind; the unlabeled series is the aggregate.")
	writeUint(b, "voicegod_sink_underruns_total", s.SinkUnderruns)
	for _, c := range s.SinkUnderrunCounts {
		fmt.Fprintf(b, "voicegod_sink_underruns_total{module=%q,kind=%q} %d\n", c.Module, c.Kind, c.Count)
	}

	writeHelpType(b, "voicegod_sink_residual_cancels_total", "counter",
		"Residual sink Cancel calls issued by an output arbiter.")
	writeUint(b, "voicegod_sink_residual_cancels_total", s.SinkResidualCancels)

	writeHelpType(b, "voicegod_sink_stuck_events_total", "counter",
		"Output modules marked stuck after a device op ignored cancellation.")
	writeUint(b, "voicegod_sink_stuck_events_total", s.SinkStuckEvents)

	writeHelpType(b, "voicegod_sink_device_loss_total", "counter",
		"Asynchronous sink device-loss/reset events by module and kind (lost|reset).")
	for _, c := range s.SinkDeviceLoss {
		fmt.Fprintf(b, "voicegod_sink_device_loss_total{module=%q,kind=%q} %d\n", c.Module, c.Kind, c.Count)
	}

	writeHelpType(b, "voicegod_sink_fallbacks_total", "counter",
		"Auto output-module fallback transitions by from/to module.")
	for _, c := range s.SinkFallbacks {
		fmt.Fprintf(b, "voicegod_sink_fallbacks_total{from=%q,to=%q} %d\n", c.From, c.To, c.Count)
	}

	writeHelpType(b, "voicegod_preemptions_queued_total", "counter",
		"Queued requests removed by priority preemption.")
	writeUint(b, "voicegod_preemptions_queued_total", s.PreemptionsQueued)

	writeHelpType(b, "voicegod_preemptions_active_total", "counter",
		"Active requests cancelled by priority preemption.")
	writeUint(b, "voicegod_preemptions_active_total", s.PreemptionsActive)

	writeHelpType(b, "voicegod_audio_bytes_written_total", "counter",
		"Total PCM bytes successfully written to audio sinks.")
	writeUint(b, "voicegod_audio_bytes_written_total", s.AudioBytesWritten)

	writeHelpType(b, "voicegod_queue_depth", "gauge",
		"Requests currently queued across all triple workers.")
	writeInt(b, "voicegod_queue_depth", s.QueueDepth)

	writeHelpType(b, "voicegod_queue_rejections_total", "counter",
		"Requests rejected because the target triple queue was full.")
	writeUint(b, "voicegod_queue_rejections_total", s.QueueRejections)

	writeHelpType(b, "voicegod_pause_active", "gauge",
		"Number of clients whose dispatch pause gate is currently set.")
	writeInt(b, "voicegod_pause_active", s.PauseActive)
	writeHelpType(b, "voicegod_pause_total", "counter",
		"Successful client pause-gate transitions by action (pause|resume).")
	fmt.Fprintf(b, "voicegod_pause_total{action=\"pause\"} %d\n", s.PauseTotal.Pause)
	fmt.Fprintf(b, "voicegod_pause_total{action=\"resume\"} %d\n", s.PauseTotal.Resume)

	writeHistogram(b, "voicegod_request_queue_dwell_seconds",
		"Request enqueue to worker pickup latency in seconds.", s.QueueDwell)
	writeHistogram(b, "voicegod_request_synth_start_seconds",
		"Request enqueue to first non-empty engine PCM arrival latency in seconds.", s.SynthStart)
	writeHistogram(b, "voicegod_request_synth_rpc_seconds",
		"Synthesize call to first engine PCM arrival latency in seconds.", s.SynthRPC)
	writeHistogram(b, "voicegod_request_sink_handoff_seconds",
		"First engine PCM arrival to first successful sink write latency in seconds.", s.SinkHandoff)
	writeHistogram(b, "voicegod_sink_open_seconds",
		"Per-attempt audio sink open duration in seconds.", s.SinkOpen)
	writeHistogram(b, "voicegod_request_first_chunk_seconds",
		"Request enqueue to first successful audio sink write latency in seconds.", s.FirstChunk)
	writeHistogram(b, "voicegod_request_total_seconds",
		"Request enqueue to END latency in seconds.", s.Total)
}

func writeHelpType(b *strings.Builder, name, typ, help string) {
	fmt.Fprintf(b, "# HELP %s %s\n", name, help)
	fmt.Fprintf(b, "# TYPE %s %s\n", name, typ)
}

func writeUint(b *strings.Builder, name string, v uint64) {
	fmt.Fprintf(b, "%s %d\n", name, v)
}

func writeInt(b *strings.Builder, name string, v int64) {
	fmt.Fprintf(b, "%s %d\n", name, v)
}

func writeHistogram(b *strings.Builder, name, help string, h HistogramSnapshot) {
	writeHelpType(b, name, "histogram", help)
	for i, bucket := range h.Buckets {
		le := "+Inf"
		// The last bucket is always the +Inf overflow bucket.
		if i < len(h.Buckets)-1 {
			le = formatSeconds(bucket.UpperBound)
		}
		fmt.Fprintf(b, "%s_bucket{le=%q} %d\n", name, le, bucket.Cumulative)
	}
	fmt.Fprintf(b, "%s_sum %s\n", name, formatSeconds(h.Sum))
	fmt.Fprintf(b, "%s_count %d\n", name, h.Count)
}

func formatSeconds(d time.Duration) string {
	return strconv.FormatFloat(d.Seconds(), 'g', -1, 64)
}
