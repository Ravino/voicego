//go:build piper_real

package main

// Relocatable runtime library search path for release builds. The piper
// engine binary ships with its sherpa-onnx/onnxruntime shared libraries in a
// sibling lib/ directory ($ORIGIN/lib), so the loader prefers that directory
// over any build-host path baked in by sherpa-onnx-go-linux's cgo directives.

// #cgo LDFLAGS: -Wl,-rpath,$ORIGIN/lib -Wl,-rpath,$ORIGIN
import "C"
