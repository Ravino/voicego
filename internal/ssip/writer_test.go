package ssip

import (
	"bufio"
	"bytes"
	"strings"
	"sync"
	"testing"
)

// newWriterBuf builds a Writer over an in-memory buffer. The buffer is
// returned so tests can inspect the wire bytes after Flush.
func newWriterBuf() (*Writer, *bytes.Buffer) {
	buf := &bytes.Buffer{}
	bw := bufio.NewWriter(buf)
	return NewWriter(bw), buf
}

func TestWriter_Reply(t *testing.T) {
	t.Parallel()
	w, buf := newWriterBuf()
	if err := w.Reply(200, "OK HELLO"); err != nil {
		t.Fatalf("Reply: %v", err)
	}
	got := buf.String()
	want := "200 OK HELLO\r\n"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestWriter_ReplyMulti(t *testing.T) {
	t.Parallel()
	w, buf := newWriterBuf()
	lines := []string{"alpha", "beta", "gamma"}
	if err := w.ReplyMulti(248, lines, "OK HELP SENT"); err != nil {
		t.Fatalf("ReplyMulti: %v", err)
	}
	got := buf.String()
	want := "248-alpha\r\n248-beta\r\n248-gamma\r\n248 OK HELP SENT\r\n"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestWriter_ReplyMulti_NoLines(t *testing.T) {
	t.Parallel()
	w, buf := newWriterBuf()
	if err := w.ReplyMulti(248, nil, "OK HELP SENT"); err != nil {
		t.Fatalf("ReplyMulti: %v", err)
	}
	got := buf.String()
	want := "248 OK HELP SENT\r\n"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestWriter_ReplyQueued(t *testing.T) {
	t.Parallel()
	w, buf := newWriterBuf()
	if err := w.ReplyQueued(42); err != nil {
		t.Fatalf("ReplyQueued: %v", err)
	}
	got := buf.String()
	want := "225-42\r\n225 OK MESSAGE QUEUED\r\n"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestWriter_Event(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		code      int
		msgID     uint64
		clientID  uint64
		indexMark string
		want      string
	}{
		{
			name:     "begin",
			code:     CodeEventBegin,
			msgID:    7,
			clientID: 3,
			want:     "701-7\r\n701-3\r\n701 BEGIN\r\n",
		},
		{
			name:  "end",
			code:  CodeEventEnd,
			msgID: 1, clientID: 1,
			want: "702-1\r\n702-1\r\n702 END\r\n",
		},
		{
			name:  "cancelled",
			code:  CodeEventCancelled,
			msgID: 9, clientID: 4,
			want: "703-9\r\n703-4\r\n703 CANCELED\r\n",
		},
		{
			name:  "paused",
			code:  CodeEventPaused,
			msgID: 1, clientID: 1,
			want: "704-1\r\n704-1\r\n704 PAUSED\r\n",
		},
		{
			name:  "resumed",
			code:  CodeEventResumed,
			msgID: 1, clientID: 1,
			want: "705-1\r\n705-1\r\n705 RESUMED\r\n",
		},
		{
			name:  "index-mark",
			code:  CodeEventIndexMark,
			msgID: 5, clientID: 2,
			indexMark: "mymark",
			want:      "700-5\r\n700-2\r\n700-mymark\r\n700 INDEX MARK\r\n",
		},
		{
			name:  "unknown-code",
			code:  799,
			msgID: 1, clientID: 1,
			want: "799-1\r\n799-1\r\n799 EVENT\r\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, buf := newWriterBuf()
			if err := w.Event(tc.code, tc.msgID, tc.clientID, tc.indexMark); err != nil {
				t.Fatalf("Event: %v", err)
			}
			got := buf.String()
			if got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
}

// TestWriter_Concurrent fires N goroutines all calling Reply on the same
// Writer. The serialising mutex guarantees no partial frames interleave;
// each line must be a complete reply. Run under -race.
func TestWriter_Concurrent(t *testing.T) {
	t.Parallel()
	w, buf := newWriterBuf()
	const n = 50
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			_ = w.Reply(200, "OK HELLO")
		}()
	}
	wg.Wait()

	lines := strings.Split(buf.String(), "\r\n")
	count := 0
	for _, l := range lines {
		if l == "" {
			continue
		}
		if l != "200 OK HELLO" {
			t.Fatalf("partial/interleaved frame: %q", l)
		}
		count++
	}
	if count != n {
		t.Fatalf("got %d frames want %d", count, n)
	}
}
