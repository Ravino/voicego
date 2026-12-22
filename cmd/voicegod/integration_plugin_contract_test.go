package main

import (
	"strings"
	"testing"
	"time"

	enginehost "voicego/internal/plugin"
)

// TestIntegrationStrictLazySpawnFailureKeepsDaemonUp drives a strict lazy
// engine whose first spawn fails Validate through the full daemon: boot
// succeeds (lazy preflight only), the failure excludes that engine (LIST
// OUTPUT_MODULES drops it), SPEAK on the retained EXCLUDED pin falls back to
// the default healthy sibling (ADR-0017 §2.6), it still serves, and the
// supervisor stays healthy.
func TestIntegrationStrictLazySpawnFailureKeepsDaemonUp(t *testing.T) {
	h := startPauseHarness(t, pauseHarnessOptions{
		defaultEngine: "good",
		specs: []pauseEngineSpec{
			{name: "good", load: enginehost.LoadEager, tomlBody: "mode = \"silence\"\nmin_duration = \"10ms\"\n"},
			{name: "lazybad", load: enginehost.LoadLazy, tomlBody: "mode = \"validate_fail\"\n", validate: enginehost.ValidatePolicyStrict},
		},
	})
	if st, _ := h.supervisor.State("lazybad"); st != enginehost.StateRegistered {
		t.Fatalf("lazybad state after boot = %s, want REGISTERED", st)
	}
	if st, _ := h.supervisor.State("good"); st != enginehost.StateReady {
		t.Fatalf("good state after boot = %s, want READY", st)
	}

	c := h.dialClient(t)
	c.send(t, "HELLO")
	if fr := pauseNextFrame(t, c, 2*time.Second); fr.code != 200 {
		t.Fatalf("HELLO = %d body=%v", fr.code, fr.body)
	}
	c.send(t, "SET self OUTPUT_MODULE lazybad")
	if fr := pauseNextFrame(t, c, 2*time.Second); fr.code != 216 {
		t.Fatalf("SET OUTPUT_MODULE lazybad = %d body=%v, want 216", fr.code, fr.body)
	}
	pauseWaitFor(t, "lazybad excluded after first spawn", 10*time.Second, func() bool {
		st, _ := h.supervisor.State("lazybad")
		return st == enginehost.StateExcluded
	})

	// The session's pin stays on lazybad, but SPEAK falls back to the default
	// engine without clearing it (ADR-0017 §2.6).
	id := pauseSpeak(t, c, "engine excluded")
	frames := pauseReadCode(t, c, 702, 4*time.Second)
	if got := eventsForID(frames, id); !eqCodes(got, []int{701, 702}) {
		t.Fatalf("fallback SPEAK events = %v, want [701 702] (no 703)", got)
	}
	if !h.supervisor.Healthy() {
		t.Fatal("supervisor unhealthy after lazy strict spawn failure; daemon must stay up")
	}
	if st, _ := h.supervisor.State("good"); st != enginehost.StateReady {
		t.Fatalf("good state after lazy failure = %s, want READY", st)
	}

	c.send(t, "LIST OUTPUT_MODULES")
	list := pauseReadCode(t, c, 250, 2*time.Second)
	joined := ""
	for _, f := range list {
		joined += strings.Join(f.body, "\n") + "\n"
	}
	if !strings.Contains(joined, "good") {
		t.Fatalf("LIST OUTPUT_MODULES missing good:\n%s", joined)
	}
	if strings.Contains(joined, "lazybad") {
		t.Fatalf("LIST OUTPUT_MODULES still lists excluded lazybad:\n%s", joined)
	}

	c.send(t, "SET self OUTPUT_MODULE good")
	if fr := pauseNextFrame(t, c, 2*time.Second); fr.code != 216 {
		t.Fatalf("SET OUTPUT_MODULE good = %d body=%v, want 216", fr.code, fr.body)
	}
	idGood := pauseSpeak(t, c, "survivor")
	end := pauseReadCode(t, c, 702, 4*time.Second)
	if got := eventsForID(end, idGood); !eqCodes(got, []int{701, 702}) {
		t.Fatalf("survivor events = %v, want [701 702]", got)
	}
	c.send(t, "QUIT")
	_ = pauseReadCode(t, c, 231, 2*time.Second)
}

// TestIntegrationHostControlEnvDoesNotLeakToEngine boots the real daemon with
// hostile host control variables (VOICEGO_ENGINE_*, PLUGIN_*, stale magic
// cookie). The spawned plugin must still complete the go-plugin handshake and
// synthesize normally.
func TestIntegrationHostControlEnvDoesNotLeakToEngine(t *testing.T) {
	t.Setenv("VOICEGO_ENGINE_STANDALONE", "1")
	t.Setenv("VOICEGO_ENGINE_FUTURE_CONTROL", "1")
	t.Setenv("VOICEGO_ENGINE_PLUGIN", "stale-host-cookie")
	t.Setenv("PLUGIN_MIN_PORT", "60000")
	t.Setenv("PLUGIN_UNIX_SOCKET_DIR", "/nonexistent-plugin-socket-dir")
	t.Setenv("PLUGIN_PROTOCOL_VERSIONS", "99")

	h := startStubHarness(t, "stub", stubEngineSpec{
		name: "stub", load: enginehost.LoadEager,
		tomlBody: "mode = \"silence\"\nmin_duration = \"10ms\"\n",
	})
	if st, _ := h.supervisor.State("stub"); st != enginehost.StateReady {
		t.Fatalf("stub state = %s, want READY with hostile host env", st)
	}
	c := h.dialClient(t)
	c.send(t, "HELLO")
	if fr := pauseNextFrame(t, c, 2*time.Second); fr.code != 200 {
		t.Fatalf("HELLO = %d body=%v", fr.code, fr.body)
	}
	id := pauseSpeak(t, c, "env isolated")
	frames := pauseReadCode(t, c, 702, 4*time.Second)
	if got := eventsForID(frames, id); !eqCodes(got, []int{701, 702}) {
		t.Fatalf("events = %v, want [701 702]", got)
	}
	c.send(t, "QUIT")
	_ = pauseReadCode(t, c, 231, 2*time.Second)
}
