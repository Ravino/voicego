//go:build espeak_ng_real && voicego_ctest

package main

// Test-only wrappers around the production C ringbuffer + synth callback.
// Built ONLY with the explicit `voicego_ctest` tag in addition to
// `espeak_ng_real`, so production real-tag builds carry no test-only code.
//
// cgo is not permitted in _test.go files, hence these thin wrappers. They do
// not touch libespeak-ng state; they only allocate a ctx/ringbuffer and invoke
// the pure-C callback with synthetic events.

/*
#include <stdlib.h>
#include <string.h>
#include <espeak-ng/speak_lib.h>
#include "ringbuffer.h"

int voicego_espeak_ng_callback(short *wav, int numsamples, espeak_EVENT *events);

static voicego_espeak_ctx *vc_ctx_new(size_t cap) {
    voicego_espeak_ctx *ctx = (voicego_espeak_ctx *)malloc(sizeof(*ctx));
    if (ctx == NULL) {
        return NULL;
    }
    uint8_t *buf = (uint8_t *)malloc(cap);
    if (buf == NULL) {
        free(ctx);
        return NULL;
    }
    voicego_rb_init(ctx, buf, cap);
    return ctx;
}

static void vc_ctx_free(voicego_espeak_ctx *ctx) {
    if (ctx == NULL) {
        return;
    }
    free(ctx->buf);
    free(ctx);
}

static int vc_call_callback(voicego_espeak_ctx *ctx, int has_pcm, int numsamples,
                            const char *mark_name, int mark_pos, int want_mark) {
    static const short zero_pcm[8];
    espeak_EVENT events[2];
    memset(events, 0, sizeof(events));
    events[0].user_data = ctx;
    events[1].type = espeakEVENT_LIST_TERMINATED;
    if (want_mark) {
        events[0].type = espeakEVENT_MARK;
        events[0].id.name = (char *)mark_name;
        events[0].audio_position = mark_pos;
    }
    short *wav = has_pcm ? (short *)zero_pcm : NULL;
    if (numsamples > 8) {
        numsamples = 8;
    }
    return voicego_espeak_ng_callback(wav, numsamples, events);
}

static int vc_call_callback_null_events(void) {
    return voicego_espeak_ng_callback(NULL, 0, NULL);
}

static void vc_push_mark(voicego_espeak_ctx *ctx, const char *name, int pos) {
    voicego_rb_push_mark(ctx, name, (int32_t)pos);
}

static uint64_t vc_marks_dropped(voicego_espeak_ctx *ctx) {
    return atomic_load_explicit(&ctx->marks_dropped, memory_order_relaxed);
}

static int vc_get_int_param(int param, int current) {
    return espeak_GetParameter((espeak_PARAMETER)param, current);
}

static const char *vc_current_voice_id(void) {
    espeak_VOICE *v = espeak_GetCurrentVoice();
    return v ? v->identifier : NULL;
}
*/
import "C"

import "unsafe"

type ctRB struct {
	ctx *C.voicego_espeak_ctx
}

func ctNewRB(capBytes int) *ctRB {
	ctx := C.vc_ctx_new(C.size_t(capBytes))
	if ctx == nil {
		panic("vc_ctx_new failed")
	}
	return &ctRB{ctx: ctx}
}

func (r *ctRB) free() {
	if r.ctx != nil {
		C.vc_ctx_free(r.ctx)
		r.ctx = nil
	}
}

func boolInt(b bool) C.int {
	if b {
		return 1
	}
	return 0
}

func (r *ctRB) callback(hasPCM bool, numsamples int, mark string, markPos int, wantMark bool) int {
	var cmark *C.char
	if wantMark {
		cmark = C.CString(mark)
		defer C.free(unsafe.Pointer(cmark))
	}
	return int(C.vc_call_callback(r.ctx, boolInt(hasPCM), C.int(numsamples),
		cmark, C.int(markPos), boolInt(wantMark)))
}

func (r *ctRB) callbackNullEvents() int {
	return int(C.vc_call_callback_null_events())
}

func (r *ctRB) writeBlocking(p []byte) int {
	if len(p) == 0 {
		return 0
	}
	return int(C.voicego_rb_write_blocking(r.ctx,
		(*C.uchar)(unsafe.Pointer(&p[0])), C.size_t(len(p))))
}

func (r *ctRB) read(dst []byte) int {
	if len(dst) == 0 {
		return 0
	}
	return int(C.voicego_rb_read(r.ctx,
		(*C.uchar)(unsafe.Pointer(&dst[0])), C.size_t(len(dst))))
}

func (r *ctRB) empty() bool         { return C.voicego_rb_empty(r.ctx) != 0 }
func (r *ctRB) eos() bool           { return C.voicego_rb_eos(r.ctx) != 0 }
func (r *ctRB) dropped() uint64     { return uint64(C.voicego_rb_dropped(r.ctx)) }
func (r *ctRB) setCancelled()       { C.voicego_rb_set_cancelled(r.ctx) }
func (r *ctRB) setCancelSidecar()   { C.voicego_rb_set_cancel_sidecar(r.ctx) }
func (r *ctRB) setEOS()             { C.voicego_rb_set_eos(r.ctx) }
func (r *ctRB) cancelled() bool     { return C.voicego_rb_cancelled(r.ctx) != 0 }
func (r *ctRB) cancelSidecar() bool { return C.voicego_rb_cancel_sidecar(r.ctx) != 0 }
func (r *ctRB) pushMark(name string, pos int) {
	cname := C.CString(name)
	defer C.free(unsafe.Pointer(cname))
	C.vc_push_mark(r.ctx, cname, C.int(pos))
}
func (r *ctRB) marksDropped() uint64 { return uint64(C.vc_marks_dropped(r.ctx)) }
func (r *ctRB) popMark() (string, int, bool) {
	var cm C.voicego_mark_t
	if C.voicego_rb_pop_mark(r.ctx, &cm) == 0 {
		return "", 0, false
	}
	return C.GoString(&cm.name[0]), int(cm.audio_position_ms), true
}

// ctGetParam reads espeak_GetParameter(param, current) (e.g. RANGE=4,
// PUNCTUATION=5, CAPITALS=6 per speak_lib.h). Test-only (voicego_ctest).
func ctGetParam(param, current int) int {
	return int(C.vc_get_int_param(C.int(param), C.int(current)))
}

// ctCurrentVoiceID returns espeak_GetCurrentVoice()->identifier, or "".
func ctCurrentVoiceID() string {
	cv := C.vc_current_voice_id()
	if cv == nil {
		return ""
	}
	return C.GoString(cv)
}
