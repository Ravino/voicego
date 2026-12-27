#ifndef VESPER_PLUGIN_BRIDGE_H
#define VESPER_PLUGIN_BRIDGE_H

#include <stddef.h>
#include <stdint.h>
#include "vesper_tts.h"

#ifdef __cplusplus
extern "C" {
#endif

vesper_tts_status vesper_stream_run_bridge(vesper_tts_stream *stream,
                                         uintptr_t handle,
                                         char *err, size_t errlen);

#ifdef __cplusplus
}
#endif

#endif /* VESPER_PLUGIN_BRIDGE_H */
