//go:build !piper_real

package main

import (
	"testing"

	"voicego/pkg/sdk/engine/enginetest"
)

func TestEngineConformance(t *testing.T) {
	enginetest.CheckEngine(t, newTestEngine(t, fakeBundleHere(t, "en_US-amy-low")))
}
