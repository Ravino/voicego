//go:build piper_streaming_real

package main

/*
#cgo LDFLAGS: -lespeak-ng

#include <espeak-ng/speak_lib.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

typedef struct {
    char* phonemes;
    int terminator;
} VgClause;

const char* vg_espeak_version(void) {
    const char* info = espeak_Info(NULL);
    return (info && info[0]) ? info : "espeak-ng";
}

int vg_espeak_init(const char* data_dir, int* rate_out, char* err, size_t errsz) {
    if (errsz) err[0] = '\0';
    int rate = espeak_Initialize(AUDIO_OUTPUT_SYNCHRONOUS, 0, data_dir, 0);
    if (rate < 0) {
        snprintf(err, errsz, "espeak_Initialize failed (rate=%d) for data dir %s", rate, data_dir ? data_dir : "(default)");
        return -1;
    }
    if (rate_out) *rate_out = rate;
    return 0;
}

void vg_espeak_terminate(void) {
    espeak_Terminate();
}

int vg_espeak_set_voice(const char* voice, char* err, size_t errsz) {
    if (errsz) err[0] = '\0';
    int rc = espeak_SetVoiceByName(voice);
    if (rc != EE_OK) {
        snprintf(err, errsz, "espeak_SetVoiceByName(%s) failed: %d", voice ? voice : "", rc);
        return -1;
    }
    return 0;
}

int vg_espeak_phonemize(const char* text, VgClause** out, size_t* count, char* err, size_t errsz) {
    if (errsz) err[0] = '\0';
    if (out) *out = NULL;
    if (count) *count = 0;
    if (!text) {
        snprintf(err, errsz, "nil text passed to espeak phonemizer");
        return -1;
    }
    VgClause* arr = NULL;
    size_t n = 0, cap = 0;
    const void* ptr = (const void*)text;
    while (ptr != NULL) {
        int terminator = 0;
        const char* ph = espeak_TextToPhonemesWithTerminator(&ptr, espeakCHARS_AUTO, espeakPHONEMES_IPA, &terminator);
        if (ph == NULL) {
            for (size_t i = 0; i < n; i++) free(arr[i].phonemes);
            free(arr);
            snprintf(err, errsz, "espeak_TextToPhonemesWithTerminator failed after %zu clause(s)", n);
            return -1;
        }
        if (n == cap) {
            size_t ncap = cap ? cap * 2 : 8;
            VgClause* next = (VgClause*)realloc(arr, ncap * sizeof(VgClause));
            if (!next) {
                for (size_t i = 0; i < n; i++) free(arr[i].phonemes);
                free(arr);
                snprintf(err, errsz, "out of memory collecting espeak clauses");
                return -1;
            }
            arr = next;
            cap = ncap;
        }
        arr[n].phonemes = strdup(ph);
        if (!arr[n].phonemes) {
            for (size_t i = 0; i < n; i++) free(arr[i].phonemes);
            free(arr);
            snprintf(err, errsz, "out of memory copying espeak phonemes");
            return -1;
        }
        arr[n].terminator = terminator;
        n++;
    }
    if (out) *out = arr;
    if (count) *count = n;
    return 0;
}

void vg_espeak_clauses_free(VgClause* clauses, size_t count) {
    if (!clauses) return;
    for (size_t i = 0; i < count; i++) free(clauses[i].phonemes);
    free(clauses);
}
*/
import "C"

import (
	"fmt"
	"sync"
	"unsafe"
)

// eSpeak NG keeps process-global state (translator, current voice, data dir).
// Every native call that touches it runs under this mutex. The Phase 0 spike
// segfaulted when phonemizing concurrently without a process-wide lock.
type espeakGlobal struct {
	mu          sync.Mutex
	initialized bool
	dataDir     string
	rate        int
	// voice caches the last successfully selected process-global eSpeak
	// voice so repeated utterances skip the ~1.9 ms espeak_SetVoiceByName.
	// Reset whenever eSpeak is terminated/re-initialised.
	voice espeakVoiceCache
}

var espeakState espeakGlobal

func espeakVersionString() string {
	espeakState.mu.Lock()
	defer espeakState.mu.Unlock()
	v := C.GoString(C.vg_espeak_version())
	if v == "" {
		return "espeak-ng"
	}
	return v
}

// espeakEnsureLocked makes sure eSpeak is initialized against dataDir. Caller
// must hold espeakState.mu.
func espeakEnsureLocked(dataDir string) error {
	if espeakState.initialized && espeakState.dataDir == dataDir {
		return nil
	}
	if espeakState.initialized {
		C.vg_espeak_terminate()
	}
	// Either first init or a dataDir change: the old eSpeak instance's
	// process-global voice state is gone, so invalidate the cache before
	// initialising the new instance.
	espeakState.initialized = false
	espeakState.dataDir = ""
	espeakState.rate = 0
	espeakState.voice.reset()
	var cdir *C.char
	if dataDir != "" {
		cdir = C.CString(dataDir)
		defer C.free(unsafe.Pointer(cdir))
	}
	var rate C.int
	errbuf := make([]byte, 512)
	rc := C.vg_espeak_init(cdir, &rate, (*C.char)(unsafe.Pointer(&errbuf[0])), C.size_t(len(errbuf)))
	if rc != 0 {
		return fmt.Errorf("%w: %s", ErrModelLoad, cStringBuf(errbuf))
	}
	espeakState.initialized = true
	espeakState.dataDir = dataDir
	espeakState.rate = int(rate)
	return nil
}

func espeakPhonemize(voice, text, dataDir string) ([]clause, error) {
	espeakState.mu.Lock()
	defer espeakState.mu.Unlock()
	if err := espeakEnsureLocked(dataDir); err != nil {
		return nil, err
	}
	errbuf := make([]byte, 512)
	if espeakState.voice.needsSet(voice) {
		cvoice := C.CString(voice)
		rc := C.vg_espeak_set_voice(cvoice, (*C.char)(unsafe.Pointer(&errbuf[0])), C.size_t(len(errbuf)))
		C.free(unsafe.Pointer(cvoice))
		if rc != 0 {
			// A failed switch may leave the process-global voice in an
			// indeterminate state; invalidate so the next call re-sets it.
			espeakState.voice.reset()
			return nil, fmt.Errorf("%w: %s", ErrSynth, cStringBuf(errbuf))
		}
		// Only cache after success: a failed switch must be retried on the
		// next utterance.
		espeakState.voice.markSet(voice)
	}
	ctext := C.CString(text)
	defer C.free(unsafe.Pointer(ctext))
	var out *C.VgClause
	var count C.size_t
	rc := C.vg_espeak_phonemize(ctext, &out, &count, (*C.char)(unsafe.Pointer(&errbuf[0])), C.size_t(len(errbuf)))
	if rc != 0 {
		return nil, fmt.Errorf("%w: %s", ErrSynth, cStringBuf(errbuf))
	}
	if out != nil {
		defer C.vg_espeak_clauses_free(out, count)
	}
	n := int(count)
	clauses := make([]clause, 0, n)
	if n > 0 {
		src := unsafe.Slice(out, n)
		for _, c := range src {
			ph := ""
			if c.phonemes != nil {
				ph = C.GoString(c.phonemes)
			}
			clauses = append(clauses, newClause(ph, int(c.terminator)))
		}
	}
	return clauses, nil
}
