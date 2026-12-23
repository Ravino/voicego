package complete

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestSafeValue(t *testing.T) {
	good := []string{"ctl", "--config", "/tmp/a-b_c.d", "a:b@c+d=e", "-h", "server.log_level"}
	for _, v := range good {
		if !SafeValue(v) {
			t.Errorf("SafeValue(%q) = false, want true", v)
		}
	}
	bad := []string{"", "a b", "a\tb", "a\nb", "'q'", `"q"`, `a\b`, "$x", "`x`", "*", "?", "[a]", "a\x01", "é"}
	for _, v := range bad {
		if SafeValue(v) {
			t.Errorf("SafeValue(%q) = true, want false", v)
		}
	}
}

func TestSanitizeDescription(t *testing.T) {
	got := SanitizeDescription("  one\ttwo\r\nthree\x01four  ")
	want := "one two three four"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	long := SanitizeDescription(strings.Repeat("x", 200))
	if n := len([]rune(long)); n != maxDescriptionRunes {
		t.Fatalf("long description runes = %d, want %d", n, maxDescriptionRunes)
	}
	if got := SanitizeDescription(""); got != "" {
		t.Fatalf("empty description = %q", got)
	}
}

func TestEncodeDecode(t *testing.T) {
	var buf bytes.Buffer
	err := Encode(&buf, Result{
		Directive: DirectiveFile,
		Candidates: []Candidate{
			{Value: "zeta", Description: "line1\nline2\tbad"},
			{Value: "alpha"},
			{Value: "bad value", Description: "drop"},
			{Value: "alpha", Description: "duplicate ignored"},
			{Value: "beta", Description: "B"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := "# vgc1 file\nalpha\nbeta\tB\nzeta\tline1 line2 bad\n"
	if buf.String() != want {
		t.Fatalf("encoded:\n%q\nwant:\n%q", buf.String(), want)
	}
	res, err := Decode(&buf)
	if err != nil {
		t.Fatal(err)
	}
	wantRes := Result{
		Directive: DirectiveFile,
		Candidates: []Candidate{
			{Value: "alpha"},
			{Value: "beta", Description: "B"},
			{Value: "zeta", Description: "line1 line2 bad"},
		},
	}
	if !reflect.DeepEqual(res, wantRes) {
		t.Fatalf("decoded = %+v, want %+v", res, wantRes)
	}
}

func TestEncodeEmptyAndErrors(t *testing.T) {
	var buf bytes.Buffer
	if err := Encode(&buf, Result{}); err != nil {
		t.Fatal(err)
	}
	if buf.String() != "# vgc1 none\n" {
		t.Fatalf("empty encoding = %q", buf.String())
	}
	if err := Encode(&buf, Result{Directive: "other", Candidates: []Candidate{{Value: "a b"}}}); err != nil {
		t.Fatal(err)
	}
}

func TestDecodeMalformed(t *testing.T) {
	cases := []string{
		"",
		"not a header\n",
		"# vgc1 weird\n",
		"# vgc1 none\na b\n",
		"# vgc1 none\nalpha\tdesc\nbeta\tbad\tdesc\n",
	}
	for _, tc := range cases {
		if _, err := Decode(strings.NewReader(tc)); err == nil {
			t.Errorf("Decode(%q) succeeded, want error", tc)
		}
	}
}

func TestEncodeWriteError(t *testing.T) {
	w := &failWriter{}
	if err := Encode(w, Result{Candidates: []Candidate{{Value: "a"}}}); err == nil {
		t.Fatal("Encode on failing writer returned nil")
	}
}

type failWriter struct{}

func (*failWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }
