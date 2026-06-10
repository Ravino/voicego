//go:build espeak_real

/* voicego_espeak_callback — the pure-C glue passed to
 * espeak_SetSynthCallback. Built ONLY when the espeak_real build tag is
 * set (the only TU here referring to <espeak/speak_lib.h>); under the
 * default build the ringbuffer compiles standalone.
 *
 * Why pure C: espeak invokes this callback from its internal worker
 * thread. Crossing into Go via //export would force a system-stack
 * frame, plus risk Go scheduler interactions with espeak's thread
 * (which Go doesn't own and can't pin). Keeping the producer side
 * pure C means the only Go entry per request is the consumer goroutine's
 * voicego_rb_read loop.
 *
 * Per-request context is delivered via the SECOND argument to
 * espeak_Synth's user_data path: we pass our voicego_espeak_ctx
 * pointer there; espeak forwards it as events[0].user_data into this
 * callback. We do NOT rely on espeak's `wav` buffer surviving past the
 * call — we copy bytes into the ringbuffer before returning.
 */

#include "ringbuffer.h"

#include <espeak/speak_lib.h>

int voicego_espeak_callback(short *wav, int numsamples,
                            espeak_EVENT *events) {
    if (events == NULL) {
        /* Defensive — should never happen per espeak's contract. */
        return 0;
    }
    voicego_espeak_ctx *ctx =
        (voicego_espeak_ctx *)events[0].user_data;
    if (ctx == NULL) {
        /* No per-request context — drop. Should never happen if the
         * serializer wired user_data correctly. */
        return 0;
    }

    /* SD-style native abort (2026-06-06, BUG 2 root fix): check the
     * cancel flag and RETURN 1 if set. Per libespeak's contract a
     * non-zero callback return tells the synthesis engine to STOP
     * (analogous to speech-dispatcher's modules/espeak.c synth_callback
     * — five identical checks against `stop_requested`, return 1).
     *
     * Why not just espeak_Cancel() from another thread? espeak_Cancel
     * is an asynchronous request — the C synth loop keeps running
     * until it next polls the request. Under owner's flat-review storm
     * (sub-300 ms SPEAK+STOP cycles) the next-poll interval is longer
     * than the request cadence, so cancels pile up while espeak keeps
     * synthesising the abandoned utterance; the resulting native-call
     * pressure is what manifests as the "wedge" class. SD avoided this
     * by abort-from-callback: every callback invocation IS the next
     * poll, so the abort is synchronous in the C synth loop.
     *
     * Per-utterance reset is automatic: ctx is allocated fresh per
     * espeak_Synth call (see backend_espeak.go:235 calloc → free at
     * release()), so `cancelled` starts at 0 for every new utterance.
     * No explicit per-call reset needed. */
    if (atomic_load_explicit(&ctx->cancelled, memory_order_acquire)) {
        return 1;
    }

    if (wav == NULL || numsamples <= 0) {
        /* Synthesis complete — signal eos. */
        atomic_store_explicit(&ctx->eos, 1, memory_order_release);
        return 0;
    }

    /* wav points to numsamples shorts of S16 PCM at the engine sample
     * rate (22050 for vanilla espeak). Copy into the ringbuffer with
     * BACKPRESSURE: the call blocks (on espeak's worker thread, NOT a Go
     * thread) until the consumer has drained enough space for every
     * byte, OR the cancel flag fires. This paces espeak's
     * faster-than-realtime synthesis to the sink's realtime drain rate
     * so no audio is dropped. The cancel flag inside
     * voicego_rb_write_blocking already breaks out of backpressure; the
     * post-write check below propagates the abort to the espeak engine
     * itself by returning 1 (SD-style). */
    size_t want = (size_t)numsamples * sizeof(short);
    (void)voicego_rb_write_blocking(ctx, (const uint8_t *)wav, want);

    /* Mid-path check: write may have observed cancel between spins;
     * propagate. */
    if (atomic_load_explicit(&ctx->cancelled, memory_order_acquire)) {
        return 1;
    }

    /* Walk the event list for marks. The list is terminated by an
     * entry whose type == espeakEVENT_LIST_TERMINATED. */
    for (espeak_EVENT *e = events;
         e->type != espeakEVENT_LIST_TERMINATED;
         e++) {
        if (e->type == espeakEVENT_MARK) {
            voicego_rb_push_mark(ctx, e->id.name,
                                 (int32_t)e->audio_position);
        }
    }

    /* Final cancel check before yielding to espeak — matches the SD
     * pattern of "every exit path observes the flag". */
    if (atomic_load_explicit(&ctx->cancelled, memory_order_acquire)) {
        return 1;
    }
    return 0;
}
