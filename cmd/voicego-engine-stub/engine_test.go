package main

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	enginev1 "voicego/pkg/api/engine/v1"
	"voicego/pkg/sdk/engine/enginetest"
)

func TestStubEngineInfoReportsConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stub.toml")
	const body = `punctuation = "all"
supports_cancel = false
supports_index_marks = false
supports_ssml = true
supports_progress = false
supports_punctuation = true
supports_cap_let_recogn = true
supports_pitch_range = true
supports_voice_type = true
supports_spelling = true
reentrant_synthesis = false
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	e := newStubEngine(cfg, slog.New(slog.DiscardHandler))
	info, err := e.Info(context.Background())
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if got := info.GetDefaultPunctuation(); got != "all" {
		t.Errorf("default_punctuation = %q, want all", got)
	}
	caps := info.GetCaps()
	if caps.GetSupportsCancel() || caps.GetSupportsIndexMarks() || !caps.GetSupportsSsml() ||
		caps.GetSupportsProgress() || !caps.GetSupportsPunctuation() ||
		!caps.GetSupportsCapLetRecogn() || !caps.GetSupportsPitchRange() ||
		!caps.GetSupportsVoiceType() || !caps.GetSupportsSpelling() ||
		caps.GetReentrantSynthesis() {
		t.Errorf("reported caps do not match config: %+v", caps)
	}
}

func TestStubEngineConformance(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		cfg, err := loadConfig("")
		if err != nil {
			t.Fatalf("loadConfig: %v", err)
		}
		enginetest.CheckEngine(t, newStubEngine(cfg, slog.New(slog.DiscardHandler)))
	})
	t.Run("configured capabilities", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "stub.toml")
		const body = `punctuation = "most"
supports_ssml = true
supports_spelling = true
supports_punctuation = true
`
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := loadConfig(path)
		if err != nil {
			t.Fatalf("loadConfig: %v", err)
		}
		enginetest.CheckEngine(t, newStubEngine(cfg, slog.New(slog.DiscardHandler)))
	})
}

func TestStubCancelUnknownAndFinished(t *testing.T) {
	cfg, err := loadConfig("")
	if err != nil {
		t.Fatal(err)
	}
	e := newStubEngine(cfg, slog.New(slog.DiscardHandler))
	accepted, err := e.Cancel(context.Background(), "")
	if err != nil || accepted {
		t.Errorf(`Cancel("") = (%v, %v), want (false, nil)`, accepted, err)
	}
	accepted, err = e.Cancel(context.Background(), "not-active")
	if err != nil || accepted {
		t.Errorf(`Cancel("not-active") = (%v, %v), want (false, nil)`, accepted, err)
	}
	// A synthesised utterance is active during Synthesize (Cancel accepts it)
	// and finished after (Cancel rejects it).
	req := &enginev1.SynthRequest{Text: "hi", UtteranceId: "u-active"}
	sink := &cancelCheckingSink{eng: e, id: "u-active"}
	if err := e.Synthesize(context.Background(), req, sink); err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if !sink.accepted || sink.err != nil {
		t.Errorf("in-flight Cancel = (%v, %v), want (true, nil)", sink.accepted, sink.err)
	}
	accepted, err = e.Cancel(context.Background(), "u-active")
	if err != nil || accepted {
		t.Errorf(`Cancel("u-active") after finish = (%v, %v), want (false, nil)`, accepted, err)
	}
}

type cancelCheckingSink struct {
	eng      *stubEngine
	id       string
	accepted bool
	err      error
}

func (s *cancelCheckingSink) WritePCM([]byte, uint32, uint32, enginev1.PCMFormat) error {
	s.accepted, s.err = s.eng.Cancel(context.Background(), s.id)
	return nil
}
func (s *cancelCheckingSink) Mark(string) error     { return nil }
func (s *cancelCheckingSink) Progress(uint32) error { return nil }
