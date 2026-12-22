package dispatch

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"voicego/internal/types"
	apisink "voicego/pkg/api/sink"
)

// TestArbiterCancelIdempotentWhenFirstWedged: once a lease Cancel has been
// accepted, a duplicate while the first device Cancel is wedged returns
// success immediately and never invokes the sink a second time or stacks
// another teardown budget onto the terminal path.
func TestArbiterCancelIdempotentWhenFirstWedged(t *testing.T) {
	var cancelCalls atomic.Int32
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
	sink := &hookSink{name: "rec", cancelFn: func(context.Context) error {
		cancelCalls.Add(1)
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release // deliberately ignore ctx: wedged device Cancel
		return nil
	}}
	d := newTestDispatcher(t, map[string]*FakeSynthClient{}, sink, nil, Config{})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = shutdownDispatcher(d, ctx)
	})
	t.Cleanup(releaseFn)

	arb, err := d.arbiter("rec")
	if err != nil {
		t.Fatalf("arbiter: %v", err)
	}
	arb.teardownBudget = 150 * time.Millisecond
	ctx := t.Context()
	l, err := arb.Acquire(ctx, LeaseRequest{
		Module: "rec", ClientID: 1, Priority: types.PriorityText, Format: pcm22050,
	})
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if err := l.Write(ctx, apisink.AudioChunk{PCM: []byte{1, 2}, Format: pcm22050}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	firstErr := make(chan error, 1)
	go func() {
		// Bounded caller context, like clearSinkPause's teardown timeout.
		cctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		defer cancel()
		firstErr <- l.Cancel(cctx)
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("first sink Cancel never entered")
	}

	dupCtx, dupCancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer dupCancel()
	if err := l.Cancel(dupCtx); err != nil {
		t.Fatalf("duplicate Cancel while first is wedged = %v, want nil", err)
	}
	if got := cancelCalls.Load(); got != 1 {
		t.Fatalf("sink Cancel calls after duplicate = %d, want 1", got)
	}

	select {
	case err := <-firstErr:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("wedged Cancel err = %v, want context.DeadlineExceeded", err)
		}
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("wedged Cancel did not return within its bounded context")
	}
	if got := cancelCalls.Load(); got != 1 {
		t.Fatalf("sink Cancel calls after wedge timeout = %d, want 1", got)
	}
	releaseFn()
	l.Release()
}
