package ssip

import (
	"strings"
	"testing"
)

func TestSanitizeLine(t *testing.T) {
	t.Parallel()
	if got := SanitizeLine("plain", 16); got != "plain" {
		t.Fatalf("safe string changed: %q", got)
	}
	got := SanitizeLine("ok\r\n250 OK\x00\x1b\tend", 0)
	if strings.ContainsAny(got, "\r\n\t\x00\x1b") {
		t.Fatalf("controls survived: %q", got)
	}
	if got != "ok  250 OK   end" {
		t.Fatalf("sanitized = %q, want %q", got, "ok  250 OK   end")
	}
	// Invalid UTF-8 is replaced, not passed through.
	got = SanitizeLine("a\xffb", 0)
	if !strings.Contains(got, "�") {
		t.Fatalf("invalid UTF-8 not replaced: %q", got)
	}
	// Truncation counts runes.
	got = SanitizeLine(strings.Repeat("é", 10), 4)
	if got != "éééé" {
		t.Fatalf("truncated = %q, want 4 runes", got)
	}
}

func TestWriterSanitizesReplyAndEventText(t *testing.T) {
	t.Parallel()
	w, buf := newWriterBuf()
	if err := w.Reply(200, "ok\r\n250 OK\x1b"); err != nil {
		t.Fatalf("Reply: %v", err)
	}
	if got, want := buf.String(), "200 ok  250 OK \r\n"; got != want {
		t.Fatalf("Reply wire = %q, want %q", got, want)
	}

	buf.Reset()
	if err := w.ReplyMulti(249, []string{"name\tlang\tvar\r250 OK"}, "OK VOICE LIST SENT"); err != nil {
		t.Fatalf("ReplyMulti: %v", err)
	}
	if got, want := buf.String(), "249-name\tlang\tvar 250 OK\r\n249 OK VOICE LIST SENT\r\n"; got != want {
		t.Fatalf("ReplyMulti wire = %q, want %q", got, want)
	}

	buf.Reset()
	if err := w.Event(CodeEventIndexMark, 1, 2, "m\r\n700-1"); err != nil {
		t.Fatalf("Event: %v", err)
	}
	if got, want := buf.String(), "700-1\r\n700-2\r\n700-m  700-1\r\n700 INDEX MARK\r\n"; got != want {
		t.Fatalf("Event wire = %q, want %q", got, want)
	}
}
