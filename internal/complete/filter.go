package complete

import (
	"sort"
	"strings"
	"unicode/utf8"
)

// maxDynamicCandidates bounds one provider response. Static grammar
// candidates are never truncated.
const maxDynamicCandidates = 256

// maxDescriptionRunes bounds sanitized candidate descriptions.
const maxDescriptionRunes = 120

// SafeValue reports whether v is in the conservative insertion-safe value
// allowlist: ASCII letters, digits and . _ - / : @ + = (flags include '-').
// Non-ASCII, whitespace, quotes, backslashes, shell metacharacters and
// control characters are rejected rather than escaped.
func SafeValue(v string) bool {
	if v == "" {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case c >= 'a' && c <= 'z':
		case c >= 'A' && c <= 'Z':
		case c >= '0' && c <= '9':
		case c == '.' || c == '_' || c == '-' || c == '/' || c == ':' || c == '@' || c == '+' || c == '=':
		default:
			return false
		}
	}
	return true
}

// SanitizeDescription turns s into one line with no tabs, CR/LF, other
// control characters or ANSI escapes, collapsed at the rune limit.
func SanitizeDescription(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	count := 0
	lastSpace := true
	for _, r := range s {
		if r == '\t' || r == '\n' || r == '\r' || r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			r = ' '
		}
		if r == ' ' {
			if lastSpace {
				continue
			}
			lastSpace = true
		} else {
			lastSpace = false
		}
		if count >= maxDescriptionRunes {
			break
		}
		b.WriteRune(r)
		count++
	}
	out := strings.TrimSpace(b.String())
	if !utf8.ValidString(out) {
		return ""
	}
	return out
}

func normalizeDirective(d Directive) Directive {
	if d == DirectiveFile {
		return DirectiveFile
	}
	return DirectiveNone
}

// finalize filters, sanitizes, deduplicates and sorts candidates bytewise by
// value. The first occurrence of a duplicate supplies the description.
func finalize(raw []Candidate, prefix string) []Candidate {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]Candidate, 0, len(raw))
	for _, c := range raw {
		if !SafeValue(c.Value) {
			continue
		}
		if prefix != "" && !strings.HasPrefix(c.Value, prefix) {
			continue
		}
		if _, dup := seen[c.Value]; dup {
			continue
		}
		seen[c.Value] = struct{}{}
		out = append(out, Candidate{Value: c.Value, Description: SanitizeDescription(c.Description)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Value < out[j].Value })
	return out
}
