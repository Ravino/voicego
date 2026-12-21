package main

import (
	"testing"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
)

func TestConfigDefaults(t *testing.T) {
	// Empty path → all defaults (the trivial silence case).
	p, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig(\"\"): %v", err)
	}
	if p.mode != modeSilence {
		t.Errorf("default mode = %q, want silence", p.mode)
	}
	if p.sampleRate != 22050 {
		t.Errorf("default sample_rate = %d, want 22050", p.sampleRate)
	}
	if p.channels != 1 {
		t.Errorf("default channels = %d, want 1", p.channels)
	}
	if p.format != enginev1.PCMFormat_PCM_S16LE {
		t.Errorf("default format = %v, want S16LE", p.format)
	}
	if !p.reentrant || !p.supportsCancel {
		t.Errorf("default caps should be reentrant+supportsCancel true")
	}
	if !p.supportsIndexMarks || p.supportsSsml || !p.supportsProgress {
		t.Errorf("default caps = indexMarks:%v ssml:%v progress:%v, want true/false/true",
			p.supportsIndexMarks, p.supportsSsml, p.supportsProgress)
	}
	if p.supportsPunctuation || p.supportsCapLetRecogn || p.supportsPitchRange ||
		p.supportsVoiceType || p.supportsSpelling {
		t.Errorf("default advisory/param caps should be false: %+v", p)
	}
	if p.defaultPunctuation != "none" {
		t.Errorf("default punctuation = %q, want none", p.defaultPunctuation)
	}
	if p.protoMajor != enginev1.ProtocolVersion {
		t.Errorf("default protoMajor = %d, want %d", p.protoMajor, enginev1.ProtocolVersion)
	}
}

func TestConfigParseAll(t *testing.T) {
	c := Config{
		Mode:            "slow_synth",
		FirstChunkDelay: "250ms",
		SampleRate:      24000,
		Format:          "f32le",
		EmitMarks:       true,
		Marks:           []string{"m1@100ms", "m2@1s"},
		IgnoreCancel:    true,
		ProtocolMinor:   3,
		Name:            "myengine",
		StartMarker:     "/tmp/slow.marker",
		Punctuation:     "most",
	}
	p, err := c.normalize()
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if p.firstChunkDelay != 250*time.Millisecond {
		t.Errorf("firstChunkDelay = %v", p.firstChunkDelay)
	}
	if p.format != enginev1.PCMFormat_PCM_F32LE {
		t.Errorf("format = %v, want F32LE", p.format)
	}
	if len(p.marks) != 2 || p.marks[0].name != "m1" || p.marks[0].offset != 100*time.Millisecond {
		t.Errorf("marks = %+v", p.marks)
	}
	if !p.ignoreCancel {
		t.Error("ignoreCancel should be true")
	}
	if p.protoMinor != 3 {
		t.Errorf("protoMinor = %d, want 3", p.protoMinor)
	}
	if p.name != "myengine" {
		t.Errorf("name = %q, want myengine", p.name)
	}
	if p.startMarker != "/tmp/slow.marker" {
		t.Errorf("startMarker = %q, want /tmp/slow.marker", p.startMarker)
	}
	if p.defaultPunctuation != "most" {
		t.Errorf("defaultPunctuation = %q, want most", p.defaultPunctuation)
	}
}

func boolPtr(b bool) *bool { return &b }

func TestConfigCapabilityKnobs(t *testing.T) {
	c := Config{
		Reentrant:            boolPtr(false),
		SupportsCancel:       boolPtr(false),
		SupportsIndexMarks:   boolPtr(false),
		SupportsSsml:         boolPtr(true),
		SupportsProgress:     boolPtr(false),
		SupportsPunctuation:  boolPtr(true),
		SupportsCapLetRecogn: boolPtr(true),
		SupportsPitchRange:   boolPtr(true),
		SupportsVoiceType:    boolPtr(true),
		SupportsSpelling:     boolPtr(true),
	}
	p, err := c.normalize()
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if p.reentrant || p.supportsCancel || p.supportsIndexMarks || !p.supportsSsml ||
		p.supportsProgress || !p.supportsPunctuation || !p.supportsCapLetRecogn ||
		!p.supportsPitchRange || !p.supportsVoiceType || !p.supportsSpelling {
		t.Errorf("capability knobs not applied: %+v", p)
	}

	// reentrant_synthesis alias works and explicit reentrant wins.
	p2, err := (Config{ReentrantSynthesis: boolPtr(false)}).normalize()
	if err != nil {
		t.Fatalf("normalize alias: %v", err)
	}
	if p2.reentrant {
		t.Error("reentrant_synthesis=false did not disable reentrant")
	}
	p3, err := (Config{Reentrant: boolPtr(true), ReentrantSynthesis: boolPtr(false)}).normalize()
	if err != nil {
		t.Fatalf("normalize both: %v", err)
	}
	if !p3.reentrant {
		t.Error("reentrant should take precedence over reentrant_synthesis alias")
	}
}

func TestConfigPunctuationTokens(t *testing.T) {
	for _, tok := range []string{"none", "some", "most", "all"} {
		p, err := (Config{Punctuation: tok}).normalize()
		if err != nil {
			t.Fatalf("normalize(%q): %v", tok, err)
		}
		if p.defaultPunctuation != tok {
			t.Errorf("defaultPunctuation = %q, want %q", p.defaultPunctuation, tok)
		}
	}
	if _, err := (Config{Punctuation: "loud"}).normalize(); err == nil {
		t.Error("unknown punctuation should error")
	}
}

func TestConfigBadFormat(t *testing.T) {
	if _, err := (Config{Format: "mp3"}).normalize(); err == nil {
		t.Error("unknown format should error")
	}
}

func TestConfigBadMark(t *testing.T) {
	if _, err := (Config{EmitMarks: true, Marks: []string{"noatsign"}}).normalize(); err == nil {
		t.Error("malformed mark should error")
	}
}
