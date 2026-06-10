//go:build !voicego_stream_debug

package dispatch

import "log/slog"

// streamDebugRecv is a no-op in default (release) builds. The
// voicego_stream_debug build tag swaps in a variant that emits a
// STREAM_RECV slog line immediately after a successful
// SynthesizeClient.Recv, paired with the plugin's STREAM_SEND line
// (one per chunk) for end-to-end streaming latency measurement.
//
// Default builds emit zero bytes of instrumentation; the call is
// inlined out by the compiler.
func streamDebugRecv(_ *slog.Logger, _ int64, _ int) {}
