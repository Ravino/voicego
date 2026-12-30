package main

import (
	"strings"
	"time"
	"unicode"

	enginev1 "voicego/pkg/api/engine/v1"
	apitypes "voicego/pkg/api/types"
)

const (
	engineName   = "newfon"
	languageCode = "ru"
	pcmFormat    = enginev1.PCMFormat_PCM_S16LE

	// backendShutdownTimeout bounds backend resource cleanup once in-flight
	// work has drained. It is independent of any single Shutdown caller's
	// context so a short deadline cannot permanently skip cleanup.
	backendShutdownTimeout = 5 * time.Second
)

// Ordered as in the Newfon core. These IDs are part of the advertised catalog.
var voices = [...]struct{ name, gender string }{
	{"newfon-male-1", "male"},
	{"newfon-female-1", "female"},
	{"newfon-male-2", "male"},
	{"newfon-female-2", "female"},
}

func supportsLanguage(language string) bool {
	return language == "" || apitypes.MatchLanguage(language, languageCode)
}

func voiceIndex(name string) int {
	if name == "" {
		return 0
	}
	for i, voice := range voices {
		if strings.EqualFold(name, voice.name) {
			return i
		}
	}
	return -1
}

// isRussianWord reports whether word is a non-empty Russian word using basic
// Cyrillic letters, matching dictionary key validation.
func isRussianWord(word string) bool {
	if word == "" {
		return false
	}
	for _, r := range word {
		r = unicode.ToLower(r)
		if (r < 'а' || r > 'я') && r != 'ё' {
			return false
		}
	}
	return true
}
