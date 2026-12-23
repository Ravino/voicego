// Phase 4.12 crash-injection — the supervisor lifecycle state machine
// (SPEC_V2 §3, §6) validated end-to-end at the SSIP wire.
//
// SPEC §3/§6 invariants under test (the headline of 4.12):
//
//   - State machine: REGISTERED → DISCOVERED → HANDSHAKING → READY ⇄ BUSY →
//     CRASHED → RESTARTING → DEAD (+ EXCLUDED for cascade-failed).
//   - Crash detection: gRPC connection loss (go-plugin's native).
//   - Restart policy: exponential backoff 1 / 2 / 4 / 8 / 16 seconds, max 5
//     retries, then mark DEAD (no auto-restart; only voicegod-restart un-deads).
//   - SPEAK on DEAD engine returns 225 then the prompt terminal failure:
//     703 CANCELED on text sessions, id-carrying 503 ERR ENGINE_DEAD on binary.
//   - SET OUTPUT_MODULE on DEAD engine still returns 216 instant (FROZEN wire);
//     the subsequent SPEAK gets the same 225 + terminal failure.
//   - In-flight synth crash → text session gets 703 CANCELED (binary gets
//     id-carrying 502 ERR INTERNAL); next SPEAK after restart gets 701/702.
//   - Cascade exclusion: Validate-fail engine → EXCLUDED, server keeps booting
//     if ≥1 engine healthy; voicegod-restart un-deads (no DB; in-memory only).
//
// Owner-explicit policy: real bug found > green test that papered over it. The
// STOP-and-discuss triggers are spelled out in each subtest's leading comment.
// If any deviation surfaces, leave the tree UNCOMMITTED and flag the report.
package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"voicego/internal/dispatch"
	enginehost "voicego/internal/plugin"
	"voicego/internal/server"
	sinkfactory "voicego/internal/sink/factory"
	"voicego/internal/transport"
	"voicego/internal/types"
	apisink "voicego/pkg/api/sink"
)

// startCrashHarness builds a stub harness with the supervisor's REAL §6 backoff
// schedule (1/2/4/8/16s) so the timing invariants are exercised verbatim. Tests
// that need a fast-backoff variant pass `fast=true`.
func startCrashHarness(t *testing.T, fast bool, specs ...stubEngineSpec) *integrationHarness {
	t.Helper()
	dir := pluginDirFor(t, specs...)
	hostSpecs := make([]enginehost.EngineSpec, 0, len(specs))
	for _, s := range specs {
		hostSpecs = append(hostSpecs, enginehost.EngineSpec{
			Name:       s.name,
			Load:       s.load,
			ConfigPath: writeStubTOML(t, s.tomlBody),
		})
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug}))

	cfg := enginehost.Config{
		Logger:           logger,
		RuntimeBase:      shortRuntimeBase(t),
		HealthInterval:   20 * time.Millisecond,
		HandshakeTimeout: 10 * time.Second,
		DrainTimeout:     2 * time.Second,
		// CR1-CR5 pin the v2.3 terminal-DEAD contract; recovery is covered by
		// integration_recovery_test.go (v2.4, recovery_cooldown = "0s" here).
		DisableRecovery: true,
	}
	if fast {
		// Fast schedule for "verify max-5-then-DEAD" tests where the backoff
		// VALUES aren't under test.
		cfg.Backoff = []time.Duration{
			5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond,
			5 * time.Millisecond, 5 * time.Millisecond,
		}
	}
	// else: zero-value Backoff → defaultBackoff = the SPEC §6 schedule.

	sup, err := enginehost.New(cfg, dir, hostSpecs)
	if err != nil {
		t.Fatalf("supervisor New: %v", err)
	}
	bootCtx, bootCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer bootCancel()
	if err := sup.Boot(bootCtx); err != nil {
		t.Fatalf("supervisor Boot: %v", err)
	}

	nullPlugin, err := sinkfactory.New("null", logger)
	if err != nil {
		t.Fatalf("null sink: %v", err)
	}
	sinks := map[string]apisink.Plugin{"null": nullPlugin}
	outputs := map[string]apisink.Config{"null": {Name: "null"}}

	disp, err := dispatch.New(routerAdapter{sup: sup}, sinks, outputs, dispatch.Defaults{
		Engine: specs[0].name, OutputModule: "null",
	}, dispatch.Config{QueueSize: 8, IdleTTL: 2 * time.Second}, logger)
	if err != nil {
		t.Fatalf("dispatch.New: %v", err)
	}

	socketPath := filepath.Join(t.TempDir(), "voicego.sock")
	srv, err := server.New(t.Context(), []server.Listener{server.NewListener(transport.NewUnix(socketPath), server.Policy{})},
		disp, types.NewAtomicIDSource(), logger, configDefaults(specs[0].name), 0)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	srv.SetEngineDirectory(engineDirAdapter{sup: sup})

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(t.Context()) }()

	h := &integrationHarness{t: t, socketPath: socketPath, supervisor: sup, dispatcher: disp, server: srv, serveErr: serveErr}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = disp.Shutdown(ctx)
		_ = sup.Shutdown(ctx)
		select {
		case <-serveErr:
		case <-ctx.Done():
		}
	})
	return h
}

// TestCR1_CrashMidSynth_RestartsAndRecovers
//
// CR-1 — single crash mid-synth:
//   - SPEAK crashes mid-synth (crash_on_synth_n=1, the FIRST Synthesize aborts
//     the process) → text session gets the terminal 703 CANCELED event
//     (binary sessions get the id-carrying 502 ERR INTERNAL reply, §1.6).
//   - Supervisor: CRASHED → RESTARTING(backoff) → READY (process respawned).
//   - We assert the supervisor state machine recovered to READY.
//
// NOTE on a "post-restart 702" assertion: with the stub's crash_on_synth + a
// fresh process synthCount=0 on respawn, the FIRST Synthesize on the new
// process would also crash. To assert end-to-end "next SPEAK lands clean
// 702" we'd need either a NEW config knob (e.g. "crash only once for the
// supervisor's lifetime") or to rebuild the harness, which mixes test
// scenarios. CR-1's load-bearing assertion is the supervisor lifecycle:
// CRASHED → RESTARTING → READY → terminal 703 CANCELED on the in-flight
// message. CR-3 covers the budget-exhaustion path; CR-6 covers voicegod-restart
// recovery.
//
// STOP triggers: the in-flight message surfaces as 702 END; the supervisor
// stays stuck without reaching READY.
func TestCR1_CrashMidSynth_RestartsAndRecovers(t *testing.T) {
	h := startCrashHarness(t, true, stubEngineSpec{
		name: "stub", load: enginehost.LoadEager,
		// crash_on_synth_n=1: the FIRST Synthesize crashes the process. The
		// supervisor sees gRPC conn loss → CRASHED → restart.
		tomlBody: `mode = "crash_on_synth"
crash_on_synth_n = 1
min_duration = "10ms"`,
	})

	client := h.dialClient(t)
	client.send(t, "HELLO")
	if _, err := client.expectCode(t, 2*time.Second, 200); err != nil {
		t.Fatalf("HELLO: %v", err)
	}

	// SPEAK crashes mid-synth → expect 225 then 703 CANCELED on the in-flight
	// message (text session).
	client.sendSpeak(t, "this will crash the engine")
	if _, err := client.expectCode(t, 2*time.Second, 225); err != nil {
		t.Fatalf("SPEAK ack: %v", err)
	}
	// On a crashed Synthesize stream: dispatcher emits OnError; the text
	// session delivers it as the 7xx-safe terminal 703 CANCELED event. (Binary
	// sessions carry 502-<id> ERR INTERNAL.) If the test sees 702 here the
	// crashed stream was wrongly reported as a clean END.
	fr, err := client.expectFrame(t, 5*time.Second, func(fr ssipFrame) bool {
		return fr.code == 703 || fr.code == 502 || fr.code == 503 || fr.code == 702
	})
	if err != nil {
		t.Fatalf("in-flight SPEAK after crash: %v", err)
	}
	if fr.code == 702 {
		t.Fatalf("STOP §1.6: in-flight stream that crashed must NOT emit 702 END (saw clean END)")
	}
	if fr.code != 703 {
		t.Fatalf("expected 703 CANCELED (text-safe terminal failure) on in-flight crash, got %d", fr.code)
	}

	// Wait for the engine to recover: CRASHED → RESTARTING → READY.
	// Fast backoff (5ms each); allow 5s slack for handshake under CI load.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if st, _ := h.supervisor.State("stub"); st == enginehost.StateReady {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if st, _ := h.supervisor.State("stub"); st != enginehost.StateReady {
		t.Fatalf("STOP §6: engine did not return to READY after crash mid-synth (state=%s)", st)
	}
	t.Log("CR-1 invariants validated: 703 on in-flight crash; CRASHED→RESTARTING→READY")
}

// TestCR2_CrashOnInit_BackoffThenReady
//
// CR-2 — crash on init:
//   - first spawn fails (mode=crash_on_init) → EXCLUDED (per §3/§7.1: a never-
//     READY failure is EXCLUDED, not a crash-loop).
//
// NOTE on SPEC ambiguity: §6 says "post-READY crashes" enter the restart
// budget; §3 step "spawn fail" goes to EXCLUDED (no restart). The current
// supervisor implements: EXCLUDED on first-spawn-failure. The owner's CR-2
// description ("first spawn fails → backoff 1s → second spawn ok → READY")
// describes a DIFFERENT scenario (crashed AFTER reaching READY at least once).
// We test the actual SPEC contract: a NEVER-READY init failure → EXCLUDED.
// The "backoff then re-init" path is covered by CR-3 via the crash_marker (the
// process comes up READY, caches catalog, then crash-loops).
//
// STOP trigger: a first-spawn-init-fail engine that is RESTARTED instead of
// EXCLUDED (would mean the supervisor is silently crash-looping a misconfigured
// plugin — bad observability + battery drain).
func TestCR2_CrashOnInit_ExcludedNotRestarted(t *testing.T) {
	// Need a healthy sibling so boot does not hit zero-engines-fatal — CR-2's
	// invariant under test is the FAILED engine's lifecycle, not the boot rule.
	h := startCrashHarness(t, true,
		stubEngineSpec{
			name: "good", load: enginehost.LoadEager,
			tomlBody: `mode = "silence"
min_duration = "10ms"`,
		},
		stubEngineSpec{
			name: "bad", load: enginehost.LoadEager,
			tomlBody: `mode = "crash_on_init"`,
		},
	)

	// The bad engine should be EXCLUDED (a first-spawn init failure is NOT a
	// crash-loop, per §3 step 1 / §7.1 warn-and-exclude).
	if st, _ := h.supervisor.State("bad"); st != enginehost.StateExcluded {
		t.Fatalf("STOP §3/§7.1: first-spawn init failure must be EXCLUDED, got %s", st)
	}
	// And we want a NEGATIVE assertion — bad must not have been restarted into
	// READY. Wait a little to catch any background restart.
	time.Sleep(200 * time.Millisecond)
	if st, _ := h.supervisor.State("bad"); st != enginehost.StateExcluded {
		t.Fatalf("STOP §3: EXCLUDED engine must not auto-recover; observed state=%s", st)
	}
	// The healthy sibling still serves.
	if st, _ := h.supervisor.State("good"); st != enginehost.StateReady {
		t.Fatalf("good engine = %s, want READY", st)
	}
	client := h.dialClient(t)
	client.send(t, "HELLO")
	if _, err := client.expectCode(t, 2*time.Second, 200); err != nil {
		t.Fatalf("HELLO: %v", err)
	}
	client.sendSpeak(t, "sibling still works")
	if _, err := client.expectCode(t, 3*time.Second, 702); err != nil {
		t.Fatalf("sibling SPEAK 702: %v", err)
	}
}

// TestCR2_BackoffOneSecondGap
//
// CR-2 timing — the SPEC §6 invariant that backoff[0] = 1s. We measure the gap
// between two consecutive CRASHED transitions (the first observed CRASHED →
// the second CRASHED after the §6[0]=1s backoff + a fresh failed respawn).
// The stub's crash_marker mechanism makes this deterministic: first spawn
// boots READY + drops marker + self-crashes after 1s; respawn finds the
// marker + exits with code 4 (handshake fail) — so each restart attempt
// ≈ (backoff + handshake timeout) and the gap CRASHED→CRASHED ≈ backoff[i].
// crash_after must comfortably exceed cold plugin startup + go-plugin
// handshake: the stub arms it before serving, and a pre-READY crash is
// EXCLUDED (terminal at boot), not a restart.
//
// Owner-explicit policy: ±500ms tolerance under CI load; STOP-and-flag only
// if the gap is NOWHERE NEAR 1s (e.g. <500ms or >3s).
func TestCR2_BackoffOneSecondGap(t *testing.T) {
	if testing.Short() {
		t.Skip("CR-2 timing test takes ~1.5s")
	}
	// Use the REAL SPEC §6 backoff schedule (1/2/4/8/16s), not the fast one —
	// the whole point is verifying the 1s gap.
	marker := filepath.Join(t.TempDir(), "cr2.marker")
	h := startCrashHarness(t, false /* fast=false */, stubEngineSpec{
		name: "stub", load: enginehost.LoadEager,
		tomlBody: `mode = "silence"
crash_marker = "` + marker + `"
crash_after = "1s"
min_duration = "10ms"`,
	})

	// Observe the supervisor's lifetime by polling at 1ms — handleCrash
	// transitions Crashed → Restarting with no delay between them, so we may
	// catch the Restarting (which DOES hold the backoff[i] duration) more
	// reliably than the instantaneous Crashed. Record (state, timestamp) for
	// every observed transition.
	type tick struct {
		st enginehost.State
		t  time.Time
	}
	var trace []tick
	prev := enginehost.StateRegistered
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		st, _ := h.supervisor.State("stub")
		if st != prev {
			trace = append(trace, tick{st: st, t: time.Now()})
			prev = st
		}
		// Capture at least the first restart cycle: Ready → Crashed → Restarting
		// → Handshaking → Crashed → Restarting. Stop once we have a second
		// Restarting (the §6[0] backoff has expired).
		restartingCount := 0
		for _, t := range trace {
			if t.st == enginehost.StateRestarting {
				restartingCount++
			}
		}
		if restartingCount >= 2 {
			break
		}
		time.Sleep(1 * time.Millisecond)
	}
	// Extract the two consecutive Restarting timestamps.
	var firstRestart, secondRestart time.Time
	for _, t := range trace {
		if t.st == enginehost.StateRestarting {
			if firstRestart.IsZero() {
				firstRestart = t.t
			} else {
				secondRestart = t.t
				break
			}
		}
	}
	if firstRestart.IsZero() || secondRestart.IsZero() {
		t.Logf("CR-2 state trace: %v", trace)
		t.Fatalf("STOP §6: did not observe two RESTARTING transitions (got %d) — supervisor may not be cycling crash/restart", len(trace))
	}
	gap := secondRestart.Sub(firstRestart)
	t.Logf("CR-2 RESTARTING→RESTARTING gap (≈backoff[0]=1s + handshake) = %s (SPEC target: ~1s ±500ms)", gap)
	// Loose tolerance per owner-explicit guidance: the cycle is backoff +
	// handshake (~20-100ms), so 1s ≤ gap ≤ 2.5s under CI load is fine.
	if gap < 800*time.Millisecond || gap > 3*time.Second {
		t.Fatalf("STOP §6: backoff[0] cycle %s NOT close to 1s (SPEC §6: 1/2/4/8/16 schedule)", gap)
	}
}

// TestCR3_FiveAttemptsThenDead_503Synchronous
//
// CR-3 — max-5 → DEAD (the headline reliability invariant):
//
//   - 5 sequential restart attempts → 6th is NOT attempted.
//   - Engine transitions to DEAD.
//   - SPEAK returns 225 then the prompt terminal failure: 703 CANCELED on a
//     text session (binary sessions get the id-carrying 503 ERR ENGINE_DEAD
//     reply). A DEAD engine is refused before any gRPC call (§1.6 §6 D-V2-5).
//   - Subsequent SPEAK fails the same way (no auto-recover).
//   - We measure the 5 backoff gaps; owner allows ±500ms tolerance under CI load.
//
// STOP triggers: failure event NOT prompt; DEAD recovers without restart;
// max-retries != 5; backoff intervals not approximately 1/2/4/8/16s.
func TestCR3_FiveAttemptsThenDead_503Synchronous(t *testing.T) {
	if testing.Short() {
		t.Skip("CR-3 exercises full SPEC §6 backoff (~31s)")
	}
	marker := filepath.Join(t.TempDir(), "cr3.marker")
	// Use the REAL §6 backoff (1/2/4/8/16s). Total: ~31s of waits.
	h := startCrashHarness(t, false, stubEngineSpec{
		name: "stub", load: enginehost.LoadEager,
		tomlBody: `mode = "silence"
crash_marker = "` + marker + `"
crash_after = "1s"
min_duration = "10ms"`,
	})

	// Capture the state-transition timeline at 1ms granularity. Crashed →
	// Restarting is instantaneous (no delay in handleCrash); RESTARTING is the
	// stable state during the backoff sleep. The gap between consecutive
	// RESTARTING entries == backoff[i] + handshake time. We observe up to 5
	// RESTARTINGs (one per restart attempt) → 4 inter-RESTARTING gaps =
	// backoff[1..4] = 2,4,8,16 — the gap for backoff[0]=1s is from the FIRST
	// observed CRASHED to the first RESTARTING.
	type tick struct {
		st enginehost.State
		t  time.Time
	}
	var trace []tick
	prevState := enginehost.StateRegistered
	deadDeadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadDeadline) {
		st, _ := h.supervisor.State("stub")
		if st != prevState {
			trace = append(trace, tick{st: st, t: time.Now()})
			prevState = st
		}
		if st == enginehost.StateDead {
			break
		}
		time.Sleep(1 * time.Millisecond)
	}
	if st, _ := h.supervisor.State("stub"); st != enginehost.StateDead {
		t.Fatalf("STOP §6: engine never reached DEAD within 45s (state=%s, trace=%v)", st, trace)
	}

	// Extract RESTARTING timestamps from the trace; each RESTARTING start
	// marks the beginning of a backoff sleep. We expect up to 5 RESTARTINGs
	// (one per restart attempt within budget).
	var restartTimes []time.Time
	for _, t := range trace {
		if t.st == enginehost.StateRestarting {
			restartTimes = append(restartTimes, t.t)
		}
	}
	t.Logf("CR-3 observed %d RESTARTING transitions in %d trace events", len(restartTimes), len(trace))

	// Inter-RESTARTING gaps measure: backoff[i] + handshake(handshake fails ≈
	// quickly). The owner allows ±500ms tolerance under CI load.
	gaps := make([]time.Duration, 0)
	for i := 1; i < len(restartTimes); i++ {
		gaps = append(gaps, restartTimes[i].Sub(restartTimes[i-1]))
	}
	t.Logf("CR-3 per-run RESTARTING→RESTARTING gaps (≈backoff[i+1]+handshake): %v", gaps)

	// SPEC §6: with attempts 1..5, the supervisor waits backoff[0..4] =
	// 1,2,4,8,16s before each respawn attempt. Each RESTARTING transition
	// is entered just after a CRASHED, and stays until the backoff wait
	// elapses + the respawn handshake fails → the next CRASHED → the next
	// RESTARTING. So inter-RESTARTING gap[i] ≈ backoff[i] + tiny handshake
	// time. With 5 RESTARTING events, we get 4 gaps that should match
	// backoff[0..3] = 1,2,4,8s. (backoff[4]=16s is the last wait BEFORE
	// going DEAD; there's no 6th RESTARTING after it.)
	wantedGaps := []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}
	// Total restart attempts = len(restartTimes) — there should be exactly 5
	// (one Restarting per backoff slot in the schedule). If we see more, the
	// supervisor is over-restarting. If we see fewer, it's giving up early.
	if len(restartTimes) != 5 {
		t.Errorf("STOP §6: observed %d RESTARTING transitions, SPEC requires EXACTLY 5 (max 5 restart attempts)", len(restartTimes))
	}
	for i := 0; i < len(gaps) && i < len(wantedGaps); i++ {
		got, want := gaps[i], wantedGaps[i]
		// ±500ms tolerance + up to 1.5s handshake slack.
		lo := want - 500*time.Millisecond
		hi := want + 2*time.Second
		if got < lo || got > hi {
			t.Errorf("STOP §6: backoff[%d] gap = %s, want ~%s (SPEC §6 1/2/4/8/16s; tol)", i, got, want)
		}
	}

	// SPEAK to DEAD: the session emits 225 OK MESSAGE QUEUED (FROZEN wire),
	// then the dispatcher's EnsureReady returns ErrEngineDead → OnError → the
	// text-safe terminal 703 CANCELED event (binary sessions get the id-keyed
	// 503 ERR ENGINE_DEAD reply). The failure lands PROMPTLY: no waiting on a
	// backoff, the engine is DEAD and EnsureReady returns at once.
	client := h.dialClient(t)
	client.send(t, "HELLO")
	if _, err := client.expectCode(t, 2*time.Second, 200); err != nil {
		t.Fatalf("HELLO: %v", err)
	}
	speakStart := time.Now()
	client.sendSpeak(t, "to dead engine")
	if _, err := client.expectCode(t, 2*time.Second, 225); err != nil {
		t.Fatalf("SPEAK ack: %v", err)
	}
	if _, err := client.expectCode(t, 2*time.Second, 703); err != nil {
		t.Fatalf("STOP §1.6/§6: SPEAK on DEAD engine must return the 703 CANCELED failure event: %v", err)
	}
	speakLatency := time.Since(speakStart)
	t.Logf("CR-3 SPEAK-on-DEAD latency = %s (must be prompt; not blocked on a phantom backoff)", speakLatency)
	if speakLatency > 1*time.Second {
		t.Errorf("STOP §1.6: SPEAK on DEAD took %s — the failure event must fire promptly (no hang)", speakLatency)
	}

	// Second SPEAK on the same DEAD engine: still 703 (no auto-recover).
	client.sendSpeak(t, "again")
	if _, err := client.expectCode(t, 2*time.Second, 225); err != nil {
		t.Fatalf("second SPEAK ack: %v", err)
	}
	if _, err := client.expectCode(t, 2*time.Second, 703); err != nil {
		t.Fatalf("STOP §6: subsequent SPEAK on DEAD must still fail with 703 (no auto-recover): %v", err)
	}

	// Confirm the DEAD engine retains its last-known catalog (§7.6, D-V2-5).
	if cat, _ := h.supervisor.Catalog("stub"); cat == nil {
		t.Errorf("STOP §7.6/D-V2-5: DEAD engine must retain its last-known catalog")
	}
}

// TestCR4_SetOutputModuleOnDead216ThenSpeak503
//
// CR-4 — SET on DEAD:
//   - SET OUTPUT_MODULE <dead> returns 216 INSTANT (FROZEN wire; D1 fix).
//   - Subsequent SPEAK gets 225 then 703 CANCELED on text sessions (binary
//     sessions get id-carrying 503 ERR ENGINE_DEAD).
//   - GET returns the engine name regardless of state.
//
// STOP triggers: SET returns anything but 216 OK (would break FROZEN Orca
// wire); SET blocks (would block Orca on a dead module — never).
func TestCR4_SetOutputModuleOnDead216ThenSpeak503(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "cr4.marker")
	// Need a healthy default so HELLO + initial SET succeeds; the "dead"
	// engine reaches DEAD via the crash_marker mechanism.
	h := startCrashHarness(t, true, /* fast=true */
		stubEngineSpec{
			name: "alive", load: enginehost.LoadEager,
			tomlBody: `mode = "silence"
min_duration = "10ms"`,
		},
		stubEngineSpec{
			name: "doomed", load: enginehost.LoadEager,
			tomlBody: `mode = "silence"
crash_marker = "` + marker + `"
crash_after = "1s"
min_duration = "10ms"`,
		},
	)
	// Wait for doomed → DEAD (1s crash_after + fast backoff 5×5ms; allow
	// generous slack for cold startup on a loaded runner).
	waitSupState(t, h.supervisor, "doomed", enginehost.StateDead, 10*time.Second)

	client := h.dialClient(t)
	client.send(t, "HELLO")
	if _, err := client.expectCode(t, 2*time.Second, 200); err != nil {
		t.Fatalf("HELLO: %v", err)
	}

	// SET OUTPUT_MODULE doomed → 216 INSTANT. STOP if it blocks or is anything
	// but 216.
	setStart := time.Now()
	client.send(t, "SET self OUTPUT_MODULE doomed")
	if _, err := client.expectCode(t, 1*time.Second, 216); err != nil {
		t.Fatalf("STOP §1.6/D1: SET OUTPUT_MODULE on DEAD must return 216 OK INSTANT: %v", err)
	}
	if elapsed := time.Since(setStart); elapsed > 200*time.Millisecond {
		t.Fatalf("STOP §1.6/D1: SET OUTPUT_MODULE on DEAD not instant: %s", elapsed)
	}

	// GET OUTPUT_MODULE returns "doomed" regardless of state.
	client.send(t, "GET OUTPUT_MODULE")
	fr, err := client.expectFrame(t, 2*time.Second, func(fr ssipFrame) bool {
		return fr.code >= 200 && fr.code < 300
	})
	if err != nil {
		t.Fatalf("GET OUTPUT_MODULE: %v", err)
	}
	body := strings.Join(fr.body, " ")
	if !strings.Contains(strings.ToLower(body), "doomed") {
		t.Errorf("STOP §7.6/D-V2-5: GET OUTPUT_MODULE should return 'doomed' even when DEAD; got %v", fr.body)
	}

	// SPEAK to doomed → 225 then the text-safe terminal 703 failure event.
	client.sendSpeak(t, "to dead via SET")
	if _, err := client.expectCode(t, 2*time.Second, 225); err != nil {
		t.Fatalf("SPEAK ack: %v", err)
	}
	if _, err := client.expectCode(t, 2*time.Second, 703); err != nil {
		t.Fatalf("STOP §1.6: SPEAK on SET-selected DEAD engine must return 703 failure event: %v", err)
	}
}

// TestCR5_CascadeExcludedAndServe
//
// CR-5 — cascade exclusion:
//   - Engine that fails Validate at boot is marked EXCLUDED (not DEAD).
//   - Supervisor logs warn-and-exclude (D-V2-3 default).
//   - voicegod still starts if ≥1 engine is healthy.
//   - Boot is FATAL if zero engines (covered by TestIntegration_CascadeAllFailFatal).
//   - LIST OUTPUT_MODULES omits the EXCLUDED engine.
//
// STOP trigger: a validate-fail engine that lands DEAD (not EXCLUDED) — wrong
// state and worse, eligible for the no-auto-recover terminal rule.
func TestCR5_CascadeExcludedAndServe(t *testing.T) {
	h := startCrashHarness(t, true,
		stubEngineSpec{
			name: "good", load: enginehost.LoadEager,
			tomlBody: `mode = "silence"
min_duration = "10ms"`,
		},
		stubEngineSpec{
			name: "vfail", load: enginehost.LoadEager,
			tomlBody: `mode = "validate_fail"`,
		},
	)
	if st, _ := h.supervisor.State("vfail"); st != enginehost.StateExcluded {
		t.Fatalf("STOP §3/§7.1: validate-fail engine must be EXCLUDED, got %s", st)
	}
	if st, _ := h.supervisor.State("good"); st != enginehost.StateReady {
		t.Fatalf("good engine = %s, want READY", st)
	}
	// LIST OUTPUT_MODULES must list "good" and omit "vfail" (excluded engines
	// are absent from X-/LIST per §7.2/§7.7).
	client := h.dialClient(t)
	client.send(t, "HELLO")
	if _, err := client.expectCode(t, 2*time.Second, 200); err != nil {
		t.Fatalf("HELLO: %v", err)
	}
	client.send(t, "LIST OUTPUT_MODULES")
	fr, err := client.expectCode(t, 2*time.Second, 250)
	if err != nil {
		t.Fatalf("LIST OUTPUT_MODULES: %v", err)
	}
	joined := strings.Join(fr.body, "\n")
	if !strings.Contains(joined, "good") {
		t.Errorf("LIST OUTPUT_MODULES missing good: %v", fr.body)
	}
	if strings.Contains(joined, "vfail") {
		t.Errorf("STOP §7.2: LIST OUTPUT_MODULES must NOT list EXCLUDED vfail: %v", fr.body)
	}
	// The survivor works.
	client.sendSpeak(t, "survivor")
	if _, err := client.expectCode(t, 3*time.Second, 702); err != nil {
		t.Fatalf("survivor 702: %v", err)
	}
}

// TestCR6_VoicegoRestartUnDeads
//
// CR-6 — voicegod-restart un-deads:
//   - After CR-3 hits DEAD, simulate restart (build a fresh supervisor with
//     the SAME plugin dir and config, but REMOVE the crash_marker so the
//     second-life process doesn't re-crash).
//   - New supervisor: engine spawns fresh, no DEAD memory persisted
//     (no DB; in-memory only — SPEC §6 recovery paths #2).
//   - SPEAK works.
//
// STOP trigger: a fresh supervisor that "remembers" the DEAD state (would
// imply file-backed state we never agreed to).
func TestCR6_VoicegoRestartUnDeads(t *testing.T) {
	if testing.Short() {
		t.Skip("CR-6 builds two supervisors back-to-back; not short-mode")
	}
	dir := pluginDirFor(t, stubEngineSpec{name: "stub"})
	marker := filepath.Join(t.TempDir(), "cr6.marker")
	// Phase A: crash-loop the engine to DEAD using a fast backoff.
	cfgPath := writeStubTOML(t, `mode = "silence"
crash_marker = "`+marker+`"
crash_after = "1s"
min_duration = "10ms"`)
	specs := []enginehost.EngineSpec{
		{Name: "stub", Load: enginehost.LoadEager, ConfigPath: cfgPath},
	}
	cfg := enginehost.Config{
		RuntimeBase:      shortRuntimeBase(t),
		HandshakeTimeout: 10 * time.Second,
		DisableRecovery:  true,
		Backoff: []time.Duration{
			5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond,
			5 * time.Millisecond, 5 * time.Millisecond,
		},
	}
	sup1, err := enginehost.New(cfg, dir, specs)
	if err != nil {
		t.Fatalf("sup1 New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := sup1.Boot(ctx); err != nil {
		t.Fatalf("sup1 Boot: %v", err)
	}
	waitSupState(t, sup1, "stub", enginehost.StateDead, 10*time.Second)
	if _, err := sup1.EnsureReady(ctx, "stub"); err == nil {
		t.Fatalf("sup1 EnsureReady on DEAD must error")
	}
	// Cleanly shut down sup1 (voicegod restart simulation).
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := sup1.Shutdown(shutCtx); err != nil {
		t.Errorf("sup1 Shutdown: %v", err)
	}
	shutCancel()

	// Phase B: remove the marker so the next process comes up healthy, then
	// build a FRESH supervisor (the voicegod-restart simulation). The new
	// supervisor must spawn the engine clean — no DEAD memory persisted.
	if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
		t.Fatalf("remove marker: %v", err)
	}
	cfgPath2 := writeStubTOML(t, `mode = "silence"
min_duration = "10ms"`)
	specs2 := []enginehost.EngineSpec{
		{Name: "stub", Load: enginehost.LoadEager, ConfigPath: cfgPath2},
	}
	sup2, err := enginehost.New(cfg, dir, specs2)
	if err != nil {
		t.Fatalf("sup2 New: %v", err)
	}
	defer func() {
		sc, c := context.WithTimeout(context.Background(), 5*time.Second)
		_ = sup2.Shutdown(sc)
		c()
	}()
	bootCtx, bootCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer bootCancel()
	if err := sup2.Boot(bootCtx); err != nil {
		t.Fatalf("STOP §6 recovery #2: voicegod-restart must un-dead the engine; sup2 Boot: %v", err)
	}
	if st, _ := sup2.State("stub"); st != enginehost.StateReady {
		t.Fatalf("STOP §6 recovery #2: after voicegod restart, state=%s want READY", st)
	}
	if _, err := sup2.EnsureReady(bootCtx, "stub"); err != nil {
		t.Fatalf("STOP §6 recovery #2: post-restart EnsureReady failed: %v", err)
	}
	t.Log("CR-6 validated: fresh supervisor brings DEAD engine back to READY (no persisted DEAD)")
}

// waitSupState polls the supervisor until name reaches want or the deadline
// elapses. Like waitState in the harness_test.go but accepts any Supervisor.
func waitSupState(t *testing.T, sup *enginehost.Supervisor, name string, want enginehost.State, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if got, ok := sup.State(name); ok && got == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	got, _ := sup.State(name)
	t.Fatalf("engine %q: state %s did not reach %s within %s", name, got, want, within)
}
