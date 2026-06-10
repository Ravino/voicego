//go:build !voicego_stream_debug

package engine

// streamDebugSend is a no-op in default (release) builds. The
// voicego_stream_debug build tag swaps in the variant in
// streamdebug_debug.go that emits per-chunk STREAM_SEND stderr lines
// for end-to-end streaming latency measurement.
//
// Default builds emit zero bytes of instrumentation; the call is
// inlined out by the compiler.
func streamDebugSend(_ int64, _ int) {}
