//go:build rhvoice_real

/* voicego_rhvoice_* callbacks — the pure-C glue registered in
 * RHVoice_init_params at RHVoice_new_tts_engine time. Built ONLY under the
 * rhvoice_real build tag (the only TU here referring to <RHVoice.h>); under the
 * default build the ringbuffer is gated out and the pure-Go stub backend is
 * used.
 *
 * THREADING / per-request routing: RHVoice registers these callbacks ONCE per
 * engine (not per synth). The per-request context is routed via the user_data
 * pointer the caller passes to RHVoice_new_message; RHVoice forwards it verbatim
 * into every callback for that message. We pass our voicego_rhvoice_ctx* there,
 * so each in-flight synth's callbacks land in the right ringbuffer.
 *
 * Why pure C: RHVoice invokes play_speech from inside RHVoice_speak on the
 * synth-worker goroutine's pinned OS thread. Keeping the producer side pure C
 * means the only Go entry per request is the consumer goroutine's
 * voicego_rh_read loop — no //export trampoline on the audio hot path.
 *
 * VARIANT C — set_sample_rate: unlike the Phase-4 monolith (which ignored the
 * callback and probed the rate at init), set_sample_rate RECORDS the rate
 * RHVoice reports into the per-request ctx (voicego_rh_set_reported_rate). The
 * Go consumer reads it back and stamps each AudioChunk with it, so a voice that
 * reports a non-default rate streams correctly — and 24000 (rhvoice) flows
 * alongside 22050 (espeak-ng) through one sink with each true rate on the wire.
 *
 * INDEX MARKS: RHVoice delivers SSML <mark name="..."/> via process_mark. We
 * push each named mark into the ringbuffer's bounded mark queue, stamped with
 * the bytes produced so far; the Go consumer drains it and emits an AudioChunk
 * IndexMark. We do NOT wire word_starts / sentence_starts — only named marks
 * carry a client-meaningful index-mark identifier.
 */

#include "ringbuffer.h"

#include <RHVoice.h>

/* set_sample_rate: RHVoice calls this first (and again if the rate changes).
 * Record the reported rate into the per-request ctx so the Go side can stamp it
 * on every AudioChunk. Return 0 would signal an error to RHVoice. */
int voicego_rhvoice_set_sample_rate(int sample_rate, void *user_data) {
    voicego_rhvoice_ctx *ctx = (voicego_rhvoice_ctx *)user_data;
    if (ctx != NULL && sample_rate > 0) {
        voicego_rh_set_reported_rate(ctx, sample_rate);
    }
    return 1;
}

/* play_speech: RHVoice delivers `count` int16 samples of mono PCM at the engine
 * sample rate (24000 on Debian 13). We copy them into the per-request
 * ringbuffer with BACKPRESSURE. Return 0 to STOP synthesis (our cancel path);
 * non-zero to continue. */
int voicego_rhvoice_play_speech(const short *samples, unsigned int count,
                                void *user_data) {
    voicego_rhvoice_ctx *ctx = (voicego_rhvoice_ctx *)user_data;
    if (ctx == NULL) {
        return 0; /* No per-request context — abort this synth. */
    }
    if (atomic_load_explicit(&ctx->cancelled, memory_order_acquire)) {
        return 0; /* Cancel requested — tell RHVoice to stop. */
    }
    if (samples == NULL || count == 0) {
        return 1; /* Nothing to copy; keep going. */
    }
    size_t want = (size_t)count * sizeof(short);
    (void)voicego_rh_write_blocking(ctx, (const uint8_t *)samples, want);
    /* If the blocking write returned early because of cancel, stop synthesis. */
    if (atomic_load_explicit(&ctx->cancelled, memory_order_acquire)) {
        return 0;
    }
    return 1;
}

/* process_mark: SSML <mark name="..."/>. Push the named mark; the Go consumer
 * surfaces it as an AudioChunk IndexMark. Return non-zero to continue. */
int voicego_rhvoice_process_mark(const char *name, void *user_data) {
    voicego_rhvoice_ctx *ctx = (voicego_rhvoice_ctx *)user_data;
    if (ctx != NULL && name != NULL) {
        voicego_rh_push_mark(ctx, name);
    }
    return 1;
}
