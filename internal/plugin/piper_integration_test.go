package enginehost

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
)

// This file is the Phase-4.10 integration gate for the piper plugin: it builds
// cmd/voicego-engine-piper with the STUB backend (so CI works without
// sherpa-onnx), spawns it through the real supervisor + go-plugin, and drives
// the full RPC set end-to-end over real gRPC. It mirrors the 4.8 rhvoice and
// 4.7 espeak-ng integration tests but exercises the FOURTH and LAST real
// engine binary.

var (
	piperBuildOnce sync.Once
	piperBuildPath string
	piperBuildErr  error
)

// buildPiper compiles cmd/voicego-engine-piper (default/stub backend) once per
// test binary run.
func buildPiper(t testing.TB) string {
	t.Helper()
	piperBuildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "voicego-engine-piper-bin-")
		if err != nil {
			piperBuildErr = err
			return
		}
		out := filepath.Join(dir, "voicego-engine-piper")
		cmd := exec.Command("go", "build", "-o", out, "./cmd/voicego-engine-piper")
		cmd.Dir = moduleRoot(t)
		if b, berr := cmd.CombinedOutput(); berr != nil {
			piperBuildErr = &buildError{out: string(b), err: berr}
			return
		}
		piperBuildPath = out
	})
	if piperBuildErr != nil {
		t.Fatalf("building piper engine: %v", piperBuildErr)
	}
	return piperBuildPath
}

// piperDir lays the built plugin into a fresh temp dir under
// "voicego-engine-piper" so Discover picks it up by name "piper".
func piperDir(t *testing.T) string {
	t.Helper()
	src := buildPiper(t)
	dir := t.TempDir()
	linkOrCopy(t, src, filepath.Join(dir, "voicego-engine-piper"))
	return dir
}

// piperFakeBundleHere materialises a usable VITS bundle layout under root that
// the plugin's stub backend opens without touching real sherpa-onnx. The stub
// only needs the files to EXIST so the scan passes; their contents are
// irrelevant on the stub path.
func piperFakeBundleHere(t *testing.T, voice string) string {
	t.Helper()
	root := t.TempDir()
	bundleDir := filepath.Join(root, "vits-piper-"+voice)
	if err := os.MkdirAll(filepath.Join(bundleDir, "espeak-ng-data"), 0o755); err != nil {
		t.Fatalf("mkdir bundle: %v", err)
	}
	for _, f := range []string{voice + ".onnx", "tokens.txt"} {
		if err := os.WriteFile(filepath.Join(bundleDir, f), nil, 0o600); err != nil {
			t.Fatalf("write %s: %v", f, err)
		}
	}
	sidecar := `{"audio":{"sample_rate":16000},"language":{"code":"en_US","family":"en","region":"US"}}`
	if err := os.WriteFile(filepath.Join(bundleDir, voice+".onnx.json"), []byte(sidecar), 0o600); err != nil {
		t.Fatalf("write sidecar: %v", err)
	}
	return root
}

// writePiperConfig writes a plugin TOML and returns its path.
func writePiperConfig(t *testing.T, modelsPath, defaultVoice string) string {
	t.Helper()
	body := fmt.Sprintf(`models_path = %q
default_voice = %q
default_language = "en-US"
num_threads = 4
voice_lru_cap = 1
`, modelsPath, defaultVoice)
	path := filepath.Join(t.TempDir(), "piper.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write piper config: %v", err)
	}
	return path
}

func TestPiper_SpawnCatalogAndControlPlane(t *testing.T) {
	t.Parallel()
	dir := piperDir(t)
	models := piperFakeBundleHere(t, "en_US-amy-low")
	cfgPath := writePiperConfig(t, models, "en_US-amy-low")
	s := newSupervisorForTest(t, dir, cfgPath, []EngineSpec{
		{Name: "piper", Load: LoadEager, ConfigPath: cfgPath},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}

	st, ok := s.State("piper")
	if !ok || st != StateReady {
		t.Fatalf("want READY, got %s (ok=%v)", st, ok)
	}

	client, err := s.EnsureReady(ctx, "piper")
	if err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}

	info, err := client.GetInfo(ctx)
	if err != nil {
		t.Fatalf("GetInfo: %v", err)
	}
	if info.GetName() != "piper" {
		t.Errorf("EngineInfo.name = %q, want piper", info.GetName())
	}
	if info.GetCaps().GetReentrantSynthesis() {
		t.Error("piper must be Reentrant=false")
	}
	if info.GetCaps().GetSupportsIndexMarks() {
		t.Error("piper must advertise SupportsIndexMarks=false")
	}
	if info.GetProtocolVersion() != enginev1.ProtocolVersion {
		t.Errorf("protocol_version = %d, want %d", info.GetProtocolVersion(), enginev1.ProtocolVersion)
	}

	langs, err := client.ListLanguages(ctx)
	if err != nil || len(langs) == 0 {
		t.Fatalf("ListLanguages: langs=%d err=%v", len(langs), err)
	}
	voices, err := client.ListVoices(ctx, "en-US")
	if err != nil || len(voices) == 0 {
		t.Fatalf("ListVoices(en-US): voices=%d err=%v", len(voices), err)
	}
	// Voice name is the .onnx stem (the catalogue key), NOT the bundle dir name.
	var foundAmy bool
	for _, v := range voices {
		if v.GetName() == "en_US-amy-low" {
			foundAmy = true
		}
	}
	if !foundAmy {
		t.Errorf("expected voice en_US-amy-low (the .onnx stem), got %v", voiceNames(voices))
	}

	// Validate: known voice valid; unknown invalid with detail.
	if r, err := client.Validate(ctx, "en_US-amy-low", "en-US"); err != nil || !r.GetValid() {
		t.Fatalf("Validate(en_US-amy-low,en-US) = %v err=%v", r, err)
	}
	if r, err := client.Validate(ctx, "nonesuch", "en-US"); err != nil || r.GetValid() {
		t.Fatalf("Validate(nonesuch,en-US) should be invalid, got %v err=%v", r, err)
	}
}

func voiceNames(vs []*enginev1.Voice) []string {
	out := make([]string, 0, len(vs))
	for _, v := range vs {
		out = append(out, v.GetName())
	}
	return out
}

func TestPiper_SynthesizeStream(t *testing.T) {
	t.Parallel()
	dir := piperDir(t)
	models := piperFakeBundleHere(t, "en_US-amy-low")
	cfgPath := writePiperConfig(t, models, "en_US-amy-low")
	s := newSupervisorForTest(t, dir, cfgPath, []EngineSpec{
		{Name: "piper", Load: LoadEager, ConfigPath: cfgPath},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	client, err := s.EnsureReady(ctx, "piper")
	if err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}

	st, err := client.Synthesize(ctx, &enginev1.SynthRequest{
		Text:        "hello from piper",
		Voice:       "en_US-amy-low",
		UtteranceId: "piper-1",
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
	// VARIANT C anchor: the piper stub reports 16000 (distinct from espeak-ng
	// 22050 + rhvoice 24000) — three engines, three rates, one sink.
	if firstRate != 16000 {
		t.Errorf("chunk sample_rate = %d, want 16000 (piper stub native, distinct from espeak-ng 22050 + rhvoice 24000)", firstRate)
	}
}

func TestPiper_CancelMidStream(t *testing.T) {
	t.Parallel()
	dir := piperDir(t)
	models := piperFakeBundleHere(t, "en_US-amy-low")
	cfgPath := writePiperConfig(t, models, "en_US-amy-low")
	s := newSupervisorForTest(t, dir, cfgPath, []EngineSpec{
		{Name: "piper", Load: LoadEager, ConfigPath: cfgPath},
	})
	bctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.Boot(bctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	client, err := s.EnsureReady(bctx, "piper")
	if err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}

	streamCtx, streamCancel := context.WithCancel(bctx)
	st, err := client.Synthesize(streamCtx, &enginev1.SynthRequest{
		Text: "cancel me", Voice: "en_US-amy-low", UtteranceId: "piper-cancel",
	})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if _, e := st.Recv(); e != nil && !errors.Is(e, io.EOF) {
		t.Fatalf("first Recv: %v", e)
	}
	streamCancel()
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
