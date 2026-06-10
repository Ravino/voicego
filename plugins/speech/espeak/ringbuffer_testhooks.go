//go:build espeak_real

package espeak

// Test-only Go wrappers around the C SPSC ringbuffer primitives.
//
// cgo is not permitted in *_test.go files, so the ringbuffer
// backpressure/cancel C-level tests (ringbuffer_real_test.go) cannot
// call the C functions directly. These thin wrappers live in a regular
// (non-test) source file under the espeak_real build tag so the test can
// reach the C primitives without dragging libespeak synthesis in.
//
// They allocate/free their own ctx + backing buffer so a test can
// exercise voicego_rb_write_blocking / voicego_rb_read / cancel in
// isolation from espeak_Synth. NOT used by production code paths.

// #include <stdlib.h>
// #include "ringbuffer.h"
import "C"

import "unsafe"

// rbTestCtx is a standalone ringbuffer for tests: a C ctx + backing
// buffer, freed via free().
type rbTestCtx struct {
	ctx *C.voicego_espeak_ctx
	buf unsafe.Pointer
}

// newRBTestCtx allocates a ringbuffer of the given (power-of-two)
// capacity for direct C-level ringbuffer tests.
func newRBTestCtx(capBytes int) *rbTestCtx {
	ctx := (*C.voicego_espeak_ctx)(C.malloc(C.size_t(unsafe.Sizeof(C.voicego_espeak_ctx{}))))
	buf := C.malloc(C.size_t(capBytes))
	C.voicego_rb_init(ctx, (*C.uchar)(buf), C.size_t(capBytes))
	return &rbTestCtx{ctx: ctx, buf: buf}
}

func (r *rbTestCtx) free() {
	if r.buf != nil {
		C.free(r.buf)
		r.buf = nil
	}
	if r.ctx != nil {
		C.free(unsafe.Pointer(r.ctx))
		r.ctx = nil
	}
}

// writeBlocking wraps voicego_rb_write_blocking; returns bytes written.
func (r *rbTestCtx) writeBlocking(p []byte) int {
	if len(p) == 0 {
		return 0
	}
	return int(C.voicego_rb_write_blocking(r.ctx,
		(*C.uchar)(unsafe.Pointer(&p[0])), C.size_t(len(p))))
}

// read wraps voicego_rb_read; returns bytes copied into dst.
func (r *rbTestCtx) read(dst []byte) int {
	if len(dst) == 0 {
		return 0
	}
	return int(C.voicego_rb_read(r.ctx,
		(*C.uchar)(unsafe.Pointer(&dst[0])), C.size_t(len(dst))))
}

func (r *rbTestCtx) empty() bool     { return C.voicego_rb_empty(r.ctx) != 0 }
func (r *rbTestCtx) dropped() uint64 { return uint64(C.voicego_rb_dropped(r.ctx)) }
func (r *rbTestCtx) setCancelled()   { C.voicego_rb_set_cancelled(r.ctx) }
