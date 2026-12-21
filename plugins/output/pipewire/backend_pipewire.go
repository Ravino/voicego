//go:build pipewire_real

// Package pipewire real backend selected by the pipewire_real build tag.
//
// CGO justification: there is no pure-Go PipeWire client library; the native
// libpipewire-0.3 stream API is the only supported way to create an
// in-process pw_stream output node with an RT process callback. The library
// is loaded dynamically with dlopen(RTLD_NOW|RTLD_LOCAL) so a missing
// libpipewire-0.3.so.0 degrades to Probe/Open returning ErrUnavailable
// instead of preventing voicegod from starting and no libpipewire DT_NEEDED
// is acquired. Headers are needed only at build time (libpipewire-0.3-dev).
package pipewire

/*
// Headers-only include paths: libpipewire is dlopen'd at runtime, so we must
// NOT pass pkg-config's --libs (-lpipewire-0.3). A fixed CFLAGS list keeps
// libpipewire out of DT_NEEDED even on linkers that do not default to
// --as-needed. Install libpipewire-0.3-dev (or distro headers at these paths).
#cgo CFLAGS: -I/usr/include/pipewire-0.3 -I/usr/include/spa-0.2 -D_REENTRANT
#cgo LDFLAGS: -ldl -lpthread

#include <pipewire/pipewire.h>
#include <spa/param/audio/raw.h>
// format-utils.h provides spa_format_audio_raw_build/parse in both SPA 0.2
// (PipeWire 0.3.x, where raw-utils.h does not exist) and 1.x (where it
// includes raw-utils.h). Do not include raw-utils.h directly.
#include <spa/param/audio/format-utils.h>
#include <spa/buffer/buffer.h>
#include <spa/utils/dict.h>
#include <spa/utils/hook.h>
#include <stdatomic.h>
#include <stddef.h>
#include <stdint.h>
#include <stdio.h>
#include <stdarg.h>
#include <stdlib.h>
#include <string.h>
#include <errno.h>
#include <dlfcn.h>
#include <pthread.h>
#include <time.h>

// --- dynamically resolved libpipewire-0.3.so.0 function table ---------------

typedef struct {
    void (*pw_init)(int *argc, char **argv[]);
    void (*pw_deinit)(void);
    // Optional (present since 0.3.0): runtime library version string. Used to
    // decide at runtime whether struct pw_buffer carries the .requested field
    // added in PipeWire 0.3.49, independently of build-time headers.
    const char *(*pw_get_library_version)(void);
    struct pw_main_loop *(*pw_main_loop_new)(const struct spa_dict *props);
    void (*pw_main_loop_destroy)(struct pw_main_loop *loop);
    struct pw_loop *(*pw_main_loop_get_loop)(struct pw_main_loop *loop);
    int (*pw_main_loop_run)(struct pw_main_loop *loop);
    int (*pw_main_loop_quit)(struct pw_main_loop *loop);
    struct pw_context *(*pw_context_new)(struct pw_loop *main_loop, struct pw_properties *props, size_t user_data_size);
    void (*pw_context_destroy)(struct pw_context *context);
    struct pw_core *(*pw_context_connect)(struct pw_context *context, struct pw_properties *properties, size_t user_data_size);
    int (*pw_core_disconnect)(struct pw_core *core);
    struct pw_properties *(*pw_properties_new)(const char *key, ...);
    int (*pw_properties_set)(struct pw_properties *properties, const char *key, const char *value);
    void (*pw_properties_free)(struct pw_properties *properties);
    struct pw_stream *(*pw_stream_new)(struct pw_core *core, const char *name, struct pw_properties *props);
    void (*pw_stream_destroy)(struct pw_stream *stream);
    void (*pw_stream_add_listener)(struct pw_stream *stream, struct spa_hook *listener, const struct pw_stream_events *events, void *data);
    int (*pw_stream_connect)(struct pw_stream *stream, enum pw_direction direction, uint32_t target_id, enum pw_stream_flags flags, const struct spa_pod **params, uint32_t n_params);
    int (*pw_stream_disconnect)(struct pw_stream *stream);
    int (*pw_stream_get_state)(struct pw_stream *stream, const char **error);
    struct pw_buffer *(*pw_stream_dequeue_buffer)(struct pw_stream *stream);
    int (*pw_stream_queue_buffer)(struct pw_stream *stream, struct pw_buffer *buffer);
    int (*pw_stream_set_active)(struct pw_stream *stream, bool active);
    uint32_t (*pw_stream_get_node_id)(struct pw_stream *stream);
} voicego_pw_api;

#define VG_PW_MAX_LIBS 8
typedef struct {
    char path[256];
    void *dl;
    voicego_pw_api api;
    // refs counts live Open/Probe users of this exact path. pw_init is called
    // on the 0->1 transition and pw_deinit + dlclose on 1->0, so each path has
    // its own ref-counted init/deinit lifetime. Guarded by vg_pw_lib_mu.
    int refs;
    // has_requested is true when the loaded runtime library is >= 0.3.49 and
    // therefore provides struct pw_buffer.requested. Determined from the
    // runtime version string, NOT from the compile-time headers: release
    // binaries built on older headers (e.g. PipeWire 0.3.48 on Ubuntu 22.04)
    // may run against a newer libpipewire at runtime.
    int has_requested;
    char version[32];
} voicego_pw_lib;

static pthread_mutex_t vg_pw_lib_mu = PTHREAD_MUTEX_INITIALIZER;
static voicego_pw_lib vg_pw_libs[VG_PW_MAX_LIBS];
static int vg_pw_libs_n = 0;

// vg_pw_version_at_least parses a "major.minor.micro" library version string
// (e.g. "1.4.2", "0.3.48") and reports whether it is >= the wanted version.
// Missing/empty/unparseable strings report false (conservative: caller then
// avoids reading version-gated struct fields).
static int vg_pw_version_at_least(const char *v, int want_major, int want_minor, int want_micro) {
    if (!v || !v[0]) return 0;
    int major = 0, minor = 0, micro = 0;
    int n = sscanf(v, "%d.%d.%d", &major, &minor, &micro);
    if (n < 2) return 0;
    if (major != want_major) return major > want_major;
    if (minor != want_minor) return minor > want_minor;
    return micro >= want_micro;
}

static void vg_pw_set_err(char *buf, size_t len, const char *fmt, ...) {
    if (!buf || len == 0) return;
    va_list ap;
    va_start(ap, fmt);
    vsnprintf(buf, len, fmt, ap);
    va_end(ap);
    buf[len - 1] = '\0';
}

// vg_pw_lib_acquire looks up (or dlopen's) the library at path, calls its
// pw_init on the first live user, and returns the cached entry with a held
// reference. Every successful acquire must be paired with vg_pw_lib_release.
static voicego_pw_lib *vg_pw_lib_acquire(const char *path, char *errbuf, size_t errlen) {
    if (!path || !path[0]) {
        vg_pw_set_err(errbuf, errlen, "empty library name");
        return NULL;
    }
    pthread_mutex_lock(&vg_pw_lib_mu);
    voicego_pw_lib *e = NULL;
    int is_new = 0;
    void *dl = NULL;
    const char *missing = NULL;
    voicego_pw_api api;
    for (int i = 0; i < vg_pw_libs_n; i++) {
        if (strcmp(vg_pw_libs[i].path, path) == 0) {
            e = &vg_pw_libs[i];
            break;
        }
    }
    if (!e) {
        if (vg_pw_libs_n >= VG_PW_MAX_LIBS) {
            pthread_mutex_unlock(&vg_pw_lib_mu);
            vg_pw_set_err(errbuf, errlen, "too many distinct pipewire library paths");
            return NULL;
        }
        e = &vg_pw_libs[vg_pw_libs_n];
        memset(e, 0, sizeof(*e));
        strncpy(e->path, path, sizeof(e->path) - 1);
        is_new = 1;
    }
    if (!e->dl) {
        dlerror();
        dl = dlopen(path, RTLD_NOW | RTLD_LOCAL);
        if (!dl) {
            const char *de = dlerror();
            vg_pw_set_err(errbuf, errlen, "%s", de ? de : "dlopen failed");
            if (is_new) memset(e, 0, sizeof(*e));
            pthread_mutex_unlock(&vg_pw_lib_mu);
            return NULL;
        }
        memset(&api, 0, sizeof(api));
        missing = NULL;

#define VG_LOAD(field, sym) do { \
            void *vg_sym = dlsym(dl, #sym); \
            if (!vg_sym) { missing = #sym; goto lib_load_fail; } \
            memcpy(&api.field, &vg_sym, sizeof(vg_sym)); \
        } while (0)

        VG_LOAD(pw_init, pw_init);
        VG_LOAD(pw_deinit, pw_deinit);
        // Optional symbol: leave NULL if an ancient library lacks it.
        {
            void *vg_sym = dlsym(dl, "pw_get_library_version");
            if (vg_sym) memcpy(&api.pw_get_library_version, &vg_sym, sizeof(vg_sym));
        }
        VG_LOAD(pw_main_loop_new, pw_main_loop_new);
        VG_LOAD(pw_main_loop_destroy, pw_main_loop_destroy);
        VG_LOAD(pw_main_loop_get_loop, pw_main_loop_get_loop);
        VG_LOAD(pw_main_loop_run, pw_main_loop_run);
        VG_LOAD(pw_main_loop_quit, pw_main_loop_quit);
        VG_LOAD(pw_context_new, pw_context_new);
        VG_LOAD(pw_context_destroy, pw_context_destroy);
        VG_LOAD(pw_context_connect, pw_context_connect);
        VG_LOAD(pw_core_disconnect, pw_core_disconnect);
        VG_LOAD(pw_properties_new, pw_properties_new);
        VG_LOAD(pw_properties_set, pw_properties_set);
        VG_LOAD(pw_properties_free, pw_properties_free);
        VG_LOAD(pw_stream_new, pw_stream_new);
        VG_LOAD(pw_stream_destroy, pw_stream_destroy);
        VG_LOAD(pw_stream_add_listener, pw_stream_add_listener);
        VG_LOAD(pw_stream_connect, pw_stream_connect);
        VG_LOAD(pw_stream_disconnect, pw_stream_disconnect);
        VG_LOAD(pw_stream_get_state, pw_stream_get_state);
        VG_LOAD(pw_stream_dequeue_buffer, pw_stream_dequeue_buffer);
        VG_LOAD(pw_stream_queue_buffer, pw_stream_queue_buffer);
        VG_LOAD(pw_stream_set_active, pw_stream_set_active);
        VG_LOAD(pw_stream_get_node_id, pw_stream_get_node_id);
#undef VG_LOAD
        const char *libver = api.pw_get_library_version ? api.pw_get_library_version() : NULL;
        e->has_requested = vg_pw_version_at_least(libver, 0, 3, 49);
        if (libver) {
            strncpy(e->version, libver, sizeof(e->version) - 1);
            e->version[sizeof(e->version) - 1] = '\0';
        }
        e->dl = dl;
        e->api = api;
    }
    if (e->refs == 0) {
        e->api.pw_init(NULL, NULL);
    }
    e->refs++;
    if (is_new) vg_pw_libs_n++;
    voicego_pw_lib *result = e;
    pthread_mutex_unlock(&vg_pw_lib_mu);
    return result;

lib_load_fail:
    vg_pw_set_err(errbuf, errlen, "missing symbol %s", missing ? missing : "?");
    dlclose(dl);
    if (is_new) memset(e, 0, sizeof(*e));
    pthread_mutex_unlock(&vg_pw_lib_mu);
    return NULL;
}

static void vg_pw_lib_release(voicego_pw_lib *e) {
    if (!e) return;
    pthread_mutex_lock(&vg_pw_lib_mu);
    if (e->refs > 0) {
        e->refs--;
        if (e->refs == 0) {
            if (e->api.pw_deinit) e->api.pw_deinit();
            if (e->dl) {
                dlclose(e->dl);
                e->dl = NULL;
            }
            memset(&e->api, 0, sizeof(e->api));
        }
    }
    pthread_mutex_unlock(&vg_pw_lib_mu);
}

// --- handle + SPSC ring + RT render ----------------------------------------

typedef struct voicego_pw_handle voicego_pw_handle;
struct voicego_pw_handle {
    const voicego_pw_api *api;
    voicego_pw_lib *lib;
    struct pw_main_loop *ml;
    struct pw_context *context;
    struct pw_core *core;
    struct pw_stream *stream;
    struct spa_hook stream_listener;
    // stream_events must outlive the stream: pw_stream_add_listener keeps a
    // pointer to the events table until the stream is destroyed.
    struct pw_stream_events stream_events;
    int stream_connected;
    pthread_t thread;
    int thread_started;

    pthread_mutex_t state_mu;
    pthread_cond_t state_cv;
    int open_done;
    int open_rc;
    char open_err[256];
    int loop_done;

    char client_name[128];
    char target[256];

    uint8_t *ring;
    size_t ring_cap;
    _Atomic uint64_t ring_head;
    _Atomic uint64_t ring_tail;
    uint32_t frame_bytes;

    // gate is the RT render start state:
    //   0 = inactive (discard residual via read-side advance, play silence)
    //   1 = priming (play silence, keep prefilled ring data, no underrun)
    //   2 = active streaming
    _Atomic int gate;
    _Atomic int paused;
    _Atomic int draining;
    _Atomic int closing;
    _Atomic uint64_t underruns;

    _Atomic int state;
    _Atomic int had_connected;
    _Atomic int lost;
    _Atomic int lost_status;
    _Atomic int resync;
    _Atomic int negotiated_rate;
    _Atomic int negotiated_format;
    _Atomic int negotiated_channels;
    _Atomic int negotiated_once;
    _Atomic int format_ok;
    // process_seq counts RT render calls that actually consumed queued ring
    // bytes while active and unpaused (idle/priming/paused/empty callbacks do
    // not count). The writer compares it across a full-ring backpressure wait
    // to tell a wedged RT consumer from normal graph-quantum pacing.
    _Atomic uint64_t process_seq;
    char error[160];

    int req_rate;
    int req_period_frames;
    int ring_periods;
    int req_format_id; // 0 = f32le, 1 = s16le
    // runtime_has_requested is set from the dlopen'd library version: true
    // when struct pw_buffer.requested exists at runtime (>= 0.3.49), even if
    // the build headers predate the field.
    int runtime_has_requested;
};

struct voicego_pw_params {
    const char *library;
    const char *client_name;
    const char *target;
    int rate;
    int period_frames;
    int ring_bytes;
    int ring_periods;
    int frame_bytes;
    int format_id;
};

static size_t vg_pw_next_pow2(size_t n) {
    size_t p = 1;
    while (p < n && p < (size_t)1 << 30) p <<= 1;
    return p;
}

static void vg_pw_init_handle(voicego_pw_handle *h) {
    atomic_init(&h->ring_head, 0);
    atomic_init(&h->ring_tail, 0);
    atomic_init(&h->gate, 0);
    atomic_init(&h->paused, 0);
    atomic_init(&h->draining, 0);
    atomic_init(&h->closing, 0);
    atomic_init(&h->underruns, 0);
    atomic_init(&h->state, PW_STREAM_STATE_UNCONNECTED);
    atomic_init(&h->had_connected, 0);
    atomic_init(&h->lost, 0);
    atomic_init(&h->lost_status, 0);
    atomic_init(&h->resync, 0);
    atomic_init(&h->negotiated_rate, 0);
    atomic_init(&h->negotiated_format, 0);
    atomic_init(&h->negotiated_channels, 0);
    atomic_init(&h->negotiated_once, 0);
    atomic_init(&h->format_ok, 1);
    atomic_init(&h->process_seq, 0);
}

static size_t vg_pw_ring_write(voicego_pw_handle *h, const uint8_t *src, size_t n) {
    if (!h || !h->ring || !src || n == 0) return 0;
    uint64_t head = atomic_load_explicit(&h->ring_head, memory_order_relaxed);
    uint64_t tail = atomic_load_explicit(&h->ring_tail, memory_order_acquire);
    size_t used = (size_t)(head - tail);
    size_t freeb = h->ring_cap - used;
    if (n > freeb) n = freeb;
    if (n == 0) return 0;
    size_t mask = h->ring_cap - 1;
    size_t pos = (size_t)(head & (uint64_t)mask);
    size_t first = h->ring_cap - pos;
    if (first > n) first = n;
    memcpy(h->ring + pos, src, first);
    if (n > first) memcpy(h->ring, src + first, n - first);
    atomic_store_explicit(&h->ring_head, head + (uint64_t)n, memory_order_release);
    return n;
}

static size_t vg_pw_ring_read(voicego_pw_handle *h, uint8_t *dst, size_t want) {
    if (!h || !h->ring || !dst || want == 0) return 0;
    uint64_t tail = atomic_load_explicit(&h->ring_tail, memory_order_relaxed);
    uint64_t head = atomic_load_explicit(&h->ring_head, memory_order_acquire);
    size_t avail = (size_t)(head - tail);
    size_t n = want < avail ? want : avail;
    if (n == 0) return 0;
    size_t mask = h->ring_cap - 1;
    size_t pos = (size_t)(tail & (uint64_t)mask);
    size_t first = h->ring_cap - pos;
    if (first > n) first = n;
    memcpy(dst, h->ring + pos, first);
    if (n > first) memcpy(dst + first, h->ring, n - first);
    atomic_store_explicit(&h->ring_tail, tail + (uint64_t)n, memory_order_release);
    return n;
}

static void vg_pw_ring_discard(voicego_pw_handle *h) {
    if (!h || !h->ring) return;
    uint64_t head = atomic_load_explicit(&h->ring_head, memory_order_acquire);
    atomic_store_explicit(&h->ring_tail, head, memory_order_release);
}

static size_t vg_pw_ring_used(voicego_pw_handle *h) {
    uint64_t head = atomic_load_explicit(&h->ring_head, memory_order_acquire);
    uint64_t tail = atomic_load_explicit(&h->ring_tail, memory_order_acquire);
    return (size_t)(head - tail);
}

static size_t vg_pw_ring_free(voicego_pw_handle *h) {
    uint64_t head = atomic_load_explicit(&h->ring_head, memory_order_relaxed);
    uint64_t tail = atomic_load_explicit(&h->ring_tail, memory_order_acquire);
    return h->ring_cap - (size_t)(head - tail);
}

static size_t vg_pw_prefill_zero(voicego_pw_handle *h, size_t want) {
    if (!h || !h->ring || want == 0) return 0;
    uint64_t head = atomic_load_explicit(&h->ring_head, memory_order_relaxed);
    uint64_t tail = atomic_load_explicit(&h->ring_tail, memory_order_acquire);
    size_t used = (size_t)(head - tail);
    size_t freeb = h->ring_cap - used;
    if (want > freeb) want = freeb;
    want -= want % h->frame_bytes;
    if (want == 0) return 0;
    size_t mask = h->ring_cap - 1;
    size_t pos = (size_t)(head & (uint64_t)mask);
    size_t first = h->ring_cap - pos;
    if (first > want) first = want;
    memset(h->ring + pos, 0, first);
    if (want > first) memset(h->ring, 0, want - first);
    atomic_store_explicit(&h->ring_head, head + (uint64_t)want, memory_order_release);
    return want / h->frame_bytes;
}

// vg_pw_buffer_requested reads struct pw_buffer.requested. The field was added
// in PipeWire 0.3.49, so with older build headers it is accessed through the
// documented ABI position immediately after b->size. Callers MUST only use
// this when the loaded runtime library has requested (runtime_has_requested)
// and must never call it on a pre-0.3.49 runtime, whose pw_buffer is shorter.
static uint64_t vg_pw_buffer_requested(const struct pw_buffer *b) {
#if PW_CHECK_VERSION(0, 3, 49)
    return b->requested;
#else
    uint64_t requested = 0;
    const unsigned char *base = (const unsigned char *)b;
    memcpy(&requested, base + offsetof(struct pw_buffer, size) + sizeof(uint64_t),
           sizeof(requested));
    return requested;
#endif
}

// vg_pw_fallback_frames bounds the render chunk when pw_buffer.requested is
// unavailable (runtime < 0.3.49) or zero. It must NOT fall back to
// d->maxsize: PipeWire may size buffers up to clock.max-quantum (observed
// 12288 frames = 256 ms at 48 kHz), far larger than the configured ring
// (default 8 * 20 ms = 160 ms) and the intended ~20 ms graph period; that
// drains the ring and pads silence every callback (stutter + one underrun per
// callback). Instead round the requested latency period up to a power of two
// so it covers typical graph quantum snapping while staying close to the
// configured latency.
static uint32_t vg_pw_fallback_frames(uint32_t max_frames, uint32_t period_frames) {
    uint32_t target = period_frames > 0 ? period_frames : 1;
    uint32_t fallback = 1;
    while (fallback < target && fallback < (1u << 30)) fallback <<= 1;
    if (max_frames > 0 && fallback > max_frames) fallback = max_frames;
    if (fallback == 0) fallback = 1;
    return fallback;
}

// vg_pw_select_frames chooses the number of frames to render for one process
// callback from the buffer capacity, the configured period and the runtime's
// suggested requested frame count.
static uint32_t vg_pw_select_frames(uint32_t max_frames, uint32_t period_frames,
                                    uint64_t requested, int have_requested) {
    uint32_t frames = max_frames;
    if (have_requested && requested > 0) {
        if (requested < (uint64_t)frames) frames = (uint32_t)requested;
    } else {
        frames = vg_pw_fallback_frames(max_frames, period_frames);
    }
    if (frames == 0) frames = 1;
    return frames;
}

// vg_pw_render is the pure-C RT render gate (split from the stream process
// callback so the voicego_ctest hooks can exercise it without a server).
// Gate priority: closing -> gate==0 discard residual (read-side advance, no
// underrun) -> gate==1 priming (zero output, keep prefilled ring, no underrun)
// -> paused freeze (zero output, no ring advance, no underrun) -> normal read
// with silence padding + one underrun on short read.
static void vg_pw_render(voicego_pw_handle *h, uint8_t *dst, size_t want) {
    if (!dst || want == 0) return;
    if (atomic_load_explicit(&h->closing, memory_order_acquire)) {
        memset(dst, 0, want);
        return;
    }
    int gate = atomic_load_explicit(&h->gate, memory_order_acquire);
    if (gate == 0) {
        vg_pw_ring_discard(h);
        memset(dst, 0, want);
        return;
    }
    if (gate == 1) {
        memset(dst, 0, want);
        return;
    }
    if (atomic_load_explicit(&h->paused, memory_order_acquire)) {
        memset(dst, 0, want);
        return;
    }
    if (!atomic_load_explicit(&h->format_ok, memory_order_acquire)) {
        memset(dst, 0, want);
        return;
    }
    size_t got = vg_pw_ring_read(h, dst, want);
    if (got > 0) {
        atomic_fetch_add_explicit(&h->process_seq, 1, memory_order_relaxed);
    }
    if (got < want) {
        memset(dst + got, 0, want - got);
        // During Drain the final partial quantum is intentional
        // end-of-utterance silence, not a playback glitch.
        if (!atomic_load_explicit(&h->draining, memory_order_acquire)) {
            atomic_fetch_add_explicit(&h->underruns, 1, memory_order_relaxed);
        }
    }
}

static void vg_pw_on_process(void *data) {
    voicego_pw_handle *h = (voicego_pw_handle *)data;
    struct pw_buffer *b = h->api->pw_stream_dequeue_buffer(h->stream);
    if (!b) return;
    struct spa_buffer *buf = b->buffer;
    if (!buf || buf->n_datas == 0) {
        h->api->pw_stream_queue_buffer(h->stream, b);
        return;
    }
    struct spa_data *d = &buf->datas[0];
    struct spa_chunk *chunk = d->chunk;
    uint8_t *dst = (uint8_t *)d->data;
    if (!dst || !chunk) {
        h->api->pw_stream_queue_buffer(h->stream, b);
        return;
    }
    uint32_t frame_bytes = h->frame_bytes;
    uint32_t max_frames = frame_bytes ? d->maxsize / frame_bytes : 0;
    uint64_t requested = 0;
    int have_requested = h->runtime_has_requested;
    if (have_requested) requested = vg_pw_buffer_requested(b);
    uint32_t period_frames = h->req_period_frames > 0 ? (uint32_t)h->req_period_frames : 0;
    uint32_t frames = vg_pw_select_frames(max_frames, period_frames, requested, have_requested);
    size_t want = (size_t)frames * frame_bytes;
    if (want > d->maxsize) want = d->maxsize;
    chunk->offset = 0;
    chunk->stride = (int32_t)frame_bytes;
    chunk->flags = 0;
    vg_pw_render(h, dst, want);
    chunk->size = (uint32_t)want;
    b->size = (uint64_t)(frame_bytes ? want / frame_bytes : 0);
    h->api->pw_stream_queue_buffer(h->stream, b);
}

static void vg_pw_on_state_changed(void *data, enum pw_stream_state old,
                                   enum pw_stream_state state, const char *error) {
    voicego_pw_handle *h = (voicego_pw_handle *)data;
    (void)old;
    if (state == PW_STREAM_STATE_ERROR) {
        if (error) {
            size_t n = strlen(error);
            if (n >= sizeof(h->error)) n = sizeof(h->error) - 1;
            memcpy(h->error, error, n);
            h->error[n] = '\0';
        } else {
            h->error[0] = '\0';
        }
        atomic_store_explicit(&h->lost_status, 0x51, memory_order_relaxed);
        atomic_store_explicit(&h->lost, 1, memory_order_release);
    } else if (state == PW_STREAM_STATE_PAUSED || state == PW_STREAM_STATE_STREAMING) {
        atomic_store_explicit(&h->had_connected, 1, memory_order_release);
    } else if (state == PW_STREAM_STATE_UNCONNECTED) {
        if (atomic_load_explicit(&h->had_connected, memory_order_acquire)) {
            atomic_store_explicit(&h->lost, 1, memory_order_release);
        }
    }
    atomic_store_explicit(&h->state, (int)state, memory_order_release);
}

static void vg_pw_on_param_changed(void *data, uint32_t id, const struct spa_pod *param) {
    voicego_pw_handle *h = (voicego_pw_handle *)data;
    if (id != SPA_PARAM_Format || !param) return;
    struct spa_audio_info_raw info;
    memset(&info, 0, sizeof(info));
    if (spa_format_audio_raw_parse(param, &info) < 0) {
        atomic_store_explicit(&h->format_ok, 0, memory_order_release);
        atomic_store_explicit(&h->resync, 1, memory_order_release);
        return;
    }
    enum spa_audio_format want_format = h->req_format_id == 1
        ? SPA_AUDIO_FORMAT_S16_LE : SPA_AUDIO_FORMAT_F32_LE;
    int ok = (info.format == want_format) &&
             ((int)info.rate == h->req_rate) &&
             (info.channels == 2);
    atomic_store_explicit(&h->negotiated_rate, (int)info.rate, memory_order_release);
    atomic_store_explicit(&h->negotiated_format, (int)info.format, memory_order_release);
    atomic_store_explicit(&h->negotiated_channels, (int)info.channels, memory_order_release);
    atomic_exchange_explicit(&h->negotiated_once, 1, memory_order_acq_rel);
    if (!ok) {
        atomic_store_explicit(&h->format_ok, 0, memory_order_release);
        atomic_store_explicit(&h->resync, 1, memory_order_release);
    }
}

// vg_pw_setup_objects creates the PipeWire context/core/stream. It runs on the
// loop-owning thread (before pw_main_loop_run) so every loop-bound call is
// issued from the thread that runs the loop, per the spa loop contract.
static int vg_pw_setup_objects(voicego_pw_handle *h) {
    const voicego_pw_api *api = h->api;

    h->context = api->pw_context_new(api->pw_main_loop_get_loop(h->ml), NULL, 0);
    if (!h->context) {
        vg_pw_set_err(h->open_err, sizeof(h->open_err), "pw_context_new failed");
        return -1002;
    }
    h->core = api->pw_context_connect(h->context, NULL, 0);
    if (!h->core) {
        vg_pw_set_err(h->open_err, sizeof(h->open_err),
                      "cannot connect to PipeWire daemon: %s", strerror(errno));
        return -1002;
    }

    struct pw_properties *props = api->pw_properties_new(NULL);
    if (!props) {
        vg_pw_set_err(h->open_err, sizeof(h->open_err), "pw_properties_new failed");
        return -1002;
    }
    api->pw_properties_set(props, "media.type", "Audio");
    api->pw_properties_set(props, "media.category", "Playback");
    api->pw_properties_set(props, "media.role", "Accessibility");
    api->pw_properties_set(props, "application.name", "voicego");
    api->pw_properties_set(props, "node.name", h->client_name);
    char latency[64];
    snprintf(latency, sizeof(latency), "%d/%d", h->req_period_frames, h->req_rate);
    api->pw_properties_set(props, "node.latency", latency);
    if (h->target[0]) {
        api->pw_properties_set(props, "target.object", h->target);
        api->pw_properties_set(props, "node.target", h->target);
    }

    // Ownership of props is taken by pw_stream_new (even on failure).
    h->stream = api->pw_stream_new(h->core, h->client_name, props);
    if (!h->stream) {
        vg_pw_set_err(h->open_err, sizeof(h->open_err), "pw_stream_new failed");
        return -1002;
    }

    memset(&h->stream_events, 0, sizeof(h->stream_events));
    h->stream_events.version = PW_VERSION_STREAM_EVENTS;
    h->stream_events.state_changed = vg_pw_on_state_changed;
    h->stream_events.param_changed = vg_pw_on_param_changed;
    h->stream_events.process = vg_pw_on_process;
    api->pw_stream_add_listener(h->stream, &h->stream_listener, &h->stream_events, h);

    uint8_t podbuf[1024];
    memset(podbuf, 0, sizeof(podbuf));
    struct spa_pod_builder builder;
    memset(&builder, 0, sizeof(builder));
    spa_pod_builder_init(&builder, podbuf, sizeof(podbuf));
    struct spa_audio_info_raw info;
    memset(&info, 0, sizeof(info));
    info.format = h->req_format_id == 1 ? SPA_AUDIO_FORMAT_S16_LE : SPA_AUDIO_FORMAT_F32_LE;
    info.rate = (uint32_t)h->req_rate;
    info.channels = 2;
    info.flags = SPA_AUDIO_FLAG_UNPOSITIONED;
    struct spa_pod *pod = spa_format_audio_raw_build(&builder, SPA_PARAM_EnumFormat, &info);
    if (!pod) {
        vg_pw_set_err(h->open_err, sizeof(h->open_err), "spa_format_audio_raw_build failed");
        return -1002;
    }
    const struct spa_pod *pods[1] = { pod };
    enum pw_stream_flags flags = PW_STREAM_FLAG_AUTOCONNECT | PW_STREAM_FLAG_RT_PROCESS | PW_STREAM_FLAG_MAP_BUFFERS;
    int res = api->pw_stream_connect(h->stream, PW_DIRECTION_OUTPUT, PW_ID_ANY, flags, pods, 1);
    if (res < 0) {
        vg_pw_set_err(h->open_err, sizeof(h->open_err),
                      "pw_stream_connect failed: %s", strerror(-res));
        return -1002;
    }
    h->stream_connected = 1;
    return 0;
}

static void vg_pw_destroy_objects(voicego_pw_handle *h) {
    if (h->stream) {
        if (h->stream_connected) {
            h->api->pw_stream_disconnect(h->stream);
            h->stream_connected = 0;
        }
        h->api->pw_stream_destroy(h->stream);
        h->stream = NULL;
    }
    if (h->core) {
        h->api->pw_core_disconnect(h->core);
        h->core = NULL;
    }
    if (h->context) {
        h->api->pw_context_destroy(h->context);
        h->context = NULL;
    }
    if (h->ml) {
        h->api->pw_main_loop_destroy(h->ml);
        h->ml = NULL;
    }
}

// vg_pw_loop_thread owns the PipeWire main loop for the lifetime of the
// handle. Setup, pw_main_loop_run (which calls spa_loop_control_enter/leave
// internally), and object teardown all execute on this one thread.
static void *vg_pw_loop_thread(void *arg) {
    voicego_pw_handle *h = (voicego_pw_handle *)arg;
    int rc = vg_pw_setup_objects(h);

    pthread_mutex_lock(&h->state_mu);
    h->open_rc = rc;
    h->open_done = 1;
    if (rc != 0) h->loop_done = 1;
    pthread_cond_broadcast(&h->state_cv);
    pthread_mutex_unlock(&h->state_mu);

    if (rc == 0) {
        int lrc = h->api->pw_main_loop_run(h->ml);
        if (!atomic_load_explicit(&h->closing, memory_order_acquire)) {
            if (lrc < 0) atomic_store_explicit(&h->lost_status, 0x52, memory_order_relaxed);
            atomic_store_explicit(&h->lost, 1, memory_order_release);
        }
        pthread_mutex_lock(&h->state_mu);
        h->loop_done = 1;
        pthread_mutex_unlock(&h->state_mu);
    }

    // pw_main_loop_run has left the loop before returning; destroy every
    // loop-bound object on this same thread (teardown happens after the
    // library's leave, matching standard single-threaded main-loop usage).
    vg_pw_destroy_objects(h);
    return NULL;
}

// --- exported C API used by Go ---------------------------------------------

int voicego_pw_open(const struct voicego_pw_params *params, void **out, char *errbuf, size_t errlen) {
    if (errbuf && errlen) errbuf[0] = '\0';
    if (!params || !out) return -1002;
    voicego_pw_lib *lib = vg_pw_lib_acquire(params->library, errbuf, errlen);
    if (!lib) return -1001;
    const voicego_pw_api *api = &lib->api;

    voicego_pw_handle *h = (voicego_pw_handle *)calloc(1, sizeof(*h));
    if (!h) {
        vg_pw_set_err(errbuf, errlen, "out of memory");
        vg_pw_lib_release(lib);
        return -1002;
    }
    h->api = api;
    h->lib = lib;
    int mu_ok = (pthread_mutex_init(&h->state_mu, NULL) == 0);
    int cv_ok = mu_ok && (pthread_cond_init(&h->state_cv, NULL) == 0);
    if (!mu_ok || !cv_ok) {
        vg_pw_set_err(errbuf, errlen, "pthread sync init failed");
        if (mu_ok) pthread_mutex_destroy(&h->state_mu);
        if (cv_ok) pthread_cond_destroy(&h->state_cv);
        free(h);
        vg_pw_lib_release(lib);
        return -1002;
    }
    vg_pw_init_handle(h);
    h->req_rate = params->rate;
    h->req_period_frames = params->period_frames;
    h->ring_periods = params->ring_periods;
    h->frame_bytes = (uint32_t)params->frame_bytes;
    h->req_format_id = params->format_id;
    h->runtime_has_requested = lib->has_requested;
    strncpy(h->client_name, params->client_name ? params->client_name : "voicego", sizeof(h->client_name) - 1);
    if (params->target) strncpy(h->target, params->target, sizeof(h->target) - 1);

    if (h->frame_bytes == 0) h->frame_bytes = 8;
    size_t want_bytes = params->ring_bytes > 0 ? (size_t)params->ring_bytes : (size_t)h->frame_bytes;
    h->ring_cap = vg_pw_next_pow2(want_bytes);
    if (h->ring_cap < h->frame_bytes) h->ring_cap = h->frame_bytes;
    h->ring = (uint8_t *)calloc(1, h->ring_cap);
    if (!h->ring) {
        vg_pw_set_err(errbuf, errlen, "out of memory (ringbuffer %zu bytes)", h->ring_cap);
        goto fail_nothread;
    }

    h->ml = api->pw_main_loop_new(NULL);
    if (!h->ml) {
        vg_pw_set_err(errbuf, errlen, "pw_main_loop_new failed");
        goto fail_nothread;
    }
    // The loop thread creates the context/core/stream, runs the loop, and
    // destroys them again on the same thread. Open waits for setup completion.
    if (pthread_create(&h->thread, NULL, vg_pw_loop_thread, h) != 0) {
        vg_pw_set_err(errbuf, errlen, "pthread_create failed");
        goto fail_nothread;
    }
    h->thread_started = 1;

    pthread_mutex_lock(&h->state_mu);
    while (!h->open_done) pthread_cond_wait(&h->state_cv, &h->state_mu);
    int rc = h->open_rc;
    if (rc != 0) {
        vg_pw_set_err(errbuf, errlen, "%s", h->open_err[0] ? h->open_err : "pipewire open failed");
    }
    pthread_mutex_unlock(&h->state_mu);
    if (rc != 0) {
        // The loop thread destroys any partial objects before exiting.
        pthread_join(h->thread, NULL);
        h->thread_started = 0;
        pthread_mutex_destroy(&h->state_mu);
        pthread_cond_destroy(&h->state_cv);
        free(h->ring);
        free(h);
        vg_pw_lib_release(lib);
        return rc;
    }
    *out = h;
    return 0;

fail_nothread:
    vg_pw_destroy_objects(h);
    pthread_mutex_destroy(&h->state_mu);
    pthread_cond_destroy(&h->state_cv);
    free(h->ring);
    free(h);
    vg_pw_lib_release(lib);
    return -1002;
}

void voicego_pw_close(void *handle) {
    voicego_pw_handle *h = (voicego_pw_handle *)handle;
    if (!h) return;
    atomic_store_explicit(&h->closing, 1, memory_order_release);
    if (h->thread_started) {
        // Serialize quit against the loop thread marking itself done so the
        // main-loop object cannot be destroyed while we call quit on it.
        pthread_mutex_lock(&h->state_mu);
        if (!h->loop_done && h->ml) {
            h->api->pw_main_loop_quit(h->ml);
        }
        pthread_mutex_unlock(&h->state_mu);
        pthread_join(h->thread, NULL);
        h->thread_started = 0;
    } else {
        vg_pw_destroy_objects(h);
    }
    voicego_pw_lib *lib = h->lib;
    pthread_mutex_destroy(&h->state_mu);
    pthread_cond_destroy(&h->state_cv);
    free(h->ring);
    h->ring = NULL;
    free(h);
    vg_pw_lib_release(lib);
}

int voicego_pw_write(void *handle, const void *src, int len) {
    voicego_pw_handle *h = (voicego_pw_handle *)handle;
    if (!h || !src || len <= 0) return 0;
    return (int)vg_pw_ring_write(h, (const uint8_t *)src, (size_t)len);
}

int voicego_pw_write_space(void *handle) {
    voicego_pw_handle *h = (voicego_pw_handle *)handle;
    if (!h) return 0;
    return (int)vg_pw_ring_free(h);
}

int voicego_pw_read_space(void *handle) {
    voicego_pw_handle *h = (voicego_pw_handle *)handle;
    if (!h) return 0;
    return (int)vg_pw_ring_used(h);
}

int voicego_pw_prefill_silence(void *handle, int frames) {
    voicego_pw_handle *h = (voicego_pw_handle *)handle;
    if (!h || frames <= 0) return 0;
    size_t want = (size_t)frames * (size_t)h->frame_bytes;
    return (int)vg_pw_prefill_zero(h, want);
}

// voicego_pw_start_stream begins an utterance deterministically: the RT gate
// enters priming (silence, ring preserved, no underrun), the ring is prefilled
// with one silent period, then the gate switches to active. The RT callback can
// never observe active with an empty ring between prefill and activation.
int voicego_pw_start_stream(void *handle, int frames) {
    voicego_pw_handle *h = (voicego_pw_handle *)handle;
    if (!h) return 0;
    atomic_store_explicit(&h->gate, 1, memory_order_release);
    int wrote = 0;
    if (frames > 0) {
        size_t want = (size_t)frames * (size_t)h->frame_bytes;
        wrote = (int)vg_pw_prefill_zero(h, want);
    }
    atomic_store_explicit(&h->gate, 2, memory_order_release);
    return wrote;
}

void voicego_pw_set_active(void *handle, int active) {
    voicego_pw_handle *h = (voicego_pw_handle *)handle;
    if (h) atomic_store_explicit(&h->gate, active ? 2 : 0, memory_order_release);
}

void voicego_pw_set_paused(void *handle, int paused) {
    voicego_pw_handle *h = (voicego_pw_handle *)handle;
    if (h) atomic_store_explicit(&h->paused, paused ? 1 : 0, memory_order_release);
}

void voicego_pw_set_draining(void *handle, int draining) {
    voicego_pw_handle *h = (voicego_pw_handle *)handle;
    if (h) atomic_store_explicit(&h->draining, draining ? 1 : 0, memory_order_release);
}

uint64_t voicego_pw_take_underruns(void *handle) {
    voicego_pw_handle *h = (voicego_pw_handle *)handle;
    if (!h) return 0;
    return atomic_exchange_explicit(&h->underruns, 0, memory_order_relaxed);
}

int voicego_pw_stream_state(void *handle) {
    voicego_pw_handle *h = (voicego_pw_handle *)handle;
    if (!h) return (int)PW_STREAM_STATE_ERROR;
    return atomic_load_explicit(&h->state, memory_order_acquire);
}

void voicego_pw_error_string(void *handle, char *buf, size_t len) {
    if (!buf || len == 0) return;
    buf[0] = '\0';
    voicego_pw_handle *h = (voicego_pw_handle *)handle;
    if (!h) return;
    strncpy(buf, h->error, len - 1);
    buf[len - 1] = '\0';
}

uint64_t voicego_pw_rt_progress(void *handle) {
    voicego_pw_handle *h = (voicego_pw_handle *)handle;
    if (!h) return 0;
    return atomic_load_explicit(&h->process_seq, memory_order_acquire);
}

void voicego_pw_device_status(void *handle, int *lost, int *resync, int *status) {
    voicego_pw_handle *h = (voicego_pw_handle *)handle;
    if (lost) *lost = h ? atomic_load_explicit(&h->lost, memory_order_acquire) : 0;
    if (resync) *resync = h ? atomic_load_explicit(&h->resync, memory_order_acquire) : 0;
    if (status) *status = h ? atomic_load_explicit(&h->lost_status, memory_order_relaxed) : 0;
}

int voicego_pw_reset_rate(void *handle) {
    voicego_pw_handle *h = (voicego_pw_handle *)handle;
    if (!h) return 0;
    if (!atomic_load_explicit(&h->resync, memory_order_acquire)) return 0;
    int r = atomic_load_explicit(&h->negotiated_rate, memory_order_acquire);
    return r > 0 ? r : h->req_rate;
}

void voicego_pw_achieved(void *handle, int *period, int *buffer, int *rate, int *channels) {
    voicego_pw_handle *h = (voicego_pw_handle *)handle;
    if (!h) {
        if (period) *period = 0;
        if (buffer) *buffer = 0;
        if (rate) *rate = 0;
        if (channels) *channels = 0;
        return;
    }
    int p = h->req_period_frames;
    if (period) *period = p;
    if (buffer) *buffer = p * h->ring_periods;
    int r = atomic_load_explicit(&h->negotiated_rate, memory_order_acquire);
    if (r <= 0) r = h->req_rate;
    if (rate) *rate = r;
    int ch = atomic_load_explicit(&h->negotiated_channels, memory_order_acquire);
    if (ch <= 0) ch = 2;
    if (channels) *channels = ch;
}

// --- probe (dlopen + daemon handshake + optional target resolve) ------------

typedef struct {
    _Atomic int done;
    _Atomic int found;
    _Atomic int error;
    int sync_seq;
    const char *target;
} vg_pw_probe_ctx;

static void vg_pw_probe_core_done(void *data, uint32_t id, int seq) {
    vg_pw_probe_ctx *p = (vg_pw_probe_ctx *)data;
    (void)id;
    if (seq >= p->sync_seq) atomic_store_explicit(&p->done, 1, memory_order_release);
}

static void vg_pw_probe_core_error(void *data, uint32_t id, int seq, int res, const char *message) {
    vg_pw_probe_ctx *p = (vg_pw_probe_ctx *)data;
    (void)id; (void)seq; (void)res; (void)message;
    atomic_store_explicit(&p->error, 1, memory_order_release);
    atomic_store_explicit(&p->done, 1, memory_order_release);
}

static void vg_pw_probe_registry_global(void *data, uint32_t id, uint32_t permissions,
                                        const char *type, uint32_t version,
                                        const struct spa_dict *props) {
    vg_pw_probe_ctx *p = (vg_pw_probe_ctx *)data;
    (void)permissions; (void)version;
    if (!p->target || !p->target[0]) return;
    if (!type || strcmp(type, "PipeWire:Interface:Node") != 0) return;
    int matched = 0;
    if (props) {
        const char *name = spa_dict_lookup(props, "node.name");
        const char *serial = spa_dict_lookup(props, "object.serial");
        const char *nodeid = spa_dict_lookup(props, "node.id");
        if (name && strcmp(name, p->target) == 0) matched = 1;
        if (!matched && serial && strcmp(serial, p->target) == 0) matched = 1;
        if (!matched && nodeid && strcmp(nodeid, p->target) == 0) matched = 1;
    }
    if (!matched) {
        char *end = NULL;
        long v = strtol(p->target, &end, 10);
        if (end != p->target && *end == '\0' && v >= 0 && (uint32_t)v == id) matched = 1;
    }
    if (matched) atomic_store_explicit(&p->found, 1, memory_order_release);
}

int voicego_pw_probe(const char *library, const char *target, int timeout_ms,
                     char *errbuf, size_t errlen) {
    if (errbuf && errlen) errbuf[0] = '\0';
    if (timeout_ms <= 0) timeout_ms = 250;
    voicego_pw_lib *lib = vg_pw_lib_acquire(library, errbuf, errlen);
    if (!lib) return -1001;
    const voicego_pw_api *api = &lib->api;

    int rc = -1002;
    struct pw_main_loop *ml = NULL;
    struct pw_loop *loop = NULL;
    int loop_entered = 0;
    struct pw_context *ctx = NULL;
    struct pw_core *core = NULL;
    struct pw_registry *registry = NULL;
    struct spa_hook core_hook;
    struct spa_hook reg_hook;
    int have_core_hook = 0;
    int have_reg_hook = 0;
    memset(&core_hook, 0, sizeof(core_hook));
    memset(&reg_hook, 0, sizeof(reg_hook));

    vg_pw_probe_ctx p;
    memset(&p, 0, sizeof(p));
    atomic_init(&p.done, 0);
    atomic_init(&p.found, 0);
    atomic_init(&p.error, 0);
    p.target = target;

    ml = api->pw_main_loop_new(NULL);
    if (!ml) {
        vg_pw_set_err(errbuf, errlen, "pw_main_loop_new failed");
        goto done;
    }
    loop = api->pw_main_loop_get_loop(ml);
    if (!loop || !loop->control) {
        vg_pw_set_err(errbuf, errlen, "pw_main_loop_get_loop failed");
        goto done;
    }
    // Probe iterates the loop manually on this thread; enter/leave bracket the
    // whole loop-thread section (setup, iterate, teardown) per spa loop rules.
    spa_loop_control_enter(loop->control);
    loop_entered = 1;

    ctx = api->pw_context_new(loop, NULL, 0);
    if (!ctx) {
        vg_pw_set_err(errbuf, errlen, "pw_context_new failed");
        goto done;
    }
    core = api->pw_context_connect(ctx, NULL, 0);
    if (!core) {
        vg_pw_set_err(errbuf, errlen, "cannot connect to PipeWire daemon: %s", strerror(errno));
        goto done;
    }

    struct pw_core_events ce;
    memset(&ce, 0, sizeof(ce));
    ce.version = PW_VERSION_CORE_EVENTS;
    ce.done = vg_pw_probe_core_done;
    ce.error = vg_pw_probe_core_error;
    pw_core_add_listener(core, &core_hook, &ce, &p);
    have_core_hook = 1;

    if (target && target[0]) {
        registry = pw_core_get_registry(core, PW_VERSION_REGISTRY, 0);
        if (!registry) {
            vg_pw_set_err(errbuf, errlen, "pw_core_get_registry failed");
            goto done;
        }
        struct pw_registry_events re;
        memset(&re, 0, sizeof(re));
        re.version = PW_VERSION_REGISTRY_EVENTS;
        re.global = vg_pw_probe_registry_global;
        pw_registry_add_listener(registry, &reg_hook, &re, &p);
        have_reg_hook = 1;
    }

    int seq = pw_core_sync(core, PW_ID_CORE, 0);
    if (seq < 0) {
        vg_pw_set_err(errbuf, errlen, "pw_core_sync failed: %s", strerror(-seq));
        goto done;
    }
    p.sync_seq = seq;

    struct timespec t0;
    clock_gettime(CLOCK_MONOTONIC, &t0);
    while (!atomic_load_explicit(&p.done, memory_order_acquire) &&
           !atomic_load_explicit(&p.error, memory_order_acquire)) {
        struct timespec tnow;
        clock_gettime(CLOCK_MONOTONIC, &tnow);
        long elapsed_ms = (long)(tnow.tv_sec - t0.tv_sec) * 1000L +
                          (long)(tnow.tv_nsec - t0.tv_nsec) / 1000000L;
        if (elapsed_ms >= timeout_ms) break;
        int wait_ms = timeout_ms - (int)elapsed_ms;
        if (wait_ms > 50) wait_ms = 50;
        if (wait_ms <= 0) break;
        pw_loop_iterate(loop, wait_ms);
    }

    if (atomic_load_explicit(&p.error, memory_order_acquire)) {
        rc = -1002;
        vg_pw_set_err(errbuf, errlen, "pipewire core error during handshake");
    } else if (!atomic_load_explicit(&p.done, memory_order_acquire)) {
        rc = -1004;
        vg_pw_set_err(errbuf, errlen, "pipewire probe timed out after %d ms", timeout_ms);
    } else if (target && target[0] && !atomic_load_explicit(&p.found, memory_order_acquire)) {
        rc = -1003;
        vg_pw_set_err(errbuf, errlen, "pipewire target node %s not found", target);
    } else {
        rc = 0;
    }

done:
    if (have_reg_hook) spa_hook_remove(&reg_hook);
    if (have_core_hook) spa_hook_remove(&core_hook);
    if (core) api->pw_core_disconnect(core);
    if (ctx) api->pw_context_destroy(ctx);
    if (loop_entered) spa_loop_control_leave(loop->control);
    if (ml) api->pw_main_loop_destroy(ml);
    vg_pw_lib_release(lib);
    return rc;
}

// --- test-only C hooks (built only with -tags pipewire_real,voicego_ctest) ---

#ifdef VOICEGO_PIPEWIRE_CTEST
void *voicego_pw_test_alloc(void) {
    voicego_pw_handle *h = (voicego_pw_handle *)calloc(1, sizeof(*h));
    if (!h) return NULL;
    vg_pw_init_handle(h);
    return h;
}

void voicego_pw_test_free(void *handle) {
    voicego_pw_handle *h = (voicego_pw_handle *)handle;
    if (!h) return;
    free(h->ring);
    free(h);
}

int voicego_pw_test_init_ring(void *handle, int ring_bytes, int frame_bytes) {
    voicego_pw_handle *h = (voicego_pw_handle *)handle;
    if (!h || frame_bytes <= 0) return -1;
    size_t want = ring_bytes > 0 ? (size_t)ring_bytes : (size_t)frame_bytes;
    h->ring_cap = vg_pw_next_pow2(want);
    if (h->ring_cap < (size_t)frame_bytes) h->ring_cap = (size_t)frame_bytes;
    h->frame_bytes = (uint32_t)frame_bytes;
    free(h->ring);
    h->ring = (uint8_t *)calloc(1, h->ring_cap);
    if (!h->ring) return -1;
    atomic_store(&h->ring_head, 0);
    atomic_store(&h->ring_tail, 0);
    return 0;
}

int voicego_pw_test_write(void *handle, const void *data, int len) {
    voicego_pw_handle *h = (voicego_pw_handle *)handle;
    if (!h || !data || len <= 0) return 0;
    return (int)vg_pw_ring_write(h, (const uint8_t *)data, (size_t)len);
}

int voicego_pw_test_write_space(void *handle) {
    voicego_pw_handle *h = (voicego_pw_handle *)handle;
    return h ? (int)vg_pw_ring_free(h) : 0;
}

int voicego_pw_test_read_space(void *handle) {
    voicego_pw_handle *h = (voicego_pw_handle *)handle;
    return h ? (int)vg_pw_ring_used(h) : 0;
}

void voicego_pw_test_set_active(void *handle, int active) {
    voicego_pw_handle *h = (voicego_pw_handle *)handle;
    if (h) atomic_store_explicit(&h->gate, active ? 2 : 0, memory_order_release);
}

int voicego_pw_test_start_stream(void *handle, int frames) {
    return voicego_pw_start_stream(handle, frames);
}

void voicego_pw_test_set_paused(void *handle, int paused) {
    voicego_pw_handle *h = (voicego_pw_handle *)handle;
    if (h) atomic_store(&h->paused, paused ? 1 : 0);
}

void voicego_pw_test_set_draining(void *handle, int draining) {
    if (handle) voicego_pw_set_draining(handle, draining);
}

uint64_t voicego_pw_test_rt_progress(void *handle) {
    voicego_pw_handle *h = (voicego_pw_handle *)handle;
    if (!h) return 0;
    return atomic_load_explicit(&h->process_seq, memory_order_acquire);
}

void voicego_pw_test_set_closing(void *handle, int closing) {
    voicego_pw_handle *h = (voicego_pw_handle *)handle;
    if (h) atomic_store(&h->closing, closing ? 1 : 0);
}

void voicego_pw_test_render(void *handle, void *dst, int frames) {
    voicego_pw_handle *h = (voicego_pw_handle *)handle;
    if (!h || !dst || frames <= 0) return;
    vg_pw_render(h, (uint8_t *)dst, (size_t)frames * (size_t)h->frame_bytes);
}

uint32_t voicego_pw_test_select_frames(uint32_t max_frames, uint32_t period_frames,
                                       uint64_t requested, int have_requested) {
    return vg_pw_select_frames(max_frames, period_frames, requested, have_requested);
}

int voicego_pw_test_version_has_requested(const char *version) {
    return vg_pw_version_at_least(version, 0, 3, 49);
}

int voicego_pw_test_lib_has_requested(void *entry) {
    voicego_pw_lib *e = (voicego_pw_lib *)entry;
    return e ? e->has_requested : 0;
}

const char *voicego_pw_test_lib_version(void *entry) {
    voicego_pw_lib *e = (voicego_pw_lib *)entry;
    return e ? e->version : "";
}

uint64_t voicego_pw_test_take_underruns(void *handle) {
    voicego_pw_handle *h = (voicego_pw_handle *)handle;
    if (!h) return 0;
    return atomic_exchange_explicit(&h->underruns, 0, memory_order_relaxed);
}

void *voicego_pw_test_lib_acquire(const char *path) {
    char err[256];
    err[0] = '\0';
    return (void *)vg_pw_lib_acquire(path, err, sizeof(err));
}

void voicego_pw_test_lib_release(void *entry) {
    vg_pw_lib_release((voicego_pw_lib *)entry);
}

int voicego_pw_test_lib_refs(const char *path) {
    int refs = -1;
    pthread_mutex_lock(&vg_pw_lib_mu);
    for (int i = 0; i < vg_pw_libs_n; i++) {
        if (strcmp(vg_pw_libs[i].path, path) == 0) {
            refs = vg_pw_libs[i].refs;
            break;
        }
    }
    pthread_mutex_unlock(&vg_pw_lib_mu);
    return refs;
}

int voicego_pw_test_lib_loaded(const char *path) {
    int loaded = 0;
    pthread_mutex_lock(&vg_pw_lib_mu);
    for (int i = 0; i < vg_pw_libs_n; i++) {
        if (strcmp(vg_pw_libs[i].path, path) == 0) {
            loaded = vg_pw_libs[i].dl != NULL;
            break;
        }
    }
    pthread_mutex_unlock(&vg_pw_lib_mu);
    return loaded;
}
#endif
*/
import "C"

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"
	"unsafe"

	intsink "voicego/internal/sink"
)

const (
	probeTimeoutMS     = 250
	defaultOpenTimeout = 5 * time.Second
)

// pipewireLibraryPath returns the shared object to dlopen. The default is the
// standard soname; VOICEGO_PIPEWIRE_LIBRARY overrides it (useful to point at
// a different install path or to test the missing-library degradation path).
func pipewireLibraryPath() string {
	if v := os.Getenv("VOICEGO_PIPEWIRE_LIBRARY"); v != "" {
		return v
	}
	return "libpipewire-0.3.so.0"
}

// probeBackend implements Prober for the real build. Prober receives no
// configuration, so it verifies dlopen + daemon reachability (and not a
// configured target node; Open enforces target resolution).
func probeBackend(ctx context.Context) error {
	return probeBackendTarget(ctx, "")
}

func probeBackendTarget(ctx context.Context, target string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	lib := pipewireLibraryPath()
	type result struct {
		rc  int
		msg string
	}
	ch := make(chan result, 1)
	go func() {
		clib := C.CString(lib)
		defer C.free(unsafe.Pointer(clib))
		ctgt := C.CString(target)
		defer C.free(unsafe.Pointer(ctgt))
		var errbuf [256]C.char
		rc := int(C.voicego_pw_probe(clib, ctgt, C.int(probeTimeoutMS), &errbuf[0], C.size_t(len(errbuf))))
		ch <- result{rc: rc, msg: C.GoString(&errbuf[0])}
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case r := <-ch:
		if r.rc == 0 {
			return nil
		}
		if r.rc == -1001 {
			return errLibraryUnavailable(r.msg)
		}
		if r.msg == "" {
			r.msg = fmt.Sprintf("pipewire probe failed (code %d)", r.rc)
		}
		return errUnavailable(r.msg)
	}
}

type realHandle struct {
	ptr          unsafe.Pointer
	logger       *slog.Logger
	periodFrames int
	ringPeriods  int
	frameBytes   int
	rate         int
	closeOnce    sync.Once
}

func defaultOpenBackend(ctx context.Context, cfg extraConfig, pcm intsink.PCMFormat, logger *slog.Logger) (pipewireHandle, resampler, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	period := cfg.periodFrames()
	frameBytes := cfg.Format.FrameBytes()
	formatID := 0
	if cfg.Format == DeviceFormatS16LE {
		formatID = 1
	}
	lib := pipewireLibraryPath()
	clib := C.CString(lib)
	defer C.free(unsafe.Pointer(clib))
	cname := C.CString(cfg.ClientName)
	defer C.free(unsafe.Pointer(cname))
	ctgt := C.CString(cfg.Target)
	defer C.free(unsafe.Pointer(ctgt))

	var params C.struct_voicego_pw_params
	params.library = clib
	params.client_name = cname
	params.target = ctgt
	params.rate = C.int(cfg.Rate)
	params.period_frames = C.int(period)
	params.ring_bytes = C.int(cfg.ringBytes())
	params.ring_periods = C.int(cfg.RingPeriods)
	params.frame_bytes = C.int(frameBytes)
	params.format_id = C.int(formatID)

	var out unsafe.Pointer
	var errbuf [256]C.char
	rc := int(C.voicego_pw_open(&params, &out, &errbuf[0], C.size_t(len(errbuf))))
	if rc != 0 {
		return nil, nil, openErrorFromRC(rc, C.GoString(&errbuf[0]))
	}
	h := &realHandle{
		ptr:          out,
		logger:       logger,
		periodFrames: period,
		ringPeriods:  cfg.RingPeriods,
		frameBytes:   frameBytes,
		rate:         cfg.Rate,
	}

	waitCtx := ctx
	var cancel context.CancelFunc
	if _, ok := ctx.Deadline(); !ok {
		waitCtx, cancel = context.WithTimeout(ctx, defaultOpenTimeout)
		defer cancel()
	}
	tick := time.NewTicker(2 * time.Millisecond)
	defer tick.Stop()
	for {
		st := int(C.voicego_pw_stream_state(out))
		if st == int(C.PW_STREAM_STATE_PAUSED) || st == int(C.PW_STREAM_STATE_STREAMING) {
			break
		}
		if st == int(C.PW_STREAM_STATE_ERROR) {
			var eb [160]C.char
			C.voicego_pw_error_string(out, &eb[0], C.size_t(len(eb)))
			msg := C.GoString(&eb[0])
			if msg == "" {
				msg = "pipewire stream entered error state"
			}
			h.close()
			return nil, nil, errOpenUnavailable(msg)
		}
		select {
		case <-waitCtx.Done():
			err := waitCtx.Err()
			h.close()
			return nil, nil, errOpenWait(err)
		case <-tick.C:
		}
	}

	r, err := newResampler(pcm.SampleRate, cfg.Rate, cfg.MaxChunkFrames)
	if err != nil {
		h.close()
		return nil, nil, err
	}
	return h, r, nil
}

func (h *realHandle) writePCM(pcm []byte) int {
	if h == nil || h.ptr == nil || len(pcm) == 0 {
		return 0
	}
	return int(C.voicego_pw_write(h.ptr, unsafe.Pointer(&pcm[0]), C.int(len(pcm))))
}

func (h *realHandle) writeSpace() int {
	if h == nil || h.ptr == nil {
		return 0
	}
	return int(C.voicego_pw_write_space(h.ptr))
}

func (h *realHandle) readSpace() int {
	if h == nil || h.ptr == nil {
		return 0
	}
	return int(C.voicego_pw_read_space(h.ptr))
}

func (h *realHandle) periodSleep() int64 {
	if h == nil || h.rate <= 0 || h.periodFrames <= 0 {
		return int64(time.Millisecond)
	}
	return int64(time.Second) * int64(h.periodFrames) / int64(h.rate)
}

func (h *realHandle) setActive(active bool) {
	if h == nil || h.ptr == nil {
		return
	}
	v := C.int(0)
	if active {
		v = 1
	}
	C.voicego_pw_set_active(h.ptr, v)
}

func (h *realHandle) startStream(frames int) int {
	if h == nil || h.ptr == nil || frames <= 0 {
		if h != nil && h.ptr != nil {
			C.voicego_pw_start_stream(h.ptr, 0)
		}
		return 0
	}
	return int(C.voicego_pw_start_stream(h.ptr, C.int(frames)))
}

func (h *realHandle) setPaused(paused bool) {
	if h == nil || h.ptr == nil {
		return
	}
	v := C.int(0)
	if paused {
		v = 1
	}
	C.voicego_pw_set_paused(h.ptr, v)
}

func (h *realHandle) setDraining(draining bool) {
	if h == nil || h.ptr == nil {
		return
	}
	v := C.int(0)
	if draining {
		v = 1
	}
	C.voicego_pw_set_draining(h.ptr, v)
}

func (h *realHandle) prefillSilence(frames int) int {
	if h == nil || h.ptr == nil || frames <= 0 {
		return 0
	}
	return int(C.voicego_pw_prefill_silence(h.ptr, C.int(frames)))
}

func (h *realHandle) readUnderruns() uint64 {
	if h == nil || h.ptr == nil {
		return 0
	}
	return uint64(C.voicego_pw_take_underruns(h.ptr))
}

func (h *realHandle) achieved() intsink.AchievedParams {
	if h == nil || h.ptr == nil {
		return intsink.AchievedParams{}
	}
	var period, buffer, rate, channels C.int
	C.voicego_pw_achieved(h.ptr, &period, &buffer, &rate, &channels)
	return intsink.AchievedParams{
		PeriodFrames:    int(period),
		BufferFrames:    int(buffer),
		SampleRate:      int(rate),
		Channels:        int(channels),
		BackendResample: false,
	}
}

func (h *realHandle) rtProgress() uint64 {
	if h == nil || h.ptr == nil {
		return 0
	}
	return uint64(C.voicego_pw_rt_progress(h.ptr))
}

func (h *realHandle) deviceStatus() (lost bool, resync bool, status int) {
	if h == nil || h.ptr == nil {
		return false, false, 0
	}
	var l, r, s C.int
	C.voicego_pw_device_status(h.ptr, &l, &r, &s)
	return l != 0, r != 0, int(s)
}

func (h *realHandle) resetSampleRate() int {
	if h == nil || h.ptr == nil {
		return 0
	}
	return int(C.voicego_pw_reset_rate(h.ptr))
}

func (h *realHandle) close() error {
	if h == nil {
		return nil
	}
	h.closeOnce.Do(func() {
		if h.ptr != nil {
			C.voicego_pw_close(h.ptr)
			h.ptr = nil
		}
	})
	return nil
}
