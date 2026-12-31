//go:build !linux || !tremola_real || !cgo

package main

import (
	"testing"

	"voicego/pkg/sdk/engine/enginetest"
)

// TestEngineConformance runs the standard SDK conformance kit against the
// default stub backend (the native backend is covered by native_test.go under
// the tremola_real build tag). The kit selects a Cyrillic probe automatically
// for the ru language catalog, so the native engine passes too.
func TestEngineConformance(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("VOICEGO_VOICES_DIR", t.TempDir())
	t.Setenv("TREMOLA_VOICES_DIR", "")
	t.Setenv("TREMOLA_PACK_DIR", "")
	t.Setenv("TREMOLA_PACKS_DIR", "")
	t.Setenv("TREMOLA_DICT_DIR", "")
	cfg, err := resolveConfig(defaultConfig())
	if err != nil {
		t.Fatalf("resolveConfig: %v", err)
	}
	eng, err := newEngine(cfg, testLogger())
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	enginetest.CheckEngine(t, eng)
}
