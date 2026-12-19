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
