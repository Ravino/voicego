package main

import (
	"strings"
	"testing"
)

func TestProsodyWrapDefaults(t *testing.T) {
	// Default native params (wire 0) → rate 175 wpm = 100%, pitch 50, volume 100.
	p := mapParams(0, 0, 0)
	got := prosodyWrap("hello world", p)
	want := `<prosody rate="100%" pitch="50" volume="100">hello world</prosody>`
	if got != want {
		t.Errorf("prosodyWrap defaults =\n  %q\nwant\n  %q", got, want)
	}
}

func TestProsodyWrapExtremes(t *testing.T) {
	// wire +100 → rate 450 wpm = 257%, pitch 100, volume 200.
	hi := prosodyWrap("x", mapParams(100, 100, 100))
	if !strings.Contains(hi, `rate="257%"`) || !strings.Contains(hi, `pitch="100"`) || !strings.Contains(hi, `volume="200"`) {
		t.Errorf("max prosody missing native maxima: %q", hi)
	}
	// wire -100 → rate 80 wpm = 45%, pitch 0, volume 0.
	lo := prosodyWrap("x", mapParams(-100, -100, -100))
	if !strings.Contains(lo, `rate="45%"`) || !strings.Contains(lo, `pitch="0"`) || !strings.Contains(lo, `volume="0"`) {
		t.Errorf("min prosody missing native minima: %q", lo)
	}
}

func TestProsodyWrapBodyVerbatim(t *testing.T) {
	// An already-SSML body (e.g. one carrying a <mark>) is wrapped verbatim so the
	// mark nests inside the prosody element.
	body := `hello <mark name="m1"/> world`
	got := prosodyWrap(body, mapParams(0, 0, 0))
	if !strings.Contains(got, body) {
		t.Errorf("prosodyWrap should embed the SSML body verbatim, got %q", got)
	}
	if !strings.HasPrefix(got, "<prosody ") || !strings.HasSuffix(got, "</prosody>") {
		t.Errorf("prosodyWrap should bracket the body with <prosody>...</prosody>, got %q", got)
	}
}

func TestXMLEscape(t *testing.T) {
	cases := map[string]string{
		"plain text": "plain text",
		"a < b & c":  "a &lt; b &amp; c",
		`say "hi"`:   "say &quot;hi&quot;",
		"x > y":      "x &gt; y",
		"it's fine":  "it&apos;s fine",
		"<tag>&amp;": "&lt;tag&gt;&amp;amp;",
	}
	for in, want := range cases {
		if got := xmlEscape(in); got != want {
			t.Errorf("xmlEscape(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestXMLEscapeThenProsody is the plain-text path: a request with metacharacters
// must not break the SSML wrapper.
func TestXMLEscapeThenProsody(t *testing.T) {
	plain := `5 < 10 & "true"`
	wrapped := prosodyWrap(xmlEscape(plain), mapParams(0, 0, 0))
	// The raw '<' from the user text must not appear unescaped inside the body
	// (it would corrupt the SSML); only the prosody tag's own '<' are allowed.
	body := strings.TrimSuffix(strings.SplitN(wrapped, ">", 2)[1], "</prosody>")
	if strings.Contains(body, "< 10") {
		t.Errorf("user '<' leaked unescaped into SSML body: %q", body)
	}
	if !strings.Contains(body, "&lt; 10") {
		t.Errorf("expected escaped '&lt; 10' in body, got %q", body)
	}
}

func TestItoa(t *testing.T) {
	for _, tc := range []struct {
		in   int
		want string
	}{{0, "0"}, {7, "7"}, {175, "175"}, {450, "450"}, {-5, "-5"}} {
		if got := itoa(tc.in); got != tc.want {
			t.Errorf("itoa(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
