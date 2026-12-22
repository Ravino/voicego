package engine

import (
	"fmt"
	"strings"
	"unicode"

	enginev1 "voicego/pkg/api/engine/v1"
	apitypes "voicego/pkg/api/types"
)

// CatalogIssue is one violation of the engine catalog contract reported by
// ValidateCatalog. Field names the offending value (for example
// "languages[1].code", "voices[0].name" or "info.default_punctuation") and
// Message explains the rule that failed.
type CatalogIssue struct {
	Field   string
	Message string
}

// Error implements error as "field: message".
func (i CatalogIssue) Error() string { return i.Field + ": " + i.Message }

// ValidateCatalog checks EngineInfo + ListLanguages + ListVoices against the
// engine catalog contract (docs/ENGINE_CONTRACT.md; contract v1.2/v1.3). It
// returns nil when the catalog is valid; the host tolerates malformed entries
// at runtime, but lint and enginetest report them.
//
// Rules checked:
//   - info non-nil; name non-empty, matching [A-Za-z0-9][A-Za-z0-9._-]* and
//     at most 64 bytes;
//   - at least one language and one voice;
//   - languages non-nil entries, non-empty canonical BCP-47 codes, unique
//     after NormalizeLanguageTag;
//   - voices non-nil entries, non-empty names without whitespace/control,
//     unique per (canonical language tag, exact name); language non-empty,
//     canonical and declared by ListLanguages;
//     variant free of tab/newline/control; gender male|female|"";
//   - default_voice present in the voice catalog when non-empty;
//     default_language declared by ListLanguages when non-empty;
//     default_punctuation empty or one of none|some|most|all.
func ValidateCatalog(info *enginev1.EngineInfo, languages []*enginev1.Language, voices []*enginev1.Voice) []CatalogIssue {
	var issues []CatalogIssue
	add := func(field, format string, args ...any) {
		issues = append(issues, CatalogIssue{Field: field, Message: fmt.Sprintf(format, args...)})
	}

	if info == nil {
		add("info", "EngineInfo is nil")
	} else {
		name := info.GetName()
		switch {
		case name == "":
			add("info.name", "engine name is empty")
		case !isValidCatalogEngineName(name):
			add("info.name", "engine name %q is invalid; must match %s", name, catalogEngineNamePattern)
		case len(name) > 64:
			add("info.name", "engine name %q is %d bytes; must be at most 64 bytes", name, len(name))
		}
		if dp := info.GetDefaultPunctuation(); dp != "" && !isCanonicalPunctuation(dp) {
			add("info.default_punctuation", "default_punctuation %q is invalid; want \"\" or none|some|most|all", dp)
		}
	}

	// --- languages ---
	declared := make(map[string]struct{}, len(languages))
	if len(languages) == 0 {
		add("languages", "at least one language is required")
	}
	for i, l := range languages {
		if l == nil {
			add(fmt.Sprintf("languages[%d]", i), "language entry is nil")
			continue
		}
		code := l.GetCode()
		if code == "" {
			add(fmt.Sprintf("languages[%d].code", i), "language code is empty")
			continue
		}
		norm := apitypes.NormalizeLanguageTag(code)
		if !isCanonicalCatalogLanguageTag(code) {
			add(fmt.Sprintf("languages[%d].code", i), "language code %q is not a canonical BCP-47 tag (canonical form: %q)", code, norm)
		}
		if _, dup := declared[norm]; dup {
			add(fmt.Sprintf("languages[%d].code", i), "duplicate language code %q after normalization", norm)
		} else {
			declared[norm] = struct{}{}
		}
	}

	// --- voices ---
	voiceNames := make(map[string]int, len(voices))
	voiceKeys := make(map[[2]string]int, len(voices))
	if len(voices) == 0 {
		add("voices", "at least one voice is required")
	}
	for i, v := range voices {
		if v == nil {
			add(fmt.Sprintf("voices[%d]", i), "voice entry is nil")
			continue
		}
		name := v.GetName()
		vl := v.GetLanguage()
		normLang := apitypes.NormalizeLanguageTag(vl)
		if name == "" {
			add(fmt.Sprintf("voices[%d].name", i), "voice name is empty")
		} else {
			if hasCatalogSpaceOrControl(name) {
				add(fmt.Sprintf("voices[%d].name", i), "voice name %q contains whitespace or control characters", name)
			}
			if _, exists := voiceNames[name]; !exists {
				voiceNames[name] = i
			}
			key := [2]string{normLang, name}
			if prev, dup := voiceKeys[key]; dup {
				add(fmt.Sprintf("voices[%d].name", i), "duplicate voice name %q for language %q (already declared at voices[%d])", name, normLang, prev)
			} else {
				voiceKeys[key] = i
			}
		}

		switch {
		case vl == "":
			add(fmt.Sprintf("voices[%d].language", i), "voice %q has an empty language", name)
		case !isCanonicalCatalogLanguageTag(vl):
			add(fmt.Sprintf("voices[%d].language", i), "voice %q language %q is not a canonical BCP-47 tag (canonical form: %q)", name, vl, apitypes.NormalizeLanguageTag(vl))
		case !catalogLanguageDeclared(languages, vl):
			add(fmt.Sprintf("voices[%d].language", i), "voice %q language %q is not declared in ListLanguages", name, vl)
		}
		if hasCatalogControl(v.GetVariant()) {
			add(fmt.Sprintf("voices[%d].variant", i), "voice %q variant %q contains tab/newline/control characters", name, v.GetVariant())
		}
		switch g := v.GetGender(); g {
		case "", "male", "female":
		default:
			add(fmt.Sprintf("voices[%d].gender", i), "voice %q gender = %q; want \"male\", \"female\" or \"\"", name, g)
		}
	}

	// --- default_voice / default_language membership ---
	if info != nil {
		if dv := info.GetDefaultVoice(); dv != "" {
			if _, ok := voiceNames[dv]; !ok {
				add("info.default_voice", "default_voice %q is not in the voice catalog", dv)
			}
		}
		if dl := info.GetDefaultLanguage(); dl != "" {
			if !catalogLanguageDeclared(languages, dl) {
				add("info.default_language", "default_language %q is not declared in ListLanguages", dl)
			}
		}
	}
	return issues
}

const catalogEngineNamePattern = "[A-Za-z0-9][A-Za-z0-9._-]*"

func isValidCatalogEngineName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9'):
		case (c == '.' || c == '_' || c == '-') && i > 0:
		default:
			return false
		}
	}
	return true
}

// isCanonicalCatalogLanguageTag mirrors enginetest's canonical BCP-47 syntax
// check: equal to NormalizeLanguageTag(tag), dash-separated ASCII-alphanumeric
// subtags of 1..8 bytes with a 2..8-letter alphabetic primary subtag.
func isCanonicalCatalogLanguageTag(tag string) bool {
	if tag == "" || tag != apitypes.NormalizeLanguageTag(tag) {
		return false
	}
	parts := strings.Split(tag, "-")
	if len(parts) == 0 {
		return false
	}
	for i, p := range parts {
		if p == "" || len(p) > 8 {
			return false
		}
		for j := 0; j < len(p); j++ {
			c := p[j]
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')) {
				return false
			}
		}
		if i == 0 {
			if len(p) < 2 || len(p) > 8 {
				return false
			}
			for j := 0; j < len(p); j++ {
				c := p[j]
				if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
					return false
				}
			}
		}
	}
	return true
}

func catalogLanguageDeclared(langs []*enginev1.Language, tag string) bool {
	for _, l := range langs {
		if l != nil && apitypes.MatchLanguage(l.GetCode(), tag) {
			return true
		}
	}
	return false
}

func hasCatalogSpaceOrControl(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func hasCatalogControl(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) || r == '\t' || r == '\n' || r == '\r' {
			return true
		}
	}
	return false
}

func isCanonicalPunctuation(token string) bool {
	switch token {
	case "none", "some", "most", "all":
		return true
	default:
		return false
	}
}
