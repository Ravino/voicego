package server

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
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

// Text-SSIP sessions deliver asynchronous failures as a terminal 703 CANCELED
// event for the message id. Stock clients (libspeechd / Python speechd 0.12)
// treat every non-7xx line as the reply to their next command, so a bare 502
// or 503 would desynchronise the stream by one reply.
func TestSession_OnErrorTextUsesCancelledEvent(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())
	f.sendLine("HELLO")
	expectCode(t, frames, 2*time.Second, 200)
	f.sess.markActive(4242)
	f.sess.OnError(4242, errors.New("sink unavailable"))
	fr := expectCode(t, frames, 2*time.Second, 703)
	if len(fr.body) < 2 || fr.body[0] != "4242" {
		t.Fatalf("text 703 event body=%v, want msg id 4242", fr.body)
	}
	if len(fr.body) < 3 || fr.body[len(fr.body)-1] != "CANCELED" {
		t.Fatalf("text 703 event body=%v, want CANCELED terminator", fr.body)
	}
	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

func writeFrame(t *testing.T, c net.Conn, payload string) {
	t.Helper()
	b := make([]byte, 4, 4+len(payload))
	binary.BigEndian.PutUint32(b, uint32(len(payload)))
	if _, err := c.Write(append(b, payload...)); err != nil {
		t.Fatal(err)
	}
}

func readFrame(t *testing.T, c net.Conn) string {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	var h [4]byte
	if _, err := io.ReadFull(c, h[:]); err != nil {
		t.Fatalf("read frame header: %v", err)
	}
	b := make([]byte, binary.BigEndian.Uint32(h[:]))
	if _, err := io.ReadFull(c, b); err != nil {
		t.Fatalf("read frame: %v", err)
	}
	return string(b)
}

// Binary-framing sessions get the message id on a continuation line.
func TestSession_OnErrorBinaryCarriesMessageID(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	if _, err := f.client.Write([]byte{0xAA, 'V', 'G', 0x01}); err != nil {
		t.Fatal(err)
	}
	writeFrame(t, f.client, "HELLO")
	if got := readFrame(t, f.client); !strings.HasPrefix(got, "200") {
		t.Fatalf("HELLO reply %q", got)
	}
	f.sess.markActive(4242)
	f.sess.OnError(4242, errors.New("sink unavailable"))
	if got := readFrame(t, f.client); got != "502-4242\r\n502 ERR INTERNAL\r\n" {
		t.Fatalf("binary 502 frame=%q, want the id on a continuation line", got)
	}
	writeFrame(t, f.client, "QUIT")
	readFrame(t, f.client)
	waitClosed(t, done, time.Second)
}
