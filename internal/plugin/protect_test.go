package enginehost

import (
	"log/slog"
	"sync"
	"testing"
)

func newProtectPlugin() *enginePlugin {
	var wg sync.WaitGroup
	return newEnginePlugin(Discovered{Name: "x"}, LoadLazy, "", Config{Logger: slog.New(slog.DiscardHandler)}, &wg)
}

// A manager step that panics every time must not re-feed the crash path
// forever: after maxManagerPanics in a row the engine is DEAD.
func TestProtectCapsConsecutivePanics(t *testing.T) {
	p := newProtectPlugin()
	// A running health watcher must be stopped when the engine goes DEAD.
	p.healthStop = make(chan struct{})
	p.healthDone = make(chan struct{})
	go func() { <-p.healthStop; close(p.healthDone) }()
	for i := 0; i < maxManagerPanics; i++ {
		p.protect("step", func() { panic("boom") })
		if i < maxManagerPanics-1 {
			if p.pendingSelfCrash == nil {
				t.Fatalf("panic %d did not enter the crash path", i+1)
			}
			p.pendingSelfCrash = nil // simulate the manage loop draining it
		}
	}
	if got := p.getState(); got != StateDead {
		t.Fatalf("state=%v want DEAD after %d consecutive panics", got, maxManagerPanics)
	}
	if p.healthStop != nil {
		t.Fatal("health watcher still running after DEAD")
	}
}

// A healthy step resets the streak.
func TestProtectStreakResets(t *testing.T) {
	p := newProtectPlugin()
	p.protect("step", func() { panic("boom") })
	if p.pendingSelfCrash == nil {
		t.Fatal("panic did not enter the crash path")
	}
	p.pendingSelfCrash = nil // simulate the manage loop draining it
	p.protect("step", func() {})
	if p.panicStreak != 0 {
		t.Fatalf("streak=%d want 0", p.panicStreak)
	}
}
