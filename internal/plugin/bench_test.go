package enginehost

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
)

// BenchmarkSynthFirstChunk isolates the gRPC-hop + stream-start latency against
// the stub engine (SPEC_V2 §10): it measures Synthesize-call → first AudioChunk
// received, with the stub configured for instant silence (no real synth). This
// confirms the per-request transport overhead is ~hundreds of µs against the
// §13 ≤30 ms first-chunk budget. -benchmem reports the host-side per-utterance
// allocations (the gRPC codec's PCM bytes are necessarily allocated; the host's
// chunk-forwarding loop adds little).
//
// Run: go test -run=^$ -bench=BenchmarkSynthFirstChunk -benchmem ./internal/plugin/
func BenchmarkSynthFirstChunk(b *testing.B) {
	dir := stubDirB(b)
	cfgPath := writeStubConfigB(b, `mode = "silence"
duration_per_char = "1ms"
min_duration = "20ms"`)
	cfg := Config{
		RuntimeBase:        shortRuntimeBase(b),
		HealthInterval:     time.Second,
		HandshakeTimeout:   10 * time.Second,
		ShutdownRPCTimeout: time.Second,
		KillTimeout:        2 * time.Second,
		Backoff:            fastBackoff(),
	}
	s, err := New(cfg, dir, []EngineSpec{{Name: "stub", Load: LoadEager, ConfigPath: cfgPath}})
	if err != nil {
		b.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
	}()
	bootCtx, bootCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer bootCancel()
	if err := s.Boot(bootCtx); err != nil {
		b.Fatal(err)
	}
	client, err := s.EnsureReady(bootCtx, "stub")
	if err != nil {
		b.Fatal(err)
	}
	req := &enginev1.SynthRequest{Text: "x", Voice: "stub-en-us", UtteranceId: "bench"}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		st, serr := client.Synthesize(ctx, req)
		if serr != nil {
			b.Fatalf("Synthesize: %v", serr)
		}
		if _, rerr := st.Recv(); rerr != nil { // first chunk
			b.Fatalf("first Recv: %v", rerr)
		}
		// Drain the rest so the stream tears down cleanly between iterations.
		for {
			if _, rerr := st.Recv(); rerr != nil {
				if !errors.Is(rerr, io.EOF) {
					b.Fatalf("drain Recv: %v", rerr)
				}
				break
			}
		}
		cancel()
	}
}

// --- bench helpers (mirror the *testing.T harness for *testing.B) ---

func stubDirB(b *testing.B) string {
	b.Helper()
	src := buildStub(b) // buildStub takes testing.TB
	dir := b.TempDir()
	dst := filepath.Join(dir, "voicego-engine-stub")
	if err := os.Link(src, dst); err != nil {
		// fall back to a copy if hard-link is unavailable
		in, oerr := os.Open(src) //nolint:gosec // test-built binary
		if oerr != nil {
			b.Fatal(oerr)
		}
		defer in.Close()
		out, cerr := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755) //nolint:gosec // test binary
		if cerr != nil {
			b.Fatal(cerr)
		}
		if _, werr := io.Copy(out, in); werr != nil {
			_ = out.Close()
			b.Fatal(werr)
		}
		if err := out.Close(); err != nil {
			b.Fatal(err)
		}
	}
	return dir
}

func writeStubConfigB(b *testing.B, body string) string {
	b.Helper()
	path := filepath.Join(b.TempDir(), "stub.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		b.Fatal(err)
	}
	return path
}
