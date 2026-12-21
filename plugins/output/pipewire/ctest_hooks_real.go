//go:build pipewire_real && voicego_ctest

package pipewire

// Test-only cgo wrappers around the pure-C PipeWire RT render gate and SPSC
// ring. Built ONLY with -tags pipewire_real,voicego_ctest so production
// real-tag builds carry no test-only code. The C hooks live in
// backend_pipewire.go's preamble behind #ifdef VOICEGO_PIPEWIRE_CTEST; the
// CFLAGS directive below is package-scoped and defines that macro only when
// this file is part of the build.

// #cgo CFLAGS: -DVOICEGO_PIPEWIRE_CTEST=1
/*
#include <stdint.h>
#include <stddef.h>
#include <stdlib.h>

void *voicego_pw_test_alloc(void);
void voicego_pw_test_free(void *handle);
int voicego_pw_test_init_ring(void *handle, int ring_bytes, int frame_bytes);
int voicego_pw_test_write(void *handle, const void *data, int len);
int voicego_pw_test_write_space(void *handle);
int voicego_pw_test_read_space(void *handle);
void voicego_pw_test_set_active(void *handle, int active);
int voicego_pw_test_start_stream(void *handle, int frames);
void voicego_pw_test_set_paused(void *handle, int paused);
void voicego_pw_test_set_draining(void *handle, int draining);
uint64_t voicego_pw_test_rt_progress(void *handle);
void voicego_pw_test_set_closing(void *handle, int closing);
void voicego_pw_test_render(void *handle, void *dst, int frames);
uint32_t voicego_pw_test_select_frames(uint32_t max_frames, uint32_t period_frames,
                                        uint64_t requested, int have_requested);
int voicego_pw_test_version_has_requested(const char *version);
int voicego_pw_test_lib_has_requested(void *entry);
const char *voicego_pw_test_lib_version(void *entry);
uint64_t voicego_pw_test_take_underruns(void *handle);
void *voicego_pw_test_lib_acquire(const char *path);
void voicego_pw_test_lib_release(void *entry);
int voicego_pw_test_lib_refs(const char *path);
int voicego_pw_test_lib_loaded(const char *path);
*/
import "C"

import "unsafe"

type ctPwCtx struct {
	p          unsafe.Pointer
	frameBytes int
}

func ctNewPwCtx() *ctPwCtx {
	p := C.voicego_pw_test_alloc()
	if p == nil {
		panic("voicego_pw_test_alloc returned NULL")
	}
	return &ctPwCtx{p: p}
}

func (c *ctPwCtx) free() {
	if c != nil && c.p != nil {
		C.voicego_pw_test_free(c.p)
		c.p = nil
	}
}

func (c *ctPwCtx) initRing(ringBytes, frameBytes int) bool {
	if C.voicego_pw_test_init_ring(c.p, C.int(ringBytes), C.int(frameBytes)) != 0 {
		return false
	}
	c.frameBytes = frameBytes
	return true
}

func (c *ctPwCtx) write(data []byte) int {
	if len(data) == 0 {
		return 0
	}
	return int(C.voicego_pw_test_write(c.p, unsafe.Pointer(&data[0]), C.int(len(data))))
}

func (c *ctPwCtx) writeSpace() int { return int(C.voicego_pw_test_write_space(c.p)) }
func (c *ctPwCtx) readSpace() int  { return int(C.voicego_pw_test_read_space(c.p)) }

func (c *ctPwCtx) setActive(v bool) {
	iv := C.int(0)
	if v {
		iv = 1
	}
	C.voicego_pw_test_set_active(c.p, iv)
}

func (c *ctPwCtx) startStream(frames int) int {
	return int(C.voicego_pw_test_start_stream(c.p, C.int(frames)))
}

func (c *ctPwCtx) setPaused(v bool) {
	iv := C.int(0)
	if v {
		iv = 1
	}
	C.voicego_pw_test_set_paused(c.p, iv)
}

func (c *ctPwCtx) setDraining(v bool) {
	iv := C.int(0)
	if v {
		iv = 1
	}
	C.voicego_pw_test_set_draining(c.p, iv)
}

func (c *ctPwCtx) rtProgress() uint64 {
	return uint64(C.voicego_pw_test_rt_progress(c.p))
}

func (c *ctPwCtx) setClosing(v bool) {
	iv := C.int(0)
	if v {
		iv = 1
	}
	C.voicego_pw_test_set_closing(c.p, iv)
}

func (c *ctPwCtx) render(frames int) []byte {
	fb := c.frameBytes
	out := make([]byte, frames*fb)
	C.voicego_pw_test_render(c.p, unsafe.Pointer(&out[0]), C.int(frames))
	return out
}

func (c *ctPwCtx) takeUnderruns() uint64 {
	return uint64(C.voicego_pw_test_take_underruns(c.p))
}

func ctSelectFrames(maxFrames, periodFrames uint32, requested uint64, haveRequested bool) uint32 {
	have := C.int(0)
	if haveRequested {
		have = 1
	}
	return uint32(C.voicego_pw_test_select_frames(C.uint32_t(maxFrames), C.uint32_t(periodFrames), C.uint64_t(requested), have))
}

func ctVersionHasRequested(version string) bool {
	cv := C.CString(version)
	defer C.free(unsafe.Pointer(cv))
	return C.voicego_pw_test_version_has_requested(cv) != 0
}

func ctLibHasRequested(entry unsafe.Pointer) bool {
	return C.voicego_pw_test_lib_has_requested(entry) != 0
}

func ctLibVersion(entry unsafe.Pointer) string {
	return C.GoString(C.voicego_pw_test_lib_version(entry))
}

func ctLibAcquire(path string) unsafe.Pointer {
	cpath := C.CString(path)
	defer C.free(unsafe.Pointer(cpath))
	return C.voicego_pw_test_lib_acquire(cpath)
}

func ctLibRelease(entry unsafe.Pointer) { C.voicego_pw_test_lib_release(entry) }

func ctLibRefs(path string) int {
	cpath := C.CString(path)
	defer C.free(unsafe.Pointer(cpath))
	return int(C.voicego_pw_test_lib_refs(cpath))
}

func ctLibLoaded(path string) bool {
	cpath := C.CString(path)
	defer C.free(unsafe.Pointer(cpath))
	return C.voicego_pw_test_lib_loaded(cpath) != 0
}
