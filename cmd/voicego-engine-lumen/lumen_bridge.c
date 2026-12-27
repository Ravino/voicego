//go:build linux && lumen_real && cgo

#include "lumen_bridge.h"

extern int goLumenPCM(uintptr_t handle, int16_t *samples, size_t count,
                          uint32_t rate);

static int lumen_pcm_bridge(void *userdata, const int16_t *samples,
                                size_t count, uint32_t rate) {
    return goLumenPCM((uintptr_t)userdata, (int16_t *)samples, count, rate);
}

lumen_tts_status lumen_stream_run_bridge(lumen_tts_stream *stream,
                                                 uintptr_t handle,
                                                 char *err, size_t errlen) {
    return lumen_tts_stream_run(stream, lumen_pcm_bridge,
                                    (void *)handle, err, errlen);
}
