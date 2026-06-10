//go:build espeak_real

// Package espeak backend selected by the espeak_real build tag.
// Requires libespeak headers + runtime — Debian 13 ships them in
// `libespeak-dev` (vanilla, not espeak-ng); the runtime DSO is
// `/lib/x86_64-linux-gnu/libespeak.so.1`. See voicego/SPEC.md §8.1.
//
// CGO justification: libespeak is the canonical C TTS implementation;
// there is no pure-Go reimplementation. Vanilla espeak's API is
// process-global (espeak_Initialize / espeak_Terminate), so this
// backend imposes a one-instance-per-process invariant — see
// initOnce guard.
package espeak

// #cgo espeak_real LDFLAGS: -lespeak
// #include <stdlib.h>
// #include <string.h>
// #include <espeak/speak_lib.h>
// #include "ringbuffer.h"
//
// // Declared in callback.c (compiled as a sibling .c file in this
// // package under the espeak_real build tag).
// int voicego_espeak_callback(short *wav, int numsamples,
//                             espeak_EVENT *events);
//
// // Wrappers so Go code does not need to cast function pointers.
// static int voicego_set_callback(void) {
//     espeak_SetSynthCallback(voicego_espeak_callback);
//     return 0;
// }
//
// static int voicego_synth(const char *text, size_t sz,
//                          voicego_espeak_ctx *ctx) {
//     // Per speak_lib.h: espeak_Synth(text, size, position, position_type,
//     //                               end_position, flags, unique_identifier,
//     //                               user_data).
//     // user_data is delivered into the callback via events[0].user_data.
//     unsigned int uid = 0;
//     return (int)espeak_Synth(text, sz, 0,
//                              POS_CHARACTER, 0,
//                              espeakCHARS_UTF8 | espeakSSML,
//                              &uid, ctx);
// }
import "C"

import (
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"unsafe"
)

// engineSampleRate is the PCM rate vanilla espeak emits. Used to
// validate espeak_Initialize's return value.
const engineSampleRate = 22050

// realBackend is the libespeak-backed backend. All espeak_* calls
// route through here. Per SPEC §8.1 the engine is process-global; we
// guard double-init via initOnce.
type realBackend struct {
	logger *slog.Logger

	mu         sync.Mutex
	initOnce   sync.Once
	terminated atomic.Bool

	// active is the in-flight handle (if any). cancel() looks it up
	// to know whether espeak_Cancel is meaningful.
	active *realHandle
}

func defaultBackend(logger *slog.Logger) backend {
	if logger == nil {
		logger = slog.Default()
	}
	return &realBackend{logger: logger}
}

// initOnceErr captures the first init failure for the process. Init
// is a one-shot espeak_Initialize call; subsequent attempts on the
// same process MUST return the same error (or success) without
// re-entering espeak.
var (
	processInitOnce sync.Once
	processInitErr  error
)

func (b *realBackend) init(buflenMS int, voiceDataPath string) error {
	processInitOnce.Do(func() {
		var cpath *C.char
		if voiceDataPath != "" {
			cpath = C.CString(voiceDataPath)
		}
		rate := C.espeak_Initialize(
			C.AUDIO_OUTPUT_RETRIEVAL,
			C.int(buflenMS),
			cpath,
			0,
		)
		if cpath != nil {
			C.free(unsafe.Pointer(cpath))
		}
		if rate < 0 {
			processInitErr = fmt.Errorf("%w: espeak_Initialize returned %d",
				ErrEspeakInit, int(rate))
			return
		}
		if int(rate) != engineSampleRate {
			processInitErr = fmt.Errorf("%w: espeak_Initialize returned rate %d, want %d",
				ErrEspeakInit, int(rate), engineSampleRate)
			return
		}
		C.voicego_set_callback()
	})
	return processInitErr
}

func (b *realBackend) terminate() error {
	if !b.terminated.CompareAndSwap(false, true) {
		return nil
	}
	// Defensive cancel in case a watchdog raced us. Then terminate.
	C.espeak_Cancel()
	if rc := C.espeak_Terminate(); rc != C.EE_OK {
		return fmt.Errorf("espeak: espeak_Terminate returned %d", int(rc))
	}
	return nil
}

func (b *realBackend) listVoices(lang string) ([]voiceInfo, error) {
	// espeak_ListVoices(NULL) returns the full catalogue terminated
	// by a NULL pointer. We filter by lang in Go.
	pp := C.espeak_ListVoices(nil)
	if pp == nil {
		return nil, nil
	}
	var out []voiceInfo
	// pp is **espeak_VOICE, NULL-terminated.
	for i := 0; ; i++ {
		v := (**C.espeak_VOICE)(unsafe.Pointer(uintptr(unsafe.Pointer(pp)) +
			uintptr(i)*unsafe.Sizeof(uintptr(0))))
		if *v == nil {
			break
		}
		entry := *v
		info := voiceInfo{
			Name:     C.GoString(entry.name),
			Language: primaryLanguage(C.GoString(entry.languages)),
			Gender:   genderFromESpeak(int(entry.gender)),
		}
		if lang == "" || info.Language == lang {
			out = append(out, info)
		}
	}
	return out, nil
}

func genderFromESpeak(g int) string {
	switch g {
	case 1:
		return "male"
	case 2:
		return "female"
	}
	return ""
}

func (b *realBackend) setVoice(name string) error {
	if name == "" {
		return nil
	}
	cname := C.CString(name)
	defer C.free(unsafe.Pointer(cname))
	rc := C.espeak_SetVoiceByName(cname)
	return mapEspeakError(int(rc), "espeak_SetVoiceByName("+name+")")
}

// mapEspeakError translates an espeak_ERROR int into a Go error.
// EE_OK returns nil; other codes wrap one of the package sentinels
// with the op name stamped on the message so the operator can
// correlate with libespeak debug output.
//
// Lives in the espeak_real backend file because the stub backend
// produces its errors directly via fmt.Errorf — there is no place
// in the default build that consumes raw espeak_ERROR ints.
func mapEspeakError(code int, op string) error {
	switch code {
	case int(C.EE_OK):
		return nil
	case 2: // EE_NOT_FOUND in vanilla espeak
		return fmt.Errorf("%s: %w", op, ErrVoiceNotFound)
	case 1: // EE_INTERNAL_ERROR
		return fmt.Errorf("%s: %w", op, ErrEspeakSynth)
	default:
		return fmt.Errorf("%s: %w (code=%d)", op, ErrEspeakSynth, code)
	}
}

func (b *realBackend) setParams(rate, pitch, volume int) error {
	if rc := C.espeak_SetParameter(C.espeakRATE, C.int(rate), 0); rc != C.EE_OK {
		return fmt.Errorf("espeak: SetParameter(RATE,%d) = %d", rate, int(rc))
	}
	if rc := C.espeak_SetParameter(C.espeakPITCH, C.int(pitch), 0); rc != C.EE_OK {
		return fmt.Errorf("espeak: SetParameter(PITCH,%d) = %d", pitch, int(rc))
	}
	if rc := C.espeak_SetParameter(C.espeakVOLUME, C.int(volume), 0); rc != C.EE_OK {
		return fmt.Errorf("espeak: SetParameter(VOLUME,%d) = %d", volume, int(rc))
	}
	return nil
}

// realHandle is a synthHandle backed by the vendored C SPSC
// ringbuffer. The C ringbuffer + its backing byte array are both
// C.malloc'd in synth() and C.free'd in release().
type realHandle struct {
	ctx     *C.voicego_espeak_ctx
	buf     unsafe.Pointer // C.malloc'd byte array, ctx->buf
	bufSize int
}

func (b *realBackend) synth(text string) (synthHandle, error) {
	// Allocate the ringbuffer context + backing buffer in C land
	// so the espeak callback (which we cannot prove won't touch
	// these pointers post-return) is safe.
	ctx := (*C.voicego_espeak_ctx)(C.malloc(C.size_t(unsafe.Sizeof(C.voicego_espeak_ctx{}))))
	if ctx == nil {
		return nil, errors.New("espeak: malloc(ctx) failed")
	}
	buf := C.malloc(C.size_t(defaultRingbufferCap))
	if buf == nil {
		C.free(unsafe.Pointer(ctx))
		return nil, errors.New("espeak: malloc(buf) failed")
	}
	C.voicego_rb_init(ctx, (*C.uchar)(buf), C.size_t(defaultRingbufferCap))

	h := &realHandle{
		ctx:     ctx,
		buf:     buf,
		bufSize: defaultRingbufferCap,
	}

	ctext := C.CString(text)
	defer C.free(unsafe.Pointer(ctext))

	b.mu.Lock()
	b.active = h
	b.mu.Unlock()

	rc := C.voicego_synth(ctext, C.size_t(len(text)), ctx)
	if rc != C.EE_OK {
		b.mu.Lock()
		b.active = nil
		b.mu.Unlock()
		C.free(unsafe.Pointer(buf))
		C.free(unsafe.Pointer(ctx))
		return nil, mapEspeakError(int(rc), "espeak_Synth")
	}
	return h, nil
}

func (b *realBackend) synchronize() error {
	if rc := C.espeak_Synchronize(); rc != C.EE_OK {
		return fmt.Errorf("espeak: espeak_Synchronize = %d", int(rc))
	}
	return nil
}

func (b *realBackend) cancel() error {
	// Break any callback currently blocked in voicego_rb_write_blocking
	// out of its backpressure wait BEFORE espeak_Cancel. This is the
	// deadlock-freedom guarantee: the watchdog fires cancel() because
	// ctx fired, which ALSO makes the consumer goroutine stop draining
	// (it exits on cmd.ctx.Done). A callback blocked waiting for the
	// (now-idle) consumer to free space would otherwise hang espeak's
	// worker thread forever — espeak_Synchronize would never return and
	// the serializer would be stuck. Setting the cancel flag (release-
	// store) makes the blocked callback acquire-load it on its next spin
	// and return immediately. We set it on the active handle's ctx; the
	// flag lives on ctx, which release() frees only AFTER synchronize()
	// has returned (worker truly stopped), so this is a live pointer.
	b.mu.Lock()
	h := b.active
	b.mu.Unlock()
	if h != nil && h.ctx != nil {
		C.voicego_rb_set_cancelled(h.ctx)
	}
	if rc := C.espeak_Cancel(); rc != C.EE_OK {
		return fmt.Errorf("espeak: espeak_Cancel = %d", int(rc))
	}
	return nil
}

func (b *realBackend) release(h synthHandle) {
	rh, ok := h.(*realHandle)
	if !ok {
		return
	}
	b.mu.Lock()
	if b.active == rh {
		b.active = nil
	}
	b.mu.Unlock()
	// Teardown safety: set the cancel flag before freeing ctx->buf so
	// that even if (against the serializer contract) a callback were
	// still blocked in voicego_rb_write_blocking, it breaks out instead
	// of touching freed memory. In the normal flow this is redundant —
	// release() runs only after synchronize() returned, i.e. espeak's
	// worker has finished and no callback is in flight — but it is the
	// belt-and-suspenders for the "consumer stops while producer
	// blocked" teardown path the spec demands we cover everywhere.
	if rh.ctx != nil {
		C.voicego_rb_set_cancelled(rh.ctx)
	}
	if rh.buf != nil {
		C.free(rh.buf)
		rh.buf = nil
	}
	if rh.ctx != nil {
		C.free(unsafe.Pointer(rh.ctx))
		rh.ctx = nil
	}
}

func (h *realHandle) read(dst []byte) int {
	if h.ctx == nil || len(dst) == 0 {
		return 0
	}
	n := C.voicego_rb_read(h.ctx, (*C.uchar)(unsafe.Pointer(&dst[0])), C.size_t(len(dst)))
	return int(n)
}

func (h *realHandle) eos() bool {
	if h.ctx == nil {
		return true
	}
	return C.voicego_rb_eos(h.ctx) != 0
}

func (h *realHandle) empty() bool {
	if h.ctx == nil {
		return true
	}
	return C.voicego_rb_empty(h.ctx) != 0
}

func (h *realHandle) dropped() uint64 {
	if h.ctx == nil {
		return 0
	}
	return uint64(C.voicego_rb_dropped(h.ctx))
}
