package dispatch

// Diagnostic-only ordering trace for the cancel-vs-stream race investigation.
// Gated by VOICEGO_TRACE_ORDERING=1 at voicegod start (also enabled by
// VOICEGO_TRACE_FIRSTCHUNK=1 so the existing first-chunk harness gets the
// ordering points without needing a second env var). When OFF, every helper
// short-circuits on an atomic.Bool load — zero allocations, one branch on the
// hot path.
//
// Purpose (2026-06-07): the lang-switch silent-fail symptom shows 0 BEGIN on
// rhvoice and 2 BEGIN on espeak-ng even though the per-utterance first-chunk
// latency in steady state is 2-3 ms. The hypothesis under test is that the
// Go-side dispatcher / engine gate cancels a SPEAK before its gRPC call reaches
// the plugin's serializer, so the C synth never starts and no 701 BEGIN is ever
// emitted. The ordering trace stamps each stage of the SPEAK lifecycle with the
// msg_id so a grep can reconstruct the exact race per utterance.
//
// This file is benign in production: the env var is opt-in and the hot-path
// helpers compile to a single atomic.Bool load + branch.

import (
	"log/slog"
	"os"
	"sync/atomic"
	"time"

	"voicego/internal/types"
)

const (
	traceOrderingEnv   = "VOICEGO_TRACE_ORDERING"
	traceFirstChunkEnv = "VOICEGO_TRACE_FIRSTCHUNK"
)

var orderingEnabled atomic.Bool

func init() {
	if os.Getenv(traceOrderingEnv) != "" || os.Getenv(traceFirstChunkEnv) != "" {
		orderingEnabled.Store(true)
	}
}

// orderingOn returns whether the ordering trace is active. Exposed so callers
// can skip the cost of slog.Attr boxing when off.
func orderingOn() bool {
	return orderingEnabled.Load()
}

// OrderingOn is the exported variant for cross-package callers (server session
// emits SPEAK-enqueued / CANCEL-received lines). Diagnostic-only.
func OrderingOn() bool { return orderingEnabled.Load() }

// TraceOrdering is the exported variant for cross-package callers. Same
// gating, same semantics; engine may be "" when the stage is not tied to one.
func TraceOrdering(log *slog.Logger, stage string, msgID types.MessageID, engine string, extra ...any) {
	traceOrdering(log, stage, msgID, engine, extra...)
}

// ctxErrString returns a short string for ctx.Err() — "" if nil, "canceled"
// or "deadline" otherwise — for use as a trace attribute. Allocation-free for
// the common nil case.
func ctxErrString(ctx interface{ Err() error }) string {
	if ctx == nil {
		return "<nil>"
	}
	err := ctx.Err()
	if err == nil {
		return ""
	}
	return err.Error()
}

// traceOrdering emits one ORDERING line for a given stage on a given msg_id.
// The "stage" string is a free-form label matched to the comments in
// triple.go / dispatch.go so the grep aligns with the source.
func traceOrdering(log *slog.Logger, stage string, msgID types.MessageID, engine string, extra ...any) {
	if !orderingEnabled.Load() {
		return
	}
	if log == nil {
		return
	}
	args := make([]any, 0, 6+len(extra))
	args = append(args,
		"stage", stage,
		"msg_id", uint64(msgID),
		"triple_engine", engine,
		"ts_ns", time.Now().UnixNano(),
	)
	args = append(args, extra...)
	log.Info("ORDERING", args...)
}
