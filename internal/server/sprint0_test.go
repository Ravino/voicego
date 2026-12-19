package server

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"testing"
	"time"

	"voicego/internal/transport"
)

func nextFrame(t *testing.T, frames <-chan ssipFrame) ssipFrame {
	t.Helper()
	select {
	case fr, ok := <-frames:
		if !ok {
			t.Fatal("frames channel closed unexpectedly")
		}
		return fr
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SSIP frame")
	}
	return ssipFrame{}
}

// TestSession_Queued225BeforeEvents asserts the SPEAK reply (225) is written
// before any 701 BEGIN / 702 END event for the same message id, so a stock
// client has registered its callback before the events arrive.
func TestSession_Queued225BeforeEvents(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())
	f.subscribeAll(t, frames)

	f.sendSpeak("hello")
	if fr := nextFrame(t, frames); fr.code != 230 {
		t.Fatalf("first frame = %d, want 230", fr.code)
	}
	queued := nextFrame(t, frames)
	if queued.code != 225 {
		t.Fatalf("frame after 230 = %d, want 225 before any 7xx event (body=%v)", queued.code, queued.body)
	}
	begin := nextFrame(t, frames)
	if begin.code != 701 {
		t.Fatalf("frame after 225 = %d, want 701", begin.code)
	}
	if len(queued.body) == 0 || len(begin.body) == 0 || queued.body[0] != begin.body[0] {
		t.Fatalf("225 id=%v does not match 701 id=%v", queued.body, begin.body)
	}
	if end := nextFrame(t, frames); end.code != 702 {
		t.Fatalf("frame after 701 = %d, want 702", end.code)
	}

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_EmptyBinaryFrameGetsReply: a zero-length binary command frame
// must not hang the client silently; it gets 411 ERR NO COMMAND.
func TestSession_EmptyBinaryFrameGetsReply(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	if _, err := f.client.Write([]byte{0xAA, 'V', 'G', 0x01}); err != nil {
		t.Fatal(err)
	}
	writeFrame(t, f.client, "")
	if got := readFrame(t, f.client); got != "411 ERR NO COMMAND\r\n" {
		t.Fatalf("empty binary frame reply = %q, want 411 ERR NO COMMAND", got)
	}
	// Session remains usable.
	writeFrame(t, f.client, "HELLO")
	if got := readFrame(t, f.client); got != "200 OK HELLO\r\n" {
		t.Fatalf("HELLO reply = %q, want 200 OK HELLO", got)
	}
	writeFrame(t, f.client, "QUIT")
	_ = readFrame(t, f.client)
	waitClosed(t, done, time.Second)
}

// TestServer_ShutdownDrainRunsAfterCancelledCtx reproduces the Serve
// close-watcher path (Shutdown called with the just-cancelled root ctx) and
// asserts a later Shutdown(graceCtx) still waits for session goroutines to
// drain instead of returning immediately as a no-op.
func TestServer_ShutdownDrainRunsAfterCancelledCtx(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "voicego.sock")
	disp := mustNewDispatcher(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = disp.Shutdown(ctx)
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srv := newUnixServer(t, ctx, sock, disp)

	// Register a fake session whose goroutine does not finish until release,
	// so the drain wait is observable.
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	sessCtx, sessCancel := context.WithCancel(context.Background())
	fake := &session{
		ctx:    sessCtx,
		cancel: sessCancel,
		conn:   transport.WrapConn(serverConn),
	}
	srv.mu.Lock()
	srv.sessions[fake] = struct{}{}
	srv.wg.Add(1)
	srv.mu.Unlock()
	release := make(chan struct{})
	go func() {
		<-release
		srv.wg.Done()
	}()

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ctx) }()
	time.Sleep(10 * time.Millisecond) // let Serve start the accept loop + close-watcher
	cancel()                          // triggers close-watcher Shutdown(cancelled ctx)
	select {
	case err := <-serveErr:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return after ctx cancel")
	}

	graceCtx, graceCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer graceCancel()
	second := make(chan error, 1)
	go func() { second <- srv.Shutdown(graceCtx) }()
	select {
	case err := <-second:
		t.Fatalf("Shutdown(graceCtx) returned before session drain finished (err=%v)", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-second:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("Shutdown(graceCtx): %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Shutdown(graceCtx) did not return after release")
	}
}

// TestSession_CharQueued225BeforeEvents: the CHAR/KEY/SOUND_ICON admission
// path emits 225 strictly before the worker's 701/702 events, like SPEAK.
func TestSession_CharQueued225BeforeEvents(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())
	f.subscribeAll(t, frames)

	f.sendLine("CHAR x")
	queued := nextFrame(t, frames)
	if queued.code != 225 {
		t.Fatalf("CHAR first frame = %d %v, want 225", queued.code, queued.body)
	}
	begin := nextFrame(t, frames)
	if begin.code != 701 {
		t.Fatalf("CHAR frame after 225 = %d, want 701", begin.code)
	}
	if len(queued.body) == 0 || len(begin.body) == 0 || queued.body[0] != begin.body[0] {
		t.Fatalf("225 id=%v does not match 701 id=%v", queued.body, begin.body)
	}
	if end := nextFrame(t, frames); end.code != 702 {
		t.Fatalf("CHAR frame after 701 = %d, want 702", end.code)
	}

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}
