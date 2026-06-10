package main

// Diagnostic-only ordering + first-chunk trace mirror of the espeak-ng plugin's
// trace_firstchunk.go. Gated by VOICEGO_TRACE_FIRSTCHUNK=1 (alias accepted:
// VOICEGO_TRACE_ORDERING=1) in the plugin's process env. When OFF the helpers
// are zero-cost (atomic.Bool load + branch) and emit no log lines.
//
// Purpose (2026-06-07): the lang-switch silent-fail investigation needs a per
// utterance trace that stamps every stage of the SPEAK lifecycle with a stable
// id so a grep across the daemon journal can reconstruct the cancel-vs-stream
// race per utterance. The espeak-ng plugin already carries the equivalent
// machinery; this mirror gives rhvoice the same surface.
//
// This file is COMPILED IN under every build tag (stub + real). It is benign in
// production: the env var is opt-in and only the voicegod-test instance sets
// it.

import (
	"log/slog"
	"os"
	"sync/atomic"
	"time"
)

const (
	traceFirstChunkEnv = "VOICEGO_TRACE_FIRSTCHUNK"
	traceOrderingEnv   = "VOICEGO_TRACE_ORDERING"
)

// traceEnabled is set in init() from the env var; helpers cheap-check it.
var traceEnabled atomic.Bool

// synthCounter is the per-process Synthesize counter — feeds traceCtx.id so
// every per-utterance stage line shares an id the harness can group on. Bumped
// on Synthesize entry, never reset.
var synthCounter atomic.Uint64

func init() {
	if os.Getenv(traceFirstChunkEnv) != "" || os.Getenv(traceOrderingEnv) != "" {
		traceEnabled.Store(true)
	}
}

// traceCtx is the per-synth identifier the engine threads through every stage
// so log lines can be correlated for ONE utterance. Mirrors the espeak-ng shape.
type traceCtx struct {
	id    uint64
	t0    time.Time // start-of-synth (Synthesize entry)
	text  string    // for the first short bytes only, to identify the line
	stage atomic.Int32
}

// newTraceCtx returns nil when tracing is off — cheap branch on the hot path.
func newTraceCtx(text string) *traceCtx {
	if !traceEnabled.Load() {
		return nil
	}
	id := synthCounter.Add(1)
	// Cap the text we copy so a long SPEAK doesn't bloat the log line.
	if len(text) > 32 {
		text = text[:32]
	}
	return &traceCtx{id: id, t0: time.Now(), text: text}
}

// stage1 logs one named milestone with its delta from t0.
func (t *traceCtx) stage1(log *slog.Logger, name string) {
	if t == nil {
		return
	}
	t.stage.Store(stageID(name))
	dt := time.Since(t.t0)
	log.Info("trace.firstchunk", "id", t.id, "stage", name,
		"dt_us", dt.Microseconds(), "text", t.text)
}

// stageBytes logs a milestone that carries a byte count.
func (t *traceCtx) stageBytes(log *slog.Logger, name string, nBytes int) {
	if t == nil {
		return
	}
	t.stage.Store(stageID(name))
	dt := time.Since(t.t0)
	log.Info("trace.firstchunk", "id", t.id, "stage", name,
		"dt_us", dt.Microseconds(), "bytes", nBytes)
}

// stageErr logs a milestone that carries an err string (e.g.
// serveCmd_ctx_already_cancelled in pattern C).
func (t *traceCtx) stageErr(log *slog.Logger, name string, err error) {
	if t == nil {
		return
	}
	t.stage.Store(stageID(name))
	dt := time.Since(t.t0)
	if err == nil {
		log.Info("trace.firstchunk", "id", t.id, "stage", name,
			"dt_us", dt.Microseconds())
		return
	}
	log.Info("trace.firstchunk", "id", t.id, "stage", name,
		"dt_us", dt.Microseconds(), "err", err.Error())
}

// stageID is purely a documentation aid (so a journal grep can sort stages
// chronologically when timestamps are tight). The integer values do not
// matter; only the order of emission does.
func stageID(name string) int32 {
	switch name {
	case "synth_enter":
		return 1
	case "cmd_enqueued":
		return 2
	case "serializer_dequeue":
		return 3
	case "serveCmd_ctx_already_cancelled":
		return 4
	case "backend_synth_return":
		return 5
	case "first_rb_read":
		return 6
	case "first_write_pcm":
		return 7
	default:
		return 0
	}
}
