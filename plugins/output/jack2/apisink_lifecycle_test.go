//go:build !jack_real

package jack2

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestAPIPluginOpenAfterCloseRejected covers SF-8: once Close has retired the
// handle (and closed the EventSource channel), Open must fail instead of
// reusing the closed channel with a fresh monitor.
func TestAPIPluginOpenAfterCloseRejected(t *testing.T) {
	p := NewAPIPlugin(discardLogger())
	ev := p.Events()
	if err := p.Open(t.Context(), apiDefaultCfg()); err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Channel is closed exactly once and stays closed.
	if _, ok := <-ev; ok {
		t.Fatal("events channel still open after Close")
	}
	if got := p.Events(); got != ev {
		t.Fatal("Events() returned a different channel after Close")
	}
	err := p.Open(t.Context(), apiDefaultCfg())
	if err == nil {
		t.Fatal("Open after Close succeeded; want explicit rejection")
	}
	if !strings.Contains(err.Error(), "Open after Close") {
		t.Fatalf("Open after Close err=%q, want mention of Open after Close", err)
	}
	// Close remains idempotent and does not double-close the channel.
	if err := p.Close(); err != nil {
		t.Fatalf("second Close err=%v want nil", err)
	}
	if _, ok := <-ev; ok {
		t.Fatal("events channel reopened after rejected Open")
	}
}

// TestAPIPluginCloseBeforeOpenRejectsOpen verifies the close-before-open path
// retires the plugin rather than handing out a closed events channel later.
func TestAPIPluginCloseBeforeOpenRejectsOpen(t *testing.T) {
	p := NewAPIPlugin(discardLogger())
	ev := p.Events()
	if err := p.Close(); err != nil {
		t.Fatalf("Close before Open: %v", err)
	}
	if _, ok := <-ev; ok {
		t.Fatal("events channel still open after Close before Open")
	}
	if err := p.Open(t.Context(), apiDefaultCfg()); err == nil || !strings.Contains(err.Error(), "Open after Close") {
		t.Fatalf("Open after Close before Open err=%v, want Open after Close rejection", err)
	}
}

// TestAPIPluginCloseConcurrentWithWritesAndDiagnostics hammers Write/Drain/
// Cancel and the diagnostic accessors while Close runs under -race. Close must
// stop the sink before closing events, remain idempotent across concurrent
// callers, and no method may race on p.sink.
func TestAPIPluginCloseConcurrentWithWritesAndDiagnostics(t *testing.T) {
	for i := 0; i < 6; i++ {
		p := NewAPIPlugin(discardLogger())
		if err := p.Open(t.Context(), apiDefaultCfg()); err != nil {
			t.Fatalf("iter %d Open: %v", i, err)
		}
		ev := p.Events()
		ctx := context.Background()
		stop := make(chan struct{})
		var wg sync.WaitGroup

		// Diagnostic pollers.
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
					_ = p.NanScrubbed()
					_ = p.Snapshot()
					_ = p.Info()
				}
			}()
		}

		// Single writer goroutine (the Plugin contract is not concurrent-write
		// safe), exercising Write/Drain/Cancel races against Close.
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				select {
				case <-stop:
					return
				default:
				}
				_ = p.Write(ctx, rampChunk(64, 22050))
				if j%10 == 0 {
					_ = p.Drain(ctx)
					_ = p.Cancel(ctx)
				}
			}
		}()

		time.Sleep(2 * time.Millisecond)
		// Two concurrent Close callers: both return nil; the second waits for
		// the first's teardown so the channel is closed when they return.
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
		for range ev {
		}
		if err := p.Open(ctx, apiDefaultCfg()); err == nil {
			t.Fatalf("iter %d Open after Close succeeded", i)
		}
	}
}
