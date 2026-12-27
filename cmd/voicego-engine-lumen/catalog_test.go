package main

import (
	"errors"
	"strings"
	"testing"
)

func testEntries() []catalogEntry {
	rates := []uint32{22050, 48000}
	return []catalogEntry{
		{ID: "yar_premium", Name: "Yar Premium", Language: "ru", Locale: "ru-RU", SampleRate: 22050, OutputRates: rates, Frontend: "yar"},
		{ID: "kira", Name: "Kira", Language: "ru", Locale: "ru-RU", SampleRate: 22050, OutputRates: rates, Frontend: "kira"},
		{ID: "mila", Name: "Mila", Language: "ru", Locale: "ru-RU", SampleRate: 22050, OutputRates: rates, Frontend: "mila"},
		{ID: "yar", Name: "Yar", Language: "ru", Locale: "ru-RU", SampleRate: 22050, OutputRates: rates, Frontend: "yar"},
	}
}

func TestBuildCatalogDefaultsAndGender(t *testing.T) {
	cat, err := buildCatalog(testEntries(), nil, "/voices", config{DefaultPreset: "neutral"}, testLogger())
	if err != nil {
		t.Fatalf("buildCatalog: %v", err)
	}
	if cat.issue != "" || cat.defaultVoice != "yar_premium" {
		t.Fatalf("issue=%q default=%q", cat.issue, cat.defaultVoice)
	}
	if len(cat.voices) != 4 || len(cat.entries) != 4 {
		t.Fatalf("voices=%d entries=%d", len(cat.voices), len(cat.entries))
	}
	// Entries are sorted by id: kira, mila, yar, yar_premium.
	want := []struct{ name, gender string }{
		{"kira", "female"}, {"mila", "female"}, {"yar", "male"}, {"yar_premium", "male"},
	}
	for i, w := range want {
		v := cat.voices[i]
		if v.GetName() != w.name || v.GetGender() != w.gender || v.GetLanguage() != "ru" || v.GetSampleRate() != 22050 {
			t.Fatalf("voice[%d] = %+v, want %s/%s", i, v, w.name, w.gender)
		}
	}
	if got := cat.listVoices("en"); len(got) != 0 {
		t.Fatalf("listVoices(en) = %d", len(got))
	}
	if got := cat.listVoices("ru"); len(got) != 4 {
		t.Fatalf("listVoices(ru) = %d", len(got))
	}
	if _, ok := cat.find("YAR_PREMIUM"); !ok {
		t.Fatal("find did not match case-insensitively")
	}
}

func TestBuildCatalogOutputRate(t *testing.T) {
	cat, err := buildCatalog(testEntries(), nil, "/voices", config{DefaultPreset: "neutral", OutputRate: 48000}, testLogger())
	if err != nil {
		t.Fatalf("buildCatalog(48000): %v", err)
	}
	for _, v := range cat.voices {
		if v.GetSampleRate() != 48000 {
			t.Fatalf("voice %s rate = %d, want 48000", v.GetName(), v.GetSampleRate())
		}
	}
	entries := []catalogEntry{
		{ID: "only22", Name: "Only22", Language: "ru", SampleRate: 22050, OutputRates: []uint32{22050}},
	}
	if _, err := buildCatalog(entries, nil, "/voices", config{DefaultPreset: "neutral", OutputRate: 48000}, testLogger()); err == nil || !strings.Contains(err.Error(), "output_rate") {
		t.Fatalf("unsupported output_rate err = %v", err)
	}
	cat, err = buildCatalog(entries, nil, "/voices", config{DefaultPreset: "neutral"}, testLogger())
	if err != nil || cat.voices[0].GetSampleRate() != 22050 {
		t.Fatalf("native rate catalog = %+v, %v", cat, err)
	}
}

func TestBuildCatalogDefaultPreferenceAndConfig(t *testing.T) {
	entries := []catalogEntry{
		{ID: "custom", Name: "Custom", Language: "ru", SampleRate: 22050},
		{ID: "kira", Name: "Kira", Language: "ru", SampleRate: 22050, OutputRates: []uint32{22050, 48000}, Frontend: "kira"},
	}
	cat, err := buildCatalog(entries, nil, "/voices", config{DefaultPreset: "neutral"}, testLogger())
	if err != nil {
		t.Fatalf("buildCatalog: %v", err)
	}
	if cat.defaultVoice != "kira" {
		t.Fatalf("default = %q, want kira", cat.defaultVoice)
	}
	cat, err = buildCatalog(entries, nil, "/voices", config{DefaultPreset: "neutral", DefaultVoice: "CUSTOM"}, testLogger())
	if err != nil || cat.defaultVoice != "custom" {
		t.Fatalf("configured default = %+v, %v", cat, err)
	}
	if _, err := buildCatalog(entries, nil, "/voices", config{DefaultPreset: "neutral", DefaultVoice: "missing"}, testLogger()); err == nil || !strings.Contains(err.Error(), "not installed") {
		t.Fatalf("unknown default_voice err = %v", err)
	}
	if _, err := buildCatalog(entries, nil, "/voices", config{DefaultPreset: "neutral", VoicePresets: map[string]string{"missing": "warm"}}, testLogger()); err == nil || !strings.Contains(err.Error(), "voice_presets") {
		t.Fatalf("unknown voice_presets err = %v", err)
	}
}

func TestBuildCatalogSkipsInvalidEntries(t *testing.T) {
	entries := []catalogEntry{
		{ID: "", Name: "empty", Language: "ru", SampleRate: 22050},
		{ID: "bad id", Name: "space", Language: "ru", SampleRate: 22050},
		{ID: "yar", Name: "Yar", Language: "ru", SampleRate: 22050},
		{ID: "YAR", Name: "duplicate", Language: "ru", SampleRate: 22050},
		{ID: "english", Name: "English", Language: "en-US", SampleRate: 22050},
		{ID: "zero-rate", Name: "Zero", Language: "ru", SampleRate: 0},
	}
	cat, err := buildCatalog(entries, nil, "/voices", config{DefaultPreset: "neutral"}, testLogger())
	if err != nil {
		t.Fatalf("buildCatalog: %v", err)
	}
	if len(cat.entries) != 2 {
		t.Fatalf("entries = %+v", cat.entries)
	}
	if e, _ := cat.find("zero-rate"); e.SampleRate != defaultSampleRate || e.Frontend != "" {
		t.Fatalf("zero sample rate default = %+v", e)
	}
	if e, ok := cat.find("yar"); !ok || e.ID == "" {
		t.Fatalf("yar entry = %+v, %v", e, ok)
	}
}

func TestBuildCatalogEmptyAndError(t *testing.T) {
	cat, err := buildCatalog(nil, nil, "/voices", config{DefaultPreset: "neutral"}, testLogger())
	if err != nil {
		t.Fatalf("buildCatalog(empty): %v", err)
	}
	if cat.issue == "" || !strings.Contains(cat.issue, "/voices") || !strings.Contains(cat.issue, "manifest.json") {
		t.Fatalf("empty issue = %q", cat.issue)
	}
	if cat.defaultVoice != "" || len(cat.voices) != 0 {
		t.Fatalf("empty catalog = %+v", cat)
	}
	cat, err = buildCatalog(nil, errors.New("no such directory"), "/missing", config{DefaultPreset: "neutral"}, testLogger())
	if err != nil {
		t.Fatalf("buildCatalog(list error): %v", err)
	}
	if !strings.Contains(cat.issue, "cannot read voice packs") || !strings.Contains(cat.issue, "no such directory") {
		t.Fatalf("list error issue = %q", cat.issue)
	}
}
