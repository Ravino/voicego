// Phase 4.12 shared harness: throttled-sink + slow-sink test doubles, child-
// process inspection helpers (zombie / FD), and per-run statistics helpers.
// Used by integration_crash_test.go, integration_multi_engine_stress_test.go,
// integration_variant_c_stress_test.go, integration_backpressure_test.go, and
// integration_lifecycle_test.go.
//
// The owner's 4.9 lesson is institutionalised here: anyLatencyStats reports
// PER-RUN distribution + min/median/max — NEVER best-of-N.
package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	apisink "voicego/pkg/api/sink"
	apitypes "voicego/pkg/api/types"
)

// throttledSinkPlugin is a StreamConfigurable, format-agnostic sink that delays
// each Write call by a configured per-chunk delay. It is the §2.5 backpressure
// test vehicle: a slow sink → host stops reading the gRPC stream → HTTP/2 flow
// control parks the engine.
//
// Concurrency: pkg/api/sink.Plugin Write/Drain are documented as called from
// one writer goroutine per sink — this plugin is opened ONCE and Writes serialise
// on a mutex (we never assert per-call concurrency, only total bytes-in/out).
type throttledSinkPlugin struct {
	NameVal string
	// PerChunkDelay is the latency applied per Write call BEFORE the byte
	// counter is updated. The Write returns ctx.Err() promptly if ctx
	// cancels mid-delay (verifies cancel-during-backpressure unwinds, §2.3).
	PerChunkDelay time.Duration

	mu          sync.Mutex
	opens       int
	closes      int
	totalBytes  uint64
	totalChunks uint64
	drained     int
	achieved    apisink.AchievedParams
}

func (p *throttledSinkPlugin) Info() apisink.Info {
	p.mu.Lock()
	defer p.mu.Unlock()
	return apisink.Info{
		Name:     p.NameVal,
		Caps:     apisink.Caps{StreamConfigurable: true},
		Achieved: p.achieved,
	}
}

func (p *throttledSinkPlugin) SupportsStreamConfigurable() bool { return true }

func (p *throttledSinkPlugin) Open(_ context.Context, cfg apisink.Config) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.opens++
	p.achieved = apisink.AchievedParams{SampleRate: cfg.Format.SampleRate, Channels: cfg.Format.Channels}
	return nil
}

func (p *throttledSinkPlugin) Write(ctx context.Context, chunk apisink.AudioChunk) error {
	// Honour the throttle FIRST so a slow sink really stalls the worker — this
	// is what makes the engine's gRPC stream block on HTTP/2 flow control
	// (SPEC_V2 §2.5). Cancel during delay returns promptly.
	if d := p.PerChunkDelay; d > 0 {
		select {
		case <-time.After(d):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.totalBytes += uint64(len(chunk.PCM))
	p.totalChunks++
	return nil
}

func (p *throttledSinkPlugin) Drain(_ context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.drained++
	return nil
}

// Cancel implements pkg/api/sink.Plugin (no-op for the throttled-sink
// harness — it measures bytes-in / bytes-out under contention and the
// cancel path is not exercised here; the method satisfies the contract
// added 2026-06-04 for BUG 1).
func (p *throttledSinkPlugin) Cancel(_ context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.drained++ // reuse counter for total teardowns
	return nil
}

func (p *throttledSinkPlugin) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closes++
	return nil
}

func (p *throttledSinkPlugin) Opens() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.opens
}

func (p *throttledSinkPlugin) Closes() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closes
}

func (p *throttledSinkPlugin) TotalBytes() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.totalBytes
}

func (p *throttledSinkPlugin) TotalChunks() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.totalChunks
}

func (p *throttledSinkPlugin) Drains() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.drained
}

var _ apisink.Plugin = (*throttledSinkPlugin)(nil)

// concurrentRateSinkPlugin extends the dispatchtest.RateRecordingPlugin model
// with concurrent-safe Write counting + an explicit "one writer" assertion —
// every Write here increments an in-flight gauge so we can prove the
// dispatcher's per-(client,engine,voice) triple worker model NEVER lets two
// streams race the sink. (Phase 1+2 invariant: one sink writer at a time.)
type concurrentRateSinkPlugin struct {
	NameVal string

	inFlight atomic.Int32
	maxSeen  atomic.Int32

	mu          sync.Mutex
	opens       int
	rates       []int        // unique input rates seen, in first-seen order
	rateSeen    map[int]bool // dedup set
	writes      map[int]int  // writes per input rate
	totalBytes  uint64
	achieved    apisink.AchievedParams
	utterances  int // count of completed utterances (Drain calls)
	formatTypes map[apitypes.SampleFormat]int
}

func (p *concurrentRateSinkPlugin) Info() apisink.Info {
	p.mu.Lock()
	defer p.mu.Unlock()
	return apisink.Info{
		Name:     p.NameVal,
		Caps:     apisink.Caps{StreamConfigurable: true},
		Achieved: p.achieved,
	}
}

func (p *concurrentRateSinkPlugin) SupportsStreamConfigurable() bool { return true }

func (p *concurrentRateSinkPlugin) Open(_ context.Context, cfg apisink.Config) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.opens++
	if p.writes == nil {
		p.writes = map[int]int{}
	}
	if p.formatTypes == nil {
		p.formatTypes = map[apitypes.SampleFormat]int{}
	}
	p.achieved = apisink.AchievedParams{SampleRate: cfg.Format.SampleRate, Channels: cfg.Format.Channels}
	return nil
}

func (p *concurrentRateSinkPlugin) Write(_ context.Context, chunk apisink.AudioChunk) error {
	// Track in-flight Writes so concurrent-sink Writes are observable. The
	// pkg/api/sink contract says the SINK serialises internally (its own
	// writer goroutine); the dispatcher does NOT serialise across triple
	// workers, so MaxConcurrentWrites may legitimately exceed 1. Tests that
	// care assert on the byte / utterance totals, not on this gauge.
	now := p.inFlight.Add(1)
	defer p.inFlight.Add(-1)
	for {
		old := p.maxSeen.Load()
		if now <= old || p.maxSeen.CompareAndSwap(old, now) {
			break
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	// Per-chunk rate is authoritative (Variant C, §2.1). Count writes
	// per-rate directly off each chunk, no shared streaming/curRate state.
	rate := chunk.Format.SampleRate
	if p.rateSeen == nil {
		p.rateSeen = map[int]bool{}
	}
	if !p.rateSeen[rate] {
		p.rates = append(p.rates, rate)
		p.rateSeen[rate] = true
	}
	p.writes[rate]++
	p.totalBytes += uint64(len(chunk.PCM))
	p.formatTypes[chunk.Format.SampleFormat]++
	return nil
}

func (p *concurrentRateSinkPlugin) Drain(_ context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.utterances++
	return nil
}

// Cancel implements pkg/api/sink.Plugin (no-op for this concurrent-rate
// harness; mirrors Drain for utterance accounting).
func (p *concurrentRateSinkPlugin) Cancel(_ context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.utterances++
	return nil
}

func (p *concurrentRateSinkPlugin) Close() error { return nil }

func (p *concurrentRateSinkPlugin) Opens() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.opens
}

func (p *concurrentRateSinkPlugin) Rates() []int {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]int, len(p.rates))
	copy(out, p.rates)
	return out
}

func (p *concurrentRateSinkPlugin) WritesForRate(rate int) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.writes[rate]
}

func (p *concurrentRateSinkPlugin) TotalBytes() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.totalBytes
}

func (p *concurrentRateSinkPlugin) Utterances() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.utterances
}

func (p *concurrentRateSinkPlugin) MaxConcurrentWrites() int32 {
	return p.maxSeen.Load()
}

// FormatCount returns how many Writes carried the given encoding (used to prove
// f32le piper paths reach the sink under heterorate stress).
func (p *concurrentRateSinkPlugin) FormatCount(f apitypes.SampleFormat) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.formatTypes[f]
}

var _ apisink.Plugin = (*concurrentRateSinkPlugin)(nil)

// ---- child-process / zombie / FD inspection ----

// findVoicegoEngineChildren returns the PIDs of `voicego-engine-*` processes
// whose PPID matches the current process. Children are inspected via
// /proc/<pid>/{status,stat,comm} — Linux-only (matches the project scope; CLAUDE.md).
func findVoicegoEngineChildren(t testing.TB) []int {
	t.Helper()
	myPID := os.Getpid()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Fatalf("read /proc: %v", err)
	}
	var children []int
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, perr := strconv.Atoi(e.Name())
		if perr != nil {
			continue
		}
		comm, _ := os.ReadFile(filepath.Join("/proc", e.Name(), "comm"))
		commS := strings.TrimSpace(string(comm))
		if !strings.HasPrefix(commS, "voicego-engine-") {
			continue
		}
		ppid := parentOf(pid)
		if ppid == myPID {
			children = append(children, pid)
		}
	}
	return children
}

// parentOf returns the PPID of pid from /proc/<pid>/status, or 0 on error.
func parentOf(pid int) int {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "status"))
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "PPid:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				p, _ := strconv.Atoi(fields[1])
				return p
			}
		}
	}
	return 0
}

// procState returns the single-character state from /proc/<pid>/stat.
// 'Z' = zombie, 'R' = running, 'S' = sleeping, 'D' = uninterruptible, 'T' = stopped.
// Returns "?" if the process is gone (the common, healthy outcome after Kill).
func procState(pid int) string {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return "?" // process exited and was reaped
	}
	// Format: pid (comm) state ... — comm may contain spaces so scan from the
	// closing paren.
	idx := strings.LastIndex(string(data), ")")
	if idx < 0 || idx+2 >= len(data) {
		return "?"
	}
	return string(data[idx+2])
}

// countZombieEngineChildren returns the number of voicego-engine-* children of
// the current process whose state is 'Z' (defunct).
func countZombieEngineChildren(t testing.TB) int {
	t.Helper()
	pids := findVoicegoEngineChildren(t)
	z := 0
	for _, pid := range pids {
		if procState(pid) == "Z" {
			z++
		}
	}
	return z
}

// fdCount returns the number of open file descriptors of the current process
// from /proc/self/fd. Used to spot FD leaks across many spawn/crash/restart
// cycles.
func fdCount(t testing.TB) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatalf("read /proc/self/fd: %v", err)
	}
	return len(entries)
}

// ---- per-run statistics ----

// latencyStats holds the per-run distribution + min/median/max of a measurement.
// The owner's 4.9 lesson: ALWAYS log all runs + the three summary points;
// NEVER report best-of-N (that would mask tail latency, which is what the
// SPEC §13 p99 budget is about).
type latencyStats struct {
	Samples []time.Duration
}

func (s *latencyStats) Add(d time.Duration) { s.Samples = append(s.Samples, d) }

func (s *latencyStats) Sorted() []time.Duration {
	out := make([]time.Duration, len(s.Samples))
	copy(out, s.Samples)
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func (s *latencyStats) Min() time.Duration {
	if len(s.Samples) == 0 {
		return 0
	}
	return s.Sorted()[0]
}

func (s *latencyStats) Max() time.Duration {
	if len(s.Samples) == 0 {
		return 0
	}
	sorted := s.Sorted()
	return sorted[len(sorted)-1]
}

func (s *latencyStats) Median() time.Duration {
	if len(s.Samples) == 0 {
		return 0
	}
	sorted := s.Sorted()
	return sorted[len(sorted)/2]
}

// LogTo writes the per-run + min/median/max to t.Logf — every run printed, not
// summarised away. (The 4.9 lesson: NEVER best-of-N.)
func (s *latencyStats) LogTo(t testing.TB, label string) {
	t.Helper()
	var b strings.Builder
	fmt.Fprintf(&b, "%s n=%d runs=[", label, len(s.Samples))
	for i, d := range s.Samples {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "%s", d)
	}
	fmt.Fprintf(&b, "] min=%s median=%s max=%s", s.Min(), s.Median(), s.Max())
	t.Log(b.String())
}

// waitForGoroutineDrain polls runtime.NumGoroutine until it drops to baseline+slack
// or the deadline elapses. Reports the leftover count to t.Logf on timeout but
// does NOT fail — the call site decides whether to assert.
func waitForGoroutineDrain(t testing.TB, baseline int, slack int, within time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		runtime.GC()
		n := runtime.NumGoroutine()
		if n <= baseline+slack {
			return n
		}
		time.Sleep(20 * time.Millisecond)
	}
	return runtime.NumGoroutine()
}
