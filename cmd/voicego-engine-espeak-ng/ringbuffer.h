/* SPSC ringbuffer + bounded mark queue shared between espeak-ng's internal
 * synth thread (producer) and the Go consumer goroutine (the Synthesize RPC
 * goroutine draining into the gRPC Sink).
 *
 * Vendored, freestanding (no espeak-ng headers here) so this header compiles
 * under the default voicego-engine-espeak-ng build with no libespeak-ng present.
 * The libespeak-ng-coupled glue lives in callback.c, compiled ONLY under the
 * espeak_ng_real build tag.
 *
 * Semantics:
 *   - One producer, one consumer. Concurrent producer + consumer is OK;
 *     concurrent producers or concurrent consumers is NOT.
 *   - head is the producer index, tail the consumer index; both monotonically
 *     grow, capacity enforced via masking on a power-of-two `cap`.
 *   - BACKPRESSURE (the streaming-correct path): the producer (espeak-ng's
 *     worker thread, inside the synth callback) calls voicego_rb_write_blocking,
 *     which writes what fits then WAITS for the consumer to free space, looping
 *     until every byte is accepted. This paces espeak-ng's faster-than-realtime
 *     worker to the consumer's drain rate (here: the gRPC Send's HTTP/2 flow
 *     control). No bytes are dropped on this path.
 *   - CANCEL-SAFETY: `cancelled` is a release/acquire flag. The Go side
 *     release-stores it (Cancel / teardown); a producer blocked in
 *     voicego_rb_write_blocking acquire-loads it each spin and breaks out
 *     IMMEDIATELY, returning without writing the rest (abandoned bytes counted
 *     in `dropped` — legitimate post-cancel truncation, NOT a streaming bug).
 *     Without it a blocked producer whose consumer stopped would deadlock
 *     espeak-ng's worker thread forever.
 *
 * Memory ordering:
 *   - Producer: store-release on `head` after the copy is published; acquire on
 *     `tail` to observe the consumer's copy-out before computing free space.
 *   - Consumer: load-acquire on `head`; store-release on `tail` after copy-out.
 *   - cancelled: release-store by the setter, acquire-load by the blocked
 *     producer, paired so the break-out is observed promptly.
 *
 * The mark queue is a tiny bounded SPSC (64 slots). The producer pushes one per
 * espeakEVENT_MARK; the consumer drains them. Overflow increments marks_dropped.
 */

#ifndef VOICEGO_ESPEAKNG_RINGBUFFER_H
#define VOICEGO_ESPEAKNG_RINGBUFFER_H

#include <stddef.h>
#include <stdint.h>
#include <stdatomic.h>

#define VOICEGO_MARK_NAME_MAX 64
#define VOICEGO_MARK_QUEUE_CAP 64

typedef struct {
    /* Name bytes; NUL-terminated. Truncated at MAX-1 if longer. */
    char     name[VOICEGO_MARK_NAME_MAX];
    /* audio_position in ms within the current utterance as espeak-ng reports
     * it; the consumer maps this to a PCM byte offset using the sample rate. */
    int32_t  audio_position_ms;
} voicego_mark_t;

typedef struct {
    uint8_t          *buf;
    size_t            cap;       /* MUST be a power of two */
    _Atomic size_t    head;      /* producer index, byte units, monotonic */
    _Atomic size_t    tail;      /* consumer index, byte units, monotonic */
    _Atomic int       eos;       /* set to 1 by callback when wav==NULL (or by Go on a submit-error path) */
    _Atomic int       cancelled; /* set by Go to break a blocked write */
    _Atomic uint64_t  dropped;   /* bytes abandoned after cancel only */

    _Atomic size_t    marks_head;
    _Atomic size_t    marks_tail;
    _Atomic uint64_t  marks_dropped;
    voicego_mark_t    marks[VOICEGO_MARK_QUEUE_CAP];

    /* Cooperative cancel sidecar — set by Go via voicego_rb_set_cancel_sidecar
     * when Cancel fires. The synth callback acquire-loads it on every entry
     * and returns 1 (espeak-ng's abort signal) immediately if set, so the
     * worker exits the synth WITHOUT touching libespeak-ng from any Go
     * thread other than the executor's pinned one. This is the
     * thread-confinement story for cancel: the synth runs on the
     * CGoExecutor's pinned thread (so TLS is coherent), and cancel just
     * raises a flag the callback observes — espeak_ng_Cancel is NEVER
     * called from another goroutine.
     *
     * Separate from `cancelled` (which only unblocks a parked
     * voicego_rb_write_blocking): cancel_sidecar makes the callback
     * EXIT, dropping any subsequent callbacks that espeak-ng would have
     * delivered. Belt-and-braces: both are set by cancel(); both signal
     * the same intent at slightly different layers. */
    _Atomic int       cancel_sidecar;

    /* DIAGNOSTIC ONLY (first-chunk-latency profiling): nanoseconds since
     * the Unix epoch when the first non-trivial voicego_rb_write_blocking
     * call (with positive n) entered. Stamped by the C producer; read by
     * Go via voicego_rb_first_write_ns once first_rb_read fires. Zero means
     * "no PCM has been written yet". This costs one CAS per produce path;
     * always compiled in, only read by the Go side when the trace env var
     * is on. Decoupled from the synthesis hot path's correctness. */
    _Atomic uint64_t  first_write_ns;
} voicego_espeak_ctx;

static inline void voicego_rb_init(voicego_espeak_ctx *ctx,
                                   uint8_t *buf, size_t cap) {
    ctx->buf = buf;
    ctx->cap = cap;
    atomic_store_explicit(&ctx->head, 0, memory_order_relaxed);
    atomic_store_explicit(&ctx->tail, 0, memory_order_relaxed);
    atomic_store_explicit(&ctx->eos, 0, memory_order_relaxed);
    atomic_store_explicit(&ctx->cancelled, 0, memory_order_relaxed);
    atomic_store_explicit(&ctx->dropped, 0, memory_order_relaxed);
    atomic_store_explicit(&ctx->marks_head, 0, memory_order_relaxed);
    atomic_store_explicit(&ctx->marks_tail, 0, memory_order_relaxed);
    atomic_store_explicit(&ctx->marks_dropped, 0, memory_order_relaxed);
    atomic_store_explicit(&ctx->cancel_sidecar, 0, memory_order_relaxed);
    atomic_store_explicit(&ctx->first_write_ns, 0, memory_order_relaxed);
}

/* Non-blocking write: copies up to n bytes, returns the count accepted. Does
 * NOT touch `dropped`. Producer-side. */
size_t voicego_rb_write(voicego_espeak_ctx *ctx, const uint8_t *src, size_t n);

/* Blocking write: copies ALL n bytes, applying backpressure (writes what fits,
 * waits for the consumer to advance tail, retries). Cancel-safe: each spin
 * acquire-loads `cancelled` and returns early on set (abandoned bytes added to
 * `dropped`). The wait is a sub-ms C-side sleep — enters NO Go runtime, takes NO
 * locks, allocates nothing. Returns the bytes written (== n normally). */
size_t voicego_rb_write_blocking(voicego_espeak_ctx *ctx, const uint8_t *src, size_t n);

/* release-stores cancelled = 1. Idempotent. Called from Go. */
void voicego_rb_set_cancelled(voicego_espeak_ctx *ctx);
/* acquire-loads cancelled. Test/diagnostic helper. */
int voicego_rb_cancelled(voicego_espeak_ctx *ctx);

/* release-stores cancel_sidecar = 1. Idempotent. Called from Go by cancel()
 * so the synth callback exits without any further libespeak-ng work from
 * any thread other than the executor's pinned one. */
void voicego_rb_set_cancel_sidecar(voicego_espeak_ctx *ctx);
/* acquire-loads cancel_sidecar. Test/diagnostic helper. */
int voicego_rb_cancel_sidecar(voicego_espeak_ctx *ctx);

/* release-stores eos = 1. Idempotent. Called from Go when a synth request
 * can never produce a callback completion (e.g. the CGoExecutor Submit error
 * path), so a consumer parked on (eos && empty) exits instead of polling
 * forever. Normally eos is set by the C callback itself. */
void voicego_rb_set_eos(voicego_espeak_ctx *ctx);

/* Consumer-side: copies up to n bytes out, returns the count copied. */
size_t voicego_rb_read(voicego_espeak_ctx *ctx, uint8_t *dst, size_t n);
/* 1 when empty, 0 otherwise. Consumer-side acquire load on head. */
int voicego_rb_empty(voicego_espeak_ctx *ctx);
/* acquire-loads eos. Consumer checks (eos==1 && empty) for completion. */
int voicego_rb_eos(voicego_espeak_ctx *ctx);
/* cumulative dropped-bytes counter. */
uint64_t voicego_rb_dropped(voicego_espeak_ctx *ctx);

/* Mark queue: push (producer), pop (consumer). pop returns 1 if a mark was
 * popped, 0 if empty. */
void voicego_rb_push_mark(voicego_espeak_ctx *ctx, const char *name, int32_t audio_position_ms);
int  voicego_rb_pop_mark(voicego_espeak_ctx *ctx, voicego_mark_t *out);

/* DIAGNOSTIC ONLY: returns ctx->first_write_ns (0 if no PCM yet). The producer
 * stamps it from voicego_rb_write_blocking on its first n>0 call so Go can
 * compute the gap between exec_submit_running and the first PCM byte produced
 * by espeak-ng's worker (the "in-C waiting" stage). */
uint64_t voicego_rb_first_write_ns(voicego_espeak_ctx *ctx);

#endif /* VOICEGO_ESPEAKNG_RINGBUFFER_H */
