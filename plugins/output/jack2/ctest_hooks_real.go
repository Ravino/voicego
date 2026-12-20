//go:build jack_real && voicego_ctest

package jack2

// Test-only cgo wrappers around the pure-C JACK supervision callbacks.
// Built ONLY with the explicit `voicego_ctest` tag in addition to `jack_real`,
// so production real-tag builds carry no test-only code (Go or C). The C
// hooks they call live in backend_jack.go's preamble behind
// `#ifdef VOICEGO_JACK_CTEST`; the CFLAGS directive below is package-scoped
// and defines that macro only when this file is part of the build. They add
// no behaviour of their own; they simply invoke the same static callbacks
// jackd would call.

// #cgo CFLAGS: -DVOICEGO_JACK_CTEST=1
/*
#include <stdlib.h>
#include <stdint.h>

void *voicego_jack_test_alloc_ctx(void);
void voicego_jack_test_free_ctx(void *ctx);
void voicego_jack_test_fire_info_shutdown(void *ctx, int status);
void voicego_jack_test_fire_shutdown(void *ctx);
void voicego_jack_test_fire_rate_change(void *ctx, int rate);
int voicego_jack_test_take_shutdown(void *ctx, int *status);
int voicego_jack_test_take_rate_change(void *ctx);
int voicego_jack_test_is_lost(void *ctx, int *status);
int voicego_jack_test_rate_changed(void *ctx);
int voicego_jack_test_last_rate(void *ctx);

int voicego_jack_test_init_ring(void *ctx, size_t bytes);
size_t voicego_jack_test_ring_write(void *ctx, const void *data, size_t n);
size_t voicego_jack_test_read_space(void *ctx);
void voicego_jack_test_set_active(void *ctx, int active);
void voicego_jack_test_set_paused(void *ctx, int paused);
int voicego_jack_test_is_paused(void *ctx);
void voicego_jack_test_render(void *ctx, void *out_l, void *out_r, int nframes);
uint64_t voicego_jack_test_read_underruns(void *ctx);
*/
import "C"

import "unsafe"

type ctJackCtx struct {
	p unsafe.Pointer
}

func ctNewJackCtx() *ctJackCtx {
	p := C.voicego_jack_test_alloc_ctx()
	if p == nil {
		panic("voicego_jack_test_alloc_ctx returned NULL")
	}
	return &ctJackCtx{p: p}
}

func (c *ctJackCtx) free() {
	if c != nil && c.p != nil {
		C.voicego_jack_test_free_ctx(c.p)
		c.p = nil
	}
}

func (c *ctJackCtx) fireInfoShutdown(status int) {
	C.voicego_jack_test_fire_info_shutdown(c.p, C.int(status))
}

func (c *ctJackCtx) fireShutdown() {
	C.voicego_jack_test_fire_shutdown(c.p)
}

func (c *ctJackCtx) fireRateChange(rate int) {
	C.voicego_jack_test_fire_rate_change(c.p, C.int(rate))
}

func (c *ctJackCtx) takeShutdown() (bool, int) {
	var status C.int
	pending := C.voicego_jack_test_take_shutdown(c.p, &status) != 0
	return pending, int(status)
}

func (c *ctJackCtx) takeRateChange() bool {
	return C.voicego_jack_test_take_rate_change(c.p) != 0
}

func (c *ctJackCtx) isLost() (bool, int) {
	var status C.int
	lost := C.voicego_jack_test_is_lost(c.p, &status) != 0
	return lost, int(status)
}

func (c *ctJackCtx) rateChanged() bool {
	return C.voicego_jack_test_rate_changed(c.p) != 0
}

func (c *ctJackCtx) lastRate() int {
	return int(C.voicego_jack_test_last_rate(c.p))
}

func (c *ctJackCtx) initRing(bytes int) bool {
	return C.voicego_jack_test_init_ring(c.p, C.size_t(bytes)) == 0
}

func (c *ctJackCtx) ringWrite(stereo []byte) int {
	if len(stereo) == 0 {
		return 0
	}
	return int(C.voicego_jack_test_ring_write(c.p, unsafe.Pointer(&stereo[0]), C.size_t(len(stereo))))
}

func (c *ctJackCtx) readSpace() int {
	return int(C.voicego_jack_test_read_space(c.p))
}

func (c *ctJackCtx) setActive(active bool) {
	v := C.int(0)
	if active {
		v = 1
	}
	C.voicego_jack_test_set_active(c.p, v)
}

func (c *ctJackCtx) setPaused(paused bool) {
	v := C.int(0)
	if paused {
		v = 1
	}
	C.voicego_jack_test_set_paused(c.p, v)
}

func (c *ctJackCtx) isPaused() bool {
	return C.voicego_jack_test_is_paused(c.p) != 0
}

func (c *ctJackCtx) render(frames int) (left, right []float32) {
	left = make([]float32, frames)
	right = make([]float32, frames)
	C.voicego_jack_test_render(c.p,
		unsafe.Pointer(&left[0]),
		unsafe.Pointer(&right[0]),
		C.int(frames))
	return left, right
}

func (c *ctJackCtx) readUnderruns() uint64 {
	return uint64(C.voicego_jack_test_read_underruns(c.p))
}
