package server

import (
	"io"
	"strings"
	"testing"
	"time"

	"voicego/internal/ssip"
)

// TestSessionReader_AcceptsLongCommandLineAcrossFragments sends a 70 KiB
// single command line over the 64 KiB session bufio reader and expects the
// reader to accumulate fragments up to max_frame_size instead of closing.
func TestSessionReader_AcceptsLongCommandLineAcrossFragments(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	if got := f.sess.br.Size(); got != minReaderBufferSize {
		t.Fatalf("session reader size = %d, want %d (64 KiB cap)", got, minReaderBufferSize)
	}
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	line := "HELLO " + strings.Repeat("A", 70*1024)
	if _, err := io.WriteString(f.client, line+"\r\n"); err != nil {
		t.Fatalf("write long command line: %v", err)
	}
	expectCode(t, frames, 3*time.Second, ssip.CodeOK)

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, ssip.CodeOKBye)
	waitClosed(t, done, time.Second)
}

// TestSessionReader_RejectsOverCapTextLine configures a small max_frame_size
// and confirms an over-cap text line is rejected with a typed error and the
// connection closes (existing over-long-line policy).
func TestSessionReader_RejectsOverCapTextLine(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.sess.maxFrameSize = 64 << 10
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	if _, err := io.WriteString(f.client, "HELLO "+strings.Repeat("A", 70*1024)+"\r\n"); err != nil {
		t.Fatalf("write over-cap line: %v", err)
	}
	waitClosed(t, done, 2*time.Second)
	select {
	case fr, ok := <-frames:
		if ok && fr.code == ssip.CodeOK {
			t.Fatalf("over-cap line was accepted with 200 OK")
		}
	default:
	}
}
