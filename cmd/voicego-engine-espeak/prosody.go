package main

import "strings"

// prosody.go builds the SSML <prosody> wrapper used by the REAL classic-espeak
// backend to apply rate/pitch/volume WITHOUT espeak_SetParameter (each
// SetParameter call blocks ~50ms on classic libespeak 1.48 — the 4.9 perf
// finding; see backend_real.go realBackend.curParams). It lives in a non-tagged
// file so it is unit-testable in the default (stub) build; the stub backend does
// not use it (the stub emits a fixed sine), but the projection logic is worth
// covering regardless.
//
// espeak SSML <prosody> attribute semantics (verified empirically against
// libespeak 1.48 on Debian 13 with the EN sweep harness 2026-06-03):
//   - rate:   PERCENTAGE of the engine default (175 wpm). Bare wpm numbers
//             (e.g. rate="118") are SILENTLY IGNORED by libespeak 1.48 —
//             the engine plays at default speed regardless. The fix is the
//             W3C SSML 1.0 relative form rate="N%", where 100% = the
//             engine default. mapParams returns absolute wpm (80..450), so
//             prosodyWrap converts: pct = p.Rate * 100 / 175.
//   - pitch:  0..100 (the espeakPITCH value).
//   - volume: 0..200 (the espeakVOLUME value; >100 amplifies).
// Pitch and volume bare-number forms work as documented; only rate needs
// the percent suffix.

// prosodyWrap wraps an SSML body in a <prosody rate=.. pitch=.. volume=..> element
// carrying the native param values. body MUST already be valid SSML (plain text
// is XML-escaped by the caller before wrapping). Pitch range is not carried in
// the <prosody> wrapper: the classic engine applies SSIP PITCH_RANGE separately
// via espeak_SetParameter(espeakRANGE) (setRange, cached and called on change).
func prosodyWrap(body string, p nativeParams) string {
	var b strings.Builder
	b.Grow(len(body) + 64)
	b.WriteString(`<prosody rate="`)
	// libespeak 1.48 ignores bare wpm in SSML rate; use the W3C relative form
	// "N%" (100% = engine default 175 wpm). See the package comment above.
	b.WriteString(itoa(p.Rate * 100 / espeakRateDef))
	b.WriteString(`%" pitch="`)
	b.WriteString(itoa(p.Pitch))
	b.WriteString(`" volume="`)
	b.WriteString(itoa(p.Volume))
	b.WriteString(`">`)
	b.WriteString(body)
	b.WriteString(`</prosody>`)
	return b.String()
}

// xmlEscape escapes the five XML metacharacters in plain text so that wrapping it
// in <prosody> (which forces SSML parsing) does not misinterpret '<', '&', '>',
// quotes as markup. Mirrors encoding/xml's escaping for text content but is
// inlined to avoid the heavier xml.EscapeText (which also escapes newlines as
// entities espeak need not see).
func xmlEscape(s string) string {
	if !strings.ContainsAny(s, `<>&"'`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 16)
	for _, r := range s {
		switch r {
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		case '&':
			b.WriteString("&amp;")
		case '"':
			b.WriteString("&quot;")
		case '\'':
			b.WriteString("&apos;")
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// itoa renders a non-negative-ish int without strconv's allocation profile being
// a concern (params are tiny). Negative values (should not occur for clamped
// native params) render with a leading '-'.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
