//go:build jack_real && linux

package main

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"voicego/internal/dispatch"
	"voicego/internal/metrics"
	enginehost "voicego/internal/plugin"
	"voicego/internal/server"
	sinkfactory "voicego/internal/sink/factory"
	"voicego/internal/testutil"
	"voicego/internal/transport"
	inttypes "voicego/internal/types"
	apisink "voicego/pkg/api/sink"
	apitypes "voicego/pkg/api/types"
)

// TestJackDummyLiveDaemonStopRestartReconnect exercises the daemon-level
// ADR-0006 contract with an isolated test voicegod pipeline (in-process
// dispatcher + SSIP server over a private socket, stub engine plugin, real
// libjack jack2 sink) and a private `jackd -d dummy` started by the test:
//
//  1. first SPEAK opens the real JACK sink, emits 701 BEGIN;
//  2. stopping ONLY the private jackd process group makes the active utterance
//     fail once (703), increments voicegod_sink_device_loss_total{module="jack2",
//     kind="lost"}, and leaves the server responsive (HELLO 200);
//  3. restarting jackd on the same private server name lets a fresh SPEAK
//     reopen a new sink handle (SinkOpensOK increases) and complete 701/702;
//  4. shutdown returns without hanging.
//
// Opt-in only: VOICEGO_JACK_DUMMY_LIVE=1 (scripts/test_jack_dummy_live.sh).
// It never references ~/.local/bin/voicegod, the production socket, or the
// owner's live JACK/PipeWire server; all scratch files live in a fresh
// /tmp/<uid>/voicego-test/jack-live-* directory and cleanup signals only the
// process group this test started.
func TestJackDummyLiveDaemonStopRestartReconnect(t *testing.T) {
	testutil.RequireJackDummyOptIn(t)
	jd := testutil.StartJackDummy(t)

	logger := slog.New(slog.DiscardHandler)
	reg := metrics.New()

	specs := []stubEngineSpec{{
		name: "stub",
		load: enginehost.LoadEager,
		tomlBody: "mode = \"silence\"\n" +
			"duration_per_char = \"100ms\"\n" +
			"min_duration = \"100ms\"\n",
	}}
	dir := pluginDirFor(t, specs...)
	hostSpecs := make([]enginehost.EngineSpec, 0, len(specs))
	for _, s := range specs {
		hostSpecs = append(hostSpecs, enginehost.EngineSpec{
			Name:       s.name,
			Load:       s.load,
			ConfigPath: writeStubTOML(t, s.tomlBody),
		})
	}
	sup, err := enginehost.New(enginehost.Config{
		Logger:           logger,
		Metrics:          reg,
		RuntimeBase:      shortRuntimeBase(t),
		HealthInterval:   20 * time.Millisecond,
		HandshakeTimeout: 10 * time.Second,
		DrainTimeout:     2 * time.Second,
		KillTimeout:      1 * time.Second,
		Backoff:          []time.Duration{5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond},
	}, dir, hostSpecs)
	if err != nil {
		t.Fatalf("supervisor New: %v", err)
	}
	registerSupervisorCleanup(t, sup)
	bootCtx, bootCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer bootCancel()
	if err := sup.Boot(bootCtx); err != nil {
		t.Fatalf("supervisor Boot: %v", err)
	}

	jackPlugin, err := sinkfactory.New("jack2", logger)
	if err != nil {
		t.Fatalf("sinkfactory.New(jack2): %v", err)
	}
	jackExtra := map[string]any{
		"client_name":    "voicego-jack-live-daemon",
		"drain_fudge_ms": 20,
		"ring_periods":   8,
	}
	sinks := map[string]apisink.Plugin{"jack2": jackPlugin}
	outputs := map[string]apisink.Config{"jack2": {Name: "jack2", Extra: jackExtra}}
	disp, err := dispatch.New(routerAdapter{sup: sup}, sinks, outputs,
		dispatch.Defaults{Engine: "stub", OutputModule: "jack2"},
		dispatch.Config{
			QueueSize:       8,
			IdleTTL:         2 * time.Second,
			SinkOpenTimeout: 1500 * time.Millisecond,
			Metrics:         reg,
			SinkFactory: func(module string) (apisink.Plugin, error) {
				return sinkfactory.New(module, logger)
			},
		}, logger)
	if err != nil {
		t.Fatalf("dispatch.New: %v", err)
	}

	// Private socket inside our isolated run dir; never the production path.
	socketPath := filepath.Join(jd.Dir, "voicegod.sock")
	serverDefaults := configDefaults("stub")
	serverDefaults.OutputModule = "jack2"
	srv, err := server.New(t.Context(),
		[]server.Listener{server.NewListener(transport.NewUnix(socketPath), server.Policy{})},
		disp, inttypes.NewAtomicIDSource(), logger, serverDefaults, 0)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	srv.SetEngineDirectory(engineDirAdapter{sup: sup})
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(t.Context()) }()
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

	client := dialUnixClient(t, socketPath)
	client.send(t, "HELLO")
	if _, err := client.expectCode(t, 2*time.Second, 200); err != nil {
		t.Fatalf("HELLO: %v\njackd log:\n%s", err, jd.LogTail())
	}

	// 1. Long utterance opens the real JACK sink and begins.
	longText := "jack live lifecycle long utterance jack live lifecycle"
	client.sendSpeak(t, longText)
	if _, err := client.expectCode(t, 8*time.Second, 225); err != nil {
		t.Fatalf("first SPEAK 225 (JACK sink open): %v\njackd log:\n%s", err, jd.LogTail())
	}
	if _, err := client.expectCode(t, 8*time.Second, 701); err != nil {
		t.Fatalf("first SPEAK 701 BEGIN: %v\njackd log:\n%s", err, jd.LogTail())
	}

	// 2. Stop only our private dummy jackd and observe the ADR-0006 loss path.
	jd.Stop()
	if err := waitFor(6*time.Second, func() bool {
		return deviceLossCount(reg.Snapshot(), "jack2", "lost") >= 1
	}); err != nil {
		t.Fatalf("sink_device_loss_total{module=jack2,kind=lost} not recorded: %v\njackd log:\n%s", err, jd.LogTail())
	}
	if _, err := client.expectCode(t, 6*time.Second, 703); err != nil {
		t.Fatalf("active SPEAK after jackd stop did not fail with 703: %v", err)
	}
	if got := deviceLossCount(reg.Snapshot(), "jack2", "lost"); got != 1 {
		t.Fatalf("sink_device_loss_total{module=jack2,kind=lost}=%d, want exactly 1", got)
	}

	// Server must stay responsive (no crash/hang) while the device is down.
	client.send(t, "HELLO")
	if _, err := client.expectCode(t, 2*time.Second, 200); err != nil {
		t.Fatalf("HELLO after device loss: %v", err)
	}

	// 3. Restart jackd, wait until a real JACK client can connect, then verify
	// the dispatcher reopens a fresh handle for the next utterance.
	jd.Restart()
	waitDummyJackReady(t, jd, logger)
	opensBefore := reg.Snapshot().SinkOpensOK
	client.sendSpeak(t, "ok")
	if _, err := client.expectCode(t, 8*time.Second, 225); err != nil {
		t.Fatalf("SPEAK after jackd restart 225: %v\njackd log:\n%s", err, jd.LogTail())
	}
	if _, err := client.expectCode(t, 8*time.Second, 701); err != nil {
		t.Fatalf("SPEAK after jackd restart 701: %v\njackd log:\n%s", err, jd.LogTail())
	}
	if _, err := client.expectCode(t, 8*time.Second, 702); err != nil {
		t.Fatalf("SPEAK after jackd restart 702: %v\njackd log:\n%s", err, jd.LogTail())
	}
	if got := reg.Snapshot().SinkOpensOK; got <= opensBefore {
		t.Fatalf("SinkOpensOK=%d after restart, want > %d (fresh handle reopen)", got, opensBefore)
	}
	if got := deviceLossCount(reg.Snapshot(), "jack2", "reset"); got != 0 {
		t.Fatalf("unexpected sink_device_loss_total{module=jack2,kind=reset}=%d", got)
	}
	// Still responsive after recovery.
	client.send(t, "HELLO")
	if _, err := client.expectCode(t, 2*time.Second, 200); err != nil {
		t.Fatalf("HELLO after recovery: %v", err)
	}
}

// waitFor polls cond until it returns true or the timeout expires.
func waitFor(timeout time.Duration, cond func() bool) error {
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("condition not met within %s", timeout)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// deviceLossCount returns the current counter value for (module, kind).
func deviceLossCount(snap metrics.Snapshot, module, kind string) uint64 {
	var n uint64
	for _, c := range snap.SinkDeviceLoss {
		if c.Module == module && c.Kind == kind {
			n = c.Count
		}
	}
	return n
}

// waitDummyJackReady waits until a separate throwaway real-jack2 client can
// open against the restarted private dummy server. The probe uses the sink
// factory directly so it does not perturb dispatcher open metrics.
func waitDummyJackReady(t *testing.T, jd *testutil.JackDummy, logger *slog.Logger) {
	t.Helper()
	cfg := apisink.Config{
		Name: "jack2",
		Format: apitypes.PCMFormat{
			SampleRate:   22050,
			Channels:     1,
			SampleFormat: apitypes.FormatS16LE,
		},
		Extra: map[string]any{"client_name": "voicego-jack-live-probe"},
	}
	deadline := time.Now().Add(10 * time.Second)
	var lastErr error
	for {
		p, err := sinkfactory.New("jack2", logger)
		if err != nil {
			t.Fatalf("probe sinkfactory.New(jack2): %v", err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		err = p.Open(ctx, cfg)
		cancel()
		if err == nil {
			_ = p.Close()
			return
		}
		lastErr = err
		_ = p.Close()
		if time.Now().After(deadline) {
			t.Fatalf("private dummy jackd did not accept clients within 10s: %v\njackd log:\n%s", lastErr, jd.LogTail())
		}
		time.Sleep(100 * time.Millisecond)
	}
}
