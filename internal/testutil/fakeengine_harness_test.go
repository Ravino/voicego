package testutil

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	enginehost "voicego/internal/plugin"
	"voicego/internal/testutil/fakeengine"
	enginev1 "voicego/pkg/api/engine/v1"
)

func TestMain(m *testing.M) {
	code := m.Run()
	CleanupBuilds()
	os.Exit(code)
}

func testSupervisorConfig(t testing.TB) enginehost.Config {
	t.Helper()
	return enginehost.Config{
		Logger:             slog.New(slog.DiscardHandler),
		RuntimeBase:        ShortRuntimeBase(t),
		HealthInterval:     20 * time.Millisecond,
		HealthPingTimeout:  300 * time.Millisecond,
		HandshakeTimeout:   10 * time.Second,
		DrainTimeout:       500 * time.Millisecond,
		ShutdownRPCTimeout: 400 * time.Millisecond,
		KillTimeout:        1 * time.Second,
		StableResetAfter:   40 * time.Millisecond,
		Backoff:            []time.Duration{20 * time.Millisecond, 20 * time.Millisecond, 20 * time.Millisecond, 20 * time.Millisecond, 20 * time.Millisecond},
		DisableRecovery:    true,
	}
}

func newTestSupervisor(t testing.TB, dir string, cfg enginehost.Config, specs []enginehost.EngineSpec) *enginehost.Supervisor {
	t.Helper()
	s, err := enginehost.New(cfg, dir, specs)
	if err != nil {
		t.Fatalf("enginehost.New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.Shutdown(ctx); err != nil {
			t.Errorf("supervisor Shutdown: %v", err)
		}
	})
	return s
}

func bootSupervisor(t testing.TB, s *enginehost.Supervisor, within time.Duration) time.Duration {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	start := time.Now()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("supervisor Boot: %v", err)
	}
	return time.Since(start)
}

func waitEngineState(t testing.TB, s *enginehost.Supervisor, name string, want enginehost.State, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	var got enginehost.State
	for {
		var ok bool
		got, ok = s.State(name)
		if ok && got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("engine %q state = %v (known=%v), want %v within %s", name, got, ok, want, within)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func waitFile(t testing.TB, path string, within time.Duration) []byte {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		data, err := os.ReadFile(path)
		if err == nil && len(data) > 0 {
			return data
		}
		if time.Now().After(deadline) {
			t.Fatalf("file %s not ready within %s (err=%v)", path, within, err)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func readEchoReport(t testing.TB, path string, within time.Duration) fakeengine.EchoReport {
	t.Helper()
	data := waitFile(t, path, within)
	var report fakeengine.EchoReport
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatalf("decode echo report %s: %v\n%s", path, err, data)
	}
	return report
}

func readPIDMarker(t testing.TB, path string, within time.Duration) int {
	t.Helper()
	data := waitFile(t, path, within)
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		t.Fatalf("spawn marker %s = %q, want PID", path, data)
	}
	return pid
}

func waitProcessGone(t testing.TB, pid int, within time.Duration) {
	t.Helper()
	proc := "/proc/" + strconv.Itoa(pid)
	deadline := time.Now().Add(within)
	for {
		if _, err := os.Stat(proc); os.IsNotExist(err) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("process %d still present at %s after %s", pid, proc, within)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func quickConfig() fakeengine.Config {
	return fakeengine.Config{
		MinDuration:     "5ms",
		DurationPerChar: "1ms",
	}
}

func mustToml(t testing.TB, cfg fakeengine.Config) string {
	t.Helper()
	body, err := cfg.TOML()
	if err != nil {
		t.Fatalf("Config.TOML: %v", err)
	}
	return body
}

func TestFakeEngineNormalCatalogAndConfigEcho(t *testing.T) {
	NewXDG(t)
	echoPath := filepath.Join(t.TempDir(), "echo", "report.json")
	spawnMarker := filepath.Join(t.TempDir(), "spawned", "marker")

	cfg := quickConfig()
	cfg.Mode = fakeengine.ModeNormal
	cfg.Name = "fake"
	cfg.SampleRate = 24000
	cfg.EchoPath = echoPath
	cfg.SpawnMarker = spawnMarker
	cfg.Voices = []fakeengine.VoiceConfig{{
		Name: "custom-de", Language: "de-DE", Variant: "alt", Gender: "female",
	}}
	body := mustToml(t, cfg)
	configPath := WriteFakeEngineConfig(t, body)
	dir := NewFakeEngineDir(t, "fake")

	s := newTestSupervisor(t, dir, testSupervisorConfig(t), []enginehost.EngineSpec{{
		Name: "fake", Load: enginehost.LoadEager, ConfigPath: configPath,
	}})
	bootSupervisor(t, s, 10*time.Second)
	if st, _ := s.State("fake"); st != enginehost.StateReady {
		t.Fatalf("state = %v, want READY", st)
	}

	cat, ok := s.Catalog("fake")
	if !ok || cat == nil {
		t.Fatal("Catalog(fake) missing")
	}
	if cat.Info.GetName() != "fake" || cat.Info.GetDefaultFormat() != enginev1.PCMFormat_PCM_S16LE {
		t.Fatalf("catalog info = %+v", cat.Info)
	}
	if len(cat.Languages) != 1 || cat.Languages[0].GetCode() != "de-DE" {
		t.Fatalf("languages = %v", cat.Languages)
	}
	if len(cat.Voices) != 1 {
		t.Fatalf("voices = %v", cat.Voices)
	}
	v := cat.Voices[0]
	if v.GetName() != "custom-de" || v.GetLanguage() != "de-DE" || v.GetSampleRate() != 24000 {
		t.Fatalf("voice = %+v", v)
	}
	if cat.Validation == nil || !cat.Validation.GetValid() {
		t.Fatalf("validation = %v", cat.Validation)
	}

	report := readEchoReport(t, echoPath, 3*time.Second)
	if report.PID <= 0 {
		t.Fatalf("echo PID = %d", report.PID)
	}
	if report.ConfigEnv != configPath || report.ConfigPath != configPath || !report.ConfigPresent {
		t.Fatalf("echo config env/path/present = %q/%q/%v, want %q", report.ConfigEnv, report.ConfigPath, report.ConfigPresent, configPath)
	}
	sum := sha256.Sum256([]byte(body))
	if report.ConfigSHA256 != hex.EncodeToString(sum[:]) || report.ConfigSize != len(body) {
		t.Fatalf("echo config hash/size = %s/%d, want %s/%d", report.ConfigSHA256, report.ConfigSize, hex.EncodeToString(sum[:]), len(body))
	}
	if report.Mode != fakeengine.ModeNormal || report.Name != "fake" || len(report.Voices) != 1 || report.Voices[0].Name != "custom-de" {
		t.Fatalf("echo effective config = %+v", report)
	}
	if filepath.Base(report.Argv0) != "voicego-engine-fake" || filepath.Base(report.Exe) != "voicego-engine-fake" {
		t.Fatalf("echo argv0/exe = %q/%q", report.Argv0, report.Exe)
	}
	if report.HandshakeHang || report.HandshakeDelay != "" {
		t.Fatalf("unexpected handshake fields = %+v", report)
	}
	if got := readPIDMarker(t, spawnMarker, 3*time.Second); got != report.PID {
		t.Fatalf("spawn marker PID = %d, echo PID = %d", got, report.PID)
	}
	for _, p := range []string{echoPath, spawnMarker} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat %s: %v", p, err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("%s mode = %o, want 600", p, fi.Mode().Perm())
		}
	}
}

func TestFakeEngineEnvOverrideEchoAndSpawnMarker(t *testing.T) {
	NewXDG(t)
	echoPath := filepath.Join(t.TempDir(), "env-echo.json")
	spawnMarker := filepath.Join(t.TempDir(), "env-spawn.marker")
	t.Setenv(fakeengine.EchoEnv, echoPath)
	t.Setenv(fakeengine.SpawnMarkerEnv, spawnMarker)

	body := mustToml(t, quickConfig())
	configPath := WriteFakeEngineConfig(t, body)
	dir := NewFakeEngineDir(t, "fake")
	s := newTestSupervisor(t, dir, testSupervisorConfig(t), []enginehost.EngineSpec{{
		Name: "fake", Load: enginehost.LoadEager, ConfigPath: configPath,
	}})
	bootSupervisor(t, s, 10*time.Second)
	waitEngineState(t, s, "fake", enginehost.StateReady, 2*time.Second)

	report := readEchoReport(t, echoPath, 3*time.Second)
	if report.ConfigPath != configPath || report.ConfigEnv != configPath {
		t.Fatalf("echo config path = %q (env %q), want %q", report.ConfigPath, report.ConfigEnv, configPath)
	}
	sum := sha256.Sum256([]byte(body))
	if report.ConfigSHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("echo hash = %s, want %s", report.ConfigSHA256, hex.EncodeToString(sum[:]))
	}
	if got := readPIDMarker(t, spawnMarker, 3*time.Second); got != report.PID {
		t.Fatalf("spawn marker PID = %d, echo PID = %d", got, report.PID)
	}
	// The fake config file itself must not have been overwritten by the env
	// override path.
	if data, err := os.ReadFile(configPath); err != nil || string(data) != body {
		t.Fatalf("config file changed: err=%v data=%q", err, data)
	}
}

func TestFakeEngineNameMismatch(t *testing.T) {
	t.Run("warn_excluded_with_healthy_sibling", func(t *testing.T) {
		NewXDG(t)
		dir := NewFakeEngineDir(t, "good", "bad")
		goodCfg := WriteFakeEngineConfig(t, mustToml(t, quickConfig()))
		bad := quickConfig()
		bad.Name = "impostor"
		badCfg := WriteFakeEngineConfig(t, mustToml(t, bad))
		s := newTestSupervisor(t, dir, testSupervisorConfig(t), []enginehost.EngineSpec{
			{Name: "good", Load: enginehost.LoadEager, ConfigPath: goodCfg},
			{Name: "bad", Load: enginehost.LoadEager, ConfigPath: badCfg},
		})
		bootSupervisor(t, s, 10*time.Second)
		if st, _ := s.State("good"); st != enginehost.StateReady {
			t.Fatalf("good state = %v, want READY", st)
		}
		if st, _ := s.State("bad"); st != enginehost.StateExcluded {
			t.Fatalf("bad state = %v, want EXCLUDED", st)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if _, err := s.EnsureReady(ctx, "bad"); !errors.Is(err, enginehost.ErrEngineExcluded) {
			t.Fatalf("EnsureReady(bad) = %v, want ErrEngineExcluded", err)
		}
		// Lookup succeeds for a known engine, but a failed handshake never
		// commits a catalog snapshot.
		if cat, ok := s.Catalog("bad"); !ok || cat != nil {
			t.Fatalf("Catalog(bad) = %v, %v; want known engine with nil catalog", cat, ok)
		}
	})

	t.Run("strict_boot_fails", func(t *testing.T) {
		NewXDG(t)
		dir := NewFakeEngineDir(t, "good", "bad")
		goodCfg := WriteFakeEngineConfig(t, mustToml(t, quickConfig()))
		bad := quickConfig()
		bad.Name = "impostor"
		badCfg := WriteFakeEngineConfig(t, mustToml(t, bad))
		s := newTestSupervisor(t, dir, testSupervisorConfig(t), []enginehost.EngineSpec{
			{Name: "good", Load: enginehost.LoadEager, ConfigPath: goodCfg},
			{Name: "bad", Load: enginehost.LoadEager, ConfigPath: badCfg, Validate: enginehost.ValidatePolicyStrict},
		})
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err := s.Boot(ctx)
		if err == nil {
			t.Fatal("Boot succeeded under strict name mismatch")
		}
		if !strings.Contains(err.Error(), "validate=strict") || !strings.Contains(err.Error(), `"bad"`) {
			t.Fatalf("Boot error = %v, want validate=strict + engine bad", err)
		}
	})
}

func TestFakeEngineCatalogAndValidateFailuresExclude(t *testing.T) {
	NewXDG(t)
	dir := NewFakeEngineDir(t, "good", "catvoices", "catlangs", "vfail")
	goodCfg := WriteFakeEngineConfig(t, mustToml(t, quickConfig()))
	catVoices := quickConfig()
	catVoices.Mode = fakeengine.ModeCatalogFail
	catVoices.CatalogFailAt = "voices"
	catVoices.CatalogError = "UNAVAILABLE"
	catVoicesCfg := WriteFakeEngineConfig(t, mustToml(t, catVoices))
	catLangs := quickConfig()
	catLangs.Mode = fakeengine.ModeCatalogFail
	catLangs.CatalogFailAt = "languages"
	catLangsCfg := WriteFakeEngineConfig(t, mustToml(t, catLangs))
	vfail := quickConfig()
	vfail.Mode = fakeengine.ModeValidateFail
	vfailCfg := WriteFakeEngineConfig(t, mustToml(t, vfail))

	s := newTestSupervisor(t, dir, testSupervisorConfig(t), []enginehost.EngineSpec{
		{Name: "good", Load: enginehost.LoadEager, ConfigPath: goodCfg},
		{Name: "catvoices", Load: enginehost.LoadEager, ConfigPath: catVoicesCfg},
		{Name: "catlangs", Load: enginehost.LoadEager, ConfigPath: catLangsCfg},
		{Name: "vfail", Load: enginehost.LoadEager, ConfigPath: vfailCfg},
	})
	bootSupervisor(t, s, 10*time.Second)
	if st, _ := s.State("good"); st != enginehost.StateReady {
		t.Fatalf("good state = %v, want READY", st)
	}
	for _, name := range []string{"catvoices", "catlangs", "vfail"} {
		if st, _ := s.State(name); st != enginehost.StateExcluded {
			t.Errorf("%s state = %v, want EXCLUDED", name, st)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, err := s.EnsureReady(ctx, name)
		cancel()
		if !errors.Is(err, enginehost.ErrEngineExcluded) {
			t.Errorf("EnsureReady(%s) = %v, want ErrEngineExcluded", name, err)
		}
	}
}

func TestFakeEngineSlowHandshake(t *testing.T) {
	NewXDG(t)
	echoPath := filepath.Join(t.TempDir(), "slow-echo.json")
	dir := NewFakeEngineDir(t, "slow")
	cfg := quickConfig()
	cfg.HandshakeDelay = "200ms"
	cfg.EchoPath = echoPath
	configPath := WriteFakeEngineConfig(t, mustToml(t, cfg))

	s := newTestSupervisor(t, dir, testSupervisorConfig(t), []enginehost.EngineSpec{{
		Name: "slow", Load: enginehost.LoadEager, ConfigPath: configPath,
	}})
	elapsed := bootSupervisor(t, s, 10*time.Second)
	if elapsed < 180*time.Millisecond {
		t.Fatalf("Boot took %s, want >= ~200ms handshake delay", elapsed)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("Boot took %s, want bounded", elapsed)
	}
	if st, _ := s.State("slow"); st != enginehost.StateReady {
		t.Fatalf("slow state = %v, want READY", st)
	}
	report := readEchoReport(t, echoPath, 2*time.Second)
	if report.HandshakeDelay != "200ms" || report.Mode != fakeengine.ModeNormal {
		t.Fatalf("echo handshake delay = %q mode = %q", report.HandshakeDelay, report.Mode)
	}
}

func TestFakeEngineHangingHandshakeBoundedAndKilled(t *testing.T) {
	NewXDG(t)
	echoPath := filepath.Join(t.TempDir(), "hang-echo.json")
	spawnMarker := filepath.Join(t.TempDir(), "hang-spawn.marker")
	dir := NewFakeEngineDir(t, "good", "hang")
	goodCfg := WriteFakeEngineConfig(t, mustToml(t, quickConfig()))
	hang := quickConfig()
	hang.HandshakeHang = true
	hang.EchoPath = echoPath
	hang.SpawnMarker = spawnMarker
	hangCfg := WriteFakeEngineConfig(t, mustToml(t, hang))

	scfg := testSupervisorConfig(t)
	scfg.HandshakeTimeout = 500 * time.Millisecond
	s := newTestSupervisor(t, dir, scfg, []enginehost.EngineSpec{
		{Name: "good", Load: enginehost.LoadEager, ConfigPath: goodCfg},
		{Name: "hang", Load: enginehost.LoadEager, ConfigPath: hangCfg},
	})
	elapsed := bootSupervisor(t, s, 10*time.Second)
	if elapsed < 350*time.Millisecond || elapsed > 5*time.Second {
		t.Fatalf("Boot with hanging handshake took %s, want bounded around 500ms", elapsed)
	}
	if st, _ := s.State("good"); st != enginehost.StateReady {
		t.Fatalf("good state = %v, want READY", st)
	}
	// ADR-0022: a handshake timeout is timeout-class and quarantines the
	// engine as recoverable DEAD instead of permanent EXCLUDED.
	if st, _ := s.State("hang"); st != enginehost.StateDead {
		t.Fatalf("hang state = %v, want DEAD (recoverable timeout quarantine)", st)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	start := time.Now()
	_, err := s.EnsureReady(ctx, "hang")
	cancel()
	if !errors.Is(err, enginehost.ErrEngineDead) {
		t.Fatalf("EnsureReady(hang) = %v, want ErrEngineDead", err)
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("EnsureReady(hang) fast-fail took %s, want fast 503 path", elapsed)
	}

	report := readEchoReport(t, echoPath, 2*time.Second)
	if !report.HandshakeHang || report.Mode != fakeengine.ModeNormal {
		t.Fatalf("echo report = %+v, want handshake_hang=true", report)
	}
	pid := readPIDMarker(t, spawnMarker, 2*time.Second)
	if pid != report.PID {
		t.Fatalf("spawn marker PID = %d, echo PID = %d", pid, report.PID)
	}
	waitProcessGone(t, pid, 3*time.Second)
}

func TestFakeEngineCrashOnSynthRestarts(t *testing.T) {
	NewXDG(t)
	spawnMarker := filepath.Join(t.TempDir(), "crash-spawn.marker")
	dir := NewFakeEngineDir(t, "crash")
	cfg := quickConfig()
	cfg.Mode = fakeengine.ModeCrashOnSynth
	cfg.CrashOnSynthN = 2 // eager warmup consumes #1; first user utterance crashes
	cfg.SpawnMarker = spawnMarker
	configPath := WriteFakeEngineConfig(t, mustToml(t, cfg))

	s := newTestSupervisor(t, dir, testSupervisorConfig(t), []enginehost.EngineSpec{{
		Name: "crash", Load: enginehost.LoadEager, ConfigPath: configPath,
	}})
	bootSupervisor(t, s, 10*time.Second)
	waitEngineState(t, s, "crash", enginehost.StateReady, 2*time.Second)
	pid1 := readPIDMarker(t, spawnMarker, 2*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, err := s.EnsureReady(ctx, "crash")
	if err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}
	stream, err := client.Synthesize(ctx, &enginev1.SynthRequest{
		Text: "crash now", Voice: "fake-en-us", UtteranceId: "crash-utterance-1",
	})
	if err == nil {
		for {
			if _, rerr := stream.Recv(); rerr != nil {
				break
			}
		}
	}

	// The supervisor must notice the dead child and respawn it; the new process
	// rewrites the spawn marker with a different PID.
	deadline := time.Now().Add(5 * time.Second)
	newPID := pid1
	for {
		data, rerr := os.ReadFile(spawnMarker)
		if rerr == nil {
			if p, perr := strconv.Atoi(strings.TrimSpace(string(data))); perr == nil && p > 0 && p != pid1 {
				newPID = p
				break
			}
		}
		if time.Now().After(deadline) {
			st, _ := s.State("crash")
			t.Fatalf("engine did not respawn after crash_on_synth (state=%v, pid=%d)", st, pid1)
		}
		time.Sleep(5 * time.Millisecond)
	}
	waitEngineState(t, s, "crash", enginehost.StateReady, 5*time.Second)
	waitProcessGone(t, pid1, 2*time.Second)
	if newPID == pid1 {
		t.Fatalf("restart PID unchanged: %d", pid1)
	}
}

func recvWithTimeout(t testing.TB, stream *enginehost.SynthStream, within time.Duration) (*enginev1.AudioChunk, error) {
	t.Helper()
	type result struct {
		chunk *enginev1.AudioChunk
		err   error
	}
	ch := make(chan result, 1)
	go func() {
		c, e := stream.Recv()
		ch <- result{c, e}
	}()
	select {
	case r := <-ch:
		return r.chunk, r.err
	case <-time.After(within):
		t.Fatalf("stream Recv did not return within %s", within)
		return nil, nil
	}
}

func waitRecvError(t testing.TB, stream *enginehost.SynthStream, within time.Duration) error {
	t.Helper()
	errCh := make(chan error, 1)
	go func() {
		for {
			if _, err := stream.Recv(); err != nil {
				errCh <- err
				return
			}
		}
	}()
	select {
	case err := <-errCh:
		return err
	case <-time.After(within):
		t.Fatalf("stream Recv did not return an error within %s", within)
		return nil
	}
}

func TestFakeEngineLongSynthCancelAndShutdownBounded(t *testing.T) {
	NewXDG(t)
	startMarker := filepath.Join(t.TempDir(), "start.marker")
	spawnMarker := filepath.Join(t.TempDir(), "spawn.marker")
	dir := NewFakeEngineDir(t, "long")
	cfg := quickConfig()
	cfg.Mode = fakeengine.ModeLongSynth
	cfg.LongSynthDuration = "0s" // stream until canceled
	cfg.LongSynthChunkInterval = "20ms"
	cfg.StartMarker = startMarker
	cfg.SpawnMarker = spawnMarker
	configPath := WriteFakeEngineConfig(t, mustToml(t, cfg))

	scfg := testSupervisorConfig(t)
	scfg.DrainTimeout = 400 * time.Millisecond
	scfg.ShutdownRPCTimeout = 200 * time.Millisecond
	s := newTestSupervisor(t, dir, scfg, []enginehost.EngineSpec{{
		Name: "long", Load: enginehost.LoadLazy, ConfigPath: configPath,
	}})
	bootSupervisor(t, s, 10*time.Second)
	if st, _ := s.State("long"); st != enginehost.StateRegistered {
		t.Fatalf("lazy engine state = %v, want REGISTERED", st)
	}
	if _, err := os.Stat(spawnMarker); !os.IsNotExist(err) {
		t.Fatalf("lazy engine spawned at boot (spawn marker err=%v)", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, err := s.EnsureReady(ctx, "long")
	if err != nil {
		t.Fatalf("EnsureReady(long): %v", err)
	}
	waitEngineState(t, s, "long", enginehost.StateReady, 2*time.Second)
	pid := readPIDMarker(t, spawnMarker, 2*time.Second)

	// Utterance 1: cancel via Cancel RPC.
	streamCtx, streamCancel := context.WithCancel(context.Background())
	defer streamCancel()
	stream, err := client.Synthesize(streamCtx, &enginev1.SynthRequest{
		Text: "long utterance canceled", Voice: "fake-en-us", UtteranceId: "long-cancel-1",
	})
	if err != nil {
		t.Fatalf("Synthesize long-1: %v", err)
	}
	chunk, err := recvWithTimeout(t, stream, 3*time.Second)
	if err != nil {
		t.Fatalf("first chunk: %v", err)
	}
	if len(chunk.GetPcm()) == 0 || chunk.GetSampleRate() != 22050 || chunk.GetChannels() != 1 || chunk.GetFormat() != enginev1.PCMFormat_PCM_S16LE {
		t.Fatalf("first chunk metadata = pcm=%d rate=%d ch=%d fmt=%v",
			len(chunk.GetPcm()), chunk.GetSampleRate(), chunk.GetChannels(), chunk.GetFormat())
	}
	if got := string(waitFile(t, startMarker, 2*time.Second)); got != "long-cancel-1" {
		t.Fatalf("start marker = %q, want utterance id", got)
	}
	cctx, ccancel := context.WithTimeout(context.Background(), 2*time.Second)
	accepted, err := client.Cancel(cctx, "long-cancel-1")
	ccancel()
	if err != nil || !accepted {
		t.Fatalf("Cancel(long-cancel-1) = %v, %v; want true", accepted, err)
	}
	rerr := waitRecvError(t, stream, 3*time.Second)
	if status.Code(rerr) != codes.Canceled {
		t.Fatalf("stream after Cancel err = %v (code %v), want Canceled", rerr, status.Code(rerr))
	}
	streamCancel()

	// Utterance 2: leave a long stream in flight and shut the supervisor down;
	// Shutdown must return bounded while the plugin is killed.
	stream2Ctx, stream2Cancel := context.WithCancel(context.Background())
	defer stream2Cancel()
	stream2, err := client.Synthesize(stream2Ctx, &enginev1.SynthRequest{
		Text: "long utterance in flight", Voice: "fake-en-us", UtteranceId: "long-shutdown-2",
	})
	if err != nil {
		t.Fatalf("Synthesize long-2: %v", err)
	}
	if chunk, err := recvWithTimeout(t, stream2, 3*time.Second); err != nil || len(chunk.GetPcm()) == 0 {
		t.Fatalf("second stream first chunk = %v, %v", chunk, err)
	}

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
	start := time.Now()
	err = s.Shutdown(shutCtx)
	elapsed := time.Since(start)
	shutCancel()
	if err != nil {
		t.Fatalf("Shutdown with active long synth: %v (after %s)", err, elapsed)
	}
	if elapsed > 4*time.Second {
		t.Fatalf("Shutdown took %s, want bounded (drain 400ms, kill 1s)", elapsed)
	}
	waitProcessGone(t, pid, 3*time.Second)
	if err := waitRecvError(t, stream2, 2*time.Second); err == nil {
		t.Fatal("stream2 Recv returned nil error after Shutdown")
	}
	// A closed supervisor rejects lookups (ErrSupervisorClosed), so public
	// State reports not-found after Shutdown.
	if st, ok := s.State("long"); ok {
		t.Fatalf("State after Shutdown = %v, want lookup failure on closed supervisor", st)
	}
}

func TestFakeEngineHelpersRejectUnsafeNamesAndInstall(t *testing.T) {
	for _, name := range []string{"", ".", "..", "a/b", `a\b`, "a\x00b"} {
		if err := validateEngineName(name); err == nil {
			t.Errorf("validateEngineName(%q) succeeded, want error", name)
		}
	}
	if err := validateEngineName("my-engine_1"); err != nil {
		t.Errorf("validateEngineName(valid) = %v", err)
	}
	dir := NewFakeEngineDir(t, "one", "two")
	for _, name := range []string{"one", "two"} {
		path := filepath.Join(dir, "voicego-engine-"+name)
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat installed %s: %v", path, err)
		}
		if fi.Mode().Perm()&0o111 == 0 {
			t.Errorf("installed %s not executable: %o", path, fi.Mode().Perm())
		}
	}
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatalf("plugin dir mode = %v err=%v, want 755", fi, err)
	}
	root := ModuleRoot(t)
	if !filepath.IsAbs(root) {
		t.Fatalf("ModuleRoot = %q, want absolute", root)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("ModuleRoot = %q lacks go.mod: %v", root, err)
	}
}
