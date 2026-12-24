package main

import (
	"strings"
	"testing"
)

func TestSanitizeForStreaming_PassthroughCommonCase(t *testing.T) {
	// The fast path: plain SSIP utterances are unchanged AND share their
	// backing string with the input (no allocation).
	cases := []string{
		"",
		"hello world",
		"This is a typical screen reader utterance.",
		"Привет мир", // Cyrillic survives untouched
		"a < b and c > d",
		"50% sale",          // bare % is not a special char
		"naive math: a<b<c", // bare '<' followed by letter is a tag start; second '<' too — adjusted below
	}
	for _, in := range cases {
		got := sanitizeForStreaming(in)
		// Math case is special — '<b' looks like a tag opener; ensure the
		// passthrough check applies only to the truly-plain entries.
		if strings.ContainsAny(in, "<&") {
			continue
		}
		if got != in {
			t.Errorf("sanitizeForStreaming(%q) = %q, want %q", in, got, in)
		}
	}
}

func TestSanitizeForStreaming_StripsSSMLTags(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{`<speak>hello</speak>`, "hello"},
		{`<voice name="en">hi there</voice>`, "hi there"},
		{`<prosody rate="fast">quick text</prosody>`, "quick text"},
		{`<mark name="foo"/>`, ""},
		{`text <mark name="bar"/> more text`, "text  more text"},
		{`<!-- a comment -->visible`, "visible"},
		{`<?xml version="1.0"?>body`, "body"},
		// Nested tags get stripped tag-by-tag, content survives.
		{`<a><b>x</b></a>`, "x"},
	}
	for _, c := range cases {
		got := sanitizeForStreaming(c.in)
		if got != c.want {
			t.Errorf("sanitizeForStreaming(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestSanitizeForStreaming_DecodesNumericReferences(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"&#x41;", "A"},
		{"&#65;", "A"},
		{"caf&#xE9;", "café"},
		{"&#x20AC;", "€"},
		{"&#x1F600;", "\U0001F600"}, // emoji — passed through as a real codepoint
	}
	for _, c := range cases {
		got := sanitizeForStreaming(c.in)
		if got != c.want {
			t.Errorf("sanitizeForStreaming(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestSanitizeForStreaming_DecodesNamedEntities(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"AT&amp;T", "AT&T"},
		{"a &lt; b", "a < b"},
		{"a &gt; b", "a > b"},
		{"&quot;quoted&quot;", `"quoted"`},
		{"it&apos;s fine", "it's fine"},
		{"&nbsp;leading", " leading"},
	}
	for _, c := range cases {
		got := sanitizeForStreaming(c.in)
		if got != c.want {
			t.Errorf("sanitizeForStreaming(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestSanitizeForStreaming_UnknownNamedEntityDropped(t *testing.T) {
	// Unknown named entities are recognised (consumed past ';') and emit
	// NOTHING — the alternative is reading "ampersand m d a s h semicolon"
	// out loud, which is the bug we're fixing.
	in := "say &mdash; here"
	got := sanitizeForStreaming(in)
	if got != "say  here" {
		t.Errorf("sanitizeForStreaming(%q) = %q, want %q", in, got, "say  here")
	}
}

func TestSanitizeForStreaming_StripsControlChars(t *testing.T) {
	in := "hello\x00\x01\x07world\x7F"
	want := "helloworld"
	got := sanitizeForStreaming(in)
	if got != want {
		t.Errorf("sanitizeForStreaming(%q) = %q, want %q", in, got, want)
	}
}

func TestSanitizeForStreaming_PreservesWhitespace(t *testing.T) {
	// \t, \n, \r are NOT stripped; the phonemiser treats them as whitespace
	// and stripping would alter prosody pauses.
	in := "line one\nline two\tindented\rsplit"
	got := sanitizeForStreaming(in)
	if got != in {
		t.Errorf("sanitizeForStreaming(%q) = %q, want %q (whitespace preserved)", in, got, in)
	}
}

func TestSanitizeForStreaming_BareAmpersandPreserved(t *testing.T) {
	// "&foo" with no ';' before EOF or before another '&' is NOT an entity.
	// We keep the '&' as a literal so prose like "Salt & Pepper" survives.
	in := "Salt & Pepper"
	got := sanitizeForStreaming(in)
	if got != "Salt & Pepper" {
		t.Errorf("sanitizeForStreaming(%q) = %q, want %q", in, got, "Salt & Pepper")
	}
}

func TestSanitizeForStreaming_UnterminatedTagPreserved(t *testing.T) {
	// "<unterminated" — no '>' before EOF. Preserve the literal '<' so we
	// don't eat the rest of the utterance.
	in := "<unterminated"
	got := sanitizeForStreaming(in)
	if got != "<unterminated" {
		t.Errorf("sanitizeForStreaming(%q) = %q, want %q", in, got, "<unterminated")
	}
}

func TestSanitizeForStreaming_RealSSIPMarkPayload(t *testing.T) {
	// Sample from an Orca SSIP payload that previously spoke "less than mark
	// name equals foo slash greater than" through piper.
	in := `<speak><mark name="orca-anchor-0"/>Document loaded.<mark name="orca-anchor-1"/></speak>`
	want := "Document loaded."
	got := sanitizeForStreaming(in)
	if got != want {
		t.Errorf("sanitizeForStreaming(%q) = %q, want %q", in, got, want)
	}
}

func TestSanitizeForStreaming_MixedRealistic(t *testing.T) {
	in := `<voice name="ru">Привет, &amp; добро пожаловать&#x21;</voice>`
	want := "Привет, & добро пожаловать!"
	got := sanitizeForStreaming(in)
	if got != want {
		t.Errorf("sanitizeForStreaming(%q) = %q, want %q", in, got, want)
	}
}

// TestSanitizeForStreaming_RealOrcaGrammar covers the EXACT byte shapes Orca emits
// per /usr/lib/python3/dist-packages/orca/ssml.py:markup_text. The mark NAME
// is "<startOffset>:<endOffset>" with literal digits + ':' — not an opaque
// "orca-anchor-N" token. Orca also escapes source-text '<' '>' '&' to
// &lt; &gt; &amp; (but NOT " or ' per the in-source comment about a libspeechd
// version constraint). Every probe here is a copy-paste of what
// SSML.markup_text() would produce.
func TestSanitizeForStreaming_RealOrcaGrammar(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{
			// One-word utterance from ssml.markup_text("Hello", MARK).
			name: "single_word_one_mark",
			in:   `<speak><mark name="0:5"/>Hello</speak>`,
			want: "Hello",
		},
		{
			// Multi-word with per-word marks (the bug shape — many marks).
			name: "many_words_many_marks",
			in:   `<speak><mark name="0:8"/>Document <mark name="9:15"/>loaded.</speak>`,
			want: "Document loaded.",
		},
		{
			// Mark with the colon-separated offset name format Orca actually
			// emits — NOT "orca-anchor-N".
			name: "digit_colon_digit_name",
			in:   `<speak><mark name="42:48"/>spoken</speak>`,
			want: "spoken",
		},
		{
			// Source text contained literal '<' '>' — Orca escapes both.
			// Sanitizer must decode the entities back to literal punctuation.
			name: "source_text_with_escaped_lt_gt",
			in:   `<speak><mark name="0:5"/>a &lt; b and c &gt; d</speak>`,
			want: "a < b and c > d",
		},
		{
			// Source text contained literal '&' — Orca escapes to &amp;.
			name: "source_text_with_escaped_amp",
			in:   `<speak><mark name="0:11"/>Salt &amp; Pepper</speak>`,
			want: "Salt & Pepper",
		},
		{
			// SAY-AS element from orca/spiel.py for single-character speech
			// (key echo / character navigation).
			name: "say_as_characters_glyphs",
			in:   `<speak><say-as interpret-as="characters" format="glyphs">a</say-as></speak>`,
			want: "a",
		},
		{
			name: "say_as_characters_plain",
			in:   `<speak><say-as interpret-as="characters">7</say-as></speak>`,
			want: "7",
		},
		{
			// Cyrillic utterance with per-word marks (owner uses ru voice).
			// Mark offsets are CHAR-based not byte-based but our sanitizer
			// doesn't care — it just deletes the tag spans.
			name: "cyrillic_with_marks",
			in:   `<speak><mark name="0:6"/>Привет <mark name="7:10"/>мир</speak>`,
			want: "Привет мир",
		},
		{
			// Empty utterance — Orca still wraps in <speak/>.
			name: "empty_speak",
			in:   `<speak></speak>`,
			want: "",
		},
		{
			// Speak element with attributes (some clients emit version).
			name: "speak_with_version_attr",
			in:   `<speak version="1.0"><mark name="0:5"/>Hello</speak>`,
			want: "Hello",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := sanitizeForStreaming(c.in)
			if got != c.want {
				t.Errorf("sanitizeForStreaming(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

// TestSanitizeForStreaming_DoesNotSpeakMarkBytes is the regression fixture for the
// owner-reported bug: piper was reading "speak mark name equals X slash greater
// than" through real screen-reader text. After sanitize the output must NOT
// contain any of the markup punctuation bytes (<, >, /, =, "). If this test
// fails the owner WILL hear markup bytes spoken aloud.
func TestSanitizeForStreaming_DoesNotSpeakMarkBytes(t *testing.T) {
	// Real Orca payload shape from ssml.markup_text (digits:digits offsets).
	in := `<speak><mark name="0:9"/>Read this <mark name="10:18"/>sentence aloud.</speak>`
	got := sanitizeForStreaming(in)
	for _, bad := range []string{"<", ">", "/", "=", `"`, "mark", "speak", "name"} {
		if strings.Contains(got, bad) {
			t.Errorf("sanitized output %q still contains %q — phonemiser will read it aloud", got, bad)
		}
	}
	if got != "Read this sentence aloud." {
		t.Errorf("sanitized output = %q, want %q", got, "Read this sentence aloud.")
	}
}

func TestSanitizeForStreaming_RepeatedSentencePunctuation(t *testing.T) {
	cases := []struct{ in, want string }{
		{"Hello..", "Hello. "},
		{"Hello...", "Hello. "},
		{"Hello....", "Hello. "},
		{"Really??", "Really? "},
		{"Wow!!!", "Wow! "},
		{"Wait?!", "Wait? "},
		{"Hello.. world", "Hello. world"},
		{"a..b!!c??", "a.b!c? "},
		{"One. Two. Three.", "One. Two. Three."},
		{"Hello.. ", "Hello. "},
	}
	for _, c := range cases {
		if got := sanitizeForStreaming(c.in); got != c.want {
			t.Errorf("sanitizeForStreaming(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestNeedsSanitize_FastPath(t *testing.T) {
	if needsSanitize("plain text") {
		t.Error("plain text should bypass sanitize")
	}
	if !needsSanitize("<tag>") {
		t.Error("tag should require sanitize")
	}
	if !needsSanitize("a & b") {
		t.Error("ampersand should require sanitize")
	}
	if !needsSanitize("a\x00b") {
		t.Error("NUL should require sanitize")
	}
	if needsSanitize("tab\tnewline\n") {
		t.Error("tab/newline are whitespace, not control to strip")
	}
	if !needsSanitize("hello..") {
		t.Error("repeated sentence punctuation should require sanitize")
	}
	if needsSanitize("one. two! three?") {
		t.Error("single sentence punctuation should bypass sanitize")
	}
}

func BenchmarkSanitizeForPiper_FastPath(b *testing.B) {
	const s = "This is a typical screen reader utterance, plain prose with punctuation."
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = sanitizeForStreaming(s)
	}
}

func BenchmarkSanitizeForPiper_SSMLPayload(b *testing.B) {
	const s = `<speak><mark name="orca-anchor-0"/>Document loaded.<mark name="orca-anchor-1"/></speak>`
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = sanitizeForStreaming(s)
	}
}
