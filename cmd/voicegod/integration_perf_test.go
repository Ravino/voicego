package main

import (
	"bufio"
	"io"
	"log/slog"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"voicego/internal/server"
	"voicego/internal/transport"
	"voicego/internal/types"
)

// BenchmarkE2EFirstChunkLatency measures the END-TO-END SPEAK→701 BEGIN
// latency through the REAL 4.4 path: SSIP → dispatcher → stub plugin (gRPC) →
// null sink. 701 BEGIN fires on the first engine AudioChunk (§2.4), BEFORE sink
// lease acquisition/write, so this is the engine-first-PCM / transport-SSIP
// clock — NOT the sink first-write clock. The first-chunk metric and the E2E
// latency gate (perf_gate_test.go) stop at the first successful sink Write;
// see DESIGN_OBSERVABILITY.md for the split clocks.
//
// The stub is min_duration=10ms with no first-chunk delay, so the measured time
// is the host's SSIP-parse + enqueue + EnsureReady(cached READY) + the gRPC
// Synthesize round-trip to the first chunk. Reports us/op; SPEC §13 budget is
// 30 ms. STOP-and-discuss on >10% regression vs the Phase-4-monolith baseline.
func BenchmarkE2EFirstChunkLatency(b *testing.B) {
	disp, sup := newStubDispatcher(b, "stub")
	socketPath := filepath.Join(b.TempDir(), "voicego.sock")
	srv, err := server.New(b.Context(), []server.Listener{
		server.NewListener(transport.NewUnix(socketPath), server.Policy{}),
	}, disp, types.NewAtomicIDSource(), slog.New(slog.DiscardHandler), configDefaults("stub"), 0)
	if err != nil {
		b.Fatalf("server.New: %v", err)
	}
	srv.SetEngineDirectory(engineDirAdapter{sup: sup})
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(b.Context()) }()
	b.Cleanup(func() {
		ctx, cancel := contextShut(3 * time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		<-serveErr
	})

	conn, err := net.Dial("unix", socketPath)
	if err != nil {
		b.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	r := bufio.NewReader(conn)

	writeLine(b, conn, "HELLO\r\n")
	readUntilCode(b, conn, r, 200, 2*time.Second)
	// Notifications default off (upstream speech-dispatcher behaviour); the
	// benchmark waits for 701/702 lifecycle events, so subscribe explicitly.
	writeLine(b, conn, "SET self NOTIFICATION all on\r\n")
	readUntilCode(b, conn, r, 220, 2*time.Second)

	var total time.Duration
	b.ResetTimer()
	for b.Loop() {
		start := time.Now()
		if _, err := io.WriteString(conn, "SPEAK\r\nx\r\n.\r\n"); err != nil {
			b.Fatalf("SPEAK: %v", err)
		}
		readUntilCode(b, conn, r, 701, 2*time.Second) // first-chunk BEGIN
		total += time.Since(start)
		readUntilCode(b, conn, r, 702, 2*time.Second) // drain END for a clean next iter
	}
	b.StopTimer()
	if b.N > 0 {
		b.ReportMetric(float64(total.Microseconds())/float64(b.N), "us/first-chunk")
	}
}

func writeLine(b *testing.B, conn net.Conn, s string) {
	b.Helper()
	if _, err := io.WriteString(conn, s); err != nil {
		b.Fatalf("write %q: %v", s, err)
	}
}

// readUntilCode reads SSIP lines until a terminator line (CODE␠...) with the
// wanted code arrives, ignoring continuation lines and other codes. The
// connection read deadline bounds every read: go test's -timeout does not
// apply to benchmarks, so a missing event must fail fast instead of hanging.
func readUntilCode(b *testing.B, conn net.Conn, r *bufio.Reader, code int, timeout time.Duration) {
	b.Helper()
	deadline := time.Now().Add(timeout)
	if err := conn.SetReadDeadline(deadline); err != nil {
		b.Fatalf("set read deadline: %v", err)
	}
	defer func() { _ = conn.SetReadDeadline(time.Time{}) }()
	for time.Now().Before(deadline) {
		line, err := r.ReadString('\n')
		if err != nil {
			b.Fatalf("read (waiting for %d): %v", code, err)
		}
		line = strings.TrimRight(line, "\r\n")
		if len(line) < 4 || line[3] != ' ' {
			continue // continuation line or junk
		}
		c, _ := strconv.Atoi(line[:3])
		if c == code {
			return
		}
	}
	b.Fatalf("timeout waiting for code %d", code)
}
