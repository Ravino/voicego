package ssip

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

// readerFromString returns a Reader over s using bufio's default size.
func readerFromString(s string) *Reader {
	return NewReader(bufio.NewReader(strings.NewReader(s)))
}

// TestReadCommand_Verbs exercises every verb shape that the SSIP front-end
// receives. Each line is independently parsed so the parser is exercised
// against the same trimming + framing logic the server depends on.
func TestReadCommand_Verbs(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"hello", "HELLO\r\n", "HELLO"},
		{"quit", "QUIT\r\n", "QUIT"},
		{"set-rate", "SET self RATE 50\r\n", "SET self RATE 50"},
		{"set-quoted", "SET self CLIENT_NAME \"orca:reader:main\"\r\n", "SET self CLIENT_NAME \"orca:reader:main\""},
		{"speak", "SPEAK\r\n", "SPEAK"},
		{"cancel", "CANCEL\r\n", "CANCEL"},
		{"stop", "STOP self\r\n", "STOP self"},
		{"list-modules", "LIST OUTPUT_MODULES\r\n", "LIST OUTPUT_MODULES"},
		{"lf-only", "HELLO\n", "HELLO"},
		{"trailing-space", "HELLO  \r\n", "HELLO  "},
		{"leading-space", "  HELLO\r\n", "  HELLO"},
		{"empty", "\r\n", ""},
		{"empty-lf", "\n", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := readerFromString(tc.raw)
			got, err := r.ReadCommand()
			if err != nil {
				t.Fatalf("ReadCommand: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
}

// TestReadCommand_EOFClean asserts that a clean EOF on a connection (no
// partial line) yields ErrConnClosed which is errors.Is-compatible.
func TestReadCommand_EOFClean(t *testing.T) {
	t.Parallel()
	r := readerFromString("")
	_, err := r.ReadCommand()
	if !errors.Is(err, ErrConnClosed) {
		t.Fatalf("err=%v want ErrConnClosed", err)
	}
}

// TestReadCommand_EOFPartial asserts a partial line followed by EOF
// surfaces io.EOF (not ErrConnClosed). The caller treats a partial-line
// EOF as a wire-protocol violation rather than a clean close.
func TestReadCommand_EOFPartial(t *testing.T) {
	t.Parallel()
	r := readerFromString("HELLO")
	_, err := r.ReadCommand()
	if err == nil {
		t.Fatalf("expected error on partial-line EOF, got nil")
	}
	if errors.Is(err, ErrConnClosed) {
		t.Fatalf("partial EOF should NOT map to ErrConnClosed")
	}
	if !errors.Is(err, io.EOF) {
		t.Fatalf("err=%v want io.EOF", err)
	}
}

// TestReadCommand_LineTooLong drives a line longer than bufio's default
// buffer size. The parser must surface bufio.ErrBufferFull so the server
// can reject the message without dropping the connection in an
// indistinguishable I/O error.
func TestReadCommand_LineTooLong(t *testing.T) {
	t.Parallel()
	// bufio default size is 4096 bytes; pad past it.
	huge := strings.Repeat("A", 8192) + "\r\n"
	r := readerFromString(huge)
	_, err := r.ReadCommand()
	if !errors.Is(err, bufio.ErrBufferFull) {
		t.Fatalf("err=%v want bufio.ErrBufferFull", err)
	}
}

// TestReadCommand_EmbeddedNUL ensures NUL bytes inside a command line are
// passed through as-is. SSIP doesn't forbid them; the verb dispatcher
// rejects malformed commands at a higher layer.
func TestReadCommand_EmbeddedNUL(t *testing.T) {
	t.Parallel()
	r := readerFromString("HE\x00LLO\r\n")
	got, err := r.ReadCommand()
	if err != nil {
		t.Fatalf("ReadCommand: %v", err)
	}
	if got != "HE\x00LLO" {
		t.Fatalf("got %q want HE\\x00LLO", got)
	}
}

// TestReadCommand_MultipleLines asserts sequential ReadCommand calls
// return successive lines from the same reader.
func TestReadCommand_MultipleLines(t *testing.T) {
	t.Parallel()
	r := readerFromString("HELLO\r\nSET self RATE 0\r\nQUIT\r\n")
	want := []string{"HELLO", "SET self RATE 0", "QUIT"}
	for _, w := range want {
		got, err := r.ReadCommand()
		if err != nil {
			t.Fatalf("ReadCommand: %v", err)
		}
		if got != w {
			t.Fatalf("got %q want %q", got, w)
		}
	}
}

// TestReadData_HappyPath drives a typical SPEAK data block and asserts
// dot-stuffing is removed and the terminator returns the assembled text.
func TestReadData_HappyPath(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"single-line", "hello\r\n.\r\n", "hello"},
		{"multi-line", "hello\r\nworld\r\n.\r\n", "hello\nworld"},
		{"empty-body", ".\r\n", ""},
		{"dot-stuffed", "..hidden\r\n.\r\n", ".hidden"},
		{"dot-stuffed-multi", "first\r\n..dotted\r\n.\r\n", "first\n.dotted"},
		{"lf-only", "one\ntwo\n.\n", "one\ntwo"},
		{"trailing-blank", "x\r\n\r\n.\r\n", "x\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := readerFromString(tc.raw)
			got, err := r.ReadData()
			if err != nil {
				t.Fatalf("ReadData: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
}

// TestReadData_EOFBeforeTerminator returns ErrConnClosed when the
// connection closes cleanly before a "." terminator is seen.
func TestReadData_EOFBeforeTerminator(t *testing.T) {
	t.Parallel()
	r := readerFromString("hello\r\nworld\r\n")
	_, err := r.ReadData()
	if !errors.Is(err, ErrConnClosed) {
		t.Fatalf("err=%v want ErrConnClosed", err)
	}
}

// TestReadData_EOFAfterPartial: partial last line (no trailing \n) before
// EOF should surface io.EOF, not ErrConnClosed.
func TestReadData_EOFAfterPartial(t *testing.T) {
	t.Parallel()
	r := readerFromString("hello\r\npartial")
	_, err := r.ReadData()
	if err == nil {
		t.Fatalf("expected error on partial last line, got nil")
	}
	if errors.Is(err, ErrConnClosed) {
		t.Fatalf("partial last line must not map to ErrConnClosed")
	}
}

// TestSplitCommand covers verb upper-casing and arg pass-through.
func TestSplitCommand(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		line string
		verb string
		args []string
	}{
		{"empty", "", "", nil},
		{"whitespace-only", "   ", "", nil},
		{"verb-only", "HELLO", "HELLO", []string{}},
		{"lower-verb", "hello", "HELLO", []string{}},
		{"mixed", "Set Self Rate 50", "SET", []string{"Self", "Rate", "50"}},
		{"tabs", "SET\tself\tRATE\t10", "SET", []string{"self", "RATE", "10"}},
		{"multispace", "SET  self  RATE  10", "SET", []string{"self", "RATE", "10"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			verb, args := SplitCommand(tc.line)
			if verb != tc.verb {
				t.Fatalf("verb=%q want %q", verb, tc.verb)
			}
			if len(args) != len(tc.args) {
				t.Fatalf("args=%v want %v", args, tc.args)
			}
			for i, a := range args {
				if a != tc.args[i] {
					t.Fatalf("args[%d]=%q want %q", i, a, tc.args[i])
				}
			}
		})
	}
}

// BenchmarkSSIPReadCommand measures the steady-state cost of ReadCommand
// when feeding many SPEAK-style lines from a bytes.Reader. DESIGN §13.3
// target: 0 allocs/op via the in-place trim.
func BenchmarkSSIPReadCommand(b *testing.B) {
	const lineCount = 1024
	const line = "SET self RATE 0\r\n"
	corpus := bytes.Repeat([]byte(line), lineCount)
	// Use a buffered reader large enough to hold the entire corpus so each
	// call to ReadCommand is a pure in-buffer slice trim.
	br := bufio.NewReaderSize(bytes.NewReader(corpus), 1<<16)
	r := NewReader(br)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, err := r.ReadCommand()
		if err == nil {
			continue
		}
		if !errors.Is(err, ErrConnClosed) && !errors.Is(err, io.EOF) {
			b.Fatalf("ReadCommand: %v", err)
		}
		// Reset for the next iteration so we don't blow past the corpus.
		b.StopTimer()
		br = bufio.NewReaderSize(bytes.NewReader(corpus), 1<<16)
		r = NewReader(br)
		b.StartTimer()
	}
}
