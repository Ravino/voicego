package main

// Text sanitizer for the piper plugin. sherpa-onnx VITS uses espeak-ng's
// phonemiser as its grapheme→phoneme stage; it has NO SSML / mark / control-
// character awareness. Whatever bytes the host hands to GenerateWithCallback,
// the phonemiser tries to PRONOUNCE — so an unhandled "<mark name=foo/>"
// arriving from an Orca SSML payload is read aloud as "less than mark name
// equals foo slash greater than". espeak-ng and rhvoice silently swallow this
// shape because their own front-ends parse SSML; piper does not.
//
// The plugin advertises SupportsSsml=false in its EngineInfo (see engine.go
// Info()), so the host's dispatcher is expected to send plain text. But two
// failure modes leak structured bytes through anyway:
//
//   1. Clients (Orca, espeak-bench scripts) that hard-code SSML for one engine
//      and re-use the same body when SET OUTPUT_MODULE selects piper.
//   2. SSIP CHAR / KEY / SOUND_ICON paths that emit small XML-style payloads
//      (mark, sound icon name) regardless of engine caps.
//
// The sanitizer is the engine-side belt-and-braces: every byte that arrives
// at backend.generate() goes through sanitizeForPiper() first. The function
// is total — never fails, never alloc-amplifies — and returns the original
// string if no transformation was needed (the COMMON case: a plain SSIP
// utterance body has no tags or control chars).
//
// Scope (what we DO touch):
//   - SSML element tags: <speak>, </speak>, <voice ...>, <prosody ...>, etc.
//     Tag form: '<' [a-zA-Z] ... '>'. Per the SSIP 4.10 spec we strip the
//     tag entirely; the spoken content between paired tags survives because
//     it is plain text by the time the closing tag is consumed.
//   - SSML self-closing mark elements: <mark name="..."/>. Stripped wholesale.
//   - XML-style numeric character references: &#NN; / &#xHH; — decoded into the
//     referenced rune (so "&#xE9;" becomes "é", surviving as natural text the
//     phonemiser handles). Out-of-range references collapse to U+FFFD.
//   - XML named entities: &amp; &lt; &gt; &quot; &apos; — decoded to the literal
//     character. Unknown names are dropped (avoids reading "ampersand m d a s h
//     semicolon" aloud).
//   - ASCII control characters in [0x00, 0x1F] except '\t' '\n' '\r' which the
//     phonemiser treats as whitespace.
//   - DEL (0x7F).
//
// What we DO NOT touch:
//   - Plain text. The fast path is a single scan + a "no work needed" return.
//   - Unicode punctuation, accented characters, Cyrillic, CJK — the phonemiser
//     handles those; we are not in the business of normalising prose.
//   - Whitespace runs. Compaction is the phonemiser's call, not ours; collapsing
//     whitespace would alter prosody.
//
// HOT PATH: the sanitizer runs once per SPEAK, BEFORE we hold the LRU lock.
// Today's typical SSIP utterance is well under 1 KiB; we use a single scan
// + a strings.Builder grown to the input size. No per-rune allocation. The
// "needs no work" probe runs first so the common case allocates nothing at
// all.

import (
	"strings"
	"unicode/utf8"
)

// sanitizeForPiper strips SSML tags, mark elements, XML character/entity
// references, and ASCII control characters from text. Returns text unchanged
// when no transformation was needed (the common SSIP-utterance-body case).
//
// The function is total: any input — including malformed SSML or a stray '<'
// in prose — yields a well-defined output. A bare '<' that does not begin a
// recognisable tag is preserved verbatim (so naive math "a<b" survives).
func sanitizeForPiper(text string) string {
	if text == "" {
		return text
	}
	if !needsSanitize(text) {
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

// needsSanitize is the fast-path probe: scans for any byte that could trigger
// a transformation. Plain prose returns false instantly and the caller skips
// the Builder allocation. Worst case it's a single linear scan of the input.
func needsSanitize(text string) bool {
	for i := 0; i < len(text); i++ {
		c := text[i]
		if c == '<' || c == '&' || isStrippedControl(c) {
			return true
		}
		if isSentencePunct(c) && i+1 < len(text) && isSentencePunct(text[i+1]) {
			return true
		}
	}
	return false
}

// isSentencePunct reports whether c is an ASCII sentence punctuation byte.
func isSentencePunct(c byte) bool {
	return c == '.' || c == '!' || c == '?'
}

// isStrippedControl reports whether c is an ASCII control character we delete
// (\t, \n, \r are NOT stripped — the phonemiser treats them as whitespace).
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

// scanTag inspects text[start:] starting at a '<'. Returns (endOffset, true)
// when text[start:end] is a recognisable SSML/XML tag (the caller skips that
// span); returns (_, false) when the '<' is not the start of a tag (a bare
// '<' that should pass through as-is).
//
// Recognition rule: '<' followed by '/' or an ASCII letter, terminated by the
// next '>'. We DO NOT try to parse the tag — the goal is to delete it, not
// validate. An unterminated '<...' (no closing '>') is treated as not-a-tag
// (the caller passes the '<' through; the rest of the bytes still flow).
func scanTag(text string, start int) (int, bool) {
	if start+1 >= len(text) {
		return start, false
	}
	c := text[start+1]
	// Allow '<!' (comments, CDATA, DOCTYPE) and '<?' (processing instructions)
	// alongside the usual tag opener — they MUST be stripped too because the
	// phonemiser would otherwise read them aloud.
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

// scanEntity inspects text[start:] starting at '&'. Returns (rune, endOffset,
// true) when text[start:end] decodes to a numeric character reference or a
// known named entity; returns (_, _, false) for a bare '&' that should pass
// through. Unknown named entities are RECOGNISED (end past the ';') and
// returned with rune utf8.RuneError so the caller drops them without leaving
// the literal "&badname;" text in place to be pronounced.
func scanEntity(text string, start int) (rune, int, bool) {
	// Find the terminating ';'; entities are short, cap the scan at 16 bytes
	// to bound the work on malformed input.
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

// sanitizeForStreaming applies the piper SSML/control-character sanitizer,
// collapses runs of repeated ASCII sentence punctuation (".", "!", "?") to a
// single character, and appends one trailing space when the collapsed result
// ends in sentence punctuation. Collapsing implements ADR-0020's text
// normalization rule; the trailing separator prevents the eSpeak NG clause
// state leak seen with ".." (a malformed trailing punctuation corrupting the
// next utterance in the process, including across languages) without altering
// the audible utterance.
func sanitizeForStreaming(text string) string {
	s := sanitizeForPiper(text)
	hadTrailingRepeat := len(s) >= 2 && isSentencePunct(s[len(s)-1]) && isSentencePunct(s[len(s)-2])
	collapsed, changed := collapseRepeatedSentencePunctuation(s)
	if changed {
		s = collapsed
	}
	if hadTrailingRepeat {
		return s + " "
	}
	return s
}

// collapseRepeatedSentencePunctuation replaces each maximal run of two or more
// ASCII sentence punctuation bytes with its first byte. Input unchanged means
// the returned string shares its backing array with s.
func collapseRepeatedSentencePunctuation(s string) (string, bool) {
	first := -1
	for i := 0; i+1 < len(s); i++ {
		if isSentencePunct(s[i]) && isSentencePunct(s[i+1]) {
			first = i
			break
		}
	}
	if first < 0 {
		return s, false
	}
	var b strings.Builder
	b.Grow(len(s))
	b.WriteString(s[:first])
	for i := first; i < len(s); {
		c := s[i]
		if !isSentencePunct(c) {
			b.WriteByte(c)
			i++
			continue
		}
		b.WriteByte(c)
		i++
		for i < len(s) && isSentencePunct(s[i]) {
			i++
		}
	}
	return b.String(), true
}
