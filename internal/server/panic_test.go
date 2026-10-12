package server

import (
	"errors"
	"strings"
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

type panicWriter struct{}

func (panicWriter) Reply(int, string) error                 { panic("injected writer panic") }
func (panicWriter) ReplyMulti(int, []string, string) error  { panic("injected writer panic") }
func (panicWriter) Event(int, uint64, uint64, string) error { panic("injected writer panic") }

// A panic while writing may leave a half-written frame, so the session must
// close its connection instead of carrying on with a corrupt stream.
func TestSession_WriterPanicClosesConnection(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.sess.w = panicWriter{}
	f.sess.dispatchWriteOp(writeOp{reply: &replyOp{code: 200, msg: "OK"}})

	if !f.sess.writerPoisoned.Load() {
		t.Fatal("writer not poisoned after a panic")
	}
	f.client.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := f.client.Read(make([]byte, 1)); err == nil || err.Error() == "" {
		t.Fatalf("client read err=%v, want the connection closed", err)
	}
	// Later ops are dropped without touching the writer again.
	before := safego.Panics()
	f.sess.dispatchWriteOp(writeOp{reply: &replyOp{code: 200, msg: "OK"}})
	if safego.Panics() != before {
		t.Fatal("poisoned writer was used again")
	}
}

// An asynchronous failure must say which message failed: the 502 reply carries
// the message id on a continuation line, like the 225 reply.
func TestSession_OnErrorCarriesMessageID(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())
	f.sendLine("HELLO")
	expectCode(t, frames, 2*time.Second, 200)
	f.sess.markActive(4242)
	f.sess.OnError(4242, errors.New("sink unavailable"))
	fr := expectCode(t, frames, 2*time.Second, 502)
	if len(fr.body) == 0 || strings.TrimSpace(fr.body[0]) != "4242" {
		t.Fatalf("502 reply body=%v, want the message id 4242", fr.body)
	}
	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}
