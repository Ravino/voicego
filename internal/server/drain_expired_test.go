package server

import (
	"context"
	"testing"
	"time"
)

// TestDrainSessionsExpiredContextNoSessions pins the zero-session grace-0
// contract: an already-expired shutdown budget still performs the synchronous
// initiation (stop accepting, mark draining) and returns nil because there is
// nothing left to wait for.
func TestDrainSessionsExpiredContextNoSessions(t *testing.T) {
	f := newShutdownFixture(t, 0)
	if got := f.srv.ActiveSessions(); got != 0 {
		t.Fatalf("ActiveSessions = %d, want 0", got)
	}
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if err := f.srv.DrainSessions(ctx); err != nil {
		t.Fatalf("DrainSessions with expired ctx and zero sessions = %v, want nil", err)
	}
	if !f.srv.draining.Load() {
		t.Error("draining flag not set by expired-context DrainSessions")
	}
}
