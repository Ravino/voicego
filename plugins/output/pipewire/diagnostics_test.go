//go:build !pipewire_real

package pipewire

import (
	"sync"
	"testing"
	"time"
)

func waitUnderruns(t *testing.T, p *APIPlugin, want uint64, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if p.Underruns() == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("Underruns=%d want %d after %s", p.Underruns(), want, timeout)
}

func TestUnderrunsDrainedByMonitorAndRetainedPostClose(t *testing.T) {
	p, sb := openStubAPIPlugin(t, stubAPIConfig(nil))
	sb.setUnderruns(3)
	waitUnderruns(t, p, 3, monitorInterval+time.Second)

	sb.setUnderruns(2)
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Close stops the monitor (final drain) before clearing p.sink; the
	// cumulative count must remain readable post-Close.
	if got := p.Underruns(); got != 5 {
		t.Fatalf("post-Close Underruns=%d want 5", got)
	}
}

func TestUnderrunsConcurrentReads(t *testing.T) {
	p, sb := openStubAPIPlugin(t, stubAPIConfig(nil))
	defer p.Close()
	sb.setUnderruns(10)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				_ = p.Underruns()
			}
		}()
	}
	wg.Wait()
	waitUnderruns(t, p, 10, monitorInterval+time.Second)
}

func TestUnderrunsOnZeroStream(t *testing.T) {
	p := NewAPIPlugin(testLogger())
	if got := p.Underruns(); got != 0 {
		t.Fatalf("Underruns before Open=%d want 0", got)
	}
	var nilP *APIPlugin
	if got := nilP.Underruns(); got != 0 {
		t.Fatalf("nil Underruns=%d want 0", got)
	}
}
