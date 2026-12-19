//go:build !jack_real

package jack2

import (
	"sync"
	"testing"
	"time"

	apisink "voicego/pkg/api/sink"
)

// waitUnderruns polls d.Underruns until it reaches want or the deadline.
func waitUnderruns(t *testing.T, d apisink.Diagnostics, want uint64, timeout time.Duration) uint64 {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var got uint64
	for time.Now().Before(deadline) {
		got = d.Underruns()
		if got >= want {
			return got
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("Underruns = %d after %s, want >= %d", got, timeout, want)
	return got
}

// TestAPIPluginUnderrunsBeforeOpen asserts the diagnostic accessor is
// safe before Open.
func TestAPIPluginUnderrunsBeforeOpen(t *testing.T) {
	p := NewAPIPlugin(discardLogger())
	var d apisink.Diagnostics = p
	if got := d.Underruns(); got != 0 {
		t.Fatalf("Underruns before Open = %d, want 0", got)
	}
}

// TestAPIPluginUnderrunsAccumulatesAndFlushesAtClose verifies the monitor
// drains into a cumulative total across periodic ticks and that Close's
// final shutdown drain is included.
func TestAPIPluginUnderrunsAccumulatesAndFlushesAtClose(t *testing.T) {
	p := NewAPIPlugin(discardLogger())
	if err := p.Open(t.Context(), apiDefaultCfg()); err != nil {
		t.Fatalf("Open: %v", err)
	}
	stub := stubFromAPISink(t, p)

	// Periodic drain: the monitor ticks every 250 ms and readUnderruns
	// swaps the stub counter to 0; total must accumulate.
	setStubUnderrunCount(stub, 5)
	if got := waitUnderruns(t, p, 5, 2*time.Second); got != 5 {
		t.Fatalf("Underruns after first inject = %d, want 5", got)
	}
	setStubUnderrunCount(stub, 3)
	if got := waitUnderruns(t, p, 8, 2*time.Second); got != 8 {
		t.Fatalf("Underruns after second inject = %d, want 8", got)
	}
	if got := p.sink.Underruns(); got != 8 {
		t.Fatalf("jack2Sink.Underruns = %d, want 8", got)
	}

	// Final shutdown drain: inject a delta and close immediately so the
	// monitor's ctx.Done path must scoop it into total.
	setStubUnderrunCount(stub, 7)
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := p.Underruns(); got != 15 {
		t.Fatalf("Underruns after Close = %d, want 15 (final shutdown drain included)", got)
	}
}

// TestAPIPluginUnderrunsConcurrentRead exercises concurrent reads while
// the monitor updates total, under -race.
func TestAPIPluginUnderrunsConcurrentRead(t *testing.T) {
	p := NewAPIPlugin(discardLogger())
	if err := p.Open(t.Context(), apiDefaultCfg()); err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer p.Close()
	stub := stubFromAPISink(t, p)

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
	setStubUnderrunCount(stub, 1)
	wg.Wait()
}
