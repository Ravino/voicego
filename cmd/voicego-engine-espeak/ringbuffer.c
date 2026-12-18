//go:build espeak_real

/* SPSC ringbuffer implementation. Pure C; no espeak headers pulled in. Compiled
 * as one TU only under the espeak_real build tag. */

#include "ringbuffer.h"

#include <string.h>
#include <time.h>
#include <sched.h>

/* Spin parameters for the blocking write: a handful of cheap sched_yields (keeps
 * first-chunk latency low when the consumer keeps up), then a short sub-ms
 * nanosleep so a full ring with a realtime-paced consumer does not burn a core. */
#define VOICEGO_RB_SPIN_YIELDS 64
#define VOICEGO_RB_SLEEP_NS    200000L /* 200 us */

size_t voicego_espeakc_write(voicego_espeakc_ctx *ctx, const uint8_t *src, size_t n) {
    if (n == 0) {
        return 0;
    }
    size_t head = atomic_load_explicit(&ctx->head, memory_order_relaxed);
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

size_t voicego_espeakc_write_blocking(voicego_espeakc_ctx *ctx, const uint8_t *src, size_t n) {
    size_t written = 0;
    unsigned spins = 0;
    while (written < n) {
        if (atomic_load_explicit(&ctx->cancelled, memory_order_acquire)) {
            size_t abandoned = n - written;
            if (abandoned > 0) {
                atomic_fetch_add_explicit(&ctx->dropped, (uint64_t)abandoned,
                                          memory_order_relaxed);
            }
            return written;
        }
        size_t w = voicego_espeakc_write(ctx, src + written, n - written);
        written += w;
        if (written >= n) {
            break;
        }
        if (w > 0) {
            spins = 0; /* made progress; stay on the cheap path */
        }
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

void voicego_espeakc_set_cancelled(voicego_espeakc_ctx *ctx) {
    atomic_store_explicit(&ctx->cancelled, 1, memory_order_release);
}

int voicego_espeakc_cancelled(voicego_espeakc_ctx *ctx) {
    return atomic_load_explicit(&ctx->cancelled, memory_order_acquire);
}

void voicego_espeakc_set_eos(voicego_espeakc_ctx *ctx) {
    atomic_store_explicit(&ctx->eos, 1, memory_order_release);
}

size_t voicego_espeakc_read(voicego_espeakc_ctx *ctx, uint8_t *dst, size_t n) {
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

int voicego_espeakc_empty(voicego_espeakc_ctx *ctx) {
    size_t tail = atomic_load_explicit(&ctx->tail, memory_order_relaxed);
    size_t head = atomic_load_explicit(&ctx->head, memory_order_acquire);
    return (head == tail) ? 1 : 0;
}

int voicego_espeakc_eos(voicego_espeakc_ctx *ctx) {
    return atomic_load_explicit(&ctx->eos, memory_order_acquire);
}

uint64_t voicego_espeakc_dropped(voicego_espeakc_ctx *ctx) {
    return atomic_load_explicit(&ctx->dropped, memory_order_relaxed);
}

void voicego_espeakc_push_mark(voicego_espeakc_ctx *ctx, const char *name, int32_t audio_position_ms) {
    size_t head = atomic_load_explicit(&ctx->marks_head, memory_order_relaxed);
    size_t tail = atomic_load_explicit(&ctx->marks_tail, memory_order_acquire);
    if (head - tail >= VOICEGO_MARK_QUEUE_CAP) {
        atomic_fetch_add_explicit(&ctx->marks_dropped, 1, memory_order_relaxed);
        return;
    }
    voicego_mark_t *slot = &ctx->marks[head % VOICEGO_MARK_QUEUE_CAP];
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
    atomic_store_explicit(&ctx->marks_head, head + 1, memory_order_release);
}

int voicego_espeakc_pop_mark(voicego_espeakc_ctx *ctx, voicego_mark_t *out) {
    size_t tail = atomic_load_explicit(&ctx->marks_tail, memory_order_relaxed);
    size_t head = atomic_load_explicit(&ctx->marks_head, memory_order_acquire);
    if (head == tail) {
        return 0;
    }
    *out = ctx->marks[tail % VOICEGO_MARK_QUEUE_CAP];
    atomic_store_explicit(&ctx->marks_tail, tail + 1, memory_order_release);
    return 1;
}
