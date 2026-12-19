package types

import "strings"

// NormalizeLanguageTag returns a canonical display/compare form for a BCP-47
// language tag: surrounding whitespace is trimmed, '_' is normalised to '-',
// the primary subtag is lower-case, a 4-letter script subtag is Titlecase, a
// 2-letter or 3-digit region subtag is UPPERCASE (digits are unchanged) and
// remaining (variant) subtags are lower-case. Malformed input (empty subtags, non-ASCII-alphanumeric
// characters, non-alphabetic primary subtag) falls back to the trimmed,
// ASCII-lowercased input.
//
// The transformation is idempotent: NormalizeLanguageTag(NormalizeLanguageTag(t))
// == NormalizeLanguageTag(t).
func NormalizeLanguageTag(tag string) string {
	raw := strings.TrimSpace(tag)
	if raw == "" {
		return ""
	}
	s := strings.ReplaceAll(raw, "_", "-")
	parts := strings.Split(s, "-")
	for i, p := range parts {
		if p == "" || !isASCIIAlnum(p) {
			return asciiLower(raw)
		}
		if i == 0 && !isASCIIAlpha(p) {
			return asciiLower(raw)
		}
	}
	out := make([]string, len(parts))
	for i, p := range parts {
		switch {
		case i == 0:
			out[i] = asciiLower(p)
		case i == 1 && len(p) == 4 && isASCIIAlpha(p):
			// Script subtag (e.g. Latn, Hans): Titlecase.
			out[i] = asciiTitle(p)
		case isRegionSubtag(p) && isRegionPosition(parts, i):
			// Region subtag (e.g. US, RU, 419): UPPERCASE.
			out[i] = asciiUpper(p)
		default:
			// Variant (or extension) subtag: lower-case.
			out[i] = asciiLower(p)
		}
	}
	return strings.Join(out, "-")
}

// MatchLanguage reports whether two BCP-47 language tags refer to the same
// language/dialect for SSIP matching purposes. Tags are compared after
// NormalizeLanguageTag. Two normalised tags match when they are equal, or
// when at least one side carries no region subtag and their primary subtags
// are equal. Thus "en" matches "en-US" and "en-US" matches "en-us", while
// "en-GB" does not match "en-US".
func MatchLanguage(a, b string) bool {
	na := NormalizeLanguageTag(a)
	nb := NormalizeLanguageTag(b)
	if na == "" || nb == "" {
		return na == nb
	}
	if na == nb {
		return true
	}
	if primaryLanguageSubtag(na) != primaryLanguageSubtag(nb) {
		return false
	}
	return !hasRegionSubtag(na) || !hasRegionSubtag(nb)
}

// PrimaryLanguageSubtag returns the normalised primary subtag of tag (the
// part before the first '-'), lower-cased. Empty input returns "".
func PrimaryLanguageSubtag(tag string) string {
	return primaryLanguageSubtag(NormalizeLanguageTag(tag))
}

func primaryLanguageSubtag(normalized string) string {
	if normalized == "" {
		return ""
	}
	if i := strings.IndexByte(normalized, '-'); i >= 0 {
		return normalized[:i]
	}
	return normalized
}

func hasRegionSubtag(normalized string) bool {
	if normalized == "" {
		return false
	}
	parts := strings.Split(normalized, "-")
	for i := 1; i < len(parts); i++ {
		p := parts[i]
		if isRegionSubtag(p) && isRegionPosition(parts, i) {
			return true
		}
	}
	return false
}

// isRegionPosition reports whether parts[i] occupies the BCP-47 region
// position: right after the primary subtag, or right after a 4-letter script
// subtag following the primary.
func isRegionPosition(parts []string, i int) bool {
	if i < 1 || i >= len(parts) {
		return false
	}
	if len(parts[0]) == 0 {
		return false
	}
	if i == 1 {
		return true
	}
	if i == 2 && len(parts[1]) == 4 && isASCIIAlpha(parts[1]) {
		return true
	}
	return false
}

// isRegionSubtag reports whether p has the shape of a BCP-47 region subtag:
// a 2-letter alphabetic country code (US, RU) or a 3-digit UN M.49 area code
// (419 for Latin America, 001 for the world).
func isRegionSubtag(p string) bool {
	if len(p) == 2 {
		return isASCIIAlpha(p)
	}
	if len(p) == 3 {
		for i := 0; i < len(p); i++ {
			if p[i] < '0' || p[i] > '9' {
				return false
			}
		}
		return true
	}
	return false
}

func isASCIIAlpha(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	return true
}

func isASCIIAlnum(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

func asciiLower(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		b.WriteByte(c)
	}
	return b.String()
}

func asciiUpper(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		b.WriteByte(c)
	}
	return b.String()
}

func asciiTitle(s string) string {
	if s == "" {
		return ""
	}
	b := []byte(asciiLower(s))
	if b[0] >= 'a' && b[0] <= 'z' {
		b[0] -= 'a' - 'A'
	}
	return string(b)
}
