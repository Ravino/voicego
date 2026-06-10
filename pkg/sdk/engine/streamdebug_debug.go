//go:build voicego_stream_debug

package engine

import (
	"fmt"
	"os"
	"time"
)

// originalStderr is the plugin process's pre-Serve stderr file (fd 2 of
// the child as launched by the host). hashicorp/go-plugin's Serve later
// reassigns os.Stderr to a pipe whose far end is the gRPC stdio service
// — and the host installs io.Discard as SyncStderr by default, so any
// post-Serve write to the redirected os.Stderr is dropped. Writes to
// the saved original *os.File continue to land on the subprocess's
// stderr stream, which the host's hashicorp/go-plugin Client reads via
// exec.Cmd's stderr pipe (logStderr in client.go) and forwards to its
// hclog logger at Debug level — the same path the plugin's own slog
// uses pre-Serve.
//
// Captured at package init so Serve has not yet redirected os.Stderr.
var originalStderr = os.Stderr

// streamDebugSend emits a STREAM_SEND line on the plugin's original
// (pre-Serve) stderr file. It is paired with the host's STREAM_RECV
// slog line (gated under the same build tag in
// internal/dispatch/streamdebug_debug.go) — seq+t lets the operator
// compute per-chunk in-flight latency for streaming sanity checks.
//
// Compiled only under the voicego_stream_debug build tag (see
// streamdebug_release.go for the default no-op).
func streamDebugSend(seq int64, bytes int) {
	fmt.Fprintf(originalStderr, "STREAM_SEND seq=%d t=%d bytes=%d\n",
		seq, time.Now().UnixNano(), bytes)
}
