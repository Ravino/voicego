/* SPSC ringbuffer + bounded mark queue shared between classic espeak's internal
 * synth thread (producer) and the Go consumer goroutine (the Synthesize RPC
 * goroutine draining into the gRPC Sink).
 *
 * Vendored, freestanding (no espeak headers here) so this header compiles under
 * the default voicego-engine-espeak build with no libespeak present. The
 * libespeak-coupled glue lives in callback.c, compiled ONLY under the
 * espeak_real build tag.
 *
 * SYMBOL PREFIX: the context type is voicego_espeakc_ctx and the functions are
 * voicego_espeakc_* — the "c" is for CLASSIC, deliberately distinct from the
 * espeak-ng plugin (voicego_rb_* / voicego_espeak_ctx) and the rhvoice plugin
 * (voicego_rh_* / voicego_rhvoice_ctx). The three engine plugins are SEPARATE
 * binaries, so a collision is impossible, but the distinct prefix is
 * defence-in-depth and matches the proven layout convention.
 *
 * Semantics:
 *   - One producer, one consumer. Concurrent producer + consumer is OK;
 *     concurrent producers or concurrent consumers is NOT.
 *   - head is the producer index, tail the consumer index; both monotonically
 *     grow, capacity enforced via masking on a power-of-two `cap`.
 *   - BACKPRESSURE (the streaming-correct path): the producer (espeak's worker
 *     thread, inside the synth callback) calls voicego_espeakc_write_blocking,
 *     which writes what fits then WAITS for the consumer to free space, looping
 *     until every byte is accepted. This paces espeak's faster-than-realtime
 *     worker to the consumer's drain rate (here: the gRPC Send's HTTP/2 flow
 *     control). No bytes are dropped on this path.
 *   - CANCEL-SAFETY: `cancelled` is a release/acquire flag. The Go side
 *     release-stores it (Cancel / teardown); a producer blocked in
 *     voicego_espeakc_write_blocking acquire-loads it each spin and breaks out
 *     IMMEDIATELY, returning without writing the rest (abandoned bytes counted in
 *     `dropped` — legitimate post-cancel truncation, NOT a streaming bug).
 *     Without it a blocked producer whose consumer stopped would deadlock
 *     espeak's worker thread forever.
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

#ifndef VOICEGO_ESPEAKC_RINGBUFFER_H
#define VOICEGO_ESPEAKC_RINGBUFFER_H

#include <stddef.h>
#include <stdint.h>
#include <stdatomic.h>

#define VOICEGO_MARK_NAME_MAX 64
#define VOICEGO_MARK_QUEUE_CAP 64

typedef struct {
    /* Name bytes; NUL-terminated. Truncated at MAX-1 if longer. */
    char     name[VOICEGO_MARK_NAME_MAX];
    /* audio_position in ms within the current utterance as espeak reports it;
     * the consumer maps this to a PCM byte offset using the sample rate. */
    int32_t  audio_position_ms;
} voicego_mark_t;

typedef struct {
    uint8_t          *buf;
    size_t            cap;       /* MUST be a power of two */
    _Atomic size_t    head;      /* producer index, byte units, monotonic */
    _Atomic size_t    tail;      /* consumer index, byte units, monotonic */
    _Atomic int       eos;       /* set to 1 by callback when wav==NULL */
    _Atomic int       cancelled; /* set by Go to break a blocked write */
    _Atomic uint64_t  dropped;   /* bytes abandoned after cancel only */

    _Atomic size_t    marks_head;
    _Atomic size_t    marks_tail;
    _Atomic uint64_t  marks_dropped;
    voicego_mark_t    marks[VOICEGO_MARK_QUEUE_CAP];
} voicego_espeakc_ctx;

static inline void voicego_espeakc_init(voicego_espeakc_ctx *ctx,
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
}

/* Non-blocking write: copies up to n bytes, returns the count accepted. Does NOT
 * touch `dropped`. Producer-side. */
size_t voicego_espeakc_write(voicego_espeakc_ctx *ctx, const uint8_t *src, size_t n);

/* Blocking write: copies ALL n bytes, applying backpressure (writes what fits,
 * waits for the consumer to advance tail, retries). Cancel-safe: each spin
 * acquire-loads `cancelled` and returns early on set (abandoned bytes added to
 * `dropped`). The wait is a sub-ms C-side sleep — enters NO Go runtime, takes NO
 * locks, allocates nothing. Returns the bytes written (== n normally). */
size_t voicego_espeakc_write_blocking(voicego_espeakc_ctx *ctx, const uint8_t *src, size_t n);

/* release-stores cancelled = 1. Idempotent. Called from Go. */
void voicego_espeakc_set_cancelled(voicego_espeakc_ctx *ctx);
/* acquire-loads cancelled. Test/diagnostic helper. */
int voicego_espeakc_cancelled(voicego_espeakc_ctx *ctx);
/* release-stores eos = 1. Idempotent. Called from Go on cancel so a consumer
 * parked on (eos && empty) exits even if the aborted synth delivers no final
 * wav == NULL callback. */
void voicego_espeakc_set_eos(voicego_espeakc_ctx *ctx);

/* Consumer-side: copies up to n bytes out, returns the count copied. */
size_t voicego_espeakc_read(voicego_espeakc_ctx *ctx, uint8_t *dst, size_t n);
/* 1 when empty, 0 otherwise. Consumer-side acquire load on head. */
int voicego_espeakc_empty(voicego_espeakc_ctx *ctx);
/* acquire-loads eos. Consumer checks (eos==1 && empty) for completion. */
int voicego_espeakc_eos(voicego_espeakc_ctx *ctx);
/* cumulative dropped-bytes counter. */
uint64_t voicego_espeakc_dropped(voicego_espeakc_ctx *ctx);

/* Mark queue: push (producer), pop (consumer). pop returns 1 if a mark was
 * popped, 0 if empty. */
void voicego_espeakc_push_mark(voicego_espeakc_ctx *ctx, const char *name, int32_t audio_position_ms);
int  voicego_espeakc_pop_mark(voicego_espeakc_ctx *ctx, voicego_mark_t *out);

#endif /* VOICEGO_ESPEAKC_RINGBUFFER_H */
