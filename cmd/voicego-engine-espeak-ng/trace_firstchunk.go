package main

// Diagnostic-only first-chunk-latency trace. Gated by VOICEGO_TRACE_FIRSTCHUNK=1
// in the engine plugin's env (the host inherits/forwards env into the spawned
// plugin). When OFF the helpers are zero-cost branches (atomic-bool check) and
// emit no log lines.
//
// This file is COMPILED IN under every build tag — including the stub used by
// CI — so its presence is benign. The instrumentation is OFF unless the env
// var is set at process start, which voicegod-test only does for the test
// instance the owner runs from /tmp/user/1000/voicego-test-libexec.
//
// It is NOT a production telemetry surface; it exists to answer one question
// (where does the first PCM byte of "Russian" spend its 200-500 ms?) and will
// be removed once the bottleneck is fixed.

import (
	"log/slog"
	"os"
	"sync/atomic"
	"time"
)

// traceFirstChunkEnv controls all helpers in this file.
const traceFirstChunkEnv = "VOICEGO_TRACE_FIRSTCHUNK"

// traceEnabled is set in init() from the env var; helpers cheap-check it.
var traceEnabled atomic.Bool

func init() {
	if os.Getenv(traceFirstChunkEnv) != "" {
		traceEnabled.Store(true)
	}
}

// traceID is a per-synth identifier the engine threads through every stage so
// log lines can be correlated for ONE utterance. We use the synth-total counter
// already maintained on espeakEngine for it.
type traceCtx struct {
	id    uint64
	t0    time.Time // start-of-synth (Synthesize entry)
	text  string    // for the first short bytes only, to identify the line
	rate  uint32
	stage atomic.Int32 // monotonically-increasing stage id seen so far
}

// newTraceCtx returns nil when tracing is off — cheap branch in the hot path.
func newTraceCtx(id uint64, text string, rate uint32) *traceCtx {
	if !traceEnabled.Load() {
		return nil
	}
	return &traceCtx{id: id, t0: time.Now(), text: text, rate: rate}
}

// stage logs one named milestone with its delta from t0.
func (t *traceCtx) stage1(log *slog.Logger, name string) {
	if t == nil {
		return
	}
	t.stage.Store(stageID(name))
	dt := time.Since(t.t0)
	log.Info("trace.firstchunk", "id", t.id, "stage", name, "dt_us", dt.Microseconds(), "text", t.text)
}

// stageBytes logs a milestone that carries a byte count (first ringbuffer read,
// first sink WritePCM).
func (t *traceCtx) stageBytes(log *slog.Logger, name string, nBytes int) {
	if t == nil {
		return
	}
	t.stage.Store(stageID(name))
	dt := time.Since(t.t0)
	log.Info("trace.firstchunk", "id", t.id, "stage", name, "dt_us", dt.Microseconds(), "bytes", nBytes)
}

// stageID is purely a documentation aid (so a journal grep can sort stages
// chronologically when timestamps are tight). The exact integer values do not
// matter; only the order of emission does.
func stageID(name string) int32 {
	switch name {
	case "synth_enter":
		return 1
	case "cmd_enqueued":
		return 2
	case "serializer_dequeue":
		return 3
	case "prepare_done":
		return 4
	case "backend_synth_return":
		return 5
	case "exec_submit_running":
		return 6
	case "first_pcm_callback":
		return 7
	case "first_rb_read":
		return 8
	case "first_write_pcm":
		return 9
	default:
		return 0
	}
}
