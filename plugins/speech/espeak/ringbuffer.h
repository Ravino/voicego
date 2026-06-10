/* SPSC ringbuffer + bounded mark queue shared between espeak's internal
 * synth thread (producer) and a Go consumer goroutine.
 *
 * Vendored, header-only, freestanding (no espeak headers pulled in here)
 * so the file compiles under the default voicego build with no libespeak
 * present. The libespeak-coupled glue lives in callback.c which IS
 * compiled only under the espeak_real build tag.
 *
 * Semantics:
 *   - One producer, one consumer. Concurrent producer + consumer is OK,
 *     concurrent producers or concurrent consumers is NOT.
 *   - head is the producer index, tail is the consumer index. Both
 *     monotonically grow; capacity is enforced via masking on power-of-two
 *     `cap`.
 *   - The buffer occupancy invariant: (head - tail) in [0, cap]. When
 *     (head - tail) == cap the buffer is full.
 *   - BACKPRESSURE (the streaming-correct path): the producer
 *     (espeak's worker thread, inside the synth callback) calls
 *     voicego_rb_write_blocking, which writes what fits then WAITS for
 *     the consumer to free space, looping until every byte is accepted.
 *     This paces espeak's faster-than-realtime worker to the consumer's
 *     realtime drain rate — the correct RETRIEVAL-mode streaming design.
 *     espeak explicitly permits its synth callback to take arbitrary
 *     time: the worker simply blocks in the callback, slowing synthesis
 *     to match consumption. No bytes are dropped on this path.
 *   - CANCEL-SAFETY: `cancelled` is a release/acquire flag. The setter
 *     (the consumer-stop / watchdog-cancel / teardown paths in Go) does
 *     a release-store; a producer blocked in voicego_rb_write_blocking
 *     does an acquire-load each spin and breaks out IMMEDIATELY when it
 *     observes the flag, returning without writing the rest (the
 *     abandoned bytes are counted in `dropped` — legitimate, post-cancel
 *     truncation, NOT the streaming-truncation bug). Without this flag a
 *     blocked producer whose consumer has stopped draining would
 *     deadlock espeak's worker thread forever.
 *
 * Memory ordering:
 *   - Producer: store-release on `head` after the data copy is published.
 *   - Consumer: load-acquire on `head` to pair with the producer.
 *   - Producer reads `tail` with acquire ordering (to observe the
 *     consumer's copy-out before computing free space — required so the
 *     blocking write makes progress as the consumer advances tail).
 *   - Consumer stores `tail` with release ordering after copy-out.
 *   - cancelled: release-store by the setter, acquire-load by the
 *     blocked producer, paired so the break-out is observed promptly.
 *
 * The mark queue is a tiny bounded SPSC with 64 slots. Marks are pushed
 * by the producer (one per espeakEVENT_MARK seen) and drained by the
 * consumer. Overflow increments `marks_dropped`.
 */

#ifndef VOICEGO_ESPEAK_RINGBUFFER_H
#define VOICEGO_ESPEAK_RINGBUFFER_H

#include <stddef.h>
#include <stdint.h>
#include <stdatomic.h>

#define VOICEGO_MARK_NAME_MAX 64
#define VOICEGO_MARK_QUEUE_CAP 64

typedef struct {
    /* Name bytes; NUL-terminated. Truncated at MAX-1 if longer. */
    char     name[VOICEGO_MARK_NAME_MAX];
    /* audio_position in ms within the current utterance, as espeak
     * reports it. The consumer maps this to a PCM byte offset using
     * the engine sample rate. */
    int32_t  audio_position_ms;
} voicego_mark_t;

typedef struct {
    /* PCM ringbuffer. `cap` MUST be a power of two. */
    uint8_t          *buf;
    size_t            cap;
    _Atomic size_t    head;   /* producer index, byte units, monotonic */
    _Atomic size_t    tail;   /* consumer index, byte units, monotonic */
    _Atomic int       eos;    /* set to 1 by callback when wav==NULL */
    _Atomic int       cancelled;/* set by Go to break a blocked write */
    _Atomic uint64_t  dropped;/* bytes abandoned after cancel only */

    /* Bounded mark queue (SPSC). */
    _Atomic size_t    marks_head;
    _Atomic size_t    marks_tail;
    _Atomic uint64_t  marks_dropped;
    voicego_mark_t    marks[VOICEGO_MARK_QUEUE_CAP];
} voicego_espeak_ctx;

/* voicego_rb_init initialises ctx around a caller-allocated buffer.
 * `cap` MUST be a power of two; callers SHOULD assert this in Go before
 * calling. */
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
}

/* voicego_rb_write copies up to `n` bytes from `src` into the
 * ringbuffer. Returns the number of bytes accepted (== n only if there
 * was room; bytes that did not fit are NOT written and NOT counted here
 * — the caller is responsible for the remainder). This is the
 * non-blocking primitive used by voicego_rb_write_blocking; it does NOT
 * touch `dropped`.
 *
 * Called from the producer (espeak callback thread).
 */
size_t voicego_rb_write(voicego_espeak_ctx *ctx,
                        const uint8_t *src, size_t n);

/* voicego_rb_write_blocking copies ALL `n` bytes from `src` into the
 * ringbuffer, applying BACKPRESSURE: it writes what fits, then waits for
 * the consumer to advance the tail (free space), then writes the rest,
 * looping until every byte is accepted. This is the streaming-correct
 * path — it paces espeak's faster-than-realtime worker thread to the
 * consumer's realtime drain rate, so no audio is dropped.
 *
 * The wait is a short C-side sleep (nanosleep, sub-millisecond) between
 * spins; the function enters NO Go runtime, takes NO locks, and
 * allocates nothing. It runs on espeak's internal worker thread.
 *
 * Cancel-safety: each spin acquire-loads ctx->cancelled. If the flag is
 * set (release-stored by the Go consumer-stop / watchdog-cancel /
 * teardown paths), the function returns IMMEDIATELY without writing the
 * remainder; the abandoned tail bytes are added to ctx->dropped (a
 * legitimate post-cancel count). On the normal path the function never
 * observes the flag and never drops a byte.
 *
 * Returns the number of bytes actually written (== n on the normal
 * path; < n if cancelled mid-write).
 *
 * Called from the producer (espeak callback thread).
 */
size_t voicego_rb_write_blocking(voicego_espeak_ctx *ctx,
                                 const uint8_t *src, size_t n);

/* voicego_rb_set_cancelled release-stores ctx->cancelled = 1. A
 * producer blocked in voicego_rb_write_blocking acquire-loads it each
 * spin and breaks out immediately. Idempotent. Called from Go on every
 * path where the consumer may stop while the producer might still be
 * blocked: the watchdog cancel path and request teardown (release). */
void voicego_rb_set_cancelled(voicego_espeak_ctx *ctx);

/* voicego_rb_cancelled returns the current value of ctx->cancelled with
 * acquire ordering. Test/diagnostic helper. */
int voicego_rb_cancelled(voicego_espeak_ctx *ctx);

/* voicego_rb_read copies up to `n` bytes from the ringbuffer into
 * `dst`. Returns the number of bytes copied (0 if empty).
 *
 * Called from the consumer (Go goroutine via cgo).
 */
size_t voicego_rb_read(voicego_espeak_ctx *ctx,
                       uint8_t *dst, size_t n);

/* voicego_rb_empty returns 1 when the ringbuffer is empty, 0 otherwise.
 * Consumer-side helper; uses acquire load on head paired with the
 * producer's release. */
int voicego_rb_empty(voicego_espeak_ctx *ctx);

/* voicego_rb_eos returns the current value of ctx->eos with acquire
 * ordering. The consumer checks (eos==1 && empty) for completion. */
int voicego_rb_eos(voicego_espeak_ctx *ctx);

/* voicego_rb_dropped returns the cumulative dropped-bytes counter. */
uint64_t voicego_rb_dropped(voicego_espeak_ctx *ctx);

/* voicego_rb_push_mark publishes one mark to the bounded mark queue.
 * Overflow increments marks_dropped. Producer-side. */
void voicego_rb_push_mark(voicego_espeak_ctx *ctx,
                          const char *name, int32_t audio_position_ms);

/* voicego_rb_pop_mark drains one mark into *out. Returns 1 if a mark
 * was popped, 0 if the queue was empty. Consumer-side. */
int voicego_rb_pop_mark(voicego_espeak_ctx *ctx, voicego_mark_t *out);

#endif /* VOICEGO_ESPEAK_RINGBUFFER_H */
