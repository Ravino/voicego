// Package ssml provides the host-side SSML/XML text stripper used by the
// dispatcher when an engine advertises supports_ssml=false (contract v1.3).
//
// It is the public reference implementation of the semantic rules defined by
// cmd/voicego-engine-piper/sanitize.go (sanitizeForPiper): tags, comments,
// CDATA, DOCTYPE and processing instructions are removed, XML named and
// numeric character references are decoded, unknown named entities and
// invalid/out-of-range numeric references are dropped, and ASCII control
// bytes (except tab, newline, carriage return) plus DEL are stripped. Bare
// '<' and '&' that do not open a tag/entity are preserved, as is all Unicode
// text (Cyrillic, CJK, punctuation, whitespace runs).
//
// Strip is total: it never fails and returns the input string unchanged
// (without allocating) when no transformation is needed. The piper plugin
// keeps its own sanitizer as belt-and-braces; the two are kept aligned by the
// parity fixture table in ssml_test.go.
package ssml

import (
	"strings"
	"unicode/utf8"
)

// Strip removes SSML/XML markup and control bytes from text, decoding the
// standard XML entities. Total: never fails; returns text unchanged when no
// transformation is needed. The result may be empty.
//
// Scope:
//   - Tags: '<' followed by '/', '!', '?' or an ASCII letter, terminated by
//     the next '>' is removed wholesale (open/close/self-closing tags,
//     comments, CDATA, DOCTYPE, processing instructions). An unterminated
//     '<...' or a bare '<' not followed by one of those bytes (for example
//     "a<b" with no later '>' or "<3") is preserved verbatim.
//   - Entities: &amp; &lt; &gt; &quot; &apos; &nbsp; decode to & < > " ' and
//     space; decimal &#NN; and hex &#xHH;/&#XHH; decode to the referenced
//     rune. Out-of-range/invalid numeric references and unknown named
//     entities whose ';' terminates within 16 bytes of '&' are dropped; a
//     bare '&' is preserved.
//   - ASCII C0 controls except '\t' '\n' '\r', and DEL (0x7F), are dropped.
//     All other bytes (including non-ASCII UTF-8) are preserved unchanged.
//
// Fast path: returns the same string without allocating when no '<', '&' or
// stripped control byte is present.
func Strip(text string) string {
	if text == "" {
		return text
	}
	if !needsStrip(text) {
		return text
	}

	var b strings.Builder
	b.Grow(len(text))

	for i := 0; i < len(text); {
		c := text[i]
		switch {
		case c == '<':
			if end, ok := scanTag(text, i); ok {
				// Skip the tag entirely (open, close, self-closing all the same).
				i = end
				continue
			}
			// Not a recognisable tag — keep the '<' as a literal byte.
			b.WriteByte(c)
			i++
		case c == '&':
			if r, end, ok := scanEntity(text, i); ok {
				if r != utf8.RuneError {
					b.WriteRune(r)
				}
				i = end
				continue
			}
			// Bare '&' — keep it.
			b.WriteByte(c)
			i++
		case isStrippedControl(c):
			i++
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}

// needsStrip is the fast-path probe: scans for any byte that could trigger a
// transformation. Plain prose returns false immediately and the caller skips
// the Builder allocation. Worst case it is a single linear scan of the input.
func needsStrip(text string) bool {
	for i := 0; i < len(text); i++ {
		c := text[i]
		if c == '<' || c == '&' || isStrippedControl(c) {
			return true
		}
	}
	return false
}

// isStrippedControl reports whether c is an ASCII control character that is
// deleted (\t, \n, \r are not stripped; they are whitespace).
func isStrippedControl(c byte) bool {
	switch {
	case c == '\t' || c == '\n' || c == '\r':
		return false
	case c < 0x20:
		return true
	case c == 0x7F:
		return true
	default:
		return false
	}
}

// scanTag inspects text[start:] starting at a '<'. It returns (endOffset, true)
// when text[start:end] is a recognisable SSML/XML tag (the caller skips that
// span), and (_, false) when the '<' is not the start of a tag (a bare '<'
// that passes through as-is).
//
// Recognition rule: '<' followed by '/', '!', '?' or an ASCII letter,
// terminated by the next '>'. The tag is deleted, not parsed or validated. An
// unterminated '<...' (no closing '>') is treated as not-a-tag.
func scanTag(text string, start int) (int, bool) {
	if start+1 >= len(text) {
		return start, false
	}
	c := text[start+1]
	switch {
	case c == '/' || c == '!' || c == '?':
		// fall through to the terminator search
	case isASCIILetter(c):
		// fall through
	default:
		return start, false
	}
	for j := start + 2; j < len(text); j++ {
		if text[j] == '>' {
			return j + 1, true
		}
	}
	// Unterminated tag — treat the '<' as a literal byte.
	return start, false
}

// scanEntity inspects text[start:] starting at '&'. It returns (rune, endOffset,
// true) when text[start:end] decodes to a numeric character reference or a
// known named entity, and (_, _, false) for a bare '&' that passes through.
// Unknown named entities and invalid/out-of-range numeric references are
// recognised (end past the ';') and returned with rune utf8.RuneError so the
// caller drops them instead of leaving the literal reference in spoken text.
func scanEntity(text string, start int) (rune, int, bool) {
	// Find the terminating ';'; entities are short, cap the scan at 16 bytes
	// to bound the work on malformed input (exact piper scan limit).
	end := -1
	limit := start + 16
	if limit > len(text) {
		limit = len(text)
	}
	for j := start + 1; j < limit; j++ {
		if text[j] == ';' {
			end = j
			break
		}
	}
	if end < 0 {
		return 0, start, false
	}
	body := text[start+1 : end]
	if body == "" {
		return 0, start, false
	}
	if body[0] == '#' {
		if len(body) < 2 {
			return 0, start, false
		}
		var n int
		var ok bool
		if body[1] == 'x' || body[1] == 'X' {
			n, ok = parseHex(body[2:])
		} else {
			n, ok = parseDec(body[1:])
		}
		if !ok || n < 0 || n > 0x10FFFF {
			return utf8.RuneError, end + 1, true
		}
		return rune(n), end + 1, true
	}
	switch body {
	case "amp":
		return '&', end + 1, true
	case "lt":
		return '<', end + 1, true
	case "gt":
		return '>', end + 1, true
	case "quot":
		return '"', end + 1, true
	case "apos":
		return '\'', end + 1, true
	case "nbsp":
		return 0x20, end + 1, true
	}
	// Unknown named entity — recognised (end past ';') but mapped to a sentinel
	// so the caller emits nothing for it.
	return utf8.RuneError, end + 1, true
}

func isASCIILetter(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// parseDec parses an ASCII-decimal number. Returns (n, true) on success.
func parseDec(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	n := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int(c-'0')
		if n > 0x10FFFF {
			return 0, false
		}
	}
	return n, true
}

// parseHex parses an ASCII-hex number. Returns (n, true) on success.
func parseHex(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	n := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		var v int
		switch {
		case c >= '0' && c <= '9':
			v = int(c - '0')
		case c >= 'a' && c <= 'f':
			v = int(c-'a') + 10
		case c >= 'A' && c <= 'F':
			v = int(c-'A') + 10
		default:
			return 0, false
		}
		n = n*16 + v
		if n > 0x10FFFF {
			return 0, false
		}
	}
	return n, true
}
