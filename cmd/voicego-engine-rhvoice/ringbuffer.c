//go:build rhvoice_real

/* SPSC ringbuffer implementation for the RHVoice backend. Pure C; no RHVoice
 * headers pulled in. Compiled as one TU only under the rhvoice_real build tag
 * (the default build links the pure-Go stub backend and never touches this TU).
 *
 * voicego_rh_* mirrors the espeak-ng voicego_rb_* ringbuffer with a distinct
 * symbol set + an added reported_rate field (the Variant C set_sample_rate
 * sink). */

#include "ringbuffer.h"

#include <string.h>
#include <time.h>
#include <sched.h>

/* Spin parameters for the blocking write: a handful of cheap sched_yields
 * (keeps first-chunk latency low when the consumer keeps up), then a short
 * sub-ms nanosleep so a full ring with a realtime-paced consumer does not burn
 * a core. */
#define VOICEGO_RH_SPIN_YIELDS 64
#define VOICEGO_RH_SLEEP_NS    200000L /* 200 us */

size_t voicego_rh_write(voicego_rhvoice_ctx *ctx, const uint8_t *src, size_t n) {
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
    /* Count total produced so the mark queue can stamp PCM offsets. relaxed is
     * fine: only the producer thread reads+writes produced. */
    atomic_store_explicit(&ctx->produced,
                          atomic_load_explicit(&ctx->produced, memory_order_relaxed) + accept,
                          memory_order_relaxed);
    return accept;
}

size_t voicego_rh_write_blocking(voicego_rhvoice_ctx *ctx, const uint8_t *src, size_t n) {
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
        size_t w = voicego_rh_write(ctx, src + written, n - written);
        written += w;
        if (written >= n) {
            break;
        }
        if (w > 0) {
            spins = 0; /* made progress; stay on the cheap path */
        }
        if (spins < VOICEGO_RH_SPIN_YIELDS) {
            spins++;
            sched_yield();
        } else {
            struct timespec ts = { .tv_sec = 0, .tv_nsec = VOICEGO_RH_SLEEP_NS };
            nanosleep(&ts, NULL);
        }
    }
    return written;
}

void voicego_rh_set_cancelled(voicego_rhvoice_ctx *ctx) {
    atomic_store_explicit(&ctx->cancelled, 1, memory_order_release);
}

int voicego_rh_cancelled(voicego_rhvoice_ctx *ctx) {
    return atomic_load_explicit(&ctx->cancelled, memory_order_acquire);
}

size_t voicego_rh_read(voicego_rhvoice_ctx *ctx, uint8_t *dst, size_t n) {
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

int voicego_rh_empty(voicego_rhvoice_ctx *ctx) {
    size_t tail = atomic_load_explicit(&ctx->tail, memory_order_relaxed);
    size_t head = atomic_load_explicit(&ctx->head, memory_order_acquire);
    return (head == tail) ? 1 : 0;
}

void voicego_rh_set_eos(voicego_rhvoice_ctx *ctx) {
    atomic_store_explicit(&ctx->eos, 1, memory_order_release);
}

int voicego_rh_eos(voicego_rhvoice_ctx *ctx) {
    return atomic_load_explicit(&ctx->eos, memory_order_acquire);
}

uint64_t voicego_rh_dropped(voicego_rhvoice_ctx *ctx) {
    return atomic_load_explicit(&ctx->dropped, memory_order_relaxed);
}

void voicego_rh_set_reported_rate(voicego_rhvoice_ctx *ctx, int rate) {
    atomic_store_explicit(&ctx->reported_rate, rate, memory_order_release);
}

int voicego_rh_reported_rate(voicego_rhvoice_ctx *ctx) {
    return atomic_load_explicit(&ctx->reported_rate, memory_order_acquire);
}

void voicego_rh_push_mark(voicego_rhvoice_ctx *ctx, const char *name) {
    size_t head = atomic_load_explicit(&ctx->marks_head, memory_order_relaxed);
    size_t tail = atomic_load_explicit(&ctx->marks_tail, memory_order_acquire);
    if (head - tail >= VOICEGO_RH_MARK_QUEUE_CAP) {
        atomic_fetch_add_explicit(&ctx->marks_dropped, 1, memory_order_relaxed);
        return;
    }
    voicego_rh_mark_t *slot = &ctx->marks[head % VOICEGO_RH_MARK_QUEUE_CAP];
    if (name == NULL) {
        slot->name[0] = '\0';
    } else {
        size_t i = 0;
        while (i < VOICEGO_RH_MARK_NAME_MAX - 1 && name[i] != '\0') {
            slot->name[i] = name[i];
            i++;
        }
        slot->name[i] = '\0';
    }
    /* Stamp with the bytes produced so far so the consumer can map the mark to a
     * PCM offset within the utterance. relaxed: same (producer) thread. */
    slot->audio_offset_bytes =
        atomic_load_explicit(&ctx->produced, memory_order_relaxed);
    atomic_store_explicit(&ctx->marks_head, head + 1, memory_order_release);
}

int voicego_rh_pop_mark(voicego_rhvoice_ctx *ctx, voicego_rh_mark_t *out) {
    size_t tail = atomic_load_explicit(&ctx->marks_tail, memory_order_relaxed);
    size_t head = atomic_load_explicit(&ctx->marks_head, memory_order_acquire);
    if (head == tail) {
        return 0;
    }
    *out = ctx->marks[tail % VOICEGO_RH_MARK_QUEUE_CAP];
    atomic_store_explicit(&ctx->marks_tail, tail + 1, memory_order_release);
    return 1;
}
