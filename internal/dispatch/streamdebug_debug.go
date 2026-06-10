//go:build voicego_stream_debug

package dispatch

import (
	"log/slog"
	"time"
)

// streamDebugRecv emits a STREAM_RECV line on the host's slog
// immediately after SynthesizeClient.Recv returns a chunk. Together
// with the plugin's STREAM_SEND counterpart (gated under the same
// build tag in pkg/sdk/engine/streamdebug_debug.go), the seq+t pair
// supplies per-chunk in-flight latency for streaming sanity checks.
//
// Compiled only under the voicego_stream_debug build tag (see
// streamdebug_release.go for the default no-op).
func streamDebugRecv(log *slog.Logger, seq int64, bytes int) {
	if log == nil {
		return
	}
	log.Debug("STREAM_RECV",
		"seq", seq,
		"t", time.Now().UnixNano(),
		"bytes", bytes,
	)
}
