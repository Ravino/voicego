//go:build espeak_real

/* Header-only-ish — the implementations live here so cgo compiles
 * exactly one TU. Pure C; no espeak headers pulled in. */

#include "ringbuffer.h"

#include <string.h>
#include <time.h>
#include <sched.h>

/* Spin parameters for the blocking write. We first spin a handful of
 * times with sched_yield (cheap, keeps first-chunk latency low when the
 * consumer is keeping up), then fall back to a short nanosleep so a full
 * ringbuffer with a realtime-paced consumer does not burn a core. The
 * sleep is sub-millisecond so it does not add audible latency to the
 * pacing. */
#define VOICEGO_RB_SPIN_YIELDS 64
#define VOICEGO_RB_SLEEP_NS    200000L /* 200 us */

size_t voicego_rb_write(voicego_espeak_ctx *ctx,
                        const uint8_t *src, size_t n) {
    if (n == 0) {
        return 0;
    }
    size_t head = atomic_load_explicit(&ctx->head, memory_order_relaxed);
    /* Acquire on tail so we observe the consumer's most recent copy-out
     * before computing free space; required for the blocking write to
     * make forward progress as the consumer advances. */
    size_t tail = atomic_load_explicit(&ctx->tail, memory_order_acquire);
    size_t used = head - tail;
    size_t free_bytes = (used > ctx->cap) ? 0 : (ctx->cap - used);
    size_t accept = (n <= free_bytes) ? n : free_bytes;
    if (accept == 0) {
        return 0;
    }
    size_t mask = ctx->cap - 1;
    size_t off = head & mask;
    size_t first = ctx->cap - off;
    if (first > accept) first = accept;
    memcpy(ctx->buf + off, src, first);
    if (accept > first) {
        memcpy(ctx->buf, src + first, accept - first);
    }
    atomic_store_explicit(&ctx->head, head + accept, memory_order_release);
    return accept;
}

size_t voicego_rb_write_blocking(voicego_espeak_ctx *ctx,
                                 const uint8_t *src, size_t n) {
    size_t written = 0;
    unsigned spins = 0;
    while (written < n) {
        /* Cancel check FIRST so a write that begins after cancel (or a
         * cancel observed between spins) breaks out before doing more
         * work. Acquire pairs with the release-store in
         * voicego_rb_set_cancelled. */
        if (atomic_load_explicit(&ctx->cancelled, memory_order_acquire)) {
            size_t abandoned = n - written;
            if (abandoned > 0) {
                atomic_fetch_add_explicit(&ctx->dropped,
                                          (uint64_t)abandoned,
                                          memory_order_relaxed);
            }
            return written;
        }
        size_t w = voicego_rb_write(ctx, src + written, n - written);
        written += w;
        if (written >= n) {
            break;
        }
        if (w > 0) {
            /* Made forward progress this iteration — the consumer is
             * keeping up, so stay on the cheap yield path rather than
             * escalating to nanosleep. */
            spins = 0;
        }
        /* Ringbuffer is (at least partly) full. Back off so the
         * consumer can drain, then retry. Cheap yields first, then a
         * short sleep to avoid spinning a core when the consumer is
         * realtime-paced and the ring stays full. */
        if (spins < VOICEGO_RB_SPIN_YIELDS) {
            spins++;
            sched_yield();
        } else {
            struct timespec ts = { .tv_sec = 0, .tv_nsec = VOICEGO_RB_SLEEP_NS };
            nanosleep(&ts, NULL);
        }
    }
    return written;
}

void voicego_rb_set_cancelled(voicego_espeak_ctx *ctx) {
    atomic_store_explicit(&ctx->cancelled, 1, memory_order_release);
}

int voicego_rb_cancelled(voicego_espeak_ctx *ctx) {
    return atomic_load_explicit(&ctx->cancelled, memory_order_acquire);
}

size_t voicego_rb_read(voicego_espeak_ctx *ctx,
                       uint8_t *dst, size_t n) {
    if (n == 0) {
        return 0;
    }
    size_t tail = atomic_load_explicit(&ctx->tail, memory_order_relaxed);
    size_t head = atomic_load_explicit(&ctx->head, memory_order_acquire);
    size_t used = head - tail;
    size_t take = (n <= used) ? n : used;
    if (take == 0) {
        return 0;
    }
    size_t mask = ctx->cap - 1;
    size_t off = tail & mask;
    size_t first = ctx->cap - off;
    if (first > take) first = take;
    memcpy(dst, ctx->buf + off, first);
    if (take > first) {
        memcpy(dst + first, ctx->buf, take - first);
    }
    atomic_store_explicit(&ctx->tail, tail + take, memory_order_release);
    return take;
}

int voicego_rb_empty(voicego_espeak_ctx *ctx) {
    size_t tail = atomic_load_explicit(&ctx->tail, memory_order_relaxed);
    size_t head = atomic_load_explicit(&ctx->head, memory_order_acquire);
    return (head == tail) ? 1 : 0;
}

int voicego_rb_eos(voicego_espeak_ctx *ctx) {
    return atomic_load_explicit(&ctx->eos, memory_order_acquire);
}

uint64_t voicego_rb_dropped(voicego_espeak_ctx *ctx) {
    return atomic_load_explicit(&ctx->dropped, memory_order_relaxed);
}

void voicego_rb_push_mark(voicego_espeak_ctx *ctx,
                          const char *name, int32_t audio_position_ms) {
    size_t head = atomic_load_explicit(&ctx->marks_head, memory_order_relaxed);
    size_t tail = atomic_load_explicit(&ctx->marks_tail, memory_order_acquire);
    if (head - tail >= VOICEGO_MARK_QUEUE_CAP) {
        atomic_fetch_add_explicit(&ctx->marks_dropped, 1,
                                  memory_order_relaxed);
        return;
    }
    voicego_mark_t *slot = &ctx->marks[head % VOICEGO_MARK_QUEUE_CAP];
    /* Defensive copy with NUL-termination. */
    if (name == NULL) {
        slot->name[0] = '\0';
    } else {
        size_t i = 0;
        while (i < VOICEGO_MARK_NAME_MAX - 1 && name[i] != '\0') {
            slot->name[i] = name[i];
            i++;
        }
        slot->name[i] = '\0';
    }
    slot->audio_position_ms = audio_position_ms;
    atomic_store_explicit(&ctx->marks_head, head + 1,
                          memory_order_release);
}

int voicego_rb_pop_mark(voicego_espeak_ctx *ctx, voicego_mark_t *out) {
    size_t tail = atomic_load_explicit(&ctx->marks_tail, memory_order_relaxed);
    size_t head = atomic_load_explicit(&ctx->marks_head, memory_order_acquire);
    if (head == tail) {
        return 0;
    }
    *out = ctx->marks[tail % VOICEGO_MARK_QUEUE_CAP];
    atomic_store_explicit(&ctx->marks_tail, tail + 1,
                          memory_order_release);
    return 1;
}
