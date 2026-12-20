package sink_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"voicego/pkg/api/sink"
)

// probeSink proves the optional Prober extension is additive: a Plugin need
// not implement it, and one that does satisfies sink.Prober independently.
type probeSink struct {
	mockSink
	err error
}

var _ sink.Plugin = (*probeSink)(nil)
var _ sink.Prober = (*probeSink)(nil)

func (p *probeSink) Probe(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return p.err
}

func TestProber_OptionalExtension(t *testing.T) {
	// A sink without Prober still satisfies Plugin only.
	var plain sink.Plugin = &mockSink{}
	if _, ok := plain.(sink.Prober); ok {
		t.Fatal("mockSink unexpectedly implements sink.Prober")
	}

	var p sink.Plugin = &probeSink{}
	prober, ok := p.(sink.Prober)
	if !ok {
		t.Fatal("probeSink does not satisfy sink.Prober")
	}
	if err := prober.Probe(context.Background()); err != nil {
		t.Fatalf("Probe() = %v, want nil", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := prober.Probe(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Probe(cancelled) = %v, want context.Canceled", err)
	}
}

func TestErrUnavailable_Wrappable(t *testing.T) {
	if sink.ErrUnavailable == nil {
		t.Fatal("ErrUnavailable is nil")
	}
	wrapped := fmt.Errorf("%w: libpipewire missing", sink.ErrUnavailable)
	if !errors.Is(wrapped, sink.ErrUnavailable) {
		t.Fatalf("errors.Is(%v, ErrUnavailable) = false", wrapped)
	}
	if errors.Is(errors.New("other"), sink.ErrUnavailable) {
		t.Fatal("unrelated error matched ErrUnavailable")
	}
}
