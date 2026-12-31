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
		{ID: "diktor", Name: "Диктор", Language: "ru", SampleRate: 22050, Version: "1.0.0", Path: "/voices/full", Aliases: []string{"диктор", "dictor"}, Default: true, Preset: "allophon", Timbre: 1},
		{ID: "petrovich", Name: "Петрович", Language: "ru", SampleRate: 22050, Version: "1.0.0", Path: "/voices/full", Aliases: []string{"петрович"}, Preset: "builtin", Timbre: 2},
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
	if len(cat.entries) != 2 || len(cat.voices) != 2 || len(cat.languages) != 1 {
		t.Fatalf("entries=%d voices=%d languages=%d", len(cat.entries), len(cat.voices), len(cat.languages))
	}
	if cat.defaultVoice != "diktor" {
		t.Fatalf("defaultVoice = %q", cat.defaultVoice)
	}
	if cat.voices[0].GetName() != "diktor" || cat.voices[0].GetLanguage() != "ru" || cat.voices[0].GetSampleRate() != 22050 {
		t.Fatalf("voice = %+v", cat.voices[0])
	}
	if entry, ok := cat.find("DIKTOR"); !ok || entry.Path != "/voices/full" {
		t.Fatalf("case-insensitive find = %+v, %v", entry, ok)
	}
	if entry, ok := cat.find("диктор"); !ok || entry.ID != "diktor" {
		t.Fatalf("alias find = %+v, %v", entry, ok)
	}
	if entry, ok := cat.find("Петрович"); !ok || entry.ID != "petrovich" {
		t.Fatalf("display-name alias find = %+v, %v", entry, ok)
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
	cfg := config{VoicesDir: "/voices", DefaultVoice: "missing"}
	if _, err := buildCatalog(testEntries(), nil, cfg.VoicesDir, cfg, testLogger()); err == nil || !strings.Contains(err.Error(), "available: diktor, petrovich") {
		t.Fatalf("unknown default = %v", err)
	}
	cfg.DefaultVoice = ""
	entries := []catalogEntry{
		{ID: "zeta", Language: "ru", SampleRate: 22050, Path: "/v/zeta"},
		{ID: "alpha", Language: "ru", SampleRate: 22050, Path: "/v/alpha"},
		{ID: "diktor", Language: "ru", SampleRate: 22050, Path: "/v/diktor"},
	}
	cat, err := buildCatalog(entries, nil, cfg.VoicesDir, cfg, testLogger())
	if err != nil {
		t.Fatalf("buildCatalog: %v", err)
	}
	if cat.defaultVoice != "diktor" {
		t.Fatalf("defaultVoice = %q, want diktor", cat.defaultVoice)
	}
	entries = []catalogEntry{
		{ID: "zeta", Language: "ru", SampleRate: 22050, Path: "/v/zeta"},
		{ID: "alpha", Language: "ru", SampleRate: 22050, Path: "/v/alpha", Default: true},
	}
	cat, err = buildCatalog(entries, nil, cfg.VoicesDir, cfg, testLogger())
	if err != nil {
		t.Fatalf("buildCatalog: %v", err)
	}
	if cat.defaultVoice != "alpha" {
		t.Fatalf("defaultVoice = %q, want alpha", cat.defaultVoice)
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
		t.Fatalf("buildCatalog: %v", err)
	}
	if cat.issue == "" || !strings.Contains(cat.issue, "/missing/voices") || !strings.Contains(cat.issue, "Tremola") {
		t.Fatalf("issue = %q", cat.issue)
	}
	cat, err = buildCatalog(nil, errors.New("permission denied"), cfg.VoicesDir, cfg, testLogger())
	if err != nil {
		t.Fatalf("buildCatalog err: %v", err)
	}
	if !strings.Contains(cat.issue, "cannot read Tremola voice pack") || !strings.Contains(cat.issue, "permission denied") {
		t.Fatalf("issue = %q", cat.issue)
	}
}

func TestBuildCatalogSkipsInvalidEntries(t *testing.T) {
	entries := []catalogEntry{
		{ID: "bad id", Language: "ru", SampleRate: 22050, Path: "/v/a"},
		{ID: "german", Language: "de-DE", SampleRate: 22050, Path: "/v/b"},
		{ID: "", Language: "ru", SampleRate: 22050, Path: "/v/c"},
		{ID: "dup", Name: "Dup", Language: "ru", SampleRate: 22050, Path: "/v/d1"},
		{ID: "DUP", Name: "Dup2", Language: "ru", SampleRate: 22050, Path: "/v/d2"},
		{ID: "good", Name: "", Language: "ru", SampleRate: 0, Path: "/v/e"},
		{ID: "nopath", Language: "ru", SampleRate: 22050},
	}
	cfg := config{VoicesDir: "/voices"}
	cat, err := buildCatalog(entries, nil, cfg.VoicesDir, cfg, testLogger())
	if err != nil {
		t.Fatalf("buildCatalog: %v", err)
	}
	if len(cat.entries) != 2 {
		t.Fatalf("entries = %+v, want 2", cat.entries)
	}
	if cat.entries[0].ID != "DUP" || cat.entries[1].ID != "good" ||
		cat.entries[1].Name != "good" || cat.entries[1].SampleRate != defaultSampleRate {
		t.Fatalf("entries = %+v", cat.entries)
	}
}
