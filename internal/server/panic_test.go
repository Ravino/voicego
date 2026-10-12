package server

import (
	"testing"
	"time"

	"voicego/internal/safego"
)

// panicDir is an EngineDirectory whose Engines() panics, used to inject a
// panic into a command handler (X-ENGINES).
type panicDir struct{ *fakeEngineDir }

func (panicDir) Engines() []string { panic("injected handler panic") }

// TestSession_HandlerPanicIsContained injects a panic into a command handler
// and checks that the client gets a 502 reply, the same session keeps serving
// and the process survives.
func TestSession_HandlerPanicIsContained(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.srv.SetEngineDirectory(panicDir{newFakeEngineDir()})
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())
	before := safego.Panics()

	f.sendLine("X-ENGINES")
	expectCode(t, frames, 2*time.Second, 502)
	if got := safego.Panics(); got != before+1 {
		t.Fatalf("contained panics = %d, want %d", got, before+1)
	}

	// The session is still alive and answers normal commands.
	f.sendLine("HELLO")
	expectCode(t, frames, 2*time.Second, 200)
	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}
