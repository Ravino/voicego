//go:build espeak_real

/* voicego_espeakc_callback — the pure-C glue passed to espeak_SetSynthCallback.
 * Built ONLY under the espeak_real build tag (the only TU here referring to
 * <espeak/speak_lib.h>); under the default build the ringbuffer compiles
 * standalone.
 *
 * Because this plugin is its OWN process and links ONLY classic libespeak (never
 * libespeak-ng), the espeak_* symbols resolve to classic espeak's own
 * implementations — no cross-library collision. That collision existed ONLY in
 * the Phase-4 monolith that tried to link both libespeak AND libespeak-ng into
 * one binary (22 colliding symbols); subprocess isolation dissolves it.
 *
 * Why pure C: classic espeak invokes this callback from its internal worker
 * thread. Crossing into Go via //export would force a system-stack frame and
 * risk Go scheduler interactions with a thread Go does not own. Keeping the
 * producer side pure C means the only Go entry per request is the consumer
 * goroutine's voicego_espeakc_read loop.
 *
 * Per-request context rides the user_data path of espeak_Synth: we pass our
 * voicego_espeakc_ctx there; espeak forwards it as events[0].user_data. We copy
 * PCM into the ringbuffer before returning (we do NOT rely on espeak's `wav`
 * surviving past the call).
 *
 * INDEX MARKS: classic espeak delivers espeakEVENT_MARK for SSML <mark
 * name="..."/>. We push each NAMED mark into the bounded mark queue with its
 * audio position (ms); the Go consumer drains it and emits an AudioChunk
 * IndexMark, which the dispatcher turns into a 700 SSIP INDEX MARK. We push ONLY
 * named MARK events (not unnamed WORD-boundary events).
 */

#include "ringbuffer.h"

#include <espeak/speak_lib.h>

int voicego_espeakc_callback(short *wav, int numsamples, espeak_EVENT *events) {
    if (events == NULL) {
        return 0; /* defensive — should never happen per espeak's contract */
    }
    voicego_espeakc_ctx *ctx = (voicego_espeakc_ctx *)events[0].user_data;
    if (ctx == NULL) {
        return 0; /* no per-request context — should never happen */
    }

    /* SD-style native abort (2026-06-07, wedge root fix): if the cancel flag is
     * set, return 1 — libespeak's contract is that a non-zero callback return
     * stops synthesis from inside the C synth loop. speech-dispatcher's
     * src/modules/espeak.c synth_callback uses the same pattern (5 identical
     * checks against stop_requested, return 1) and is wedge-free under the same
     * flat-review storm. Pure Go-side cancel (espeak_Cancel + a ringbuffer flag
     * that only breaks out of backpressure) does NOT unblock libespeak 1.48's
     * internal synth state machine reliably — synth_callback return 1 does.
     * Per-utterance reset is automatic: ctx is allocated fresh per espeak_Synth
     * call, so `cancelled` starts at 0 for every new utterance. */
    if (atomic_load_explicit(&ctx->cancelled, memory_order_acquire)) {
        return 1;
    }

    if (wav == NULL || numsamples <= 0) {
        /* Synthesis complete — signal eos. */
        atomic_store_explicit(&ctx->eos, 1, memory_order_release);
        return 0;
    }

    /* wav points to numsamples shorts of S16 PCM at the engine sample rate
     * (22050 for classic espeak). Copy into the ringbuffer with BACKPRESSURE: the
     * call blocks (on espeak's worker thread, NOT a Go thread) until the consumer
     * drains enough space for every byte, OR the cancel flag fires. The post-write
     * check below propagates the abort to the espeak engine itself by returning 1
     * (SD-style). */
    size_t want = (size_t)numsamples * sizeof(short);
    (void)voicego_espeakc_write_blocking(ctx, (const uint8_t *)wav, want);

    /* Mid-path check: write_blocking may have observed cancel between spins;
     * propagate. */
    if (atomic_load_explicit(&ctx->cancelled, memory_order_acquire)) {
        return 1;
    }

    for (espeak_EVENT *e = events; e->type != espeakEVENT_LIST_TERMINATED; e++) {
        if (e->type == espeakEVENT_MARK && e->id.name != NULL) {
            voicego_espeakc_push_mark(ctx, e->id.name, (int32_t)e->audio_position);
        }
    }

    /* Final cancel check before yielding back to espeak's synth loop. */
    if (atomic_load_explicit(&ctx->cancelled, memory_order_acquire)) {
        return 1;
    }
    return 0;
}
