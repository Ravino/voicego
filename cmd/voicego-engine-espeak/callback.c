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
 * CALLBACK CONTRACT (speak_lib.h): wav == NULL marks synthesis completion;
 * numsamples may legitimately be zero on a non-NULL wav (an event-only block)
 * and does NOT mean end of synthesis. We therefore set eos only when wav ==
 * NULL, and always drain the event list for marks even on a zero-sample block.
 * An abort return (1, the cancel path) also sets eos: classic espeak's synth
 * may terminate without a final wav == NULL callback, and the Go consumer
 * exits only on (eos && empty).
 *
 * INDEX MARKS: classic espeak delivers espeakEVENT_MARK for SSML <mark
 * name="..."/>. We push each NAMED mark into the bounded mark queue with its
 * audio position (ms); the Go consumer drains it and emits an AudioChunk
 * IndexMark, which the dispatcher turns into a 700 SSIP INDEX MARK. We push ONLY
 * named MARK events (not unnamed WORD-boundary events).
 */

#include "ringbuffer.h"

#include <espeak/speak_lib.h>

static void voicego_espeakc_emit_marks(voicego_espeakc_ctx *ctx,
                                       espeak_EVENT *events) {
    if (events == NULL) {
        return;
    }
    for (espeak_EVENT *e = events; e->type != espeakEVENT_LIST_TERMINATED; e++) {
        if (e->type == espeakEVENT_MARK && e->id.name != NULL) {
            voicego_espeakc_push_mark(ctx, e->id.name, (int32_t)e->audio_position);
        }
    }
}

int voicego_espeakc_callback(short *wav, int numsamples, espeak_EVENT *events) {
    voicego_espeakc_ctx *ctx = NULL;
    if (events != NULL) {
        ctx = (voicego_espeakc_ctx *)events[0].user_data;
    }
    if (ctx == NULL) {
        return 0; /* defensive — should never happen per espeak's contract */
    }

    /* SD-style native abort (2026-06-07, wedge root fix): if the cancel flag is
     * set, return 1 — libespeak's contract is that a non-zero callback return
     * stops synthesis from inside the C synth loop. speech-dispatcher's
     * src/modules/espeak.c synth_callback uses the same pattern (5 identical
     * checks against stop_requested, return 1) and is wedge-free under the same
     * flat-review storm. The Go side only sets the per-utterance ringbuffer
     * cancel flag (never espeak_Cancel, whose internal FIFO semaphores can
     * deadlock under concurrent Cancel + consumer-abort); this callback's
     * return 1 is what actually stops libespeak 1.48's synth loop. Per-utterance
     * reset is automatic: ctx is allocated fresh per espeak_Synth call, so
     * `cancelled` starts at 0 for every new utterance.
     *
     * Every abort return sets eos first: an aborted classic synth may not
     * deliver a trailing wav == NULL callback, and the Go consumer's exit
     * condition is (eos && empty). Without this the consumer (and serializer)
     * could park forever after a Cancel. */
    if (atomic_load_explicit(&ctx->cancelled, memory_order_acquire)) {
        atomic_store_explicit(&ctx->eos, 1, memory_order_release);
        return 1;
    }

    if (wav == NULL) {
        /* Synthesis complete — signal eos. Emit any marks carried on the final
         * event list before publishing eos so the consumer can drain them. */
        voicego_espeakc_emit_marks(ctx, events);
        atomic_store_explicit(&ctx->eos, 1, memory_order_release);
        return 0;
    }

    if (numsamples > 0) {
        /* wav points to numsamples shorts of S16 PCM at the engine sample rate
         * (22050 for classic espeak). Copy into the ringbuffer with
         * BACKPRESSURE: the call blocks (on espeak's worker thread, NOT a Go
         * thread) until the consumer drains enough space for every byte, OR the
         * cancel flag fires. The post-write check below propagates the abort to
         * the espeak engine itself by returning 1 (SD-style). */
        size_t want = (size_t)numsamples * sizeof(short);
        (void)voicego_espeakc_write_blocking(ctx, (const uint8_t *)wav, want);

        /* Mid-path check: write_blocking may have observed cancel between spins;
         * propagate, and mark eos because the synth may stop without a final
         * wav == NULL callback. */
        if (atomic_load_explicit(&ctx->cancelled, memory_order_acquire)) {
            atomic_store_explicit(&ctx->eos, 1, memory_order_release);
            return 1;
        }
    }
    /* numsamples <= 0 with a non-NULL wav is an event-only block: it is NOT
     * end-of-synthesis (speak_lib.h). Fall through to emit the marks and keep
     * the stream open for the remaining callbacks. */
    voicego_espeakc_emit_marks(ctx, events);

    /* Final cancel check before yielding back to espeak's synth loop. */
    if (atomic_load_explicit(&ctx->cancelled, memory_order_acquire)) {
        atomic_store_explicit(&ctx->eos, 1, memory_order_release);
        return 1;
    }
    return 0;
}
