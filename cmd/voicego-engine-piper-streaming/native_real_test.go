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
