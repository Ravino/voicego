package main

// Diagnostic-only first-chunk-latency trace for the piper-streaming plugin.
// Modelled on cmd/voicego-engine-espeak-ng/trace_firstchunk.go so a journal
// grep for "trace.firstchunk" pulls all engines onto the same timeline.
//
// Gated by VOICEGO_TRACE_FIRSTCHUNK=1 in the plugin's env. When OFF, every
// helper is a single atomic.Bool load + branch — zero allocations, no log
// lines. The constructor returns nil so the calling code can do `if tr != nil`
// or rely on the nil-receiver methods (both are zero-cost on the cold path).
//
// Stages — chronological order:
//
//	synth_enter           Synthesize() entered (caller goroutine).
//	generate_start        About to call the backend stream synthesis (the
//	                      wrapper owns sanitization, model LRU/load and
//	                      decoder scheduling).
//	first_pcm_callback    Wrapper PCM callback fired with the first samples.
//	first_write_pcm       sink.WritePCM accepted the first chunk.
//
// The deltas decompose SPEAK→first-PCM; cold-load/model-load time is reported
// by the wrapper and is not split into separate plugin stages.

import (
	"log/slog"
	"os"
	"sync/atomic"
	"time"
)

// traceFirstChunkEnv controls every helper in this file.
const traceFirstChunkEnv = "VOICEGO_TRACE_FIRSTCHUNK"

// tracePiperTextEnv gates a per-SPEAK Debug log of the EXACT request bytes
// piper received from voicegod. Off in production; on for triaging the
// sanitizer (e.g. "did Orca actually send <speak><mark.../>?"). The setting
// is plugin-wide and process-lifetime — we read it once at init.
const tracePiperTextEnv = "VOICEGO_TRACE_PIPER_TEXT"

// traceEnabled is set in init() from the env var; helpers cheap-check it.
var traceEnabled atomic.Bool

// tracePiperTextEnabled is set in init() from VOICEGO_TRACE_PIPER_TEXT.
// Read by Synthesize() in engine.go to gate the raw-bytes Debug line.
var tracePiperTextEnabled bool

func init() {
	if os.Getenv(traceFirstChunkEnv) != "" {
		traceEnabled.Store(true)
	}
	if v := os.Getenv(tracePiperTextEnv); v != "" && v != "0" && v != "false" {
		tracePiperTextEnabled = true
	}
}

// traceCtx is per-synth state threaded from Synthesize through the backend
// callback path. Stage helpers take a *traceCtx; nil means tracing is off and
// the helpers are no-ops.
type traceCtx struct {
	id    uint64
	t0    time.Time
	text  string // first ~80 bytes only — identifies the line in the log
	voice string
}

// traceIDSource is the per-process monotonic id generator.
var traceIDSource atomic.Uint64

// newTraceCtx returns nil when tracing is off — cheap branch in the hot path.
// text is truncated for the log so a paragraph doesn't blow up the line.
func newTraceCtx(text, voice string) *traceCtx {
	if !traceEnabled.Load() {
		return nil
	}
	return &traceCtx{
		id:    traceIDSource.Add(1),
		t0:    time.Now(),
		text:  truncForLogTrace(text),
		voice: voice,
	}
}

// stage logs one named milestone with its delta from t0. nil receiver is a
// no-op — the cold path is always a single nil check.
func (t *traceCtx) stage(log *slog.Logger, name string) {
	if t == nil || log == nil {
		return
	}
	log.Info("trace.firstchunk",
		"engine", engineName,
		"id", t.id,
		"stage", name,
		"dt_us", time.Since(t.t0).Microseconds(),
		"voice", t.voice,
		"text", t.text,
	)
}

// stageDur logs a milestone that carries an additional sub-duration. The
// "dt_us" field is still the delta from t0; "phase_us" is the sub-duration
// the caller measured.
func (t *traceCtx) stageDur(log *slog.Logger, name string, phase time.Duration) {
	if t == nil || log == nil {
		return
	}
	log.Info("trace.firstchunk",
		"engine", engineName,
		"id", t.id,
		"stage", name,
		"dt_us", time.Since(t.t0).Microseconds(),
		"phase_us", phase.Microseconds(),
		"voice", t.voice,
		"text", t.text,
	)
}

// stageBytes logs a milestone carrying a byte count (first_pcm_callback,
// first_write_pcm).
func (t *traceCtx) stageBytes(log *slog.Logger, name string, nBytes int) {
	if t == nil || log == nil {
		return
	}
	log.Info("trace.firstchunk",
		"engine", engineName,
		"id", t.id,
		"stage", name,
		"dt_us", time.Since(t.t0).Microseconds(),
		"bytes", nBytes,
		"voice", t.voice,
		"text", t.text,
	)
}

// truncForLogTrace clips a string for log inclusion without depending on a
// specific backend build tag.
func truncForLogTrace(s string) string {
	const max = 80
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
