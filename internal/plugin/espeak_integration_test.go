package enginehost

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
)

// This file is the Phase-4.9 integration gate for the CLASSIC espeak plugin: it
// builds cmd/voicego-engine-espeak with the STUB backend (so CI works without
// libespeak), spawns it through the real supervisor + go-plugin, and drives the
// full RPC set end-to-end over real gRPC. It mirrors the 4.7 espeak-ng / 4.8
// rhvoice integration tests but exercises the THIRD real engine binary — and
// confirms the classic catalogue shape (en → "default", ru → "russian").

var (
	espeakBuildOnce sync.Once
	espeakBuildPath string
	espeakBuildErr  error
)

// buildEspeak compiles cmd/voicego-engine-espeak (default/stub backend) once per
// test binary run.
func buildEspeak(t testing.TB) string {
	t.Helper()
	espeakBuildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "voicego-engine-espeak-bin-")
		if err != nil {
			espeakBuildErr = err
			return
		}
		out := filepath.Join(dir, "voicego-engine-espeak")
		cmd := exec.Command("go", "build", "-o", out, "./cmd/voicego-engine-espeak")
		cmd.Dir = moduleRoot(t)
		if b, berr := cmd.CombinedOutput(); berr != nil {
			espeakBuildErr = &buildError{out: string(b), err: berr}
			return
		}
		espeakBuildPath = out
	})
	if espeakBuildErr != nil {
		t.Fatalf("building classic espeak engine: %v", espeakBuildErr)
	}
	return espeakBuildPath
}

// espeakDir lays the built plugin into a fresh temp dir under
// "voicego-engine-espeak" so Discover picks it up by name "espeak".
func espeakDir(t *testing.T) string {
	t.Helper()
	src := buildEspeak(t)
	dir := t.TempDir()
	linkOrCopy(t, src, filepath.Join(dir, "voicego-engine-espeak"))
	return dir
}

// writeEspeakConfig writes a plugin TOML and returns its path.
func writeEspeakConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "espeak.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write espeak config: %v", err)
	}
	return path
}

func TestEspeak_SpawnCatalogAndControlPlane(t *testing.T) {
	t.Parallel()
	dir := espeakDir(t)
	cfgPath := writeEspeakConfig(t, `default_voice = "default"
default_language = "en"`)
	s := newSupervisorForTest(t, dir, cfgPath, []EngineSpec{
		{Name: "espeak", Load: LoadEager, ConfigPath: cfgPath},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}

	st, ok := s.State("espeak")
	if !ok || st != StateReady {
		t.Fatalf("want READY, got %s (ok=%v)", st, ok)
	}

	client, err := s.EnsureReady(ctx, "espeak")
	if err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}

	info, err := client.GetInfo(ctx)
	if err != nil {
		t.Fatalf("GetInfo: %v", err)
	}
	if info.GetName() != "espeak" {
		t.Errorf("EngineInfo.name = %q, want espeak", info.GetName())
	}
	if info.GetCaps().GetReentrantSynthesis() {
		t.Error("classic espeak must be Reentrant=false")
	}
	if info.GetProtocolVersion() != enginev1.ProtocolVersion {
		t.Errorf("protocol_version = %d, want %d", info.GetProtocolVersion(), enginev1.ProtocolVersion)
	}

	langs, err := client.ListLanguages(ctx)
	if err != nil || len(langs) == 0 {
		t.Fatalf("ListLanguages: langs=%d err=%v", len(langs), err)
	}
	voices, err := client.ListVoices(ctx, "en")
	if err != nil || len(voices) == 0 {
		t.Fatalf("ListVoices(en): voices=%d err=%v", len(voices), err)
	}
	// Voice name must be the internal id ("default"), not the wire code ("en").
	for _, v := range voices {
		if v.GetName() == "en" {
			t.Errorf("voice name should be an internal id, not the wire code %q", v.GetName())
		}
	}

	// Validate: known classic voice valid; unknown invalid.
	if r, err := client.Validate(ctx, "default", "en"); err != nil || !r.GetValid() {
		t.Fatalf("Validate(default,en) = %v err=%v", r, err)
	}
	if r, err := client.Validate(ctx, "russian", "ru"); err != nil || !r.GetValid() {
		t.Fatalf("Validate(russian,ru) = %v err=%v", r, err)
	}
	if r, err := client.Validate(ctx, "nonesuch", "en"); err != nil || r.GetValid() {
		t.Fatalf("Validate(nonesuch,en) should be invalid, got %v err=%v", r, err)
	}
}

func TestEspeak_SynthesizeStream(t *testing.T) {
	t.Parallel()
	dir := espeakDir(t)
	cfgPath := writeEspeakConfig(t, `default_voice = "default"`)
	s := newSupervisorForTest(t, dir, cfgPath, []EngineSpec{
		{Name: "espeak", Load: LoadEager, ConfigPath: cfgPath},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	client, err := s.EnsureReady(ctx, "espeak")
	if err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}

	st, err := client.Synthesize(ctx, &enginev1.SynthRequest{
		Text:        "hello from classic espeak",
		Voice:       "default",
		UtteranceId: "esp-1",
	})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}

	var chunks, pcm int
	var firstRate uint32
	for {
		c, e := st.Recv()
		if e != nil {
			if errors.Is(e, io.EOF) {
				break
			}
			t.Fatalf("Recv: %v", e)
		}
		chunks++
		if len(c.GetPcm()) > 0 {
			pcm++
			if firstRate == 0 {
				firstRate = c.GetSampleRate()
			}
			if c.GetFormat() != enginev1.PCMFormat_PCM_S16LE {
				t.Errorf("chunk format = %v, want S16LE", c.GetFormat())
			}
			if c.GetChannels() != 1 {
				t.Errorf("chunk channels = %d, want 1", c.GetChannels())
			}
		}
	}
	if chunks == 0 || pcm == 0 {
		t.Fatalf("expected PCM chunks, got chunks=%d pcm=%d", chunks, pcm)
	}
	// classic espeak native rate, identical to espeak-ng (both 22050).
	if firstRate != 22050 {
		t.Errorf("chunk sample_rate = %d, want 22050 (classic espeak native)", firstRate)
	}
}

func TestEspeak_CancelMidStream(t *testing.T) {
	t.Parallel()
	dir := espeakDir(t)
	cfgPath := writeEspeakConfig(t, `default_voice = "default"`)
	s := newSupervisorForTest(t, dir, cfgPath, []EngineSpec{
		{Name: "espeak", Load: LoadEager, ConfigPath: cfgPath},
	})
	bctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.Boot(bctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	client, err := s.EnsureReady(bctx, "espeak")
	if err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}

	streamCtx, streamCancel := context.WithCancel(bctx)
	st, err := client.Synthesize(streamCtx, &enginev1.SynthRequest{
		Text: "cancel me", Voice: "default", UtteranceId: "esp-cancel",
	})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	// Read the first chunk, then cancel the stream context (the guaranteed stop).
	if _, e := st.Recv(); e != nil && !errors.Is(e, io.EOF) {
		t.Fatalf("first Recv: %v", e)
	}
	streamCancel()
	// Drain to completion/error; must terminate promptly without hanging.
	deadline := time.After(5 * time.Second)
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		for {
			if _, e := st.Recv(); e != nil {
				return
			}
		}
	}()
	select {
	case <-doneCh:
	case <-deadline:
		t.Fatal("stream did not terminate after cancel")
	}
}
