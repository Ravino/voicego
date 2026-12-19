package server

import (
	"strings"
	"testing"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
)

// TestEngineCatalogIndexedLookups exercises the O(1) index branches of
// hasVoice / hasLanguage / voiceLanguage (production snapshots always carry
// the host-derived maps; test literals fall back to linear scans).
func TestEngineCatalogIndexedLookups(t *testing.T) {
	cat := EngineCatalogSnapshot{
		Voices: []*enginev1.Voice{
			{Name: "amy", Language: "en-us"},
			{Name: "denis", Language: "ru-RU"},
		},
		VoiceNameSet: map[string]struct{}{
			"amy":   {},
			"denis": {},
		},
		VoiceLangsByName: map[string]map[string]struct{}{
			"amy":   {"en-US": {}, "en-GB": {}},
			"denis": {"ru-RU": {}},
		},
		VoiceNameToLang: map[string]string{
			"amy":   "en-us",
			"denis": "ru-RU",
		},
		LanguageSet: map[string]struct{}{
			"en-US": {},
			"en-GB": {},
			"ru-RU": {},
		},
	}

	if cat.hasVoice("", "") || cat.hasVoice("", "en-US") {
		t.Error("empty voice name must not match")
	}
	if !cat.hasVoice("amy", "") || !cat.hasVoice("denis", "") {
		t.Error("indexed lookup by name failed")
	}
	if cat.hasVoice("nobody", "") || cat.hasVoice("nobody", "en-US") {
		t.Error("unknown voice name matched")
	}
	// Exact key, normalized key, and primary-tag fallback in the per-language map.
	if !cat.hasVoice("amy", "en-US") || !cat.hasVoice("denis", "ru_RU") {
		t.Error("indexed lookup with exact/normalized language failed")
	}
	if !cat.hasVoice("denis", "ru") {
		t.Error("hasVoice(denis, ru) = false, want primary-tag match")
	}
	if cat.hasVoice("amy", "fr") {
		t.Error("hasVoice(amy, fr) = true, want false")
	}
	// A name present in VoiceNameSet but absent from VoiceLangsByName.
	cat.VoiceNameSet["nameless"] = struct{}{}
	if cat.hasVoice("nameless", "en-US") {
		t.Error("voice absent from VoiceLangsByName matched a language")
	}

	if cat.hasLanguage("") {
		t.Error("empty language matched")
	}
	if !cat.hasLanguage("en-US") || !cat.hasLanguage("en_us") {
		t.Error("indexed hasLanguage exact/normalized failed")
	}
	if !cat.hasLanguage("en") || !cat.hasLanguage("ru") {
		t.Error("indexed hasLanguage primary-tag fallback failed")
	}
	if cat.hasLanguage("en-AU") || cat.hasLanguage("fr") {
		t.Error("indexed hasLanguage matched a region mismatch/unknown language")
	}

	if got := cat.voiceLanguage(""); got != "" {
		t.Errorf("voiceLanguage(\"\") = %q, want empty", got)
	}
	if got := cat.voiceLanguage("amy"); got != "en-US" {
		t.Errorf("voiceLanguage(amy) = %q, want en-US", got)
	}
	if got := cat.voiceLanguage("denis"); got != "ru-RU" {
		t.Errorf("voiceLanguage(denis) = %q, want ru-RU", got)
	}
	if got := cat.voiceLanguage("nobody"); got != "" {
		t.Errorf("voiceLanguage(nobody) = %q, want empty", got)
	}

	// Empty but non-nil index maps must not silently fall back to the slices.
	emptyIdx := EngineCatalogSnapshot{
		Voices:           cat.Voices,
		VoiceNameSet:     map[string]struct{}{},
		VoiceLangsByName: map[string]map[string]struct{}{},
		LanguageSet:      map[string]struct{}{},
		VoiceNameToLang:  map[string]string{},
	}
	if emptyIdx.hasVoice("amy", "") || emptyIdx.hasVoice("amy", "en-US") {
		t.Error("empty index maps matched voices")
	}
	if emptyIdx.hasLanguage("en-US") {
		t.Error("empty LanguageSet matched a language")
	}
	if got := emptyIdx.voiceLanguage("amy"); got != "" {
		t.Errorf("voiceLanguage with empty index = %q, want empty", got)
	}
}

func TestEngineCatalogLinearFallbacks(t *testing.T) {
	cat := EngineCatalogSnapshot{
		Languages: []*enginev1.Language{
			{Code: "en-us", Name: "English"},
			{Code: "ru", Name: "Russian"},
		},
		Voices: []*enginev1.Voice{
			{Name: "amy", Language: "en-US"},
			{Name: "denis", Language: "ru-RU"},
		},
	}
	if cat.hasVoice("", "") || cat.hasVoice("amy", "") == false {
		t.Error("linear hasVoice basic cases failed")
	}
	if !cat.hasVoice("amy", "en") || !cat.hasVoice("denis", "ru") {
		t.Error("linear hasVoice language matching failed")
	}
	if cat.hasVoice("amy", "ru") || cat.hasVoice("nobody", "") {
		t.Error("linear hasVoice false positive")
	}
	if cat.hasVoice("amy", " ") {
		// whitespace normalizes to empty and must not match
		t.Error("whitespace language matched a voice")
	}
	if cat.hasLanguage("") || !cat.hasLanguage("en-US") || !cat.hasLanguage("ru-RU") {
		t.Error("linear hasLanguage basic cases failed")
	}
	if cat.hasLanguage("en-GB") || cat.hasLanguage("zz") {
		t.Error("linear hasLanguage false positive")
	}
	if got := cat.voiceLanguage("amy"); got != "en-US" {
		t.Errorf("linear voiceLanguage(amy) = %q", got)
	}
	if got := cat.voiceLanguage("nobody"); got != "" {
		t.Errorf("linear voiceLanguage(nobody) = %q, want empty", got)
	}
	if got := cat.voiceLanguage(""); got != "" {
		t.Errorf("linear voiceLanguage(empty) = %q, want empty", got)
	}
	if got := cat.voicesForLanguage(""); got != nil {
		t.Errorf("voicesForLanguage(empty) = %v, want nil", got)
	}
	if got := cat.voicesForLanguage("EN"); len(got) != 1 || got[0].GetName() != "amy" {
		t.Errorf("voicesForLanguage(EN) = %v, want [amy]", got)
	}
	if got := cat.voicesForLanguage("zz"); len(got) != 0 {
		t.Errorf("voicesForLanguage(zz) = %v, want empty", got)
	}

	// defaultVoiceForLanguage: indexed exact + prefix + linear fallback.
	indexed := EngineCatalogSnapshot{
		Voices:             cat.Voices,
		DefaultVoiceByLang: map[string]string{"en-US": "amy", "en": "amy", "ru": "denis"},
	}
	if got := indexed.defaultVoiceForLanguage(""); got != "" {
		t.Errorf("defaultVoiceForLanguage(empty) = %q, want empty", got)
	}
	if got := indexed.defaultVoiceForLanguage("en_us"); got != "amy" {
		t.Errorf("defaultVoiceForLanguage(en_us) = %q, want amy", got)
	}
	if got := indexed.defaultVoiceForLanguage("ru-RU"); got != "denis" {
		t.Errorf("defaultVoiceForLanguage(ru-RU) = %q, want denis", got)
	}
	if got := indexed.defaultVoiceForLanguage("fr"); got != "" {
		t.Errorf("defaultVoiceForLanguage(fr) = %q, want empty", got)
	}
	if got := cat.defaultVoiceForLanguage("ru-RU"); got != "denis" {
		t.Errorf("linear defaultVoiceForLanguage(ru-RU) = %q, want denis", got)
	}
	// languageCodes canonicalizes, skips empty and deduplicates.
	dup := EngineCatalogSnapshot{Languages: []*enginev1.Language{
		{Code: "en-us"}, {Code: "EN_US"}, {Code: ""}, {Code: "ru"},
	}}
	if got := strings.Join(dup.languageCodes(), ","); got != "en-US,ru" {
		t.Errorf("languageCodes = %q, want en-US,ru", got)
	}

	// noopEngineDirectory zero behavior.
	var noop noopEngineDirectory
	if noop.Engines() != nil || noop.IsExcluded("x") || noop.KickSpawn("x") != nil {
		t.Error("noopEngineDirectory returned unexpected non-zero values")
	}
	if _, ok := noop.Catalog("x"); ok {
		t.Error("noopEngineDirectory.Catalog reported ok")
	}
	if got := sortedEngines(noop); len(got) != 0 {
		t.Errorf("sortedEngines(noop) = %v, want empty", got)
	}
}

func TestSession_XPingAndXCapabilitiesUnit(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	// X-PING is allowed pre-HELLO, bare, with token, and ignores extra args.
	f.sendLine("X-PING")
	if fr := nextFrame(t, frames); fr.code != 280 || len(fr.body) != 1 || fr.body[0] != "PONG" {
		t.Fatalf("bare X-PING = %d %v, want 280 [PONG]", fr.code, fr.body)
	}
	f.sendLine("X-PING corr-7 extra")
	if fr := nextFrame(t, frames); fr.code != 280 || len(fr.body) != 1 || fr.body[0] != "PONG corr-7" {
		t.Fatalf("token X-PING = %d %v, want 280 [PONG corr-7]", fr.code, fr.body)
	}

	f.sendLine("X-CAPABILITIES")
	fr := nextFrame(t, frames)
	if fr.code != 281 {
		t.Fatalf("X-CAPABILITIES code = %d, want 281", fr.code)
	}
	joined := strings.Join(fr.body, "\n")
	for _, want := range []string{
		"version: " + Version,
		"framing: text",
		"framing: binary; format=1; max_frame_size=1048576",
		"transport: silent; tls=false",
		"mtls: false",
		"engine: fake",
		"extension: X-PING",
		"extension: X-CAPABILITIES",
		"extension: X-ENGINES",
		"extension: X-LANGUAGES",
		"extension: X-VOICES",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("X-CAPABILITIES missing %q in:\n%s", want, joined)
		}
	}

	f.sendLine("X-UNKNOWN")
	if fr := nextFrame(t, frames); fr.code != 420 && fr.code != 500 {
		t.Fatalf("unknown X-verb code = %d, want unknown-command error", fr.code)
	}

	f.sendLine("QUIT")
	if fr := nextFrame(t, frames); fr.code != 231 {
		t.Fatalf("QUIT reply = %d, want 231", fr.code)
	}
	waitClosed(t, done, time.Second)
}
