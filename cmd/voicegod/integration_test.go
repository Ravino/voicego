// Phase 4.4 integration gate. End-to-end tests against the engine-PLUGIN
// supervisor (cmd/voicego-engine-stub over gRPC) + the null sink, driving an
// SSIP client over a tmp UNIX socket. The in-process engine path is superseded;
// every scenario routes SPEAK through the supervisor (SSIP → dispatcher → stub
// plugin → null sink).
package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"voicego/internal/config"
	enginehost "voicego/internal/plugin"
)

// configDefaults builds a minimal [defaults] block for the given engine.
func configDefaults(engineName string) config.DefaultsSection {
	return config.DefaultsSection{
		Engine:       engineName,
		Language:     "en-US",
		Voice:        "stub-en-us",
		OutputModule: "null",
	}
}

// defaultsNull is the [defaults] block used by the transport / binary / X-verb
// compatibility tests via startHarness. Engine "null" boots a stub named
// "voicego-engine-null" (the in-process null engine is superseded).
var defaultsNull = config.DefaultsSection{
	Engine:       "null",
	Language:     "und",
	Voice:        "stub-en-us",
	OutputModule: "null",
}

// dialUnixClient opens a fresh SSIP connection wrapped in bufio readers and
// spawns a reader goroutine fanning every received frame onto a channel.
func dialUnixClient(t *testing.T, socketPath string) *ssipClient {
	t.Helper()
	conn, err := net.Dial("unix", socketPath)
	if err != nil {
		t.Fatalf("integration: dial: %v", err)
	}
	c := &ssipClient{
		conn:   conn,
		r:      bufio.NewReader(conn),
		frames: make(chan ssipFrame, 64),
		stop:   make(chan struct{}),
	}
	go c.readFrames()
	t.Cleanup(func() {
		close(c.stop)
		_ = conn.Close()
	})
	// Notifications default off (upstream speech-dispatcher behaviour); these
	// integration scenarios assert 701/702/703 lifecycle events, so subscribe
	// the session to all events (the stock Python SSIPClient does the same
	// during its handshake).
	c.subscribeAll(t)
	return c
}

// subscribeAll enables all notification events on this session and consumes
// the 220 ack so tests start with a clean frame stream.
func (c *ssipClient) subscribeAll(tb testing.TB) {
	tb.Helper()
	c.sendTB(tb, "SET self NOTIFICATION all on")
	if _, err := c.expectCodeTB(tb, 2*time.Second, 220); err != nil {
		tb.Fatalf("subscribe all notifications: %v", err)
	}
}

// ssipFrame is one complete SSIP wire frame.
type ssipFrame struct {
	code int
	body []string
}

type ssipClient struct {
	conn       net.Conn
	r          *bufio.Reader
	frames     chan ssipFrame
	stop       chan struct{}
	bufferedMu sync.Mutex
	buffered   []ssipFrame
}

func (c *ssipClient) readFrames() {
	defer close(c.frames)
	var pending []string
	for {
		line, err := c.r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		if len(line) < 4 || !isDigit(line[0]) || !isDigit(line[1]) || !isDigit(line[2]) {
			continue
		}
		code, _ := strconv.Atoi(line[:3])
		sep := line[3]
		body := line[4:]
		if sep == '-' {
			pending = append(pending, body)
			continue
		}
		copyBody := append([]string(nil), pending...)
		copyBody = append(copyBody, body)
		select {
		case c.frames <- ssipFrame{code: code, body: copyBody}:
		case <-c.stop:
			return
		}
		pending = nil
	}
}

func (c *ssipClient) send(t *testing.T, line string) {
	t.Helper()
	if _, err := io.WriteString(c.conn, line+"\r\n"); err != nil {
		t.Fatalf("ssipClient: send %q: %v", line, err)
	}
}

func (c *ssipClient) sendSpeak(t *testing.T, text string) {
	t.Helper()
	if _, err := io.WriteString(c.conn, "SPEAK\r\n"+text+"\r\n.\r\n"); err != nil {
		t.Fatalf("ssipClient: sendSpeak: %v", err)
	}
}

func (c *ssipClient) expectFrame(t *testing.T, deadline time.Duration, predicate func(ssipFrame) bool) (ssipFrame, error) {
	t.Helper()
	end := time.Now().Add(deadline)
	c.bufferedMu.Lock()
	for i, fr := range c.buffered {
		if predicate(fr) {
			c.buffered = append(c.buffered[:i], c.buffered[i+1:]...)
			c.bufferedMu.Unlock()
			return fr, nil
		}
	}
	c.bufferedMu.Unlock()

	for {
		select {
		case fr, ok := <-c.frames:
			if !ok {
				return ssipFrame{}, fmt.Errorf("expectFrame: connection closed")
			}
			if predicate(fr) {
				return fr, nil
			}
			c.bufferedMu.Lock()
			c.buffered = append(c.buffered, fr)
			c.bufferedMu.Unlock()
		case <-time.After(time.Until(end)):
			return ssipFrame{}, fmt.Errorf("expectFrame: timeout")
		}
	}
}

func (c *ssipClient) expectCode(t *testing.T, deadline time.Duration, code int) (ssipFrame, error) {
	t.Helper()
	return c.expectFrame(t, deadline, func(fr ssipFrame) bool { return fr.code == code })
}

func isDigit(b byte) bool { return b >= '0' && b <= '9' }

// contextShut returns a background context with the given timeout (shutdown
// must not use a test-scoped ctx that may already be cancelled).
func contextShut(d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), d)
}

// TestIntegration_HappyPath_SpeakStub drives HELLO + SPEAK against an eager stub
// and asserts the 225/701/702 sequence (silence streamed through the dispatcher
// → null sink) within the latency budget.
func TestIntegration_HappyPath_SpeakStub(t *testing.T) {
	h := startStubHarness(t, "stub", stubEngineSpec{name: "stub", load: enginehost.LoadEager,
		tomlBody: "mode = \"silence\"\nduration_per_char = \"1ms\"\nmin_duration = \"10ms\""})

	client := h.dialClient(t)
	client.send(t, "HELLO")
	if _, err := client.expectCode(t, 2*time.Second, 200); err != nil {
		t.Fatalf("read HELLO reply: %v", err)
	}

	speakStart := time.Now()
	client.sendSpeak(t, "test utterance")
	if _, err := client.expectCode(t, 2*time.Second, 225); err != nil {
		t.Fatalf("read SPEAK ack: %v", err)
	}
	if _, err := client.expectCode(t, 2*time.Second, 701); err != nil {
		t.Fatalf("read BEGIN: %v", err)
	}
	beginLatency := time.Since(speakStart)
	if beginLatency > 200*time.Millisecond {
		t.Fatalf("BEGIN latency too high: %s", beginLatency)
	}
	if _, err := client.expectCode(t, 2*time.Second, 702); err != nil {
		t.Fatalf("read END: %v", err)
	}

	client.send(t, "QUIT")
	_, _ = client.expectCode(t, 2*time.Second, 231)
}

// TestIntegration_SetSecondEngineThenSpeak is the exact case that 502'd in the
// monolith: two eager stubs, SET OUTPUT_MODULE to the second → 216 instant →
// SPEAK works (D1 fix + plugin routing).
func TestIntegration_SetSecondEngineThenSpeak(t *testing.T) {
	// Engine names are lowercase: SSIP SET OUTPUT_MODULE lowercases its value
	// (speech-dispatcher convention), so the discovered engine name must match.
	h := startStubHarness(t, "stub1",
		stubEngineSpec{name: "stub1", load: enginehost.LoadEager, tomlBody: "mode=\"silence\"\nmin_duration=\"10ms\""},
		stubEngineSpec{name: "stub2", load: enginehost.LoadEager, tomlBody: "mode=\"silence\"\nmin_duration=\"10ms\""})

	client := h.dialClient(t)
	client.send(t, "HELLO")
	if _, err := client.expectCode(t, 2*time.Second, 200); err != nil {
		t.Fatalf("HELLO: %v", err)
	}
	// Speak on the default (stub1) first; consume its full sequence so no stale
	// frame lingers in the client's reorder buffer.
	client.sendSpeak(t, "one")
	if _, err := client.expectCode(t, 2*time.Second, 225); err != nil {
		t.Fatalf("first SPEAK ack: %v", err)
	}
	if _, err := client.expectCode(t, 2*time.Second, 701); err != nil {
		t.Fatalf("first SPEAK BEGIN: %v", err)
	}
	if _, err := client.expectCode(t, 2*time.Second, 702); err != nil {
		t.Fatalf("first SPEAK END: %v", err)
	}
	// Switch to stub2: 216 must be instant.
	setStart := time.Now()
	client.send(t, "SET self OUTPUT_MODULE stub2")
	if _, err := client.expectCode(t, time.Second, 216); err != nil {
		t.Fatalf("SET OUTPUT_MODULE stub2: %v", err)
	}
	if elapsed := time.Since(setStart); elapsed > 200*time.Millisecond {
		t.Fatalf("SET 216 not instant: %s", elapsed)
	}
	// SPEAK on stub2 works (the monolith 502'd here).
	client.sendSpeak(t, "two")
	if _, err := client.expectCode(t, 2*time.Second, 701); err != nil {
		t.Fatalf("stub2 BEGIN: %v", err)
	}
	if _, err := client.expectCode(t, 2*time.Second, 702); err != nil {
		t.Fatalf("stub2 END: %v", err)
	}

	client.send(t, "QUIT")
	_, _ = client.expectCode(t, 2*time.Second, 231)
}

// TestIntegration_LazyEngineSpawnsOnSpeak: a lazy engine — SET OUTPUT_MODULE
// returns 216 instant (KickSpawn), then SPEAK blocks until the spawn completes
// and succeeds.
func TestIntegration_LazyEngineSpawnsOnSpeak(t *testing.T) {
	h := startStubHarness(t, "stub1",
		stubEngineSpec{name: "stub1", load: enginehost.LoadEager, tomlBody: "mode=\"silence\"\nmin_duration=\"10ms\""},
		stubEngineSpec{name: "lazy", load: enginehost.LoadLazy, tomlBody: "mode=\"silence\"\nmin_duration=\"10ms\""})

	client := h.dialClient(t)
	client.send(t, "HELLO")
	if _, err := client.expectCode(t, 2*time.Second, 200); err != nil {
		t.Fatalf("HELLO: %v", err)
	}
	client.send(t, "SET self OUTPUT_MODULE lazy")
	if _, err := client.expectCode(t, time.Second, 216); err != nil {
		t.Fatalf("SET lazy: %v", err)
	}
	client.sendSpeak(t, "lazy hello")
	if _, err := client.expectCode(t, 5*time.Second, 701); err != nil {
		t.Fatalf("lazy BEGIN (blocked on spawn): %v", err)
	}
	if _, err := client.expectCode(t, 2*time.Second, 702); err != nil {
		t.Fatalf("lazy END: %v", err)
	}

	client.send(t, "QUIT")
	_, _ = client.expectCode(t, 2*time.Second, 231)
}

// TestIntegration_DeadEngine503: a stub configured to crash-loop reaches DEAD;
// a text-session SPEAK to it gets 225 then the 7xx-safe terminal 703 CANCELED
// event (binary sessions carry the id-keyed 503 ERR ENGINE_DEAD reply).
func TestIntegration_DeadEngine503(t *testing.T) {
	marker := t.TempDir() + "/crash.marker"
	// crash_after must comfortably exceed cold plugin startup + go-plugin
	// handshake + catalog RPCs: the stub arms this timer before serving, and
	// if it fires before READY the first spawn fails mid-handshake and is
	// EXCLUDED (boot-time spawn failures are terminal, not restarts), so Boot
	// sees zero engines. Under a loaded CI runner a 20ms budget lost that race.
	h := startStubHarness(t, "dead",
		stubEngineSpec{name: "dead", load: enginehost.LoadEager,
			tomlBody: "mode=\"silence\"\ncrash_marker=\"" + marker + "\"\ncrash_after=\"2s\""})

	// Wait for the first READY process to crash and the supervisor to exhaust
	// the (fast) restart budget → DEAD.
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		st, ok := h.supervisor.State("dead")
		if ok && st == enginehost.StateDead {
			break
		}
		if ok && st == enginehost.StateExcluded {
			t.Fatalf("engine EXCLUDED before reaching READY: crash_after fired during handshake (state=%s)", st)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if st, _ := h.supervisor.State("dead"); st != enginehost.StateDead {
		t.Fatalf("engine never reached DEAD (state=%s)", st)
	}

	client := h.dialClient(t)
	client.send(t, "HELLO")
	if _, err := client.expectCode(t, 2*time.Second, 200); err != nil {
		t.Fatalf("HELLO: %v", err)
	}
	client.sendSpeak(t, "to a dead engine")
	if _, err := client.expectCode(t, 2*time.Second, 225); err != nil {
		t.Fatalf("SPEAK ack: %v", err)
	}
	if _, err := client.expectCode(t, 3*time.Second, 703); err != nil {
		t.Fatalf("expected 703 CANCELED event for the failed SPEAK: %v", err)
	}

	client.send(t, "QUIT")
	_, _ = client.expectCode(t, 2*time.Second, 231)
}

// TestIntegration_IndexMark700: a stub configured to emit a mark yields a 700
// INDEX_MARK event between BEGIN and END.
func TestIntegration_IndexMark700(t *testing.T) {
	h := startStubHarness(t, "stub", stubEngineSpec{name: "stub", load: enginehost.LoadEager,
		tomlBody: "mode=\"silence\"\nmin_duration=\"100ms\"\nemit_marks=true\nmarks=[\"m1@20ms\"]"})

	client := h.dialClient(t)
	client.send(t, "HELLO")
	if _, err := client.expectCode(t, 2*time.Second, 200); err != nil {
		t.Fatalf("HELLO: %v", err)
	}
	client.sendSpeak(t, "with a mark inside")
	if _, err := client.expectCode(t, 2*time.Second, 701); err != nil {
		t.Fatalf("BEGIN: %v", err)
	}
	mark, err := client.expectCode(t, 3*time.Second, 700)
	if err != nil {
		t.Fatalf("INDEX_MARK 700: %v", err)
	}
	if len(mark.body) == 0 || !strings.Contains(strings.Join(mark.body, " "), "m1") {
		t.Fatalf("700 frame did not carry mark name m1: %v", mark.body)
	}
	if _, err := client.expectCode(t, 2*time.Second, 702); err != nil {
		t.Fatalf("END: %v", err)
	}

	client.send(t, "QUIT")
	_, _ = client.expectCode(t, 2*time.Second, 231)
}

// TestIntegration_CancelMidStream: a slow_synth stub holds the first chunk for a
// long delay; CANCEL self during that window tears down the gRPC stream (the
// guaranteed stop, §2.3) and yields 703 CANCELED promptly. (With the null sink
// there is no backpressure to pace a completed-audio stream, so the cancellation
// window is the first-chunk delay — the realistic "engine still working" case.)
func TestIntegration_CancelMidStream(t *testing.T) {
	h := startStubHarness(t, "slow", stubEngineSpec{name: "slow", load: enginehost.LoadEager,
		tomlBody: "mode=\"slow_synth\"\nfirst_chunk_delay=\"3s\"\nmin_duration=\"10ms\""})

	client := h.dialClient(t)
	client.send(t, "HELLO")
	if _, err := client.expectCode(t, 2*time.Second, 200); err != nil {
		t.Fatalf("HELLO: %v", err)
	}
	client.sendSpeak(t, "a long utterance the engine takes its time on")
	if _, err := client.expectCode(t, 2*time.Second, 225); err != nil {
		t.Fatalf("SPEAK ack: %v", err)
	}
	// Let the SPEAK reach the engine (which is now blocked on first_chunk_delay).
	time.Sleep(100 * time.Millisecond)
	cancelStart := time.Now()
	client.send(t, "CANCEL self")
	if _, err := client.expectCode(t, time.Second, 703); err != nil {
		t.Fatalf("CANCEL event 703: %v", err)
	}
	if elapsed := time.Since(cancelStart); elapsed > 500*time.Millisecond {
		t.Fatalf("cancel propagation too slow: %s", elapsed)
	}

	client.send(t, "QUIT")
	_, _ = client.expectCode(t, 2*time.Second, 231)
}

// TestIntegration_ShutdownGrace enqueues a long SPEAK then shuts down within the
// grace deadline (server → dispatcher → supervisor).
func TestIntegration_ShutdownGrace(t *testing.T) {
	h := startStubHarness(t, "slow", stubEngineSpec{name: "slow", load: enginehost.LoadEager,
		tomlBody: "mode=\"slow_synth\"\nfirst_chunk_delay=\"5s\"\nmin_duration=\"10ms\""})

	client := h.dialClient(t)
	client.send(t, "HELLO")
	if _, err := client.expectCode(t, 2*time.Second, 200); err != nil {
		t.Fatalf("HELLO: %v", err)
	}
	client.sendSpeak(t, "long utterance")
	if _, err := client.expectCode(t, 2*time.Second, 225); err != nil {
		t.Fatalf("SPEAK ack: %v", err)
	}
	// The synth is in-flight (blocked on the 5s first-chunk delay) when we shut
	// down — exercising the drain → stream-cancel → supervisor-teardown path.
	time.Sleep(100 * time.Millisecond)

	ctxShut, cancel := contextShut(3 * time.Second)
	defer cancel()
	if err := h.server.Shutdown(ctxShut); err != nil {
		t.Fatalf("server shutdown: %v", err)
	}
	if err := h.dispatcher.Shutdown(ctxShut); err != nil {
		t.Fatalf("dispatcher shutdown: %v", err)
	}
	if err := h.supervisor.Shutdown(ctxShut); err != nil {
		t.Fatalf("supervisor shutdown: %v", err)
	}
}

// TestIntegration_CascadeExcludeAndServe: one stub validate-fails (excluded),
// the other serves. The server boots and SPEAK on the survivor works.
func TestIntegration_CascadeExcludeAndServe(t *testing.T) {
	h := startStubHarness(t, "good",
		stubEngineSpec{name: "good", load: enginehost.LoadEager, tomlBody: "mode=\"silence\"\nmin_duration=\"10ms\""},
		stubEngineSpec{name: "bad", load: enginehost.LoadEager, tomlBody: "mode=\"validate_fail\""})

	// The bad engine is EXCLUDED; the good one is READY.
	if st, _ := h.supervisor.State("bad"); st != enginehost.StateExcluded {
		t.Fatalf("bad engine state=%s want EXCLUDED", st)
	}
	if st, _ := h.supervisor.State("good"); st != enginehost.StateReady {
		t.Fatalf("good engine state=%s want READY", st)
	}

	client := h.dialClient(t)
	client.send(t, "HELLO")
	if _, err := client.expectCode(t, 2*time.Second, 200); err != nil {
		t.Fatalf("HELLO: %v", err)
	}
	// LIST OUTPUT_MODULES must list "good" but NOT the excluded "bad".
	client.send(t, "LIST OUTPUT_MODULES")
	fr, err := client.expectCode(t, 2*time.Second, 250)
	if err != nil {
		t.Fatalf("LIST OUTPUT_MODULES: %v", err)
	}
	joined := strings.Join(fr.body, "\n")
	if !strings.Contains(joined, "good") {
		t.Fatalf("LIST OUTPUT_MODULES missing good: %v", fr.body)
	}
	if strings.Contains(joined, "bad") {
		t.Fatalf("LIST OUTPUT_MODULES must not list excluded bad: %v", fr.body)
	}
	// SPEAK on the survivor works.
	client.sendSpeak(t, "survivor")
	if _, err := client.expectCode(t, 2*time.Second, 702); err != nil {
		t.Fatalf("survivor END: %v", err)
	}

	client.send(t, "QUIT")
	_, _ = client.expectCode(t, 2*time.Second, 231)
}

// TestIntegration_CascadeAllFailFatal: every eager engine validate-fails → Boot
// is fatal (zero engines available, D-V2-3). Verified directly against the
// supervisor (the harness asserts via a standalone Boot).
func TestIntegration_CascadeAllFailFatal(t *testing.T) {
	dir := pluginDirFor(t, stubEngineSpec{name: "bad1"}, stubEngineSpec{name: "bad2"})
	specs := []enginehost.EngineSpec{
		{Name: "bad1", Load: enginehost.LoadEager, ConfigPath: writeStubTOML(t, "mode=\"validate_fail\"")},
		{Name: "bad2", Load: enginehost.LoadEager, ConfigPath: writeStubTOML(t, "mode=\"validate_fail\"")},
	}
	sup, err := enginehost.New(enginehost.Config{
		RuntimeBase:      shortRuntimeBase(t),
		HandshakeTimeout: 10 * time.Second,
		Backoff:          []time.Duration{5 * time.Millisecond},
	}, dir, specs)
	if err != nil {
		t.Fatalf("supervisor New: %v", err)
	}
	ctx, cancel := contextShut(15 * time.Second)
	defer cancel()
	t.Cleanup(func() {
		sc, c := contextShut(3 * time.Second)
		defer c()
		_ = sup.Shutdown(sc)
	})
	if err := sup.Boot(ctx); err == nil {
		t.Fatal("Boot must be FATAL when zero engines are available (D-V2-3)")
	}
}

// TestIntegration_HelpVerb verifies the HELP multi-line reply still works.
func TestIntegration_HelpVerb(t *testing.T) {
	h := startStubHarness(t, "stub", stubEngineSpec{name: "stub", load: enginehost.LoadEager, tomlBody: "mode=\"silence\""})
	client := h.dialClient(t)
	client.send(t, "HELP")
	fr, err := client.expectCode(t, 2*time.Second, 248)
	if err != nil {
		t.Fatalf("HELP: %v", err)
	}
	if len(fr.body) < 2 {
		t.Fatalf("HELP reply too short: %v", fr.body)
	}
}
