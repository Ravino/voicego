//go:build piper_streaming_real

package main

import (
	"os"
	"strings"
	"testing"
)

// TestReal_NativeVersions exercises the dynamically linked ORT and patched
// eSpeak NG libraries without initializing engine state. Run with the bundled
// lib directory on LD_LIBRARY_PATH.
func TestReal_NativeVersions(t *testing.T) {
	ort := ortVersion()
	if strings.TrimSpace(ort) == "" || ort == "onnxruntime" {
		t.Fatalf("unexpected ORT version %q", ort)
	}
	espeak := espeakVersionString()
	if strings.TrimSpace(espeak) == "" || espeak == "espeak-ng" {
		t.Fatalf("unexpected eSpeak NG version %q", espeak)
	}
	t.Logf("native versions: ORT=%s eSpeak-NG=%s", ort, espeak)
}

// TestReal_PhonemizeBackport calls espeak_TextToPhonemesWithTerminator through
// the patched bundled libespeak-ng. It skips when no espeak-ng-data directory
// is installed on the host.
func TestReal_PhonemizeBackport(t *testing.T) {
	dataDir := os.Getenv("PIPER_STREAMING_ESPEAK_DATA")
	if dataDir == "" {
		for _, candidate := range []string{
			"/usr/lib/x86_64-linux-gnu/espeak-ng-data",
			"/usr/share/espeak-ng-data",
		} {
			if _, err := os.Stat(candidate + "/phondata"); err == nil {
				dataDir = candidate
				break
			}
		}
	}
	if dataDir == "" {
		t.Skip("no espeak-ng-data directory found")
	}
	clauses, err := espeakPhonemize("en-us", "hello world. Ready?", dataDir)
	if err != nil {
		t.Fatalf("espeakPhonemize: %v", err)
	}
	if len(clauses) == 0 {
		t.Fatal("expected phoneme clauses")
	}
	var all []string
	for _, c := range clauses {
		if strings.TrimSpace(c.phonemes) == "" {
			t.Fatalf("empty phonemes for terminator %#x", c.terminator)
		}
		all = append(all, c.phonemes)
	}
	joined := strings.Join(all, " ")
	if !strings.Contains(joined, "h") {
		t.Fatalf("unexpected phonemes %q", joined)
	}
	t.Logf("clauses=%d phonemes=%q", len(clauses), joined)
}

// TestReal_PhonemizeVoiceCache verifies the piper-streaming eSpeak voice-state
// cache against the real bundled espeak-ng: repeated calls in the same voice
// hit the cache and produce identical clauses, while a voice switch calls
// SetVoiceByName again and yields the new language's phonemes.
func TestReal_PhonemizeVoiceCache(t *testing.T) {
	dataDir := os.Getenv("PIPER_STREAMING_ESPEAK_DATA")
	if dataDir == "" {
		for _, candidate := range []string{
			"/usr/lib/x86_64-linux-gnu/espeak-ng-data",
			"/usr/share/espeak-ng-data",
		} {
			if _, err := os.Stat(candidate + "/phondata"); err == nil {
				dataDir = candidate
				break
			}
		}
	}
	if dataDir == "" {
		t.Skip("no espeak-ng-data directory found")
	}

	key := func(cs []clause) string {
		var sb strings.Builder
		for _, c := range cs {
			sb.WriteString(c.phonemes)
			sb.WriteByte('|')
		}
		return sb.String()
	}
	phonemize := func(voice string) (string, error) {
		cs, err := espeakPhonemize(voice, "hello world. ready?", dataDir)
		if err != nil {
			return "", err
		}
		if len(cs) == 0 {
			t.Fatalf("voice %q produced no clauses", voice)
		}
		return key(cs), nil
	}

	first, err := phonemize("en-us")
	if err != nil {
		t.Fatalf("first en-us: %v", err)
	}
	espeakState.mu.Lock()
	cachedAfterFirst := espeakState.voice
	espeakState.mu.Unlock()
	if !cachedAfterFirst.valid || cachedAfterFirst.voice != "en-us" {
		t.Fatalf("cache after first call = %+v, want valid en-us", cachedAfterFirst)
	}

	// Same voice: skipped SetVoiceByName, output identical.
	repeat, err := phonemize("en-us")
	if err != nil {
		t.Fatalf("repeat en-us: %v", err)
	}
	if repeat != first {
		t.Fatalf("repeated voice output changed: %q vs %q", repeat, first)
	}
	espeakState.mu.Lock()
	cachedAfterRepeat := espeakState.voice
	espeakState.mu.Unlock()
	if cachedAfterRepeat != cachedAfterFirst {
		t.Fatalf("cache changed on same-voice repeat: %+v -> %+v", cachedAfterFirst, cachedAfterRepeat)
	}

	// Voice switch: must update the cache and produce Russian phonemes.
	ru, err := phonemize("ru")
	if err != nil {
		t.Fatalf("ru: %v", err)
	}
	if ru == first {
		t.Fatal("ru output equals en-us output; voice switch did not take effect")
	}
	espeakState.mu.Lock()
	cachedAfterSwitch := espeakState.voice
	espeakState.mu.Unlock()
	if !cachedAfterSwitch.valid || cachedAfterSwitch.voice != "ru" {
		t.Fatalf("cache after switch = %+v, want valid ru", cachedAfterSwitch)
	}

	// Switch back to en-us: calls SetVoiceByName again and matches baseline.
	back, err := phonemize("en-us")
	if err != nil {
		t.Fatalf("en-us switch-back: %v", err)
	}
	if back != first {
		t.Fatalf("en-us after switch-back differs: %q vs %q", back, first)
	}
}
