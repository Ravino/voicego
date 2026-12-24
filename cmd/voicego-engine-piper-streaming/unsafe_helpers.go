package main

import "unsafe"

// unsafeSliceFloat32 exposes a C-owned float32 buffer as a Go slice for the
// duration of one synchronous call. The buffer remains owned by C (ONNX
// Runtime tensor) and must not escape.
func unsafeSliceFloat32(p unsafe.Pointer, n int) []float32 {
	if p == nil || n <= 0 {
		return nil
	}
	return unsafe.Slice((*float32)(p), n)
}
