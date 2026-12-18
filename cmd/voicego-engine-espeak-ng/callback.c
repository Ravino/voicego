//go:build espeak_ng_real

/* voicego_espeak_ng_callback — the pure-C glue passed to espeak_SetSynthCallback.
 * Built ONLY under the espeak_ng_real build tag (the only TU referring to
 * <espeak-ng/speak_lib.h>); under the default build the ringbuffer compiles
 * standalone.
 *
 * espeak-ng has NO native espeak_ng_SetSynthCallback; even when driving
 * synthesis through espeak_ng_Synthesize, the callback MUST be registered via
 * the LEGACY espeak_SetSynthCallback. Because this plugin is its OWN process and
 * links ONLY libespeak-ng (never classic libespeak), there is no symbol
 * collision — the legacy symbol resolves to espeak-ng's own implementation.
 *
 * Why pure C: espeak-ng invokes this callback from its internal worker thread.
 * Crossing into Go via //export would force a system-stack frame and risk Go
 * scheduler interactions with a thread Go does not own. Keeping the producer
 * side pure C means the only Go entry per request is the consumer goroutine's
 * voicego_rb_read loop.
 *
 * Per-request context rides the user_data path of espeak_ng_Synthesize: we pass
 * our voicego_espeak_ctx there; espeak-ng forwards it as events[0].user_data. We
 * copy PCM into the ringbuffer before returning (we do NOT rely on espeak-ng's
 * `wav` surviving past the call).
 *
 * CALLBACK CONTRACT (speak_lib.h): wav == NULL marks synthesis completion;
 * numsamples may legitimately be zero on a non-NULL wav (an event-only block)
 * and does NOT mean end of synthesis. We therefore set eos only when wav ==
 * NULL, and always drain the event list for marks even on a zero-sample block.
 *
 * INDEX MARKS: espeak-ng delivers espeakEVENT_MARK for SSML <mark name="..."/>.
 * We push each NAMED mark into the bounded mark queue with its audio position
 * (ms); the Go consumer drains it and emits an AudioChunk IndexMark, which the
 * dispatcher turns into a 700 SSIP INDEX MARK. We push ONLY named MARK events
 * (not unnamed WORD-boundary events).
 */

#include "ringbuffer.h"

#include <espeak-ng/speak_lib.h>

static void voicego_espeak_ng_emit_marks(voicego_espeak_ctx *ctx,
                                         espeak_EVENT *events) {
    if (events == NULL) {
        return;
    }
    for (espeak_EVENT *e = events; e->type != espeakEVENT_LIST_TERMINATED; e++) {
        if (e->type == espeakEVENT_MARK && e->id.name != NULL) {
            voicego_rb_push_mark(ctx, e->id.name, (int32_t)e->audio_position);
        }
    }
}

int voicego_espeak_ng_callback(short *wav, int numsamples, espeak_EVENT *events) {
    voicego_espeak_ctx *ctx = NULL;
    if (events != NULL) {
        ctx = (voicego_espeak_ctx *)events[0].user_data;
    }
    if (ctx == NULL) {
        return 0; /* defensive — should never happen per espeak-ng's contract */
    }

    /* Cooperative cancel sidecar: if Go set the flag (via voicego_rb_set_cancel_sidecar
     * from cancel()), return 1 — espeak-ng's documented "abort synthesis"
     * signal. Doing this here keeps libespeak-ng mutation confined to the
     * CGoExecutor's pinned OS thread: cancel() raises the flag from any
     * goroutine, but the synth itself only exits via the C callback running
     * on the executor thread. Abort also completes this request's stream, so
     * mark eos before the nonzero return. */
    if (atomic_load_explicit(&ctx->cancel_sidecar, memory_order_acquire)) {
        atomic_store_explicit(&ctx->eos, 1, memory_order_release);
        return 1;
    }

    if (wav == NULL) {
        /* Synthesis complete — signal eos. Emit any marks carried on the final
         * event list before publishing eos so the consumer can drain them. */
        voicego_espeak_ng_emit_marks(ctx, events);
        atomic_store_explicit(&ctx->eos, 1, memory_order_release);
        return 0;
    }

    if (numsamples > 0) {
        /* wav points to numsamples shorts of S16 PCM at the engine sample rate.
         * Copy into the ringbuffer with BACKPRESSURE: the call blocks (on
         * espeak-ng's worker thread, NOT a Go thread) until the consumer drains
         * enough space for every byte, OR the cancel flag fires. We always
         * return 0 to continue — the cancel flag, not the return value, is how
         * we stop early. */
        size_t want = (size_t)numsamples * sizeof(short);
        (void)voicego_rb_write_blocking(ctx, (const uint8_t *)wav, want);
    }
    /* numsamples <= 0 with a non-NULL wav is an event-only block: it is NOT
     * end-of-synthesis (speak_lib.h). Fall through to emit the marks and keep
     * the stream open for the remaining callbacks. */
    voicego_espeak_ng_emit_marks(ctx, events);
    return 0;
}
