package ssip

import (
	"bufio"
	"errors"
	"testing"
)

// failingWriter fails every Write with a sentinel error; bufio.Writer
// surfaces it on the next flush.
type failingWriter struct {
	err error
}

func (f *failingWriter) Write([]byte) (int, error) { return 0, f.err }

// TestWriter_PropagatesWriteErrors covers the error-return paths of every
// Writer method so a failed socket write is never silently swallowed.
func TestWriter_PropagatesWriteErrors(t *testing.T) {
	t.Parallel()
	sentinel := errors.New("write failed")

	cases := []struct {
		name string
		call func(*Writer) error
	}{
		{"Reply", func(w *Writer) error { return w.Reply(200, "OK") }},
		{"ReplyMulti", func(w *Writer) error { return w.ReplyMulti(248, []string{"a", "b"}, "OK") }},
		{"ReplyMultiNoLines", func(w *Writer) error { return w.ReplyMulti(248, nil, "OK") }},
		{"ReplyQueued", func(w *Writer) error { return w.ReplyQueued(7) }},
		{"Event", func(w *Writer) error { return w.Event(CodeEventBegin, 1, 2, "") }},
		{"EventIndexMark", func(w *Writer) error { return w.Event(CodeEventIndexMark, 1, 2, "m") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := NewWriter(bufio.NewWriter(&failingWriter{err: sentinel}))
			if err := tc.call(w); !errors.Is(err, sentinel) {
				t.Fatalf("%s error = %v, want sentinel write failure", tc.name, err)
			}
		})
	}
}
