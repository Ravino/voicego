//go:build espeak_ng_real

/* SPSC ringbuffer implementation. Pure C; no espeak-ng headers pulled in.
 * Compiled as one TU only under the espeak_ng_real build tag. */

#include "ringbuffer.h"

#include <string.h>
#include <time.h>
#include <sched.h>

/* Spin parameters for the blocking write: a handful of cheap sched_yields
 * (keeps first-chunk latency low when the consumer keeps up), then a short
 * sub-ms nanosleep so a full ring with a realtime-paced consumer does not burn
 * a core. */
#define VOICEGO_RB_SPIN_YIELDS 64
#define VOICEGO_RB_SLEEP_NS    200000L /* 200 us */

size_t voicego_rb_write(voicego_espeak_ctx *ctx, const uint8_t *src, size_t n) {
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

size_t voicego_rb_write_blocking(voicego_espeak_ctx *ctx, const uint8_t *src, size_t n) {
    /* DIAGNOSTIC: stamp the first non-empty produce event. Compare/swap from
     * 0 → wall-clock-ns; subsequent calls are no-ops (the CAS fails). The
     * clock_gettime + CAS cost is incurred ONCE per synth. */
    if (n > 0) {
        uint64_t prev = atomic_load_explicit(&ctx->first_write_ns, memory_order_relaxed);
        if (prev == 0) {
            struct timespec now;
            clock_gettime(CLOCK_REALTIME, &now);
            uint64_t ns = (uint64_t)now.tv_sec * 1000000000ULL + (uint64_t)now.tv_nsec;
            atomic_compare_exchange_strong_explicit(&ctx->first_write_ns, &prev, ns,
                                                    memory_order_release, memory_order_relaxed);
        }
    }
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
        size_t w = voicego_rb_write(ctx, src + written, n - written);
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

void voicego_rb_set_cancelled(voicego_espeak_ctx *ctx) {
    atomic_store_explicit(&ctx->cancelled, 1, memory_order_release);
}

int voicego_rb_cancelled(voicego_espeak_ctx *ctx) {
    return atomic_load_explicit(&ctx->cancelled, memory_order_acquire);
}

void voicego_rb_set_cancel_sidecar(voicego_espeak_ctx *ctx) {
    atomic_store_explicit(&ctx->cancel_sidecar, 1, memory_order_release);
}

int voicego_rb_cancel_sidecar(voicego_espeak_ctx *ctx) {
    return atomic_load_explicit(&ctx->cancel_sidecar, memory_order_acquire);
}

void voicego_rb_set_eos(voicego_espeak_ctx *ctx) {
    atomic_store_explicit(&ctx->eos, 1, memory_order_release);
}

size_t voicego_rb_read(voicego_espeak_ctx *ctx, uint8_t *dst, size_t n) {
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

void voicego_rb_push_mark(voicego_espeak_ctx *ctx, const char *name, int32_t audio_position_ms) {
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

uint64_t voicego_rb_first_write_ns(voicego_espeak_ctx *ctx) {
    return atomic_load_explicit(&ctx->first_write_ns, memory_order_acquire);
}

int voicego_rb_pop_mark(voicego_espeak_ctx *ctx, voicego_mark_t *out) {
    size_t tail = atomic_load_explicit(&ctx->marks_tail, memory_order_relaxed);
    size_t head = atomic_load_explicit(&ctx->marks_head, memory_order_acquire);
    if (head == tail) {
        return 0;
    }
    *out = ctx->marks[tail % VOICEGO_MARK_QUEUE_CAP];
    atomic_store_explicit(&ctx->marks_tail, tail + 1, memory_order_release);
    return 1;
}
