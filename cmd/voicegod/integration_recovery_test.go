package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"voicego/internal/config"
	"voicego/internal/dispatch"
	"voicego/internal/metrics"
	enginehost "voicego/internal/plugin"
	"voicego/internal/server"
	sinkfactory "voicego/internal/sink/factory"
	"voicego/internal/transport"
	"voicego/internal/types"
	apisink "voicego/pkg/api/sink"
)

// recoveryHarness bundles the v2.4 recovery integration spine (real stub
// plugin subprocesses, dispatcher, SSIP server on a private temp socket, null
// sink, in-process metrics registry and captured structured logs). Everything
// runs in isolated temp dirs; no production service/socket/audio path is used.
type recoveryHarness struct {
	*integrationHarness
	reg  *metrics.Registry
	logs *lineBuffer
}

func startRecoveryHarness(t *testing.T, eng config.EnginesSection, specs ...stubEngineSpec) *recoveryHarness {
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
	reg := metrics.New()
	logs := &lineBuffer{}
	logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	base := enginehost.Config{
		Logger:           logger,
		Metrics:          reg,
		RuntimeBase:      shortRuntimeBase(t),
		HealthInterval:   20 * time.Millisecond,
		HandshakeTimeout: 10 * time.Second,
		DrainTimeout:     2 * time.Second,
		KillTimeout:      1 * time.Second,
		Backoff: []time.Duration{
			5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond,
			5 * time.Millisecond, 5 * time.Millisecond,
		},
		StableResetAfter: 2 * time.Second,
	}
	sup, err := enginehost.New(applyEngineRecoveryConfig(base, eng), dir, hostSpecs)
	if err != nil {
		t.Fatalf("supervisor New: %v", err)
	}
	registerSupervisorCleanup(t, sup)
	bootCtx, bootCancel := context.WithTimeout(context.Background(), 15*time.Second)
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
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = disp.Shutdown(ctx)
		_ = sup.Shutdown(ctx)
		select {
		case <-serveErr:
		case <-ctx.Done():
		}
	})
	return &recoveryHarness{integrationHarness: h, reg: reg, logs: logs}
}

func recoveryHarnessCounts(reg *metrics.Registry, engine string) (attempts, failures, recoveries uint64, pending, dead bool) {
	snap := reg.Snapshot()
	for _, c := range snap.EngineRecoveryAttempts {
		if c.Engine == engine {
			attempts = c.Count
		}
	}
	for _, c := range snap.EngineRecoveryFailures {
		if c.Engine == engine {
			failures = c.Count
		}
	}
	for _, c := range snap.EngineRecoveries {
		if c.Engine == engine {
			recoveries = c.Count
		}
	}
	for _, e := range snap.EngineRecoveryPending {
		if e.Engine == engine {
			pending = e.Pending
		}
	}
	for _, e := range snap.EngineDead {
		if e.Engine == engine {
			dead = e.Dead
		}
	}
	return
}

func waitRecoveryCond(t *testing.T, desc string, within time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s within %s", desc, within)
}

func TestApplyEngineRecoveryConfig(t *testing.T) {
	// Unset keys leave the enginehost defaults (zero fields).
	cfg := applyEngineRecoveryConfig(enginehost.Config{}, config.EnginesSection{})
	if cfg.DisableRecovery || cfg.RecoveryCooldown != 0 || cfg.RecoveryCooldownMax != 0 || cfg.RecoveryMaxAttempts != 0 {
		t.Errorf("unset mapping = %+v, want unchanged zero fields", cfg)
	}
	// Explicit values map straight through.
	cfg = applyEngineRecoveryConfig(enginehost.Config{}, config.EnginesSection{
		RecoveryCooldownSet:    true,
		RecoveryCooldown:       15 * time.Second,
		RecoveryCooldownMaxSet: true,
		RecoveryCooldownMax:    2 * time.Minute,
		RecoveryMaxAttemptsSet: true,
		RecoveryMaxAttempts:    7,
	})
	if cfg.DisableRecovery || cfg.RecoveryCooldown != 15*time.Second ||
		cfg.RecoveryCooldownMax != 2*time.Minute || cfg.RecoveryMaxAttempts != 7 {
		t.Errorf("explicit mapping = %+v, want 15s/2m/7 enabled", cfg)
	}
	// Explicit recovery_cooldown = "0s" disables recovery.
	cfg = applyEngineRecoveryConfig(enginehost.Config{}, config.EnginesSection{
		RecoveryCooldownSet:    true,
		RecoveryCooldown:       0,
		RecoveryCooldownMaxSet: true,
		RecoveryCooldownMax:    time.Minute,
		RecoveryMaxAttemptsSet: true,
		RecoveryMaxAttempts:    3,
	})
	if !cfg.DisableRecovery || cfg.RecoveryCooldown != 0 {
		t.Errorf("0s mapping = %+v, want DisableRecovery=true", cfg)
	}
}

// TestIntegration_RecoveryQuarantineProbeReady is the v2.4 acceptance test
// (docs/reports/2026-12-21-architect-v2.4-engine-reliability.md §1.7 / §5.1):
// crash loop -> DEAD quarantine -> fast 503/703 while the session stays
// connected and the healthy sibling keeps serving -> automatic inline probe ->
// READY without restarting voicegod -> SPEAK succeeds; metrics and logs carry
// the recovery contract.
func TestIntegration_RecoveryQuarantineProbeReady(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "doomed.marker")
	eng := config.EnginesSection{
		RecoveryCooldownSet:    true,
		RecoveryCooldown:       2 * time.Second,
		RecoveryCooldownMaxSet: true,
		RecoveryCooldownMax:    10 * time.Second,
		RecoveryMaxAttemptsSet: true,
		RecoveryMaxAttempts:    3,
	}
	h := startRecoveryHarness(t, eng,
		stubEngineSpec{name: "healthy", load: enginehost.LoadEager,
			tomlBody: `mode = "silence"
min_duration = "10ms"
duration_per_char = "0s"
`},
		stubEngineSpec{name: "doomed", load: enginehost.LoadEager,
			tomlBody: fmt.Sprintf(`mode = "silence"
crash_marker = %q
crash_after = "200ms"
min_duration = "10ms"
duration_per_char = "0s"
`, marker)},
	)
	waitSupState(t, h.supervisor, "healthy", enginehost.StateReady, 5*time.Second)
	waitSupState(t, h.supervisor, "doomed", enginehost.StateDead, 10*time.Second)
	waitRecoveryCond(t, "doomed quarantined gauges", 2*time.Second, func() bool {
		_, _, _, pending, dead := recoveryHarnessCounts(h.reg, "doomed")
		return pending && dead
	})
	if !h.supervisor.Healthy() {
		t.Fatal("Healthy() = false while doomed is recoverably DEAD")
	}
	if a, _, _, _, _ := recoveryHarnessCounts(h.reg, "doomed"); a != 0 {
		t.Fatalf("recovery attempts during quarantine = %d, want 0", a)
	}

	client := h.dialClient(t)
	client.send(t, "HELLO")
	if _, err := client.expectCode(t, 2*time.Second, 200); err != nil {
		t.Fatalf("HELLO: %v", err)
	}
	client.send(t, "SET self OUTPUT_MODULE doomed")
	if _, err := client.expectCode(t, time.Second, 216); err != nil {
		t.Fatalf("SET OUTPUT_MODULE doomed: %v", err)
	}
	// SPEAK to the quarantined engine fails fast with the existing 225 then 703
	// text-session terminal event; it must not wait for the 2s recovery cooldown.
	start := time.Now()
	client.sendSpeak(t, "to quarantined engine")
	if _, err := client.expectCode(t, 2*time.Second, 225); err != nil {
		t.Fatalf("SPEAK ack: %v", err)
	}
	if _, err := client.expectCode(t, 2*time.Second, 703); err != nil {
		t.Fatalf("SPEAK on quarantined DEAD engine = %v, want 703", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("quarantined SPEAK took %s, want fast failure while cooldown is 2s", elapsed)
	}
	// Session stays connected and the healthy sibling still serves.
	client.send(t, "SET self OUTPUT_MODULE healthy")
	if _, err := client.expectCode(t, time.Second, 216); err != nil {
		t.Fatalf("SET OUTPUT_MODULE healthy: %v", err)
	}
	client.sendSpeak(t, "healthy sibling still speaks")
	if _, err := client.expectCode(t, 3*time.Second, 701); err != nil {
		t.Fatalf("healthy BEGIN: %v", err)
	}
	if _, err := client.expectCode(t, 3*time.Second, 702); err != nil {
		t.Fatalf("healthy END: %v", err)
	}

	// Clear the crash marker so the automatic recovery probe succeeds.
	if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
		t.Fatalf("remove marker: %v", err)
	}
	waitSupState(t, h.supervisor, "doomed", enginehost.StateReady, 10*time.Second)
	waitRecoveryCond(t, "recovery metrics", 2*time.Second, func() bool {
		a, f, r, pending, dead := recoveryHarnessCounts(h.reg, "doomed")
		return a == 1 && f == 0 && r == 1 && !pending && !dead
	})
	var prom bytes.Buffer
	if err := h.reg.WritePrometheus(&prom); err != nil {
		t.Fatalf("WritePrometheus: %v", err)
	}
	promText := prom.String()
	for _, want := range []string{
		`voicegod_engine_recovery_attempts_total{engine="doomed"} 1`,
		`voicegod_engine_recoveries_total{engine="doomed"} 1`,
		`voicegod_engine_dead{engine="doomed"} 0`,
		`voicegod_engine_recovery_pending{engine="doomed"} 0`,
	} {
		if !strings.Contains(promText, want) {
			t.Errorf("/metrics output missing %q:\n%s", want, promText)
		}
	}
	waitRecoveryCond(t, "recovery logs", 2*time.Second, func() bool {
		logs := h.logs.String()
		return strings.Contains(logs, `"msg":"engine dead"`) &&
			strings.Contains(logs, `"recoverable":true`) &&
			strings.Contains(logs, `"msg":"engine recovery attempt"`) &&
			strings.Contains(logs, `"msg":"engine recovered"`) &&
			strings.Contains(logs, `"dead_for_ms"`) &&
			strings.Contains(logs, `"from":"DEAD","to":"READY"`)
	})
	if !h.supervisor.Healthy() {
		t.Fatal("Healthy() = false after recovery")
	}

	// The same session (never reconnected) can SPEAK to the recovered engine.
	client.send(t, "SET self OUTPUT_MODULE doomed")
	if _, err := client.expectCode(t, time.Second, 216); err != nil {
		t.Fatalf("SET OUTPUT_MODULE recovered doomed: %v", err)
	}
	client.sendSpeak(t, "recovered engine speaks")
	if _, err := client.expectCode(t, 3*time.Second, 701); err != nil {
		t.Fatalf("recovered BEGIN: %v", err)
	}
	if _, err := client.expectCode(t, 3*time.Second, 702); err != nil {
		t.Fatalf("recovered END: %v", err)
	}
	client.send(t, "QUIT")
	if _, err := client.expectCode(t, 2*time.Second, 231); err != nil {
		t.Fatalf("QUIT: %v", err)
	}
}

// TestIntegration_RecoveryTerminalWatchdog covers the terminal recovery limit
// and watchdog liveness: recoverable DEAD counts healthy, terminal DEAD (max
// attempts exhausted) clears the pending gauge and is diagnostically unhealthy
// (Supervisor.Healthy false), while the watchdog predicate uses Supervisor.Alive
// and therefore keeps WATCHDOG=1 flowing (ADR-0022 §2.4).
func TestIntegration_RecoveryTerminalWatchdog(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "terminal.marker")
	eng := config.EnginesSection{
		RecoveryCooldownSet:    true,
		RecoveryCooldown:       800 * time.Millisecond,
		RecoveryCooldownMaxSet: true,
		RecoveryCooldownMax:    time.Second,
		RecoveryMaxAttemptsSet: true,
		RecoveryMaxAttempts:    1,
	}
	h := startRecoveryHarness(t, eng, stubEngineSpec{
		name: "doomed", load: enginehost.LoadEager,
		tomlBody: fmt.Sprintf(`mode = "silence"
crash_marker = %q
crash_after = "400ms"
min_duration = "10ms"
duration_per_char = "0s"
`, marker),
	})
	waitSupState(t, h.supervisor, "doomed", enginehost.StateDead, 10*time.Second)
	waitRecoveryCond(t, "recoverable DEAD before probe", 2*time.Second, func() bool {
		_, _, _, pending, dead := recoveryHarnessCounts(h.reg, "doomed")
		return pending && dead && h.supervisor.Healthy()
	})
	srvHealthy := &fakeHealthy{}
	srvHealthy.ok.Store(true)
	if !daemonHealthy(srvHealthy, h.supervisor)() {
		t.Fatal("daemonHealthy = false while DEAD recovery is pending, want true (keepalive kept)")
	}
	// Marker stays: the single allowed probe fails and recovery goes terminal.
	waitRecoveryCond(t, "terminal DEAD after max attempts", 5*time.Second, func() bool {
		a, f, r, pending, dead := recoveryHarnessCounts(h.reg, "doomed")
		return a == 1 && f == 1 && r == 0 && !pending && dead &&
			!h.supervisor.Healthy()
	})
	if h.supervisor.Alive() != true {
		t.Fatal("Supervisor.Alive() = false after terminal DEAD, want true")
	}
	if !daemonHealthy(srvHealthy, h.supervisor)() {
		t.Fatal("daemonHealthy = false after terminal DEAD, want true (keepalive kept while daemon alive; ADR-0022 §2.4)")
	}
	waitRecoveryCond(t, "terminal log", time.Second, func() bool {
		logs := h.logs.String()
		return strings.Contains(logs, `"terminal":true`) &&
			strings.Contains(logs, `"reason":"max_recovery_attempts"`)
	})
	if _, err := h.supervisor.EnsureReady(context.Background(), "doomed"); err == nil ||
		!strings.Contains(err.Error(), "dead") {
		t.Errorf("EnsureReady terminal = %v, want ErrEngineDead", err)
	}
}
