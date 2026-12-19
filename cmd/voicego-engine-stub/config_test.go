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
