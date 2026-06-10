package enginehost

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
)

// TestInitFailExcluded: a single eager engine whose handshake fails
// (mode=crash_on_init) is EXCLUDED, and since it is the ONLY engine boot is
// zero-engines-fatal (SPEC_V2 §3 step 1, §4.6, §5.3 D-V2-3).
func TestInitFailExcluded(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "crash_on_init"`)
	s := newSupervisorForTest(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	})
	// Single engine that fails init → boot should be zero-engines-fatal.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	err := s.Boot(ctx)
	if err == nil {
		t.Fatal("expected zero-engines-fatal boot error when the only engine fails init")
	}
	// State is EXCLUDED (handshake failed).
	if st, _ := s.State("stub"); st != StateExcluded {
		t.Errorf("state = %s, want EXCLUDED", st)
	}
}

// TestInitFailOneOfTwoOthersUnaffected: when one eager engine fails init it is
// EXCLUDED, but a healthy sibling stays READY and boot succeeds (SPEC_V2 §6
// crash isolation; D-V2-3 warn-and-exclude).
func TestInitFailOneOfTwoOthersUnaffected(t *testing.T) {
	t.Parallel()
	dir := stubDirNamed(t, "good", "bad")
	goodCfg := writeStubConfig(t, `mode = "silence"`)
	badCfg := writeStubConfig(t, `mode = "crash_on_init"`)
	s := newSupervisorForTest(t, dir, "", []EngineSpec{
		{Name: "good", Load: LoadEager, ConfigPath: goodCfg},
		{Name: "bad", Load: LoadEager, ConfigPath: badCfg},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot should succeed with one healthy engine: %v", err)
	}
	if st, _ := s.State("good"); st != StateReady {
		t.Errorf("good engine state = %s, want READY", st)
	}
	if st, _ := s.State("bad"); st != StateExcluded {
		t.Errorf("bad engine state = %s, want EXCLUDED", st)
	}
	// The good engine still serves.
	if _, err := s.EnsureReady(ctx, "good"); err != nil {
		t.Errorf("good EnsureReady: %v", err)
	}
	// EnsureReady on the excluded engine returns ErrEngineExcluded.
	if _, err := s.EnsureReady(ctx, "bad"); !errors.Is(err, ErrEngineExcluded) {
		t.Errorf("bad EnsureReady err = %v, want ErrEngineExcluded", err)
	}
}

// TestPostReadyCrashLoopToDead: the SPEC_V2 §6 / §11 "dead_after_restarts"
// scenario, driven deterministically with the stub's crash_marker knob. The
// first spawn comes up READY, creates the marker, and self-crashes after
// crash_after; the supervisor observes CRASHED and restarts. Every RESPAWN sees
// the marker and fails its handshake, so the restart budget (5 attempts:
// 1/2/4/8/16s, here the fast test backoff) is exhausted → DEAD. EnsureReady
// then returns ErrEngineDead (→ 503 in 4.4), and the last-known catalog is
// retained (D-V2-5, §7.6).
func TestPostReadyCrashLoopToDead(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	marker := filepath.Join(t.TempDir(), "crash.marker")
	cfgPath := writeStubConfig(t, `mode = "silence"
crash_marker = "`+marker+`"
crash_after = "1s"`)

	s := newSupervisorForTest(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	// First spawn reaches READY (and caches a catalog) before its self-crash.
	waitState(t, s, "stub", StateReady, 5*time.Second)

	// Crash + 5 failed respawns → DEAD.
	waitState(t, s, "stub", StateDead, 15*time.Second)

	// EnsureReady on a DEAD engine returns ErrEngineDead (→ 503 in 4.4).
	if _, err := s.EnsureReady(ctx, "stub"); !errors.Is(err, ErrEngineDead) {
		t.Errorf("EnsureReady on DEAD = %v, want ErrEngineDead", err)
	}
	// The DEAD engine keeps its last-known catalog (D-V2-5, §7.6).
	if cat, _ := s.Catalog("stub"); cat == nil {
		t.Error("DEAD engine should retain its last-known catalog")
	}
}

// TestDeadEngineOthersUnaffected: while one engine crash-loops to DEAD, a
// healthy sibling keeps serving (SPEC_V2 §6 — the screen reader does not go
// silent because one engine crash-loops).
func TestDeadEngineOthersUnaffected(t *testing.T) {
	t.Parallel()
	dir := stubDirNamed(t, "healthy", "doomed")
	healthyCfg := writeStubConfig(t, `mode = "silence"`)
	marker := filepath.Join(t.TempDir(), "doomed.marker")
	doomedCfg := writeStubConfig(t, `mode = "silence"
crash_marker = "`+marker+`"
crash_after = "1s"`)
	s := newSupervisorForTest(t, dir, "", []EngineSpec{
		{Name: "healthy", Load: LoadEager, ConfigPath: healthyCfg},
		{Name: "doomed", Load: LoadEager, ConfigPath: doomedCfg},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	waitState(t, s, "healthy", StateReady, 5*time.Second)
	waitState(t, s, "doomed", StateDead, 15*time.Second)

	// The healthy engine is unaffected and still serves.
	if st, _ := s.State("healthy"); st != StateReady {
		t.Errorf("healthy engine = %s, want READY", st)
	}
	if _, err := s.EnsureReady(ctx, "healthy"); err != nil {
		t.Errorf("healthy EnsureReady while sibling dead: %v", err)
	}
}

// TestLazyRegistration: a lazy engine is REGISTERED at boot (not spawned), its
// catalog empty until first spawn; EnsureReady spawns it → READY and populates
// the catalog (SPEC_V2 §3.1, §7.7).
func TestLazyRegistration(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"`)
	s := newSupervisorForTest(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadLazy, ConfigPath: cfgPath},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}

	// Lazy: REGISTERED at boot, NOT spawned.
	if st, _ := s.State("stub"); st != StateRegistered {
		t.Fatalf("lazy engine state = %s, want REGISTERED", st)
	}
	// Catalog empty (nil) before first spawn (§7.7).
	if cat, _ := s.Catalog("stub"); cat != nil {
		t.Errorf("lazy engine catalog should be nil before first spawn, got %+v", cat)
	}
	// Still listed in Engines (selectable, §7.7).
	if eng := s.Engines(); len(eng) != 1 || eng[0] != "stub" {
		t.Errorf("Engines() = %v, want [stub]", eng)
	}

	// First use spawns it.
	client, err := s.EnsureReady(ctx, "stub")
	if err != nil {
		t.Fatalf("EnsureReady (lazy first use): %v", err)
	}
	if client == nil {
		t.Fatal("EnsureReady returned nil client")
	}
	if st, _ := s.State("stub"); st != StateReady {
		t.Errorf("after first use state = %s, want READY", st)
	}
	if cat, _ := s.Catalog("stub"); cat == nil {
		t.Error("catalog should be populated after first spawn")
	}
}

// TestLazyKickSpawn: KickSpawn (the non-blocking SET-path primitive, #2 ruling)
// triggers a background spawn of a lazy engine without blocking (SPEC_V2 §3.1).
func TestLazyKickSpawn(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"`)
	s := newSupervisorForTest(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadLazy, ConfigPath: cfgPath},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	if err := s.KickSpawn("stub"); err != nil {
		t.Fatalf("KickSpawn: %v", err)
	}
	// Background spawn eventually reaches READY without an EnsureReady call.
	waitState(t, s, "stub", StateReady, 5*time.Second)
}

// TestConcurrentEnsureReadyCoalesce: concurrent first SPEAKs to a lazy engine
// coalesce onto one spawn (SPEC_V2 §3.1 no thundering herd) — they all get a
// READY client.
func TestConcurrentEnsureReadyCoalesce(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"`)
	s := newSupervisorForTest(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadLazy, ConfigPath: cfgPath},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}

	const n = 8
	errs := make(chan error, n)
	for range n {
		go func() {
			c, err := s.EnsureReady(ctx, "stub")
			if err == nil && c == nil {
				err = errors.New("nil client")
			}
			errs <- err
		}()
	}
	for range n {
		if err := <-errs; err != nil {
			t.Errorf("concurrent EnsureReady: %v", err)
		}
	}
	if st, _ := s.State("stub"); st != StateReady {
		t.Errorf("state = %s, want READY", st)
	}
}

// TestValidateFailExcluded: a stub whose Validate returns valid=false is
// EXCLUDED at boot cascade (SPEC_V2 §7.1).
func TestValidateFailExcluded(t *testing.T) {
	t.Parallel()
	dir := stubDirNamed(t, "good", "vfail")
	goodCfg := writeStubConfig(t, `mode = "silence"`)
	vfailCfg := writeStubConfig(t, `mode = "validate_fail"`)
	s := newSupervisorForTest(t, dir, "", []EngineSpec{
		{Name: "good", Load: LoadEager, ConfigPath: goodCfg},
		{Name: "vfail", Load: LoadEager, ConfigPath: vfailCfg},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	if st, _ := s.State("vfail"); st != StateExcluded {
		t.Errorf("validate_fail engine = %s, want EXCLUDED", st)
	}
	if st, _ := s.State("good"); st != StateReady {
		t.Errorf("good engine = %s, want READY", st)
	}
}

// TestSynthFail: mode=error_synth returns a gRPC error mid-stream that the host
// surfaces verbatim for §1.6 mapping (→ 502). The engine stays healthy (an
// error is not a crash).
func TestSynthFail(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "error_synth"
error_code = "INTERNAL"`)
	s := newSupervisorForTest(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	client, _ := s.EnsureReady(ctx, "stub")
	st, err := client.Synthesize(ctx, &enginev1.SynthRequest{Text: "hi", UtteranceId: "uerr"})
	if err != nil {
		t.Fatalf("Synthesize start: %v", err)
	}
	_, _, _, rerr := drainSynth(t, st)
	if rerr == nil {
		t.Fatal("expected a stream error from mode=error_synth")
	}
	// The engine is still healthy (error != crash): READY.
	waitState(t, s, "stub", StateReady, 3*time.Second)
}

// TestSlowSynth: mode=slow_synth delays the first chunk; the stream still
// completes (SPEC_V2 §11, §2.5 deadline path not tripped here).
func TestSlowSynth(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "slow_synth"
first_chunk_delay = "200ms"
min_duration = "100ms"`)
	s := newSupervisorForTest(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	client, _ := s.EnsureReady(ctx, "stub")
	start := time.Now()
	st, err := client.Synthesize(ctx, &enginev1.SynthRequest{Text: "hi", UtteranceId: "uslow"})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	_, pcm, _, rerr := drainSynth(t, st)
	if rerr != nil {
		t.Fatalf("drain: %v", rerr)
	}
	if pcm == 0 {
		t.Error("expected PCM after the slow delay")
	}
	if time.Since(start) < 150*time.Millisecond {
		t.Error("slow_synth should have delayed the first chunk")
	}
}
