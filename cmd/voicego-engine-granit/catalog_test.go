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
		{ID: "miron16", Name: "Granit (16k)", Language: "ru", SampleRate: 16000},
		{ID: "miron16ct", Name: "Miron (CT 16k)", Language: "ru", SampleRate: 16000},
		{ID: "miron11", Name: "Granit (11k)", Language: "ru", SampleRate: 11025},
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
	if len(cat.entries) != 3 || len(cat.voices) != 3 {
		t.Fatalf("entries=%d voices=%d, want 3/3", len(cat.entries), len(cat.voices))
	}
	// Sorted by id.
	if cat.entitiesIDs() != "miron11,miron16,miron16ct" {
		t.Fatalf("order = %s", cat.entitiesIDs())
	}
	if cat.defaultVoice != "miron16ct" {
		t.Fatalf("defaultVoice = %q, want miron16ct", cat.defaultVoice)
	}
	if len(cat.languages) != 1 || cat.languages[0].Code != "ru" {
		t.Fatalf("languages = %+v", cat.languages)
	}
	if got := cat.voices[2]; got.Name != "miron16ct" || got.Language != "ru" || got.Gender != "male" || got.SampleRate != 16000 {
		t.Fatalf("voice = %+v", got)
	}
	if got := cat.voices[0]; got.Name != "miron11" || got.SampleRate != 11025 {
		t.Fatalf("voice[0] = %+v", got)
	}
	if entry, ok := cat.find("MIRON16CT"); !ok || entry.SampleRate != 16000 {
		t.Fatalf("case-insensitive find failed: %+v ok=%v", entry, ok)
	}
	if _, ok := cat.find("missing"); ok {
		t.Fatal("find(missing) succeeded")
	}
	if n := len(cat.listVoices("")); n != 3 {
		t.Fatalf("listVoices(\"\") = %d", n)
	}
	if n := len(cat.listVoices("ru")); n != 3 {
		t.Fatalf("listVoices(ru) = %d", n)
	}
	if n := len(cat.listVoices("en")); n != 0 {
		t.Fatalf("listVoices(en) = %d, want 0", n)
	}
}

func (c *catalog) entitiesIDs() string {
	ids := make([]string, 0, len(c.entries))
	for _, e := range c.entries {
		ids = append(ids, e.ID)
	}
	return strings.Join(ids, ",")
}

func TestBuildCatalogDefaultSelection(t *testing.T) {
	cfg := config{VoicesDir: "/voices", DefaultVoice: "miron11"}
	cat, err := buildCatalog(testEntries(), nil, cfg.VoicesDir, cfg, testLogger())
	if err != nil {
		t.Fatalf("buildCatalog: %v", err)
	}
	if cat.defaultVoice != "miron11" {
		t.Fatalf("defaultVoice = %q", cat.defaultVoice)
	}

	// Unknown configured default fails init with actionable list.
	cfg.DefaultVoice = "missing"
	if _, err := buildCatalog(testEntries(), nil, cfg.VoicesDir, cfg, testLogger()); err == nil || !strings.Contains(err.Error(), "available: miron11, miron16, miron16ct") {
		t.Fatalf("buildCatalog unknown default = %v", err)
	}

	// Without known preferred ids, the first sorted entry is the default.
	cfg.DefaultVoice = ""
	entries := []catalogEntry{
		{ID: "zeta", Language: "ru", SampleRate: 16000},
		{ID: "alpha", Language: "ru", SampleRate: 16000},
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
	if cat.issue == "" || !strings.Contains(cat.issue, "/missing/voices") || !strings.Contains(cat.issue, "miron16ct") {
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
		{ID: "bad id", Language: "ru", SampleRate: 16000},
		{ID: "english", Language: "en-US", SampleRate: 16000},
		{ID: "", Language: "ru", SampleRate: 16000},
		{ID: "dup", Name: "Dup", Language: "ru", SampleRate: 16000},
		{ID: "DUP", Name: "Dup2", Language: "ru", SampleRate: 16000},
		{ID: "good", Name: "", Language: "ru-RU", SampleRate: 16000},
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
	if cat.entries[1].ID != "good" || cat.entries[1].Name != "good" {
		t.Fatalf("second entry = %+v", cat.entries[1])
	}

	// Entries all skipped -> actionable empty issue.
	cat, err = buildCatalog([]catalogEntry{{ID: "english", Language: "en", SampleRate: 16000}}, nil, cfg.VoicesDir, cfg, testLogger())
	if err != nil {
		t.Fatalf("buildCatalog: %v", err)
	}
	if len(cat.entries) != 0 || cat.issue == "" {
		t.Fatalf("expected empty issue, got %+v", cat)
	}
}

func TestBuildCatalogVoicePresetsValidation(t *testing.T) {
	cfg := config{VoicesDir: "/voices", VoicePresets: map[string]string{"unknown": "warm"}}
	if _, err := buildCatalog(testEntries(), nil, cfg.VoicesDir, cfg, testLogger()); err == nil || !strings.Contains(err.Error(), "voice_presets references unknown voice") {
		t.Fatalf("buildCatalog unknown voice preset = %v", err)
	}

	// Case-insensitive key is accepted when the catalog has packs.
	cfg = config{VoicesDir: "/voices", VoicePresets: map[string]string{"MIRON16CT": "open"}}
	if _, err := buildCatalog(testEntries(), nil, cfg.VoicesDir, cfg, testLogger()); err != nil {
		t.Fatalf("buildCatalog case-insensitive voice preset: %v", err)
	}

	// Empty catalog does not turn preset keys into a hard config failure.
	cfg = config{VoicesDir: "/voices", VoicePresets: map[string]string{"miron16ct": "open"}}
	if _, err := buildCatalog(nil, nil, cfg.VoicesDir, cfg, testLogger()); err != nil {
		t.Fatalf("buildCatalog empty with presets: %v", err)
	}
}
