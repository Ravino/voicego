package sink_test

import (
	"context"
	"errors"
	"testing"

	"voicego/pkg/api/sink"
	"voicego/pkg/api/types"
)

// pausableSink is a Plugin that also implements the optional PauseController.
type pausableSink struct {
	mockSink
	paused   bool
	pauses   int
	resumes  int
	pauseErr error
	resErr   error
}

var _ sink.Plugin = (*pausableSink)(nil)
var _ sink.PauseController = (*pausableSink)(nil)

func (p *pausableSink) Info() sink.Info {
	info := p.mockSink.Info()
	info.Caps.Pausable = true
	return info
}

func (p *pausableSink) Pause(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.paused {
		return nil
	}
	if p.pauseErr != nil {
		return p.pauseErr
	}
	p.paused = true
	p.pauses++
	return nil
}

func (p *pausableSink) Resume(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !p.paused {
		return nil
	}
	if p.resErr != nil {
		return p.resErr
	}
	p.paused = false
	p.resumes++
	return nil
}

func TestPauseControllerOptional(t *testing.T) {
	// The required Plugin method set is unchanged: a sink without PauseController
	// is still a valid Plugin, and the optional extension is discovered by
	// type assertion (host fallback path).
	plain := &mockSink{}
	if _, ok := any(plain).(sink.PauseController); ok {
		t.Fatal("mockSink unexpectedly implements PauseController")
	}
	if plain.Info().Caps.Pausable {
		t.Fatal("plain mockSink advertises Caps.Pausable=true")
	}

	p := &pausableSink{}
	if _, ok := any(p).(sink.PauseController); !ok {
		t.Fatal("pausableSink does not satisfy PauseController")
	}
	if !p.Info().Caps.Pausable {
		t.Fatal("pausableSink Info().Caps.Pausable=false")
	}
}

func TestPauseControllerLifecycleSemantics(t *testing.T) {
	p := &pausableSink{}
	ctx := context.Background()
	if err := p.Open(ctx, sink.Config{
		Name:   "pausable",
		Format: types.PCMFormat{SampleRate: 48000, Channels: 1, SampleFormat: types.FormatF32LE},
	}); err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = p.Close() }()

	// Idempotent pause/resume: no active stream is still a no-op, repeated
	// Pause/Resume do not duplicate transitions.
	if err := p.Pause(ctx); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if err := p.Pause(ctx); err != nil {
		t.Fatalf("Pause twice: %v", err)
	}
	if p.pauses != 1 || !p.paused {
		t.Fatalf("after double Pause: paused=%v pauses=%d, want true/1", p.paused, p.pauses)
	}
	if err := p.Resume(ctx); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if err := p.Resume(ctx); err != nil {
		t.Fatalf("Resume twice: %v", err)
	}
	if p.resumes != 1 || p.paused {
		t.Fatalf("after double Resume: paused=%v resumes=%d, want false/1", p.paused, p.resumes)
	}

	// Context cancellation is honoured by the controller contract.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := p.Pause(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("Pause(cancelled) err=%v, want context.Canceled", err)
	}
	if p.paused {
		t.Fatal("Pause(cancelled) changed paused state")
	}
}

func TestCapsPausableFieldExists(t *testing.T) {
	c := sink.Caps{StreamConfigurable: true, EventSource: true, Pausable: true}
	if !c.Pausable || !c.StreamConfigurable || !c.EventSource {
		t.Fatalf("Caps literal did not preserve fields: %+v", c)
	}
	var zero sink.Caps
	if zero.Pausable {
		t.Fatal("zero Caps.Pausable = true, want false")
	}
}
