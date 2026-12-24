//go:build linux && newfon && cgo

package main

/*
#include <stdint.h>
#include <stdlib.h>
#include <newfon_core.h>

#define NEWFON_BLOCK_SAMPLES 200

extern int newfonWritePCM(uintptr_t handle, void *samples, size_t count);

static inline int newfon_callback_bridge(void *samples, size_t count, void *data) {
	return newfonWritePCM(*(uintptr_t *)data, samples, count);
}

static inline void newfon_stream(const newfon_conf_t *config, const char *text, uintptr_t handle) {
	int8_t buffer[NEWFON_BLOCK_SAMPLES];
	newfon_transfer(config, text, buffer, sizeof(buffer), newfon_callback_bridge, &handle);
}
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime/cgo"
	"sync"
	"unsafe"

	enginev1 "voicego/pkg/api/engine/v1"
)

const (
	// nativeBlockSamples is the size of the C core's wave callback buffer,
	// matching NEWFON_BLOCK_SAMPLES in the C preamble (20 ms at 10 kHz).
	nativeBlockSamples = 200

	// nativeLibraryVersion identifies the pinned Newfon_core revision compiled
	// into this native backend. It intentionally does not contain "stub".
	nativeLibraryVersion = "Newfon_core a1ea7e1d3347e08a8d75f485a7c9235ea3998241"
)

type nativeBackend struct {
	cfg   config
	rulex *rulexDictionary

	warnLookupOnce sync.Once
	shutdownOnce   sync.Once
	shutdownErr    error
}

func newBackend(cfg config) backend {
	b := &nativeBackend{cfg: cfg}
	if cfg.UseRulex {
		dict, err := openRulex(cfg.rulexDictionaryPath())
		if err != nil {
			// Rulex is an optional pronunciation aid. Warn once and keep
			// synthesizing with the fallback text instead of failing startup.
			fmt.Fprintf(os.Stderr, "voicego-engine-newfon: Rulex disabled: %v\n", err)
		} else {
			b.rulex = dict
		}
	}
	return b
}

func (b *nativeBackend) libraryVersion() string {
	return nativeLibraryVersion
}

// reentrant is true because the Newfon core keeps its mutable state per
// newfon_transfer call and only const tables are shared; nativeBackend adds no
// shared mutable speech state. Rulex lookups are serialized by its executor.
func (b *nativeBackend) reentrant() bool { return true }

func (b *nativeBackend) lookup(ctx context.Context, word string) (string, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	if b == nil || b.rulex == nil {
		return "", false, nil
	}
	pronunciation, found, err := b.rulex.lookup(ctx, word)
	if err == nil {
		return pronunciation, found, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", false, ctxErr
	}
	if errors.Is(err, errRulexClosed) || errors.Is(err, errRulexInvalidKey) {
		// Closed/unavailable dictionaries and malformed words simply have no
		// usable pronunciation; ordinary synthesis continues with the word.
		return "", false, nil
	}
	b.warnLookupOnce.Do(func() {
		fmt.Fprintf(os.Stderr, "voicego-engine-newfon: Rulex lookup failed: %v\n", err)
	})
	return "", false, nil
}

type nativeCallState struct {
	ctx    context.Context
	stream *pcmStream
	err    error
}

func (b *nativeBackend) synthesize(ctx context.Context, cfg config, voice int, segments [][]byte, req *enginev1.SynthRequest, stream *pcmStream) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if stream == nil {
		return errors.New("newfon: nil PCM stream")
	}
	if req == nil {
		req = &enginev1.SynthRequest{}
	}

	var coreConfig C.newfon_conf_t
	C.newfon_config_init(&coreConfig)
	coreConfig.voice = C.int(voice)
	coreConfig.speech_rate = C.int(adjustWire(-int32(clampWire(req.GetRate())), cfg.Rate, C.NEWFON_RATE_MAX))
	coreConfig.pitch = C.int(adjustWire(req.GetPitch(), cfg.Pitch, 100))
	coreConfig.inflection = C.int(adjustWire(req.GetPitchRange(), cfg.Inflection, 100))
	coreConfig.acceleration = C.int(cfg.Acceleration)
	coreConfig.pause = C.int(cfg.InterclausePause)
	coreConfig.flags = C.int(cfg.ZeroCountMin << C.ZERO_COUNT_MIN_SHIFT)
	if cfg.LegacyRateAlgorithm {
		coreConfig.flags |= C.USE_LEGACY_RATE_ALGO
	}
	if cfg.DecimalPoint {
		coreConfig.flags |= C.DEC_SEP_POINT
	}
	if cfg.DecimalComma {
		coreConfig.flags |= C.DEC_SEP_COMMA
	}

	state := &nativeCallState{ctx: ctx, stream: stream}
	handle := cgo.NewHandle(state)
	defer handle.Delete()

	for _, segment := range segments {
		if err := ctx.Err(); err != nil {
			return err
		}
		if state.err != nil {
			return state.err
		}
		if len(segment) == 0 {
			continue
		}
		encoded := C.CString(string(segment))
		C.newfon_stream(&coreConfig, encoded, C.uintptr_t(handle))
		C.free(unsafe.Pointer(encoded))
		if state.err != nil {
			return state.err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}

func clampWire(value int32) int { return int(max(-100, min(100, value))) }

func adjustWire(value int32, base, upper int) int {
	wire := clampWire(value)
	if wire < 0 {
		return base + wire*base/100
	}
	return base + wire*(upper-base)/100
}

//export newfonWritePCM
func newfonWritePCM(handle C.uintptr_t, samples unsafe.Pointer, count C.size_t) (rc C.int) {
	var state *nativeCallState
	defer func() {
		if recovered := recover(); recovered != nil {
			rc = 1
			if state != nil && state.err == nil {
				state.err = fmt.Errorf("newfon PCM callback panic: %v", recovered)
			}
		}
	}()
	if count == 0 {
		return 0
	}
	if samples == nil || count > C.size_t(nativeBlockSamples) {
		return 1
	}
	value := cgo.Handle(handle).Value()
	var ok bool
	state, ok = value.(*nativeCallState)
	if !ok || state == nil || state.stream == nil || state.ctx == nil {
		return 1
	}
	if state.err != nil {
		return 1
	}
	if err := state.ctx.Err(); err != nil {
		state.err = err
		return 1
	}
	block := unsafe.Slice((*int8)(samples), int(count))
	if err := state.stream.writeInt8(block); err != nil {
		state.err = err
		return 1
	}
	return 0
}

func (b *nativeBackend) shutdown(ctx context.Context) error {
	if b == nil {
		return nil
	}
	b.shutdownOnce.Do(func() {
		if b.rulex == nil {
			return
		}
		if ctx == nil {
			ctx = context.Background()
		}
		b.shutdownErr = b.rulex.Close(ctx)
	})
	return b.shutdownErr
}
