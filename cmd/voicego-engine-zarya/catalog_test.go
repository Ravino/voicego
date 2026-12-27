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
		{ID: "sonya", Name: "sonya", Language: "ru", SampleRate: 22050, Path: "/voices/sonya"},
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
	if len(cat.entries) != 1 || len(cat.voices) != 1 {
		t.Fatalf("entries=%d voices=%d, want 1/1", len(cat.entries), len(cat.voices))
	}
	if cat.defaultVoice != "sonya" {
		t.Fatalf("defaultVoice = %q, want sonya", cat.defaultVoice)
	}
	if cat.entries[0].Path != "/voices/sonya" {
		t.Fatalf("path = %q", cat.entries[0].Path)
	}
	if len(cat.languages) != 1 || cat.languages[0].Code != "ru" {
		t.Fatalf("languages = %+v", cat.languages)
	}
	if got := cat.voices[0]; got.Name != "sonya" || got.Language != "ru" || got.Gender != "female" || got.SampleRate != 22050 {
		t.Fatalf("voice = %+v", got)
	}
	if entry, ok := cat.find("SONYA"); !ok || entry.SampleRate != 22050 {
		t.Fatalf("case-insensitive find failed: %+v ok=%v", entry, ok)
	}
	if _, ok := cat.find("missing"); ok {
		t.Fatal("find(missing) succeeded")
	}
	if n := len(cat.listVoices("")); n != 1 {
		t.Fatalf("listVoices(\"\") = %d", n)
	}
	if n := len(cat.listVoices("ru")); n != 1 {
		t.Fatalf("listVoices(ru) = %d", n)
	}
	if n := len(cat.listVoices("en")); n != 0 {
		t.Fatalf("listVoices(en) = %d, want 0", n)
	}
}

func TestBuildCatalogDefaultSelection(t *testing.T) {
	cfg := config{VoicesDir: "/voices", DefaultVoice: "sonya"}
	cat, err := buildCatalog(testEntries(), nil, cfg.VoicesDir, cfg, testLogger())
	if err != nil {
		t.Fatalf("buildCatalog: %v", err)
	}
	if cat.defaultVoice != "sonya" {
		t.Fatalf("defaultVoice = %q", cat.defaultVoice)
	}

	// Unknown configured default fails init with actionable list.
	cfg.DefaultVoice = "missing"
	if _, err := buildCatalog(testEntries(), nil, cfg.VoicesDir, cfg, testLogger()); err == nil || !strings.Contains(err.Error(), "available: sonya") {
		t.Fatalf("buildCatalog unknown default = %v", err)
	}

	// Known preferred sonya wins; otherwise the first sorted entry is default.
	cfg.DefaultVoice = ""
	entries := []catalogEntry{
		{ID: "zeta", Language: "ru", SampleRate: 22050, Path: "/v/zeta"},
		{ID: "alpha", Language: "ru", SampleRate: 22050, Path: "/v/alpha"},
		{ID: "sonya", Language: "ru", SampleRate: 22050, Path: "/v/sonya"},
	}
	cat, err = buildCatalog(entries, nil, cfg.VoicesDir, cfg, testLogger())
	if err != nil {
		t.Fatalf("buildCatalog: %v", err)
	}
	if cat.defaultVoice != "sonya" {
		t.Fatalf("defaultVoice = %q, want sonya", cat.defaultVoice)
	}
	entries = []catalogEntry{
		{ID: "zeta", Language: "ru", SampleRate: 22050, Path: "/v/zeta"},
		{ID: "alpha", Language: "ru", SampleRate: 22050, Path: "/v/alpha"},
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
	if cat.issue == "" || !strings.Contains(cat.issue, "/missing/voices") || !strings.Contains(cat.issue, "sonya") {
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
		{ID: "bad id", Language: "ru", SampleRate: 22050, Path: "/v/a"},
		{ID: "english", Language: "en-US", SampleRate: 22050, Path: "/v/b"},
		{ID: "", Language: "ru", SampleRate: 22050, Path: "/v/c"},
		{ID: "dup", Name: "Dup", Language: "ru", SampleRate: 22050, Path: "/v/d1"},
		{ID: "DUP", Name: "Dup2", Language: "ru", SampleRate: 22050, Path: "/v/d2"},
		{ID: "good", Name: "", Language: "ru-RU", SampleRate: 0, Path: "/v/e"},
		{ID: "nopath", Language: "ru", SampleRate: 22050},
	}
	cfg := config{VoicesDir: "/voices"}
	cat, err := buildCatalog(entries, nil, cfg.VoicesDir, cfg, testLogger())
	if err != nil {
		t.Fatalf("buildCatalog: %v", err)
	}
	if len(cat.entries) != 2 {
		t.Fatalf("entries = %+v, want 2 (dup + good)", cat.entries)
	}
	if cat.entries[0].ID != "DUP" || cat.entries[0].Language != "ru" {
		t.Fatalf("first entry = %+v", cat.entries[0])
	}
	if cat.entries[1].ID != "good" || cat.entries[1].Name != "good" || cat.entries[1].SampleRate != defaultSampleRate {
		t.Fatalf("second entry = %+v", cat.entries[1])
	}

	// Entries all skipped -> actionable empty issue.
	cat, err = buildCatalog([]catalogEntry{{ID: "english", Language: "en", SampleRate: 22050, Path: "/v/e"}}, nil, cfg.VoicesDir, cfg, testLogger())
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
	cfg = config{VoicesDir: "/voices", VoiceTones: map[string]float64{"SONYA": 0.2}}
	if _, err := buildCatalog(testEntries(), nil, cfg.VoicesDir, cfg, testLogger()); err != nil {
		t.Fatalf("buildCatalog case-insensitive voice tone: %v", err)
	}

	// Empty catalog does not turn tone keys into a hard config failure.
	cfg = config{VoicesDir: "/voices", VoiceTones: map[string]float64{"sonya": 0.2}}
	if _, err := buildCatalog(nil, nil, cfg.VoicesDir, cfg, testLogger()); err != nil {
		t.Fatalf("buildCatalog empty with tones: %v", err)
	}
}
