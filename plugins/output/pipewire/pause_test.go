//go:build !pipewire_real

package pipewire

import (
	"context"
	"testing"
	"time"
)

func TestPauseFreezesRingWithoutUnderruns(t *testing.T) {
	cfg := stubAPIConfig(map[string]any{
		"format":         "s16le",
		"latency_ms":     20,
		"ring_periods":   8,
		"drain_fudge_ms": 0,
	})
	cfg.Format.SampleRate = 48000
	p, sb := openStubAPIPlugin(t, cfg)
	defer p.Close()

	if err := p.Write(t.Context(), s16Chunk(480, 48000, 6000)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if !sb.activeFlag() {
		t.Fatal("stream not active after Write")
	}
	if err := p.Pause(t.Context()); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if !sb.pausedFlag() {
		t.Fatal("stub paused flag not set")
	}
	pendingAtPause := sb.pendingBytes()
	if pendingAtPause == 0 {
		t.Fatal("expected queued audio while paused")
	}

	// Stay paused across several periods and a monitor tick: the ring must
	// not drain and no underrun may be counted for paused silence.
	time.Sleep(350 * time.Millisecond)
	if got := sb.pendingBytes(); got != pendingAtPause {
		t.Errorf("pending while paused=%d want %d (ring advanced)", got, pendingAtPause)
	}
	if got := p.Underruns(); got != 0 {
		t.Errorf("Underruns while paused=%d want 0", got)
	}

	// Pause is idempotent.
	if err := p.Pause(t.Context()); err != nil {
		t.Fatalf("second Pause: %v", err)
	}
	if err := p.Resume(t.Context()); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if sb.pausedFlag() {
		t.Fatal("stub paused flag still set after Resume")
	}
	if err := p.Resume(t.Context()); err != nil {
		t.Fatalf("second Resume: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := p.Drain(ctx); err != nil {
		t.Fatalf("Drain after Resume: %v", err)
	}
	if sb.activeFlag() {
		t.Fatal("stream still active after Drain")
	}
}

func TestDrainWhilePausedResumesOutput(t *testing.T) {
	cfg := stubAPIConfig(map[string]any{"format": "s16le"})
	cfg.Format.SampleRate = 48000
	p, sb := openStubAPIPlugin(t, cfg)
	defer p.Close()
	sb.setFastTick(true)

	if err := p.Write(t.Context(), s16Chunk(480, 48000, 3000)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := p.Pause(t.Context()); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := p.Drain(ctx); err != nil {
		t.Fatalf("Drain while paused: %v", err)
	}
	if sb.pausedFlag() {
		t.Fatal("paused flag survived Drain")
	}
	if sb.pendingBytes() != 0 {
		t.Fatalf("pending=%d after Drain", sb.pendingBytes())
	}
}

func TestPauseIdleIsNoOp(t *testing.T) {
	p, sb := openStubAPIPlugin(t, stubAPIConfig(nil))
	defer p.Close()
	if err := p.Pause(t.Context()); err != nil {
		t.Fatalf("Pause idle: %v", err)
	}
	if sb.pausedFlag() {
		t.Fatal("Pause on idle stream set paused gate")
	}
	if err := p.Resume(t.Context()); err != nil {
		t.Fatalf("Resume idle: %v", err)
	}
}

func TestCancelWhilePausedClearsPaused(t *testing.T) {
	cfg := stubAPIConfig(map[string]any{"format": "s16le"})
	cfg.Format.SampleRate = 48000
	p, sb := openStubAPIPlugin(t, cfg)
	defer p.Close()

	if err := p.Write(t.Context(), s16Chunk(480, 48000, 4000)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := p.Pause(t.Context()); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if err := p.Cancel(t.Context()); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if sb.pausedFlag() {
		t.Fatal("paused flag survived Cancel")
	}
	if err := p.Resume(t.Context()); err != nil {
		t.Fatalf("Resume after Cancel: %v", err)
	}
	// A fresh utterance after Cancel plays (not frozen).
	sb.setFastTick(true)
	if err := p.Write(t.Context(), s16Chunk(480, 48000, 1234)); err != nil {
		t.Fatalf("Write after Cancel: %v", err)
	}
	if !sb.activeFlag() || sb.pausedFlag() {
		t.Fatalf("fresh stream active=%v paused=%v want true/false", sb.activeFlag(), sb.pausedFlag())
	}
}

func TestPauseResumeHonoursContext(t *testing.T) {
	p, _ := openStubAPIPlugin(t, stubAPIConfig(nil))
	defer p.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.Pause(ctx); err == nil {
		t.Error("Pause(cancelled) succeeded")
	}
	if err := p.Resume(ctx); err == nil {
		t.Error("Resume(cancelled) succeeded")
	}
}
