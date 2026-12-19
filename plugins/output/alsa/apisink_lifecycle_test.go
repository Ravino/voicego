//go:build !alsa_real

package alsa

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

func lifecycleAPIPlugin() *APIPlugin {
	return NewAPIPlugin(slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// TestAPIPluginOpenAfterCloseRejected covers the ALSA counterpart of SF-8:
// the adapter is single-use; Open after Close fails explicitly instead of
// reopening on a retired handle.
func TestAPIPluginOpenAfterCloseRejected(t *testing.T) {
	const device = "apitest-open-after-close"
	p := lifecycleAPIPlugin()
	if err := p.Open(t.Context(), apiCfg(device, 22050)); err != nil {
		t.Fatalf("Open: %v", err)
	}
	stub := stubFromAPISink(t, p)
	setStubUnderrunCount(stub, 4)
	if got := p.Underruns(); got != 4 {
		t.Fatalf("Underruns before Close = %d, want 4", got)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Cumulative underruns stay readable post-Close.
	if got := p.Underruns(); got != 4 {
		t.Fatalf("Underruns after Close = %d, want 4", got)
	}
	err := p.Open(t.Context(), apiCfg(device, 22050))
	if err == nil {
		t.Fatal("Open after Close succeeded; want explicit rejection")
	}
	if !strings.Contains(err.Error(), "Open after Close") {
		t.Fatalf("Open after Close err=%q, want mention of Open after Close", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("second Close err=%v want nil", err)
	}
}

// TestAPIPluginCloseConcurrentWithWritesAndDiagnostics hammers Write/Drain/
// Cancel and Underruns while Close runs under -race, with two concurrent Close
// callers. Close must be idempotent and p.sink access must be synchronized.
func TestAPIPluginCloseConcurrentWithWritesAndDiagnostics(t *testing.T) {
	ctx := context.Background()
	for i := 0; i < 6; i++ {
		device := "apitest-lifecycle-race-" + string(rune('a'+i))
		p := lifecycleAPIPlugin()
		if err := p.Open(t.Context(), apiCfg(device, 22050)); err != nil {
			t.Fatalf("iter %d Open: %v", i, err)
		}
		stop := make(chan struct{})
		var wg sync.WaitGroup

		for g := 0; g < 2; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					_ = p.Underruns()
					_ = p.Info()
				}
			}()
		}

		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				select {
				case <-stop:
					return
				default:
				}
				_ = p.Write(ctx, apiChunk(64, 22050))
				if j%10 == 0 {
					_ = p.Drain(ctx)
					_ = p.Cancel(ctx)
				}
			}
		}()

		time.Sleep(2 * time.Millisecond)
		var cwg sync.WaitGroup
		errs := make([]error, 2)
		for c := 0; c < 2; c++ {
			cwg.Add(1)
			go func(idx int) {
				defer cwg.Done()
				errs[idx] = p.Close()
			}(c)
		}
		cwg.Wait()
		close(stop)
		wg.Wait()

		for idx, err := range errs {
			if err != nil {
				t.Fatalf("iter %d Close[%d] err=%v", i, idx, err)
			}
		}
		if err := p.Open(ctx, apiCfg(device, 22050)); err == nil {
			t.Fatalf("iter %d Open after Close succeeded", i)
		}
	}
}
