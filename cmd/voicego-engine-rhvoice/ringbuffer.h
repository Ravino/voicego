/* SPSC ringbuffer + bounded mark queue shared between RHVoice's synth call
 * (producer, inside RHVoice_speak's play_speech callback on a LockOSThread-
 * pinned worker goroutine) and the Go consumer goroutine (the Synthesize RPC
 * goroutine draining into the gRPC Sink).
 *
 * Vendored, freestanding (no RHVoice headers here) so this header compiles under
 * the default voicego-engine-rhvoice build with no librhvoice present. The
 * librhvoice-coupled glue lives in callback.c, compiled ONLY under the
 * rhvoice_real build tag.
 *
 * SYMBOL PREFIX: every public symbol here is voicego_rh_* and the context struct
 * is voicego_rhvoice_ctx, deliberately distinct from the espeak-ng ringbuffer
 * (voicego_rb_* / voicego_espeak_ctx). The two engine plugins are SEPARATE
 * processes, so a link-time collision cannot happen across them; the distinct
 * prefix is defence-in-depth (and matches the proven Phase-4 layout) should a
 * future single binary ever link both.
 *
 * VARIANT C — REPORTED SAMPLE RATE: RHVoice calls set_sample_rate first (and
 * again if the rate changes). Unlike the Phase-4 monolith (which ignored the
 * callback and probed the rate at init), this header carries a `reported_rate`
 * field that the set_sample_rate callback release-stores; the Go side reads it
 * back (voicego_rh_reported_rate) and stamps EVERY AudioChunk with it. That is
 * what makes 24000 (rhvoice) flow alongside 22050 (espeak-ng) through one sink
 * with each stream's true rate on the wire.
 *
 * Semantics (identical SPSC contract to the espeak-ng ringbuffer):
 *   - One producer, one consumer.
 *   - head = producer index, tail = consumer index; both monotonically grow,
 *     capacity enforced via masking on a power-of-two `cap`.
 *   - BACKPRESSURE: the producer (play_speech) calls voicego_rh_write_blocking,
 *     which writes what fits then WAITS for the consumer to free space, looping
 *     until every byte is accepted. This paces RHVoice's faster-than-realtime
 *     synthesis to the consumer's drain rate (the gRPC Send's HTTP/2 flow
 *     control). No bytes are dropped on this path.
 *   - CANCEL-SAFETY: `cancelled` is a release/acquire flag. The Go side
 *     release-stores it (Cancel / teardown); a producer blocked in
 *     voicego_rh_write_blocking acquire-loads it each spin and breaks out
 *     IMMEDIATELY, returning without writing the rest (abandoned bytes counted
 *     in `dropped`). play_speech then returns 0 so RHVoice_speak unwinds.
 *
 * Memory ordering: producer store-release on head after the copy; consumer
 * load-acquire on head; producer acquire-load on tail; consumer store-release on
 * tail; cancelled + eos + reported_rate are release/acquire flags.
 *
 * The mark queue is a tiny bounded SPSC (64 slots). The producer pushes one per
 * process_mark; the consumer drains them. Overflow increments marks_dropped.
 */

#ifndef VOICEGO_RHVOICE_RINGBUFFER_H
#define VOICEGO_RHVOICE_RINGBUFFER_H

#include <stddef.h>
#include <stdint.h>
#include <stdatomic.h>

#define VOICEGO_RH_MARK_NAME_MAX 64
#define VOICEGO_RH_MARK_QUEUE_CAP 64

typedef struct {
    /* Name bytes; NUL-terminated. Truncated at MAX-1 if longer. */
    char     name[VOICEGO_RH_MARK_NAME_MAX];
    /* PCM byte offset within the utterance at which the mark fires. RHVoice
     * delivers process_mark interleaved with play_speech callbacks, so we
     * snapshot the bytes produced so far at the moment the mark arrives. */
    uint64_t audio_offset_bytes;
} voicego_rh_mark_t;

typedef struct {
    /* PCM ringbuffer. `cap` MUST be a power of two. */
    uint8_t          *buf;
    size_t            cap;
    _Atomic size_t    head;          /* producer index, byte units, monotonic */
    _Atomic size_t    tail;          /* consumer index, byte units, monotonic */
    _Atomic uint64_t  produced;      /* total bytes ever produced (mark offsets) */
    _Atomic int       eos;           /* set to 1 by Go when RHVoice_speak returns */
    _Atomic int       cancelled;     /* set by Go to break a blocked write */
    _Atomic uint64_t  dropped;       /* bytes abandoned after cancel only */
    _Atomic int       reported_rate; /* set by set_sample_rate callback (Hz) */

    /* Bounded mark queue (SPSC). */
    _Atomic size_t    marks_head;
    _Atomic size_t    marks_tail;
    _Atomic uint64_t  marks_dropped;
    voicego_rh_mark_t marks[VOICEGO_RH_MARK_QUEUE_CAP];
} voicego_rhvoice_ctx;

/* voicego_rh_init initialises ctx around a caller-allocated buffer. `cap` MUST
 * be a power of two; callers SHOULD assert this in Go before calling. */
static inline void voicego_rh_init(voicego_rhvoice_ctx *ctx,
                                   uint8_t *buf, size_t cap) {
    ctx->buf = buf;
    ctx->cap = cap;
    atomic_store_explicit(&ctx->head, 0, memory_order_relaxed);
    atomic_store_explicit(&ctx->tail, 0, memory_order_relaxed);
    atomic_store_explicit(&ctx->produced, 0, memory_order_relaxed);
    atomic_store_explicit(&ctx->eos, 0, memory_order_relaxed);
    atomic_store_explicit(&ctx->cancelled, 0, memory_order_relaxed);
    atomic_store_explicit(&ctx->dropped, 0, memory_order_relaxed);
    atomic_store_explicit(&ctx->reported_rate, 0, memory_order_relaxed);
    atomic_store_explicit(&ctx->marks_head, 0, memory_order_relaxed);
    atomic_store_explicit(&ctx->marks_tail, 0, memory_order_relaxed);
    atomic_store_explicit(&ctx->marks_dropped, 0, memory_order_relaxed);
}

/* Non-blocking write: copies up to n bytes, returns the count accepted. Does
 * NOT touch `dropped`. Producer-side. */
size_t voicego_rh_write(voicego_rhvoice_ctx *ctx, const uint8_t *src, size_t n);

/* Blocking write: copies ALL n bytes, applying backpressure (writes what fits,
 * waits for the consumer to advance tail, retries). Cancel-safe: each spin
 * acquire-loads `cancelled` and returns early on set (abandoned bytes added to
 * `dropped`). The wait is a sub-ms C-side sleep — enters NO Go runtime, takes NO
 * locks, allocates nothing. Returns the bytes written (== n normally). */
size_t voicego_rh_write_blocking(voicego_rhvoice_ctx *ctx, const uint8_t *src, size_t n);

/* release-stores cancelled = 1. Idempotent. Called from Go. */
void voicego_rh_set_cancelled(voicego_rhvoice_ctx *ctx);
/* acquire-loads cancelled. Test/diagnostic helper. */
int voicego_rh_cancelled(voicego_rhvoice_ctx *ctx);

/* Consumer-side: copies up to n bytes out, returns the count copied. */
size_t voicego_rh_read(voicego_rhvoice_ctx *ctx, uint8_t *dst, size_t n);
/* 1 when empty, 0 otherwise. Consumer-side acquire load on head. */
int voicego_rh_empty(voicego_rhvoice_ctx *ctx);
/* release-stores eos = 1. Called from Go after RHVoice_speak returns. */
void voicego_rh_set_eos(voicego_rhvoice_ctx *ctx);
/* acquire-loads eos. Consumer checks (eos==1 && empty) for completion. */
int voicego_rh_eos(voicego_rhvoice_ctx *ctx);
/* cumulative dropped-bytes counter. */
uint64_t voicego_rh_dropped(voicego_rhvoice_ctx *ctx);

/* release-stores the RHVoice-reported sample rate (Hz). Called from the
 * set_sample_rate callback. */
void voicego_rh_set_reported_rate(voicego_rhvoice_ctx *ctx, int rate);
/* acquire-loads the reported rate (0 until set_sample_rate has fired). */
int voicego_rh_reported_rate(voicego_rhvoice_ctx *ctx);

/* Mark queue: push (producer), pop (consumer). pop returns 1 if a mark was
 * popped, 0 if empty. push stamps the mark with the bytes produced so far. */
void voicego_rh_push_mark(voicego_rhvoice_ctx *ctx, const char *name);
int  voicego_rh_pop_mark(voicego_rhvoice_ctx *ctx, voicego_rh_mark_t *out);

#endif /* VOICEGO_RHVOICE_RINGBUFFER_H */
