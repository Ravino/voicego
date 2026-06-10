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

// This file is the Phase-4.8 integration gate for the rhvoice plugin: it builds
// cmd/voicego-engine-rhvoice with the STUB backend (so CI works without
// librhvoice), spawns it through the real supervisor + go-plugin, and drives the
// full RPC set end-to-end over real gRPC. It mirrors the 4.7 espeak-ng
// integration test but exercises the SECOND real engine binary — and asserts the
// streamed rate is 24000 (the Variant C anchor, distinct from espeak-ng's
// 22050).

var (
	rhBuildOnce sync.Once
	rhBuildPath string
	rhBuildErr  error
)

// buildRHVoice compiles cmd/voicego-engine-rhvoice (default/stub backend) once
// per test binary run.
func buildRHVoice(t testing.TB) string {
	t.Helper()
	rhBuildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "voicego-engine-rh-bin-")
		if err != nil {
			rhBuildErr = err
			return
		}
		out := filepath.Join(dir, "voicego-engine-rhvoice")
		cmd := exec.Command("go", "build", "-o", out, "./cmd/voicego-engine-rhvoice")
		cmd.Dir = moduleRoot(t)
		if b, berr := cmd.CombinedOutput(); berr != nil {
			rhBuildErr = &buildError{out: string(b), err: berr}
			return
		}
		rhBuildPath = out
	})
	if rhBuildErr != nil {
		t.Fatalf("building rhvoice engine: %v", rhBuildErr)
	}
	return rhBuildPath
}

// rhvoiceDir lays the built plugin into a fresh temp dir under
// "voicego-engine-rhvoice" so Discover picks it up by name "rhvoice".
func rhvoiceDir(t *testing.T) string {
	t.Helper()
	src := buildRHVoice(t)
	dir := t.TempDir()
	linkOrCopy(t, src, filepath.Join(dir, "voicego-engine-rhvoice"))
	return dir
}

// writeRHVoiceConfig writes a plugin TOML and returns its path.
func writeRHVoiceConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rhvoice.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write rhvoice config: %v", err)
	}
	return path
}

func TestRHVoice_SpawnCatalogAndControlPlane(t *testing.T) {
	t.Parallel()
	dir := rhvoiceDir(t)
	cfgPath := writeRHVoiceConfig(t, `default_voice = "Irina"
default_language = "ru"`)
	s := newSupervisorForTest(t, dir, cfgPath, []EngineSpec{
		{Name: "rhvoice", Load: LoadEager, ConfigPath: cfgPath},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}

	st, ok := s.State("rhvoice")
	if !ok || st != StateReady {
		t.Fatalf("want READY, got %s (ok=%v)", st, ok)
	}

	client, err := s.EnsureReady(ctx, "rhvoice")
	if err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}

	info, err := client.GetInfo(ctx)
	if err != nil {
		t.Fatalf("GetInfo: %v", err)
	}
	if info.GetName() != "rhvoice" {
		t.Errorf("EngineInfo.name = %q, want rhvoice", info.GetName())
	}
	if info.GetCaps().GetReentrantSynthesis() {
		t.Error("rhvoice must be Reentrant=false")
	}
	if info.GetProtocolVersion() != enginev1.ProtocolVersion {
		t.Errorf("protocol_version = %d, want %d", info.GetProtocolVersion(), enginev1.ProtocolVersion)
	}

	langs, err := client.ListLanguages(ctx)
	if err != nil || len(langs) == 0 {
		t.Fatalf("ListLanguages: langs=%d err=%v", len(langs), err)
	}
	voices, err := client.ListVoices(ctx, "ru")
	if err != nil || len(voices) == 0 {
		t.Fatalf("ListVoices(ru): voices=%d err=%v", len(voices), err)
	}
	// Voice name must be the RHVoice profile id, not the wire code.
	for _, v := range voices {
		if v.GetName() == "ru" {
			t.Errorf("voice name should be a profile id, not the wire code %q", v.GetName())
		}
	}

	// Validate: known voice valid; unknown invalid with detail.
	if r, err := client.Validate(ctx, "Irina", "ru"); err != nil || !r.GetValid() {
		t.Fatalf("Validate(Irina,ru) = %v err=%v", r, err)
	}
	if r, err := client.Validate(ctx, "nonesuch", "ru"); err != nil || r.GetValid() {
		t.Fatalf("Validate(nonesuch,ru) should be invalid, got %v err=%v", r, err)
	}
}

func TestRHVoice_SynthesizeStream(t *testing.T) {
	t.Parallel()
	dir := rhvoiceDir(t)
	cfgPath := writeRHVoiceConfig(t, `default_voice = "Irina"`)
	s := newSupervisorForTest(t, dir, cfgPath, []EngineSpec{
		{Name: "rhvoice", Load: LoadEager, ConfigPath: cfgPath},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	client, err := s.EnsureReady(ctx, "rhvoice")
	if err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}

	st, err := client.Synthesize(ctx, &enginev1.SynthRequest{
		Text:        "привет от RHVoice",
		Voice:       "Irina",
		UtteranceId: "rh-1",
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
	// VARIANT C anchor: the rhvoice plugin streams 24000 (the stub reports it via
	// the set_sample_rate path), distinct from espeak-ng's 22050.
	if firstRate != 24000 {
		t.Errorf("chunk sample_rate = %d, want 24000 (rhvoice native, distinct from espeak-ng 22050)", firstRate)
	}
}

func TestRHVoice_CancelMidStream(t *testing.T) {
	t.Parallel()
	dir := rhvoiceDir(t)
	cfgPath := writeRHVoiceConfig(t, `default_voice = "Irina"`)
	s := newSupervisorForTest(t, dir, cfgPath, []EngineSpec{
		{Name: "rhvoice", Load: LoadEager, ConfigPath: cfgPath},
	})
	bctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.Boot(bctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	client, err := s.EnsureReady(bctx, "rhvoice")
	if err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}

	streamCtx, streamCancel := context.WithCancel(bctx)
	st, err := client.Synthesize(streamCtx, &enginev1.SynthRequest{
		Text: "cancel me", Voice: "Irina", UtteranceId: "rh-cancel",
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
