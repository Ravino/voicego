package main

import (
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func testEntries() []catalogEntry {
	return []catalogEntry{
		{ID: "lina", Name: "Lina", Language: "ru", SampleRate: 44000},
		{ID: "dan", Name: "Dan", Language: "ru", SampleRate: 44000},
	}
}

func TestBuildCatalog(t *testing.T) {
	cfg := config{VoicesDir: "/voices"}
	cat, err := buildCatalog(testEntries(), nil, cfg.VoicesDir, cfg, testLogger())
	if err != nil {
		t.Fatalf("buildCatalog: %v", err)
	}
	if cat.issue != "" {
		t.Fatalf("unexpected issue: %q", cat.issue)
	}
	if len(cat.entries) != 2 || len(cat.voices) != 2 {
		t.Fatalf("entries=%d voices=%d, want 2/2", len(cat.entries), len(cat.voices))
	}
	if cat.defaultVoice != "lina" {
		t.Fatalf("defaultVoice = %q, want lina", cat.defaultVoice)
	}
	if len(cat.languages) != 1 || cat.languages[0].Code != "ru" {
		t.Fatalf("languages = %+v", cat.languages)
	}
	byName := map[string]struct {
		gender string
		rate   uint32
	}{}
	for _, v := range cat.voices {
		byName[v.Name] = struct {
			gender string
			rate   uint32
		}{v.Gender, v.SampleRate}
	}
	if byName["lina"].gender != "female" || byName["dan"].gender != "male" {
		t.Fatalf("voices = %+v", cat.voices)
	}
	if byName["lina"].rate != 44000 || byName["dan"].rate != 44000 {
		t.Fatalf("rates = %+v", byName)
	}
	if entry, ok := cat.find("LINA"); !ok || entry.SampleRate != 44000 {
		t.Fatalf("case-insensitive find failed: %+v ok=%v", entry, ok)
	}
	if _, ok := cat.find("missing"); ok {
		t.Fatal("find(missing) succeeded")
	}
	if n := len(cat.listVoices("")); n != 2 {
		t.Fatalf("listVoices(\"\") = %d", n)
	}
	if n := len(cat.listVoices("ru")); n != 2 {
		t.Fatalf("listVoices(ru) = %d", n)
	}
	if n := len(cat.listVoices("en")); n != 0 {
		t.Fatalf("listVoices(en) = %d, want 0", n)
	}
}

func TestBuildCatalogDefaultSelection(t *testing.T) {
	cfg := config{VoicesDir: "/voices", DefaultVoice: "lina"}
	cat, err := buildCatalog(testEntries(), nil, cfg.VoicesDir, cfg, testLogger())
	if err != nil {
		t.Fatalf("buildCatalog: %v", err)
	}
	if cat.defaultVoice != "lina" {
		t.Fatalf("defaultVoice = %q", cat.defaultVoice)
	}

	// Unknown configured default fails init with actionable list.
	cfg.DefaultVoice = "missing"
	if _, err := buildCatalog(testEntries(), nil, cfg.VoicesDir, cfg, testLogger()); err == nil || !strings.Contains(err.Error(), "available: dan, lina") {
		t.Fatalf("buildCatalog unknown default = %v", err)
	}

	// Known preferred lina wins; dan is second; otherwise the first sorted
	// entry is default.
	cfg.DefaultVoice = ""
	entries := []catalogEntry{
		{ID: "zeta", Language: "ru", SampleRate: 44000},
		{ID: "alpha", Language: "ru", SampleRate: 44000},
		{ID: "dan", Language: "ru", SampleRate: 44000},
	}
	cat, err = buildCatalog(entries, nil, cfg.VoicesDir, cfg, testLogger())
	if err != nil {
		t.Fatalf("buildCatalog: %v", err)
	}
	if cat.defaultVoice != "dan" {
		t.Fatalf("defaultVoice = %q, want dan", cat.defaultVoice)
	}
	entries = []catalogEntry{
		{ID: "zeta", Language: "ru", SampleRate: 44000},
		{ID: "alpha", Language: "ru", SampleRate: 44000},
	}
	cat, err = buildCatalog(entries, nil, cfg.VoicesDir, cfg, testLogger())
	if err != nil {
		t.Fatalf("buildCatalog: %v", err)
	}
	if cat.defaultVoice != "alpha" {
		t.Fatalf("defaultVoice = %q, want alpha", cat.defaultVoice)
	}
}

func TestBuildCatalogEmptyAndUnreadable(t *testing.T) {
	cfg := config{VoicesDir: "/missing/voices"}
	cat, err := buildCatalog(nil, nil, cfg.VoicesDir, cfg, testLogger())
	if err != nil {
		t.Fatalf("buildCatalog empty dir: %v", err)
	}
	if cat.issue == "" || !strings.Contains(cat.issue, "/missing/voices") || !strings.Contains(cat.issue, ".lgp") {
		t.Fatalf("issue = %q", cat.issue)
	}
	if cat.defaultVoice != "" || len(cat.voices) != 0 {
		t.Fatalf("empty catalog leaked entries: %+v", cat)
	}

	cat, err = buildCatalog(nil, errors.New("permission denied"), cfg.VoicesDir, cfg, testLogger())
	if err != nil {
		t.Fatalf("buildCatalog list error: %v", err)
	}
	if !strings.Contains(cat.issue, "cannot read voice packs") || !strings.Contains(cat.issue, "permission denied") {
		t.Fatalf("issue = %q", cat.issue)
	}
}

func TestBuildCatalogSkipsInvalidEntries(t *testing.T) {
	entries := []catalogEntry{
		{ID: "bad id", Language: "ru", SampleRate: 44000},
		{ID: "english", Language: "en-US", SampleRate: 44000},
		{ID: "", Language: "ru", SampleRate: 44000},
		{ID: "dup", Name: "Dup", Language: "ru", SampleRate: 44000},
		{ID: "DUP", Name: "Dup2", Language: "ru", SampleRate: 44000},
		{ID: "good", Name: "", Language: "ru-RU", SampleRate: 0},
	}
	cfg := config{VoicesDir: "/voices"}
	cat, err := buildCatalog(entries, nil, cfg.VoicesDir, cfg, testLogger())
	if err != nil {
		t.Fatalf("buildCatalog: %v", err)
	}
	if len(cat.entries) != 2 {
		t.Fatalf("entries = %+v, want 2 (dup + good)", cat.entries)
	}
	if cat.entries[0].ID != "dup" || cat.entries[0].Language != "ru" {
		t.Fatalf("first entry = %+v", cat.entries[0])
	}
	if cat.entries[1].ID != "good" || cat.entries[1].Name != "good" || cat.entries[1].SampleRate != defaultSampleRate {
		t.Fatalf("second entry = %+v", cat.entries[1])
	}

	// Entries all skipped -> actionable empty issue.
	cat, err = buildCatalog([]catalogEntry{{ID: "english", Language: "en", SampleRate: 44000}}, nil, cfg.VoicesDir, cfg, testLogger())
	if err != nil {
		t.Fatalf("buildCatalog: %v", err)
	}
	if len(cat.entries) != 0 || cat.issue == "" {
		t.Fatalf("expected empty issue, got %+v", cat)
	}
}

func TestBuildCatalogVoiceTonesValidation(t *testing.T) {
	cfg := config{VoicesDir: "/voices", VoiceTones: map[string]float64{"unknown": 0.2}}
	if _, err := buildCatalog(testEntries(), nil, cfg.VoicesDir, cfg, testLogger()); err == nil || !strings.Contains(err.Error(), "voice_tones references unknown voice") {
		t.Fatalf("buildCatalog unknown voice tone = %v", err)
	}

	// Case-insensitive key is accepted when the catalog has packs.
	cfg = config{VoicesDir: "/voices", VoiceTones: map[string]float64{"LINA": 0.2}}
	if _, err := buildCatalog(testEntries(), nil, cfg.VoicesDir, cfg, testLogger()); err != nil {
		t.Fatalf("buildCatalog case-insensitive voice tone: %v", err)
	}

	// Empty catalog does not turn tone keys into a hard config failure.
	cfg = config{VoicesDir: "/voices", VoiceTones: map[string]float64{"lina": 0.2}}
	if _, err := buildCatalog(nil, nil, cfg.VoicesDir, cfg, testLogger()); err != nil {
		t.Fatalf("buildCatalog empty with tones: %v", err)
	}
}
