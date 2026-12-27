#ifndef LUMEN_PLUGIN_BRIDGE_H
#define LUMEN_PLUGIN_BRIDGE_H

#include <stddef.h>
#include <stdint.h>
#include "lumen_tts.h"

#ifdef __cplusplus
extern "C" {
#endif

lumen_tts_status lumen_stream_run_bridge(lumen_tts_stream *stream,
                                                 uintptr_t handle,
                                                 char *err, size_t errlen);

#ifdef __cplusplus
}
#endif

#endif /* LUMEN_PLUGIN_BRIDGE_H */
