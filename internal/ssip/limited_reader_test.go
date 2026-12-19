package ssip

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

func limitedReaderFromString(s string, bufSize, maxLine int) *Reader {
	return NewReaderLimited(bufio.NewReaderSize(strings.NewReader(s), bufSize), maxLine)
}

func TestReaderLimited_LongCommandLines(t *testing.T) {
	const maxLine = 256 << 10
	cases := []struct {
		name    string
		content int
		bufSize int
	}{
		{"between 4KiB and 64KiB", 40 << 10, 64 << 10},
		{"exactly 64KiB", 64 << 10, 64 << 10},
		{"above 64KiB", 100 << 10, 64 << 10},
		{"small buffer many fragments", 63 << 10, 1024},
		{"exact cap", maxLine - len("HELLO "), 64 << 10},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := strings.Repeat("A", tc.content)
			r := limitedReaderFromString("HELLO "+body+"\r\n", tc.bufSize, maxLine)
			got, err := r.ReadCommand()
			if err != nil {
				t.Fatalf("ReadCommand(%d bytes): %v", tc.content, err)
			}
			if len(got) != len("HELLO ")+tc.content {
				t.Fatalf("line length = %d, want %d", len(got), len("HELLO ")+tc.content)
			}
			if !strings.HasPrefix(got, "HELLO A") {
				t.Fatalf("line head = %q", got[:min(10, len(got))])
			}
			verb, args := SplitCommand(got)
			if verb != "HELLO" || len(args) != 1 || args[0] != body {
				t.Fatalf("SplitCommand verb=%q args=%d", verb, len(args))
			}
		})
	}
}

func TestReaderLimited_OverCapReturnsTypedError(t *testing.T) {
	cases := []struct {
		name    string
		bufSize int
		content int
	}{
		{"small buffer just over", 1024, 64<<10 + 1},
		{"large buffer just over", 64 << 10, 64<<10 + 1},
		{"far over cap", 64 << 10, 512 << 10},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := limitedReaderFromString("HELLO "+strings.Repeat("A", tc.content-6)+"\r\n", tc.bufSize, 64<<10)
			_, err := r.ReadCommand()
			if !errors.Is(err, ErrLineTooLong) {
				t.Fatalf("err = %v, want ErrLineTooLong", err)
			}
		})
	}

	// Exact content cap accepted; one byte over rejected, even across CRLF
	// split by a tiny bufio buffer.
	exact := strings.Repeat("Z", 100)
	r := limitedReaderFromString(exact+"\r\n", 16, 100)
	if got, err := r.ReadCommand(); err != nil || got != exact {
		t.Fatalf("exact cap: len=%d err=%v", len(got), err)
	}
	r = limitedReaderFromString(strings.Repeat("Z", 101)+"\r\n", 16, 100)
	if _, err := r.ReadCommand(); !errors.Is(err, ErrLineTooLong) {
		t.Fatalf("over cap err = %v, want ErrLineTooLong", err)
	}
}

func TestReaderLimited_LongDataBlock(t *testing.T) {
	const maxLine = 1 << 20
	// 100 KiB single-line SPEAK body (gorca select-all shape) over a 64 KiB
	// bufio buffer must be accepted under the 1 MiB cap.
	body := strings.Repeat("g", 100<<10)
	r := limitedReaderFromString(body+"\r\n.\r\n", 64<<10, maxLine)
	got, err := r.ReadData()
	if err != nil {
		t.Fatalf("ReadData: %v", err)
	}
	if got != body {
		t.Fatalf("body length = %d, want %d", len(got), len(body))
	}

	// Multi-line block straddling fragment boundaries with dot-stuffing.
	longLine := strings.Repeat("x", 70<<10)
	r = limitedReaderFromString("short\r\n."+longLine+"\r\n.\r\n", 64<<10, maxLine)
	got, err = r.ReadData()
	if err != nil {
		t.Fatalf("ReadData multi-line: %v", err)
	}
	want := "short\n" + longLine
	if got != want {
		t.Fatalf("multi-line length = %d, want %d", len(got), len(want))
	}

	// Over-cap data line returns the typed error.
	r = limitedReaderFromString(strings.Repeat("y", 2048)+"\r\n.\r\n", 256, 1024)
	if _, err := r.ReadData(); !errors.Is(err, ErrLineTooLong) {
		t.Fatalf("over-cap data line err = %v, want ErrLineTooLong", err)
	}
}

func TestReaderLimited_EOFAndLegacySemantics(t *testing.T) {
	// Legacy NewReader still reports bufio.ErrBufferFull for an over-long line.
	legacy := NewReader(bufio.NewReader(strings.NewReader(strings.Repeat("A", 8192) + "\r\n")))
	if _, err := legacy.ReadCommand(); !errors.Is(err, bufio.ErrBufferFull) {
		t.Fatalf("legacy err = %v, want bufio.ErrBufferFull", err)
	}

	// Limited reader preserves clean EOF and partial-line EOF classes.
	r := limitedReaderFromString("", 64, 128)
	if _, err := r.ReadCommand(); !errors.Is(err, ErrConnClosed) {
		t.Fatalf("clean EOF err = %v, want ErrConnClosed", err)
	}
	r = limitedReaderFromString("HELLO", 64, 128)
	if _, err := r.ReadCommand(); !errors.Is(err, io.EOF) {
		t.Fatalf("partial line err = %v, want io.EOF", err)
	}
	r = limitedReaderFromString("SPEAK\r\npartial", 64, 128)
	if cmd, err := r.ReadCommand(); err != nil || cmd != "SPEAK" {
		t.Fatalf("command before partial data = (%q,%v)", cmd, err)
	}
	if _, err := r.ReadData(); err == nil || errors.Is(err, ErrConnClosed) {
		t.Fatalf("partial data EOF err = %v, want non-ErrConnClosed error", err)
	}
}

func TestFramedReader_LargeFramesWith64KiBBufio(t *testing.T) {
	payload := strings.Repeat("B", 100<<10)
	longCmd := "HELLO " + strings.Repeat("C", 70<<10)
	var raw []byte
	raw = append(raw, encodeFrame([]byte(longCmd))...)
	raw = append(raw, encodeFrame([]byte("SPEAK 102400"))...)
	raw = append(raw, encodeFrame([]byte(payload))...)
	fr := newFramedReader(bufio.NewReaderSize(bytes.NewReader(raw), 64<<10), 1<<20)

	cmd, err := fr.ReadCommand()
	if err != nil {
		t.Fatalf("large command frame ReadCommand: %v", err)
	}
	if cmd != longCmd {
		t.Fatalf("large command frame length = %d, want %d", len(cmd), len(longCmd))
	}
	cmd, err = fr.ReadCommand()
	if err != nil || cmd != "SPEAK" {
		t.Fatalf("SPEAK command frame = (%q,%v)", cmd, err)
	}
	got, err := fr.ReadData()
	if err != nil {
		t.Fatalf("large data frame ReadData: %v", err)
	}
	if got != payload {
		t.Fatalf("large data frame length = %d, want %d", len(got), len(payload))
	}
}
