package null_test

import (
	"testing"

	"voicego/internal/engine"
	// Imported for the init() side effect that registers the null engine.
	_ "voicego/plugins/speech/null"
)

func TestNullEngineRegistered(t *testing.T) {
	if _, ok := engine.Lookup("null"); !ok {
		t.Fatal("null engine not registered after package import")
	}
}

func TestNullEngineFactoryProducesExpectedShape(t *testing.T) {
	factory, ok := engine.Lookup("null")
	if !ok {
		t.Fatal("null engine not registered")
	}
	eng, err := factory(engine.EngineConfig{Name: "null"}, nil)
	if err != nil {
		t.Fatalf("factory error: %v", err)
	}
	if got := eng.Name(); got != "null" {
		t.Fatalf("Name=%q want %q", got, "null")
	}

	caps := eng.Capabilities()
	if caps.SharingMode != engine.SharingShared {
		t.Errorf("SharingMode=%d want SharingShared", caps.SharingMode)
	}
	if !caps.Reentrant {
		t.Error("Reentrant=false want true")
	}
	if caps.SampleRate != 22050 {
		t.Errorf("SampleRate=%d want 22050", caps.SampleRate)
	}
	if caps.Channels != 1 {
		t.Errorf("Channels=%d want 1", caps.Channels)
	}
	if caps.SampleFormat != engine.FormatS16LE {
		t.Errorf("SampleFormat=%d want FormatS16LE", caps.SampleFormat)
	}

	bounds := eng.ParamBounds()
	for tag, r := range map[string]engine.Range{"rate": bounds.Rate, "pitch": bounds.Pitch, "volume": bounds.Volume} {
		if r.Min != 0 || r.Max != 100 {
			t.Errorf("%s bounds=%+v want {0,100}", tag, r)
		}
	}
}

func TestNullEngineSynthesizeClosesImmediately(t *testing.T) {
	factory, _ := engine.Lookup("null")
	eng, err := factory(engine.EngineConfig{Name: "null"}, nil)
	if err != nil {
		t.Fatalf("factory error: %v", err)
	}
	ctx := t.Context()
	if err := eng.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	ch, err := eng.Synthesize(ctx, engine.SynthRequest{Text: "hello"})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}

	// Channel must be closed (and empty) immediately. Drain to be sure.
	chunkCount := 0
	for chunk := range ch {
		chunkCount++
		_ = chunk
	}
	if chunkCount != 0 {
		t.Fatalf("null engine emitted %d chunks; want 0", chunkCount)
	}
}

func TestNullEngineLanguagesAndVoices(t *testing.T) {
	factory, _ := engine.Lookup("null")
	eng, _ := factory(engine.EngineConfig{Name: "null"}, nil)
	ctx := t.Context()
	langs, err := eng.Languages(ctx)
	if err != nil {
		t.Fatalf("Languages: %v", err)
	}
	if len(langs) != 1 || langs[0] != "und" {
		t.Fatalf("Languages=%v want [und]", langs)
	}
	voices, err := eng.Voices(ctx, "")
	if err != nil {
		t.Fatalf("Voices: %v", err)
	}
	if len(voices) != 1 || voices[0].Name != "null" || voices[0].Language != "und" {
		t.Fatalf("Voices=%+v want [{null und  }]", voices)
	}
}

func TestNullEngineNormalizeIsIdentity(t *testing.T) {
	factory, _ := engine.Lookup("null")
	eng, _ := factory(engine.EngineConfig{Name: "null"}, nil)
	in := engine.SynthRequest{Text: "x", Voice: "null", Rate: 7, Pitch: 11, Volume: 13}
	if out := eng.Normalize(in); out != in {
		t.Fatalf("Normalize changed request: in=%+v out=%+v", in, out)
	}
}
