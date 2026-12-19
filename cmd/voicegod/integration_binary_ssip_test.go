// Phase 3.4 acceptance: the OPTIONAL binary SSIP wire format. These tests
// drive the SAME spine (null engine + null sink) as integration_test.go but
// over the binary framing, and assert the binary path yields equivalent
// dispatch + replies to the text path. A binary client sends the stream-prefix
// magic ONCE, then length-framed HELLO/SET/SPEAK/QUIT; the server replies are
// length-framed too (symmetric framing).
package main

import (
	"bufio"
	"encoding/binary"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Binary stream-prefix magic (must match internal/ssip/framing.go).
var binMagicV1 = []byte{0xAA, 0x56, 0x47, 0x01}

// binClient is a minimal binary-SSIP client over a UNIX socket. It writes the
// magic prefix once on construction, then exchanges length-prefixed frames.
type binClient struct {
	conn net.Conn
	r    *bufio.Reader
}

// dialBinClient opens a binary-SSIP connection: dial, send the magic prefix,
// and wrap the reader. The magic is sent immediately so the server's
// session-start detection sees it on the first peek.
func (h *integrationHarness) dialBinClient(t *testing.T) *binClient {
	t.Helper()
	conn, err := net.Dial("unix", h.socketPath)
	if err != nil {
		t.Fatalf("binary: dial: %v", err)
	}
	if _, err := conn.Write(binMagicV1); err != nil {
		t.Fatalf("binary: write magic: %v", err)
	}
	c := &binClient{conn: conn, r: bufio.NewReader(conn)}
	t.Cleanup(func() { _ = conn.Close() })
	// Notifications default off; subscribe all so tests observing 701/702 see
	// them. The 220 frame is consumed before returning.
	c.command(t, "SET self NOTIFICATION all on")
	c.expectCode(t, 2*time.Second, 220)
	return c
}

// writeFrame writes one length-prefixed frame.
func (c *binClient) writeFrame(t *testing.T, payload []byte) {
	t.Helper()
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(payload)))
	if _, err := c.conn.Write(hdr[:]); err != nil {
		t.Fatalf("binary: write frame header: %v", err)
	}
	if _, err := c.conn.Write(payload); err != nil {
		t.Fatalf("binary: write frame payload: %v", err)
	}
}

// command sends a verb line as one command frame (no CRLF in the payload).
func (c *binClient) command(t *testing.T, line string) {
	t.Helper()
	c.writeFrame(t, []byte(line))
}

// speak sends the SPEAK <nbytes> command frame followed by the data frame.
func (c *binClient) speak(t *testing.T, body string) {
	t.Helper()
	c.command(t, "SPEAK "+strconv.Itoa(len(body)))
	c.writeFrame(t, []byte(body))
}

// readFrame reads one length-prefixed reply frame from the server.
func (c *binClient) readFrame(t *testing.T, deadline time.Duration) []byte {
	t.Helper()
	_ = c.conn.SetReadDeadline(time.Now().Add(deadline))
	defer func() { _ = c.conn.SetReadDeadline(time.Time{}) }()
	var hdr [4]byte
	if _, err := io.ReadFull(c.r, hdr[:]); err != nil {
		t.Fatalf("binary: read reply header: %v", err)
	}
	l := binary.BigEndian.Uint32(hdr[:])
	buf := make([]byte, l)
	if _, err := io.ReadFull(c.r, buf); err != nil {
		t.Fatalf("binary: read reply payload: %v", err)
	}
	return buf
}

// expectCode reads reply frames until one whose terminator line carries the
// given code (a frame may hold continuation lines + a terminator). Returns the
// full frame payload.
func (c *binClient) expectCode(t *testing.T, deadline time.Duration, code int) []byte {
	t.Helper()
	end := time.Now().Add(deadline)
	for {
		frame := c.readFrame(t, time.Until(end))
		if frameTerminatorCode(frame) == code {
			return frame
		}
		// Not the code we want (e.g. a 230 before the 225, or an interleaved
		// event); keep reading until the deadline.
		if time.Now().After(end) {
			t.Fatalf("binary: timeout waiting for code %d", code)
		}
	}
}

// frameTerminatorCode returns the SSIP code on the frame's terminator line (a
// "CCC " line, space separator), or -1 if none. The frame payload is the exact
// bytes the text Writer produces: continuation lines "CCC-..." then "CCC ...",
// all CRLF-terminated.
func frameTerminatorCode(frame []byte) int {
	for _, line := range strings.Split(string(frame), "\r\n") {
		if len(line) < 4 {
			continue
		}
		if !isDigit(line[0]) || !isDigit(line[1]) || !isDigit(line[2]) {
			continue
		}
		if line[3] == ' ' {
			code, _ := strconv.Atoi(line[:3])
			return code
		}
	}
	return -1
}

// TestIntegration_Binary_SemanticEquivalence drives HELLO → SET → SPEAK → QUIT
// over the binary framing and asserts the SAME reply codes the text path
// produces (HELLO 200, SET 203, SPEAK 230→225 + 701/702 events, QUIT 231),
// against the null engine + null sink. This is the text-vs-binary
// dispatch-equivalence gate.
func TestIntegration_Binary_SemanticEquivalence(t *testing.T) {
	h := startHarness(t, nil, defaultsNull)

	c := h.dialBinClient(t)

	c.command(t, "HELLO")
	c.expectCode(t, 2*time.Second, 200)

	c.command(t, "SET self RATE 50")
	c.expectCode(t, 2*time.Second, 203) // CodeOKRateSet

	c.speak(t, "binary path utterance")
	// 230 RECEIVING DATA then 225 MESSAGE QUEUED (each its own frame).
	c.expectCode(t, 2*time.Second, 225)
	// Async events: 701 BEGIN, 702 END (symmetric framed).
	c.expectCode(t, 2*time.Second, 701)
	c.expectCode(t, 2*time.Second, 702)

	c.command(t, "QUIT")
	c.expectCode(t, 2*time.Second, 231)
}

// TestIntegration_Binary_SpeakDotSurvives proves the dot-stuffing-killer win:
// a SPEAK body containing a literal "\r\n.\r\n" survives byte-for-byte in
// binary mode (text mode would have terminated the data block on that line).
// We assert the SPEAK round-trips to a 225 ack (the null engine accepts any
// body); the lossless transport itself is unit-tested in internal/ssip.
func TestIntegration_Binary_SpeakDotSurvives(t *testing.T) {
	h := startHarness(t, nil, defaultsNull)

	c := h.dialBinClient(t)
	c.command(t, "HELLO")
	c.expectCode(t, 2*time.Second, 200)

	c.speak(t, "before\r\n.\r\nafter -- still one message")
	c.expectCode(t, 2*time.Second, 225)
	c.expectCode(t, 2*time.Second, 701)
	c.expectCode(t, 2*time.Second, 702)

	c.command(t, "QUIT")
	c.expectCode(t, 2*time.Second, 231)
}

// TestIntegration_Binary_OversizeFrameCloses asserts that a frame declaring a
// length over the server's max-frame-size cap causes a clean connection close
// (no reply, no hang). The harness server uses the 1 MiB default; we declare
// just over it and deliver no payload, so the server rejects on the length
// check and closes — the next read returns EOF.
func TestIntegration_Binary_OversizeFrameCloses(t *testing.T) {
	h := startHarness(t, nil, defaultsNull)

	c := h.dialBinClient(t)
	c.command(t, "HELLO")
	c.expectCode(t, 2*time.Second, 200)

	// Declare a frame 1 byte over the 1 MiB default cap. Send only the header;
	// the server must reject on the length and close without reading a payload.
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], (1<<20)+1)
	if _, err := c.conn.Write(hdr[:]); err != nil {
		t.Fatalf("binary: write oversize header: %v", err)
	}

	// The server closes; our next frame read must hit EOF within the deadline
	// (no reply frame, no hang).
	_ = c.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	var rh [4]byte
	_, err := io.ReadFull(c.r, rh[:])
	if err == nil {
		t.Fatalf("binary: expected connection close after oversize frame, got a reply")
	}
	// io.EOF or io.ErrUnexpectedEOF both indicate the server closed cleanly.
}

// TestIntegration_Binary_BadVersionCloses asserts a stream that leads with the
// magic but carries an unsupported/reserved format version is closed at
// session start WITHOUT any reply (the server never misparses). We send
// 0xAA 0x56 0x47 0x00 (reserved version) and expect the connection to close.
func TestIntegration_Binary_BadVersionCloses(t *testing.T) {
	h := startHarness(t, nil, defaultsNull)

	conn, err := net.Dial("unix", h.socketPath)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	// Magic with the reserved 0x00 version byte.
	if _, err := conn.Write([]byte{0xAA, 0x56, 0x47, 0x00}); err != nil {
		t.Fatalf("write bad-version magic: %v", err)
	}

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	var b [1]byte
	if _, err := conn.Read(b[:]); err == nil {
		t.Fatalf("expected close after bad version, got a byte 0x%02x", b[0])
	}
	// A read error (EOF) confirms the server closed without serving.
}
