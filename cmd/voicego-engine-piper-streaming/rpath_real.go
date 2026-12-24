//go:build piper_streaming_real

package main

// Relocatable runtime library search path for release builds. The
// piper-streaming engine binary ships its bundled onnxruntime/espeak-ng shared
// libraries in a sibling lib/ directory ($ORIGIN/lib), so the loader prefers
// that directory over any build-host path baked in by our cgo directives.

// #cgo LDFLAGS: -Wl,-rpath,$ORIGIN/lib -Wl,-rpath,$ORIGIN
import "C"
