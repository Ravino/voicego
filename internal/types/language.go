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
//
// An already-canonical tag (the common case on the catalog lookup hot path) is
// returned as a substring of the input without allocating.
func NormalizeLanguageTag(tag string) string {
	raw := strings.TrimSpace(tag)
	if raw == "" {
		return ""
	}
	// Fast single pass: validate every subtag and detect whether any byte of
	// the canonical form would differ from raw. An already-canonical tag (the
	// common catalog hot path) returns raw without allocating.
	n := len(raw)
	subIdx := 0
	start := 0
	prevScript := false
	needsChange := false
	for i := 0; i <= n; i++ {
		if i != n && raw[i] != '-' && raw[i] != '_' {
			continue
		}
		p := raw[start:i]
		kind, canonical, ok := subtagInfo(subIdx, p, prevScript)
		if !ok {
			return asciiLower(raw)
		}
		if !canonical {
			needsChange = true
		}
		if kind == langCaseTitle {
			prevScript = true
		} else if subIdx == 1 {
			prevScript = false
		}
		if i < n && raw[i] != '-' {
			needsChange = true
		}
		subIdx++
		start = i + 1
	}
	if !needsChange {
		return raw
	}

	// Canonicalisation pass: build the transformed tag in one allocation
	// (strings.Builder returns its buffer as the result string without an
	// extra []byte -> string copy).
	var sb strings.Builder
	sb.Grow(n)
	subIdx = 0
	start = 0
	prevScript = false
	for i := 0; i <= n; i++ {
		if i != n && raw[i] != '-' && raw[i] != '_' {
			continue
		}
		p := raw[start:i]
		kind := subtagCase(subIdx, p, prevScript)
		if subIdx == 1 {
			prevScript = len(p) == 4 && isASCIIAlpha(p)
		}
		for j := 0; j < len(p); j++ {
			sb.WriteByte(canonicalSubtagByte(p[j], j, kind))
		}
		if i < n {
			sb.WriteByte('-')
		}
		subIdx++
		start = i + 1
	}
	return sb.String()
}

// subtagInfo validates one subtag and reports its canonical casing and whether
// p already satisfies that casing. prevScript is true when subtag 1 has the
// 4-letter script shape (needed for region position at subtag 2).
func subtagInfo(idx int, p string, prevScript bool) (kind langCase, canonical, ok bool) {
	if p == "" {
		return langCaseLower, false, false
	}
	allAlpha, allDigit := true, true
	hasUpper, hasLower := false, false
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch {
		case c >= 'a' && c <= 'z':
			allDigit = false
			hasLower = true
		case c >= 'A' && c <= 'Z':
			allDigit = false
			hasUpper = true
		case c >= '0' && c <= '9':
			allAlpha = false
		default:
			return langCaseLower, false, false
		}
	}
	if idx == 0 {
		if !allAlpha {
			return langCaseLower, false, false
		}
		return langCaseLower, !hasUpper, true
	}
	switch {
	case idx == 1 && len(p) == 4 && allAlpha:
		kind = langCaseTitle
	case (idx == 1 || (idx == 2 && prevScript)) && ((len(p) == 2 && allAlpha) || (len(p) == 3 && allDigit)):
		kind = langCaseUpper
	default:
		kind = langCaseLower
	}
	switch kind {
	case langCaseUpper:
		return kind, !hasLower, true
	case langCaseTitle:
		if p[0] >= 'a' && p[0] <= 'z' {
			return kind, false, true
		}
		for j := 1; j < len(p); j++ {
			if p[j] >= 'A' && p[j] <= 'Z' {
				return kind, false, true
			}
		}
		return kind, true, true
	default:
		return kind, !hasUpper, true
	}
}

type langCase uint8

const (
	langCaseLower langCase = iota
	langCaseTitle
	langCaseUpper
)

// subtagCase reports the canonical casing for the subtag at index idx given
// the prevScript flag (whether subtag 1 has the 4-letter script shape).
func subtagCase(idx int, p string, prevScript bool) langCase {
	if idx == 0 {
		return langCaseLower
	}
	if idx == 1 && len(p) == 4 && isASCIIAlpha(p) {
		return langCaseTitle
	}
	if (idx == 1 || (idx == 2 && prevScript)) && isRegionSubtag(p) {
		return langCaseUpper
	}
	return langCaseLower
}

func canonicalSubtagByte(c byte, j int, kind langCase) byte {
	switch kind {
	case langCaseUpper:
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
	case langCaseTitle:
		if j == 0 {
			if c >= 'a' && c <= 'z' {
				c -= 'a' - 'A'
			}
		} else if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
	default:
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
	}
	return c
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

// hasRegionSubtag reports whether a normalised tag carries a region subtag in
// BCP-47 region position, without allocating (no strings.Split).
func hasRegionSubtag(normalized string) bool {
	firstDash := strings.IndexByte(normalized, '-')
	if firstDash <= 0 { // empty primary subtag or no subtags
		return false
	}
	subIdx := 1
	start := firstDash + 1
	prevScript := false
	for i := start; i <= len(normalized); i++ {
		if i != len(normalized) && normalized[i] != '-' {
			continue
		}
		p := normalized[start:i]
		if (subIdx == 1 || (subIdx == 2 && prevScript)) && isRegionSubtag(p) {
			return true
		}
		if subIdx == 1 {
			prevScript = len(p) == 4 && isASCIIAlpha(p)
		}
		subIdx++
		start = i + 1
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
	needs := false
	for i := 0; i < len(s); i++ {
		if s[i] >= 'A' && s[i] <= 'Z' {
			needs = true
			break
		}
	}
	if !needs {
		return s
	}
	b := make([]byte, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		b[i] = c
	}
	return string(b)
}
