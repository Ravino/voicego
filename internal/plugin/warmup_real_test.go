//go:build piper_real && rhvoice_real

// Real-backend warmup spec proof. Only built with `-tags piper_real,rhvoice_real`.
// The test SKIPs cleanly when the model bundles + voice data are absent
// (matching the existing real-tag tests in cmd/voicego-engine-piper /
// cmd/voicego-engine-rhvoice), so a stock CI without the assets stays green.
//
// What we prove:
//
//	With the supervisor warmup landed, the FIRST SPEAK after Boot returns
//	steady-state (~5ms rhvoice / ~70ms piper) — NOT the cold-load price
//	(~192ms rhvoice / ~1.1s piper). The cold-load has moved into Boot.
//
// Hardline discipline (the 4.9 owner lesson): PER-RUN distribution only,
// NO best-of-N. Every run's first-chunk is logged with t.Logf so the
// owner reads the shape, not a single optimistic number.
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

const (
	// realPiperModelsPath: the owner's research bundle root (must contain
	// vits-piper-en_US-amy-low/). Re-fetch from the sherpa-onnx releases page.
	realPiperModelsPath = "/tmp/sherpapiper"
	realPiperVoice      = "en_US-amy-low"

	// realRHVoiceDataPath: the librhvoice voice-data directory (Debian
	// rhvoice-en-* / rhvoice-ru-* packages install here).
	realRHVoiceDataPath = "/usr/share/RHVoice"
	realRHVoiceVoice    = "Alan" // ships in rhvoice-english on Debian 13
)

// realPiperWarmupCeiling is the upper bound for the steady-state first-chunk on
// a warmed piper handle. The owner observed ~68ms at num_threads=4; we accept
// up to 350ms before declaring "the warmup did not actually warm". The cold
// path is ~1.1s, so 350ms is well below cold but tolerant of CI jitter.
const realPiperWarmupCeiling = 350 * time.Millisecond

// realRHVoiceWarmupCeiling is the upper bound for the steady-state first-chunk
// on a warmed rhvoice handle. Steady is ~5ms; cold is ~192ms. We accept up to
// 100ms before declaring warmup-failed.
const realRHVoiceWarmupCeiling = 100 * time.Millisecond

// realWarmupRuns: number of sequential SPEAKs to time after Boot. Each is a
// separate run; we report the distribution.
const realWarmupRuns = 5

// buildPiperReal compiles cmd/voicego-engine-piper WITH the piper_real tag.
// Skips the test cleanly when the build fails (operator missing CGO libs).
var (
	piperRealBuildOnce sync.Once
	piperRealBuildPath string
	piperRealBuildErr  error
)

func buildPiperReal(t testing.TB) string {
	t.Helper()
	piperRealBuildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "voicego-engine-piper-real-bin-")
		if err != nil {
			piperRealBuildErr = err
			return
		}
		out := filepath.Join(dir, "voicego-engine-piper")
		cmd := exec.Command("go", "build", "-tags", "piper_real", "-o", out, "./cmd/voicego-engine-piper")
		cmd.Dir = moduleRoot(t)
		if b, berr := cmd.CombinedOutput(); berr != nil {
			piperRealBuildErr = &buildError{out: string(b), err: berr}
			return
		}
		piperRealBuildPath = out
	})
	if piperRealBuildErr != nil {
		t.Skipf("piper_real build unavailable (skipping warmup spec): %v", piperRealBuildErr)
	}
	return piperRealBuildPath
}

var (
	rhRealBuildOnce sync.Once
	rhRealBuildPath string
	rhRealBuildErr  error
)

func buildRHVoiceReal(t testing.TB) string {
	t.Helper()
	rhRealBuildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "voicego-engine-rhvoice-real-bin-")
		if err != nil {
			rhRealBuildErr = err
			return
		}
		out := filepath.Join(dir, "voicego-engine-rhvoice")
		cmd := exec.Command("go", "build", "-tags", "rhvoice_real", "-o", out, "./cmd/voicego-engine-rhvoice")
		cmd.Dir = moduleRoot(t)
		if b, berr := cmd.CombinedOutput(); berr != nil {
			rhRealBuildErr = &buildError{out: string(b), err: berr}
			return
		}
		rhRealBuildPath = out
	})
	if rhRealBuildErr != nil {
		t.Skipf("rhvoice_real build unavailable (skipping warmup spec): %v", rhRealBuildErr)
	}
	return rhRealBuildPath
}

// TestWarmup_Piper_RealFirstChunkIsSteadyState is the SPEC PROOF for piper.
// Boot drives the supervisor warmup; we then measure first-chunk latency on
// `realWarmupRuns` sequential SPEAKs and assert ALL of them are at or below
// the steady-state ceiling. If run 0 is still cold (~1s), the warmup didn't
// work — the test fails.
func TestWarmup_Piper_RealFirstChunkIsSteadyState(t *testing.T) {
	if _, err := os.Stat(realPiperModelsPath); err != nil {
		t.Skipf("piper warmup spec: models_path %q unavailable: %v", realPiperModelsPath, err)
	}
	src := buildPiperReal(t)

	dir := t.TempDir()
	linkOrCopy(t, src, filepath.Join(dir, "voicego-engine-piper"))

	cfgPath := filepath.Join(t.TempDir(), "piper.toml")
	cfg := fmt.Sprintf(`models_path = %q
default_voice = %q
default_language = "en-US"
num_threads = 4
voice_lru_cap = 1
`, realPiperModelsPath, realPiperVoice)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatalf("write piper config: %v", err)
	}

	s := newSupervisorForTest(t, dir, cfgPath, []EngineSpec{
		{Name: "piper", Load: LoadEager, ConfigPath: cfgPath},
	})

	bootCtx, bootCancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer bootCancel()
	bootStart := time.Now()
	if err := s.Boot(bootCtx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	bootElapsed := time.Since(bootStart)
	t.Logf("piper Boot (handshake + cascade + WARMUP) took %s", bootElapsed)

	client, err := s.EnsureReady(bootCtx, "piper")
	if err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}

	// PER-RUN distribution, NO best-of-N.
	latencies := make([]time.Duration, 0, realWarmupRuns)
	for i := range realWarmupRuns {
		runCtx, runCancel := context.WithTimeout(context.Background(), 30*time.Second)
		first := measureFirstChunk(t, client, runCtx, fmt.Sprintf("piper-run-%d", i),
			realPiperVoice, "warm steady state")
		runCancel()
		latencies = append(latencies, first)
		t.Logf("piper run %d first-chunk = %s (ceiling %s)", i, first, realPiperWarmupCeiling)
	}
	for i, d := range latencies {
		if d > realPiperWarmupCeiling {
			t.Errorf("piper run %d first-chunk = %s exceeds steady-state ceiling %s; warmup did NOT work (latencies=%v)",
				i, d, realPiperWarmupCeiling, latencies)
		}
	}
}

// TestWarmup_RHVoice_RealFirstChunkIsSteadyState is the SPEC PROOF for
// rhvoice. Same shape as the piper test — after Boot's warmup, the first
// SPEAK and all subsequent SPEAKs are steady-state, not the ~192ms cold path.
func TestWarmup_RHVoice_RealFirstChunkIsSteadyState(t *testing.T) {
	if _, err := os.Stat(realRHVoiceDataPath); err != nil {
		t.Skipf("rhvoice warmup spec: data_path %q unavailable: %v", realRHVoiceDataPath, err)
	}
	src := buildRHVoiceReal(t)

	dir := t.TempDir()
	linkOrCopy(t, src, filepath.Join(dir, "voicego-engine-rhvoice"))

	cfgPath := filepath.Join(t.TempDir(), "rhvoice.toml")
	cfg := fmt.Sprintf(`data_path = %q
default_voice = %q
default_language = "en"
`, realRHVoiceDataPath, realRHVoiceVoice)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatalf("write rhvoice config: %v", err)
	}

	s := newSupervisorForTest(t, dir, cfgPath, []EngineSpec{
		{Name: "rhvoice", Load: LoadEager, ConfigPath: cfgPath},
	})

	bootCtx, bootCancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer bootCancel()
	bootStart := time.Now()
	if err := s.Boot(bootCtx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	bootElapsed := time.Since(bootStart)
	t.Logf("rhvoice Boot (handshake + cascade + WARMUP) took %s", bootElapsed)

	client, err := s.EnsureReady(bootCtx, "rhvoice")
	if err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}

	latencies := make([]time.Duration, 0, realWarmupRuns)
	for i := range realWarmupRuns {
		runCtx, runCancel := context.WithTimeout(context.Background(), 15*time.Second)
		first := measureFirstChunk(t, client, runCtx, fmt.Sprintf("rhvoice-run-%d", i),
			realRHVoiceVoice, "warm steady state")
		runCancel()
		latencies = append(latencies, first)
		t.Logf("rhvoice run %d first-chunk = %s (ceiling %s)", i, first, realRHVoiceWarmupCeiling)
	}
	for i, d := range latencies {
		if d > realRHVoiceWarmupCeiling {
			t.Errorf("rhvoice run %d first-chunk = %s exceeds steady-state ceiling %s; warmup did NOT work (latencies=%v)",
				i, d, realRHVoiceWarmupCeiling, latencies)
		}
	}
}

// measureFirstChunk drives ONE Synthesize and returns the wall-clock latency
// from Synthesize() call to the first PCM-bearing chunk (the user-perceived
// "speech starts" moment). It drains the rest of the stream to EOF so the
// engine returns to READY for the next run.
func measureFirstChunk(t *testing.T, client *Client, ctx context.Context, uid, voice, text string) time.Duration {
	t.Helper()
	start := time.Now()
	stream, err := client.Synthesize(ctx, &enginev1.SynthRequest{
		Text:        text,
		Voice:       voice,
		UtteranceId: uid,
	})
	if err != nil {
		t.Fatalf("Synthesize(%s): %v", uid, err)
	}
	var firstPCM time.Duration
	for {
		c, e := stream.Recv()
		if e != nil {
			if errors.Is(e, io.EOF) {
				break
			}
			t.Fatalf("Recv(%s): %v", uid, e)
		}
		if firstPCM == 0 && len(c.GetPcm()) > 0 {
			firstPCM = time.Since(start)
		}
	}
	if firstPCM == 0 {
		t.Fatalf("%s: no PCM chunk produced", uid)
	}
	return firstPCM
}
