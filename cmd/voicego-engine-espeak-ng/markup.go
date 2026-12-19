package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	enginev1 "voicego/pkg/api/engine/v1"
)

// markup.go implements the per-utterance SSIP G6 (SPELLING) and G13
// (CHAR / KEY / SOUND_ICON) transformations for the espeak-ng plugin.
// Pure-Go and deterministic so it is unit-testable on the stub build; the
// engine applies it just before handing text to backend.synthTrace and passes
// the returned ssml flag to the C synthesizer.

// xmlEscapeText escapes the XML metacharacters in text content. Mirrors the
// classic plugin's helper; kept local so each plugin owns its text processing.
func xmlEscapeText(s string) string {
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

// charMarkup wraps the first rune of text in the upstream espeak
// <say-as interpret-as="tts:char">&#N;</say-as> markup.
func charMarkup(text string) string {
	r, _ := utf8.DecodeRuneInString(text)
	if r == utf8.RuneError && len(text) == 0 {
		r = ' '
	}
	return `<say-as interpret-as="tts:char">&#` + strconv.Itoa(int(r)) + `;</say-as>`
}

// keyToken maps unspeakable key tokens to speakable names exactly like
// upstream speech-dispatcher's espeak module (and espeak-ng's ReplaceKeyName).
func keyToken(key string) string {
	switch key {
	case " ":
		return "space"
	case "\t":
		return "tab"
	case "_":
		return "underscore"
	case `"`:
		return "double-quote"
	}
	return key
}

// keyMarkup wraps the mapped key token in <say-as interpret-as="tts:key">.
func keyMarkup(text string) string {
	return `<say-as interpret-as="tts:key">` + xmlEscapeText(keyToken(text)) + `</say-as>`
}

// spellMarkup rewrites every non-whitespace rune into an individual
// tts:char say-as element, preserving whitespace so word boundaries stay
// audible. Input is plain text (callers must not pass SSML).
func spellMarkup(text string) string {
	if text == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(text) * 4)
	for _, r := range text {
		if unicode.IsSpace(r) {
			b.WriteRune(r)
			continue
		}
		b.WriteString(`<say-as interpret-as="tts:char">&#`)
		b.WriteString(strconv.Itoa(int(r)))
		b.WriteString(`;</say-as>`)
	}
	return b.String()
}

// safeIconName rejects path separators / traversal in a SOUND_ICON name so the
// plugin never reads outside sound_icons_dir.
func safeIconName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, `/\`) || strings.ContainsRune(name, 0) {
		return false
	}
	return true
}

// findSoundIcon returns the path to <dir>/<name>.wav or .ogg when it exists.
func findSoundIcon(dir, name string) string {
	if dir == "" || !safeIconName(name) {
		return ""
	}
	for _, ext := range []string{".wav", ".ogg"} {
		p := filepath.Join(dir, name+ext)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

// prepareUtteranceText applies G13 kind markup (CHAR/KEY/SOUND_ICON) or G6
// spelling rewriting (TEXT only, non-SSML) and returns the text plus the SSML
// flag the backend should use. For an SSML request with spelling on, markup is
// left untouched (the caller logs a debug note).
func prepareUtteranceText(text string, ssml, spelling bool, kind enginev1.UtteranceKind, soundIconsDir string) (string, bool) {
	switch kind {
	case enginev1.UtteranceKind_UTTERANCE_KIND_CHAR:
		return charMarkup(text), true
	case enginev1.UtteranceKind_UTTERANCE_KIND_KEY:
		return keyMarkup(text), true
	case enginev1.UtteranceKind_UTTERANCE_KIND_SOUND_ICON:
		if p := findSoundIcon(soundIconsDir, text); p != "" {
			return `<audio src="` + xmlEscapeText(p) + `">` + xmlEscapeText(text) + `</audio>`, true
		}
		// No clip present: speak the icon name as text.
		return text, false
	default: // UTTERANCE_KIND_TEXT
		if spelling && !ssml {
			return spellMarkup(text), true
		}
		return text, ssml
	}
}
