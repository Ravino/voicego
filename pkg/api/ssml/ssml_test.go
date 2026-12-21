package ssml

import (
	"strings"
	"testing"
)

// parityCase is one fixture row mirroring the piper sanitizer semantics
// (cmd/voicego-engine-piper/sanitize.go). Every case from piper's
// sanitize_test.go is reproduced here plus additional edge cases; the table
// is the cross-package parity contract for Strip.
type parityCase struct {
	name string
	in   string
	want string
}

func TestStrip_ParityFixtures(t *testing.T) {
	cases := []parityCase{
		// --- Empty / passthrough ---
		{"empty", "", ""},
		{"plain_prose", "This is a typical screen reader utterance.", "This is a typical screen reader utterance."},
		{"cyrillic_passthrough", "Привет мир", "Привет мир"},
		{"math_spaces", "a < b and c > d", "a < b and c > d"},
		{"percent", "50% sale", "50% sale"},
		{"whitespace_preserved", "line one\nline two\tindented\rsplit", "line one\nline two\tindented\rsplit"},

		// --- Tags ---
		{"speak", `<speak>hello</speak>`, "hello"},
		{"voice", `<voice name="en">hi there</voice>`, "hi there"},
		{"prosody", `<prosody rate="fast">quick text</prosody>`, "quick text"},
		{"self_closing_mark", `<mark name="foo"/>`, ""},
		{"inline_mark", `text <mark name="bar"/> more text`, "text  more text"},
		{"comment", `<!-- a comment -->visible`, "visible"},
		{"cdata", `<![CDATA[raw text]]>tail`, "tail"},
		// Exact piper parity: the tag scan ends at the first '>' even inside a
		// CDATA section, so the remainder after an inner '>' stays literal.
		{"cdata_with_gt_first_terminator", `<![CDATA[a > b]]>tail`, " b]]>tail"},
		{"doctype", `<!DOCTYPE speak>body`, "body"},
		{"processing_instruction", `<?xml version="1.0"?>body`, "body"},
		{"nested_tags", `<a><b>x</b></a>`, "x"},
		{"unterminated_tag", "<unterminated", "<unterminated"},
		{"unterminated_tag_after_text", "before <tag still open", "before <tag still open"},
		{"bare_lt_digit", "round <3 good", "round <3 good"},
		{"bare_lt_end", "trailing <", "trailing <"},
		{"empty_tag_pair", "<speak></speak>", ""},
		{"orphan_close", "hello </speak> world", "hello  world"},

		// --- Named entities ---
		{"amp", "AT&amp;T", "AT&T"},
		{"lt", "a &lt; b", "a < b"},
		{"gt", "a &gt; b", "a > b"},
		{"quot", "&quot;quoted&quot;", `"quoted"`},
		{"apos", "it&apos;s fine", "it's fine"},
		{"nbsp", "&nbsp;leading", " leading"},
		{"unknown_named", "say &mdash; here", "say  here"},
		{"bare_amp", "Salt & Pepper", "Salt & Pepper"},
		{"amp_no_semicolon", "a &amp b", "a &amp b"},
		{"amp_empty_body", "a &; b", "a &; b"},
		// Exact piper parity: the '&' scan does not stop at a second '&', so the
		// body "&amp" is an unknown named entity and the whole span is dropped.
		{"amp_double", "a &&amp; b", "a  b"},

		// --- Numeric character references ---
		{"hex_lower", "&#x41;", "A"},
		{"hex_upper_X", "&#X41;", "A"},
		{"dec", "&#65;", "A"},
		{"hex_accent", "caf&#xE9;", "café"},
		{"hex_euro", "&#x20AC;", "€"},
		{"hex_emoji", "&#x1F600;", "\U0001F600"},
		{"dec_max_unicode", "&#x10FFFF;", "\U0010FFFF"},
		{"dec_out_of_range", "a&#1114112;b", "ab"},
		{"hex_out_of_range", "a&#x110000;b", "ab"},
		{"dec_overflow", "a&#999999999999;b", "ab"},
		// Beyond the 16-byte entity window: not recognised, kept literally.
		{"long_reference_outside_window", "a&#999999999999999;b", "a&#999999999999999;b"},
		{"invalid_hex", "a&#xZZ;b", "ab"},
		{"invalid_dec", "a&#12x;b", "ab"},
		// Exact piper parity: "#x" has len>=2, parseHex("") fails, so the
		// reference is dropped; "#" has len<2 and passes through as bare '&'.
		{"empty_hex", "a&#x;b", "ab"},
		{"empty_dec", "a&#;b", "a&#;b"},
		{"numeric_no_semicolon", "a&#65 b", "a&#65 b"},
		// Exact piper parity: a numeric reference that resolves to U+FFFD
		// collides with the sentinel and is dropped; a surrogate codepoint is
		// written via WriteRune, which encodes it as U+FFFD.
		{"numeric_fffd_dropped", "a&#xFFFD;b", "ab"},
		{"surrogate_to_replacement", "a&#xD800;b", "a�b"},

		// --- Control bytes ---
		{"c0_and_del", "hello\x00\x01\x07world\x7F", "helloworld"},
		{"all_c0_except_ws", "\x00\x01\x02\x03\x04\x05\x06\x07\x08\x0b\x0c\x0e\x0f\x10\x1f\x7f text", " text"},
		{"tab_newline_cr_kept", "\t\n\r", "\t\n\r"},
		{"control_inside_tag", "<sp\x01eak>hi</speak>", "hi"},

		// --- Mixed / realistic payloads ---
		{
			"real_ssip_mark_payload",
			`<speak><mark name="orca-anchor-0"/>Document loaded.<mark name="orca-anchor-1"/></speak>`,
			"Document loaded.",
		},
		{
			"mixed_realistic",
			`<voice name="ru">Привет, &amp; добро пожаловать&#x21;</voice>`,
			"Привет, & добро пожаловать!",
		},
		{
			"single_word_one_mark",
			`<speak><mark name="0:5"/>Hello</speak>`,
			"Hello",
		},
		{
			"many_words_many_marks",
			`<speak><mark name="0:8"/>Document <mark name="9:15"/>loaded.</speak>`,
			"Document loaded.",
		},
		{
			"digit_colon_digit_name",
			`<speak><mark name="42:48"/>spoken</speak>`,
			"spoken",
		},
		{
			"source_text_escaped_lt_gt",
			`<speak><mark name="0:5"/>a &lt; b and c &gt; d</speak>`,
			"a < b and c > d",
		},
		{
			"source_text_escaped_amp",
			`<speak><mark name="0:11"/>Salt &amp; Pepper</speak>`,
			"Salt & Pepper",
		},
		{
			"say_as_characters_glyphs",
			`<speak><say-as interpret-as="characters" format="glyphs">a</say-as></speak>`,
			"a",
		},
		{
			"say_as_characters_plain",
			`<speak><say-as interpret-as="characters">7</say-as></speak>`,
			"7",
		},
		{
			"cyrillic_with_marks",
			`<speak><mark name="0:6"/>Привет <mark name="7:10"/>мир</speak>`,
			"Привет мир",
		},
		{
			"speak_with_version_attr",
			`<speak version="1.0"><mark name="0:5"/>Hello</speak>`,
			"Hello",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Strip(tc.in); got != tc.want {
				t.Errorf("Strip(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestStrip_EntityScanLimit nails the 16-byte scan window from '&' (the piper
// scanEntity limit): a ';' at offset 15 (16 bytes including '&') is seen; one
// byte later is not, so the '&' passes through literally.
func TestStrip_EntityScanLimit(t *testing.T) {
	// body of 14 chars: ';' at index 1+14 = 15 < 16 → recognised, dropped.
	in14 := "&" + strings.Repeat("a", 14) + ";"
	if got := Strip(in14); got != "" {
		t.Errorf("Strip(%q) = %q, want empty (entity within 16-byte window dropped)", in14, got)
	}
	// body of 15 chars: ';' at index 16 = limit → not scanned; bare '&' kept.
	in15 := "&" + strings.Repeat("a", 15) + ";"
	if got := Strip(in15); got != in15 {
		t.Errorf("Strip(%q) = %q, want unchanged (terminator beyond 16-byte window)", in15, got)
	}
	// Numeric reference at the boundary is likewise found only inside window.
	dec := "&#65;" // ';' at index 4
	if got := Strip(dec); got != "A" {
		t.Errorf("Strip(%q) = %q, want A", dec, got)
	}
}

func TestStrip_FastPathNoAlloc(t *testing.T) {
	plain := "This is a typical screen reader utterance, plain prose with punctuation."
	if got := Strip(plain); got != plain {
		t.Fatalf("Strip(plain) = %q, want unchanged", got)
	}
	if allocs := testing.AllocsPerRun(100, func() { _ = Strip(plain) }); allocs != 0 {
		t.Errorf("Strip fast path allocs = %v, want 0", allocs)
	}
	if got := Strip(""); got != "" {
		t.Errorf("Strip(\"\") = %q, want empty", got)
	}
	if allocs := testing.AllocsPerRun(100, func() { _ = Strip("") }); allocs != 0 {
		t.Errorf("Strip empty allocs = %v, want 0", allocs)
	}
}

// TestStrip_TotalNeverPanicsAndStripsControls feeds every byte and representative
// byte pairs/triples through Strip: it must never panic and must not leave a
// stripped control byte in the output.
func TestStrip_TotalNeverPanicsAndStripsControls(t *testing.T) {
	inputs := []string{
		"<", ">", "&", ";", "<&", "&<", "<<>>", "&&;;", "<!", "<?", "</",
		"&#", "&#x", "&#X", "\x00", "\x7f", "\x1f",
	}
	for b := 0; b < 256; b++ {
		inputs = append(inputs, string([]byte{byte(b)}))
		for _, second := range []byte{'<', '>', '&', ';', 0x00, 0x7f} {
			inputs = append(inputs, string([]byte{byte(b), second}))
			inputs = append(inputs, string([]byte{second, byte(b)}))
		}
	}
	// Malformed UTF-8 is preserved byte-for-byte (unless it contains markup).
	inputs = append(inputs, string([]byte{0xff, 0xfe, 0x80, 0x01, 0xc3}))
	for _, in := range inputs {
		got := Strip(in)
		for i := 0; i < len(got); i++ {
			if isStrippedControl(got[i]) {
				t.Fatalf("Strip(%q) = %q contains stripped control byte 0x%02x", in, got, got[i])
			}
		}
	}
}
