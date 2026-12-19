//go:build !alsa_real

package alsa

import (
	"io"
	"log/slog"
	"sync"
	"testing"

	apisink "voicego/pkg/api/sink"
)

// TestAPIPluginUnderrunsBeforeOpenAndInjected asserts the optional
// Diagnostics accessor is available on APIPlugin, returns 0 before Open,
// and exposes the backend's cumulative count.
func TestAPIPluginUnderrunsBeforeOpenAndInjected(t *testing.T) {
	p := NewAPIPlugin(slog.New(slog.NewTextHandler(io.Discard, nil)))
	var d apisink.Diagnostics = p
	if got := d.Underruns(); got != 0 {
		t.Fatalf("Underruns before Open = %d, want 0", got)
	}
	if err := p.Open(t.Context(), apiCfg("apitest-diagnostics-injected", 22050)); err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer p.Close()
	stub := stubFromAPISink(t, p)
	if got := p.Underruns(); got != 0 {
		t.Fatalf("Underruns after clean Open = %d, want 0", got)
	}
	setStubUnderrunCount(stub, 42)
	if got := d.Underruns(); got != 42 {
		t.Fatalf("Underruns = %d, want 42", got)
	}
	if got := p.sink.Underruns(); got != 42 {
		t.Fatalf("alsaSink.Underruns = %d, want 42", got)
	}
}

// TestAPIPluginUnderrunsCountsEPIPEOnly asserts the documented ALSA
// choice: a write-path -EPIPE (recovered by snd_pcm_recover) counts as
// one underrun, while -ESTRPIPE (device suspend/resume) is not counted.
func TestAPIPluginUnderrunsCountsEPIPEOnly(t *testing.T) {
	p := NewAPIPlugin(slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := p.Open(t.Context(), apiCfg("apitest-diagnostics-epipe", 22050)); err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer p.Close()
	stub := stubFromAPISink(t, p)

	// Arm one simulated write-path EPIPE; recovery must succeed and retry.
	stub.mu.Lock()
	stub.failNext = errStubEPIPE
	stub.failNextCount = 1
	stub.recoverableFail = true
	stub.mu.Unlock()
	if err := p.Write(t.Context(), apiChunk(220, 22050)); err != nil {
		t.Fatalf("Write after EPIPE: %v", err)
	}
	if got := p.Underruns(); got != 1 {
		t.Fatalf("Underruns after one EPIPE = %d, want 1", got)
	}

	// ESTRPIPE suspend/resume is not an underrun and must not increment.
	stub.mu.Lock()
	stub.failNext = errStubESTRPIPE
	stub.failNextCount = 1
	stub.recoverableFail = true
	stub.mu.Unlock()
	if err := p.Write(t.Context(), apiChunk(220, 22050)); err != nil {
		t.Fatalf("Write after ESTRPIPE: %v", err)
	}
	if got := p.Underruns(); got != 1 {
		t.Fatalf("Underruns after ESTRPIPE = %d, want 1 (ESTRPIPE must not count)", got)
	}
}

// TestAPIPluginUnderrunsConcurrentRead exercises concurrent Underruns
// calls under -race; the accessor must be safe from the arbiter goroutine.
func TestAPIPluginUnderrunsConcurrentRead(t *testing.T) {
	p := NewAPIPlugin(slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := p.Open(t.Context(), apiCfg("apitest-diagnostics-concurrent", 22050)); err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer p.Close()
	stub := stubFromAPISink(t, p)
	setStubUnderrunCount(stub, 7)

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 1000; j++ {
				_ = p.Underruns()
			}
		}()
	}
	wg.Wait()
	if got := p.Underruns(); got != 7 {
		t.Fatalf("Underruns = %d, want 7", got)
	}
}
