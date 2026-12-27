//go:build linux && vesper_real && cgo

#include "vesper_bridge.h"

extern int goVesperPCM(uintptr_t handle, int16_t *samples, size_t count,
                      uint32_t rate);

static int vesper_pcm_bridge(void *userdata, const int16_t *samples,
                            size_t count, uint32_t rate) {
    return goVesperPCM((uintptr_t)userdata, (int16_t *)samples, count, rate);
}

vesper_tts_status vesper_stream_run_bridge(vesper_tts_stream *stream,
                                         uintptr_t handle,
                                         char *err, size_t errlen) {
    return vesper_tts_stream_run(stream, vesper_pcm_bridge, (void *)handle,
                                err, errlen);
}
