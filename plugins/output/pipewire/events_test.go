//go:build !pipewire_real

package pipewire

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func waitEvent(t *testing.T, ch <-chan Event, timeout time.Duration) Event {
	t.Helper()
	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatal("events channel closed while waiting for event")
		}
		return ev
	case <-time.After(timeout):
		t.Fatalf("timed out after %s waiting for event", timeout)
		return Event{}
	}
}

func assertNoEvent(t *testing.T, ch <-chan Event, wait time.Duration) {
	t.Helper()
	select {
	case ev, ok := <-ch:
		if ok {
			t.Fatalf("unexpected event: %+v", ev)
		}
		t.Fatal("events channel unexpectedly closed")
	case <-time.After(wait):
	}
}

func TestEventsChannelIdentityAndClose(t *testing.T) {
	p := NewAPIPlugin(testLogger())
	ch := p.Events()
	if ch == nil {
		t.Fatal("Events() returned nil before Open")
	}
	if p.Events() != ch {
		t.Fatal("Events() returned a different channel before Open")
	}
	if err := p.Open(t.Context(), stubAPIConfig(nil)); err != nil {
		t.Fatalf("Open: %v", err)
	}
	if p.Events() != ch {
		t.Fatal("Events() returned a different channel after Open")
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, ok := <-ch; ok {
		t.Fatal("events channel not closed by Close")
	}
	if err := p.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestDeviceLossAndResyncEvents(t *testing.T) {
	p, sb := openStubAPIPlugin(t, stubAPIConfig(nil))
	defer p.Close()
	ch := p.Events()

	sb.injectDeviceLoss(0x20)
	ev := waitEvent(t, ch, 2*devicePollInterval+500*time.Millisecond)
	if ev.Kind != EventDeviceLost {
		t.Fatalf("kind=%v want EventDeviceLost", ev.Kind)
	}
	if !strings.Contains(ev.Reason, "0x20") {
		t.Errorf("reason=%q want status 0x20", ev.Reason)
	}
	assertNoEvent(t, ch, 3*devicePollInterval)

	sb.injectRateChange(44100)
	ev = waitEvent(t, ch, 2*devicePollInterval+500*time.Millisecond)
	if ev.Kind != EventDeviceReset {
		t.Fatalf("kind=%v want EventDeviceReset", ev.Kind)
	}
	if ev.SampleRate != 44100 {
		t.Errorf("SampleRate=%d want 44100", ev.SampleRate)
	}
	if !strings.Contains(ev.Reason, "44100") {
		t.Errorf("reason=%q want mention 44100", ev.Reason)
	}
	assertNoEvent(t, ch, 3*devicePollInterval)
}

func TestDeviceLossFailsWriterFast(t *testing.T) {
	p, sb := openStubAPIPlugin(t, stubAPIConfig(nil))
	defer p.Close()
	sb.injectDeviceLoss(0)
	deadline := time.Now().Add(time.Second)
	var err error
	for time.Now().Before(deadline) {
		err = p.Write(t.Context(), s16Chunk(32, 22050, 100))
		if err != nil {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if !errors.Is(err, ErrDeviceLost) {
		t.Fatalf("Write after device loss=%v want ErrDeviceLost", err)
	}
	if err := p.Drain(t.Context()); !errors.Is(err, ErrDeviceLost) {
		t.Fatalf("Drain after device loss=%v want ErrDeviceLost", err)
	}
	if err := p.Cancel(t.Context()); !errors.Is(err, ErrDeviceLost) {
		t.Fatalf("Cancel after device loss=%v want ErrDeviceLost", err)
	}
}

func TestEventsClosedAfterClose(t *testing.T) {
	p, _ := openStubAPIPlugin(t, stubAPIConfig(nil))
	ch := p.Events()
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("received event after Close")
		}
	case <-time.After(time.Second):
		t.Fatal("events channel not closed")
	}
}
