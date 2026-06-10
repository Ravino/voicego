package null_test

import (
	"errors"
	"testing"

	"voicego/internal/engine"
	"voicego/internal/sink"
	outnull "voicego/plugins/output/null"
)

func TestNullSinkRegistered(t *testing.T) {
	p, ok := sink.Lookup("null")
	if !ok {
		t.Fatal("null sink not registered after package import")
	}
	if p.Name() != "null" {
		t.Fatalf("Name=%q want null", p.Name())
	}
}

func TestNullSinkOpenAcceptsSupportedFormats(t *testing.T) {
	p, _ := sink.Lookup("null")
	ctx := t.Context()
	for _, f := range []engine.SampleFormat{engine.FormatS16LE, engine.FormatF32LE} {
		pcm := sink.PCMFormat{
			SampleRate:   22050,
			Channels:     1,
			SampleFormat: f,
		}
		s, achieved, err := p.Open(ctx, sink.OutputConfig{Name: "null"}, pcm)
		if err != nil {
			t.Fatalf("Open(format=%d): %v", f, err)
		}
		// Per DESIGN_PHASE2.md §1.4 the null sink mirrors the requested
		// format verbatim (no real backend to negotiate with).
		if achieved.SampleRate != pcm.SampleRate {
			t.Errorf("AchievedParams.SampleRate=%d want %d", achieved.SampleRate, pcm.SampleRate)
		}
		if achieved.Channels != pcm.Channels {
			t.Errorf("AchievedParams.Channels=%d want %d", achieved.Channels, pcm.Channels)
		}
		if achieved.BackendResample {
			t.Errorf("AchievedParams.BackendResample=true want false")
		}
		if achieved.PeriodFrames != 0 {
			t.Errorf("AchievedParams.PeriodFrames=%d want 0 (null sink has no period)", achieved.PeriodFrames)
		}
		if achieved.BufferFrames != 0 {
			t.Errorf("AchievedParams.BufferFrames=%d want 0 (null sink has no buffer)", achieved.BufferFrames)
		}
		if err := s.Write(ctx, engine.AudioChunk{PCM: []byte{1, 2, 3, 4}}); err != nil {
			t.Errorf("Write: %v", err)
		}
		if err := s.Drain(ctx); err != nil {
			t.Errorf("Drain: %v", err)
		}
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
		// Close is idempotent.
		if err := s.Close(); err != nil {
			t.Errorf("Close (second call): %v", err)
		}
	}
}

func TestNullSinkOpenRejectsUnknownFormat(t *testing.T) {
	p, _ := sink.Lookup("null")
	// Pick a value outside the defined enum range.
	bogus := engine.SampleFormat(255)
	_, _, err := p.Open(t.Context(), sink.OutputConfig{Name: "null"}, sink.PCMFormat{
		SampleRate:   22050,
		Channels:     1,
		SampleFormat: bogus,
	})
	if err == nil {
		t.Fatal("Open with unsupported format returned nil error")
	}
	if !errors.Is(err, outnull.ErrUnsupportedFormat) {
		t.Fatalf("err=%v does not wrap ErrUnsupportedFormat", err)
	}
}
