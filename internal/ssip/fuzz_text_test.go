package ssip

import (
	"bufio"
	"errors"
	"io"
	"strings"
	"testing"
)

// FuzzReaderTextDecode fuzzes the text SSIP framing (command lines +
// dot-stuffed SPEAK data blocks) and SplitCommand. The contract: the reader
// NEVER panics or hangs on arbitrary bytes, returns only the documented
// terminal errors (ErrConnClosed on clean EOF, io.EOF on a partial line,
// bufio.ErrBufferFull on an over-long line), and trims CR/LF from successful
// command lines. Run via:
//
//	go test -run=^$ -fuzz=FuzzReaderTextDecode -fuzztime=5s ./internal/ssip
func FuzzReaderTextDecode(f *testing.F) {
	seeds := []string{
		"HELLO\r\n",
		"HELLO\n",
		"SET self RATE -100\r\n",
		"SET self CLIENT_NAME \"orca:main\"\r\n",
		"SPEAK\r\nhello world\r\n.\r\n",
		"SPEAK\r\n..leading-dot\r\n.\r\n",
		"SPEAK\r\n.\r\n",
		".\r\n",
		".\n",
		"..\n.\n",
		"\r\n",
		"\n",
		"",
		"SPEAK",
		"HE\x00LLO\r\n",
		"SPEAK\r\npartial-no-terminator",
		strings.Repeat("A", 8192) + "\r\n",
		"SPEAK\r\n" + strings.Repeat("B", 8192) + "\r\n.\r\n",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, data string) {
		// Path A: command-line framing.
		r := NewReader(bufio.NewReader(strings.NewReader(data)))
		for i := 0; i < 1<<20; i++ {
			line, err := r.ReadCommand()
			if err != nil {
				assertExpectedTextErr(t, err)
				break
			}
			if len(line) > 4096 {
				t.Fatalf("ReadCommand returned %d-byte line (bufio buffer is 4096)", len(line))
			}
			if strings.HasSuffix(line, "\n") || strings.HasSuffix(line, "\r") {
				t.Fatalf("ReadCommand left trailing CR/LF in %q", line)
			}
			assertSplitCommandProperty(t, line)
		}

		// Path B: SPEAK data-block framing (dot-stuffing + "." terminator).
		dr := NewReader(bufio.NewReader(strings.NewReader(data)))
		for i := 0; i < 1<<10; i++ {
			body, err := dr.ReadData()
			if err != nil {
				assertExpectedTextErr(t, err)
				break
			}
			_ = body
		}

		// Path C (literal): every input string is also a valid command line
		// for SplitCommand, which must never panic.
		assertSplitCommandProperty(t, data)
	})
}

func assertExpectedTextErr(t *testing.T, err error) {
	t.Helper()
	switch {
	case errors.Is(err, ErrConnClosed),
		errors.Is(err, io.EOF),
		errors.Is(err, bufio.ErrBufferFull):
		return
	default:
		t.Fatalf("unexpected text-reader error class: %v", err)
	}
}

// FuzzSplitCommand checks the SplitCommand contract: the verb is the
// upper-cased first whitespace-separated field, args are the remaining fields
// unchanged, and an all-whitespace input yields ("", nil).
func FuzzSplitCommand(f *testing.F) {
	f.Add("")
	f.Add("   \t ")
	f.Add("HELLO")
	f.Add("hello")
	f.Add("SET self RATE 50")
	f.Add("SET\tself\tRATE\t-100")
	f.Add("SET  self  CLIENT_NAME \"orca:reader:main\"")
	f.Add("X-LANGUAGES espeak-ng")
	f.Add("SPEAK")
	for _, s := range []string{"\x00", "é è", "İstanbul", "A\r\nB"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, line string) {
		assertSplitCommandProperty(t, line)
	})
}

func assertSplitCommandProperty(t *testing.T, line string) {
	t.Helper()
	verb, args := SplitCommand(line)
	fields := strings.Fields(line)
	if len(fields) == 0 {
		if verb != "" || args != nil {
			t.Fatalf("SplitCommand(%q) = (%q, %v), want (\"\", nil)", line, verb, args)
		}
		return
	}
	if want := strings.ToUpper(fields[0]); verb != want {
		t.Fatalf("SplitCommand(%q) verb = %q, want %q", line, verb, want)
	}
	if len(args) != len(fields)-1 {
		t.Fatalf("SplitCommand(%q) got %d args, want %d", line, len(args), len(fields)-1)
	}
	for i := range args {
		if args[i] != fields[i+1] {
			t.Fatalf("SplitCommand(%q) arg[%d] = %q, want %q", line, i, args[i], fields[i+1])
		}
	}
}
