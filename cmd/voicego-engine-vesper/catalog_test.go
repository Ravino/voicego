package main

import (
	"errors"
	"strings"
	"testing"
)

func testEntries() []catalogEntry {
	return []catalogEntry{
		{ID: "mark", Name: "Mark", Language: "ru", SampleRate: 22050, Format: "vspk1", Path: "mark.vspk"},
		{ID: "taya", Name: "Taya", Language: "ru", SampleRate: 22050, Format: "vspk1", Path: "taya.vspk"},
	}
}

func TestBuildCatalogDefaultsAndGender(t *testing.T) {
	cat, err := buildCatalog(testEntries(), nil, "/voices", config{}, testLogger())
	if err != nil {
		t.Fatalf("buildCatalog: %v", err)
	}
	if cat.issue != "" || cat.defaultVoice != "mark" {
		t.Fatalf("issue=%q default=%q", cat.issue, cat.defaultVoice)
	}
	if len(cat.voices) != 2 || len(cat.entries) != 2 {
		t.Fatalf("voices=%d entries=%d", len(cat.voices), len(cat.entries))
	}
	// Entries are sorted by id: mark, taya.
	if cat.voices[0].GetName() != "mark" || cat.voices[0].GetGender() != "male" || cat.voices[0].GetSampleRate() != 22050 {
		t.Fatalf("voice[0] = %+v", cat.voices[0])
	}
	if cat.voices[1].GetName() != "taya" || cat.voices[1].GetGender() != "female" || cat.voices[1].GetLanguage() != "ru" {
		t.Fatalf("voice[1] = %+v", cat.voices[1])
	}
	if got := cat.listVoices("en"); len(got) != 0 {
		t.Fatalf("listVoices(en) = %d", len(got))
	}
	if got := cat.listVoices("ru"); len(got) != 2 {
		t.Fatalf("listVoices(ru) = %d", len(got))
	}
	if _, ok := cat.find("MARK"); !ok {
		t.Fatal("find did not match case-insensitively")
	}
}

func TestBuildCatalogDefaultPreferenceAndConfig(t *testing.T) {
	entries := []catalogEntry{
		{ID: "custom", Name: "Custom", Language: "ru", SampleRate: 22050},
		{ID: "taya", Name: "Taya", Language: "ru", SampleRate: 22050},
	}
	cat, err := buildCatalog(entries, nil, "/voices", config{}, testLogger())
	if err != nil {
		t.Fatalf("buildCatalog: %v", err)
	}
	if cat.defaultVoice != "taya" {
		t.Fatalf("default = %q, want taya when mark is absent", cat.defaultVoice)
	}
	cat, err = buildCatalog(entries, nil, "/voices", config{DefaultVoice: "CUSTOM"}, testLogger())
	if err != nil {
		t.Fatalf("buildCatalog(configured): %v", err)
	}
	if cat.defaultVoice != "custom" {
		t.Fatalf("configured default = %q", cat.defaultVoice)
	}
	if _, err := buildCatalog(entries, nil, "/voices", config{DefaultVoice: "missing"}, testLogger()); err == nil || !strings.Contains(err.Error(), "not installed") {
		t.Fatalf("unknown default_voice err = %v", err)
	}
}

func TestBuildCatalogSkipsInvalidEntries(t *testing.T) {
	entries := []catalogEntry{
		{ID: "", Name: "empty", Language: "ru", SampleRate: 22050},
		{ID: "bad id", Name: "space", Language: "ru", SampleRate: 22050},
		{ID: "mark", Name: "Mark", Language: "ru", SampleRate: 22050},
		{ID: "MARK", Name: "duplicate", Language: "ru", SampleRate: 22050},
		{ID: "english", Name: "English", Language: "en-US", SampleRate: 22050},
		{ID: "zero-rate", Name: "Zero", Language: "ru", SampleRate: 0},
	}
	cat, err := buildCatalog(entries, nil, "/voices", config{}, testLogger())
	if err != nil {
		t.Fatalf("buildCatalog: %v", err)
	}
	if len(cat.entries) != 2 {
		t.Fatalf("entries = %+v", cat.entries)
	}
	if e, _ := cat.find("zero-rate"); e.SampleRate != defaultSampleRate {
		t.Fatalf("zero sample rate default = %d", e.SampleRate)
	}
}

func TestBuildCatalogEmptyAndError(t *testing.T) {
	cat, err := buildCatalog(nil, nil, "/voices", config{}, testLogger())
	if err != nil {
		t.Fatalf("buildCatalog(empty): %v", err)
	}
	if cat.issue == "" || !strings.Contains(cat.issue, "/voices") || !strings.Contains(cat.issue, ".vspk") {
		t.Fatalf("empty issue = %q", cat.issue)
	}
	if cat.defaultVoice != "" || len(cat.voices) != 0 {
		t.Fatalf("empty catalog = %+v", cat)
	}
	cat, err = buildCatalog(nil, errors.New("no such directory"), "/missing", config{}, testLogger())
	if err != nil {
		t.Fatalf("buildCatalog(list error): %v", err)
	}
	if !strings.Contains(cat.issue, "cannot read voice banks") || !strings.Contains(cat.issue, "no such directory") {
		t.Fatalf("list error issue = %q", cat.issue)
	}
}
