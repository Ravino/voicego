package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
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

// ---- controllable pause-capable integration sink ----

// pauseIntegrationSink is an apisink.Plugin + PauseController + EventSource
// used by the cmd/voicegod PAUSE/RESUME integration tests. It records every
// device operation in order and lets a test introduce deterministic delays or
// gates so the test never relies on fixed sleeps to put an utterance in a
// particular phase.
type pauseIntegrationSink struct {
	mu sync.Mutex

	name string

	ops []string

	openCalls   int
	writeCalls  int // Write invocations that entered the method (incl. blocked)
	writes      int // completed Writes
	pauseCalls  int
	resumeCalls int
	drainCalls  int
	cancelCalls int
	closeCalls  int
	paused      bool

	openGate   chan struct{} // if non-nil, Open waits for close/ctx
	writeGate  chan struct{} // if non-nil, each Write waits for token/close/ctx
	writeDelay time.Duration // per-Write delay (ctx aware)
	pauseGate  chan struct{} // if non-nil, Pause waits for close/ctx
	resumeGate chan struct{} // if non-nil, Resume waits for close/ctx
	pauseOnce  sync.Once

	pauseEntered  chan struct{} // closed on first Pause call
	resumeEntered chan struct{}

	pauseErr  error
	resumeErr error

	eventCh     chan apisink.Event
	eventClosed bool
}

var _ apisink.Plugin = (*pauseIntegrationSink)(nil)
var _ apisink.PauseController = (*pauseIntegrationSink)(nil)
var _ apisink.EventSource = (*pauseIntegrationSink)(nil)

func newPauseIntegrationSink(name string) *pauseIntegrationSink {
	return &pauseIntegrationSink{
		name:    name,
		eventCh: make(chan apisink.Event, 8),
	}
}

func (s *pauseIntegrationSink) Info() apisink.Info {
	return apisink.Info{
		Name: s.name,
		Caps: apisink.Caps{
			StreamConfigurable: true,
			EventSource:        true,
			Pausable:           true,
		},
	}
}

func (s *pauseIntegrationSink) SupportsStreamConfigurable() bool { return true }

func (s *pauseIntegrationSink) Events() <-chan apisink.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.eventCh
}

// emit injects an asynchronous device event (test-driven EventSource).
func (s *pauseIntegrationSink) emit(ev apisink.Event) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.eventClosed {
		return false
	}
	select {
	case s.eventCh <- ev:
		return true
	default:
		return false
	}
}

func (s *pauseIntegrationSink) Open(ctx context.Context, _ apisink.Config) error {
	s.mu.Lock()
	gate := s.openGate
	s.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.openCalls++
	s.paused = false
	s.ops = append(s.ops, "open")
	if s.eventClosed {
		s.eventCh = make(chan apisink.Event, 8)
		s.eventClosed = false
	}
	s.mu.Unlock()
	return nil
}

func (s *pauseIntegrationSink) Write(ctx context.Context, chunk apisink.AudioChunk) error {
	s.mu.Lock()
	s.writeCalls++
	gate := s.writeGate
	delay := s.writeDelay
	s.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if delay > 0 {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	op := "write"
	if len(chunk.PCM) > 0 {
		op = fmt.Sprintf("write:%x", chunk.PCM[0])
	}
	s.mu.Lock()
	s.writes++
	s.ops = append(s.ops, op)
	s.mu.Unlock()
	return nil
}

func (s *pauseIntegrationSink) Drain(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.drainCalls++
	s.paused = false
	s.ops = append(s.ops, "drain")
	s.mu.Unlock()
	return nil
}

func (s *pauseIntegrationSink) Cancel(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.cancelCalls++
	s.paused = false
	s.ops = append(s.ops, "cancel")
	s.mu.Unlock()
	return nil
}

func (s *pauseIntegrationSink) Close() error {
	s.mu.Lock()
	s.closeCalls++
	s.paused = false
	s.ops = append(s.ops, "close")
	if !s.eventClosed {
		close(s.eventCh)
		s.eventClosed = true
	}
	s.mu.Unlock()
	return nil
}

func (s *pauseIntegrationSink) Pause(ctx context.Context) error {
	s.mu.Lock()
	gate := s.pauseGate
	entered := s.pauseEntered
	err := s.pauseErr
	s.mu.Unlock()
	if entered != nil {
		s.pauseOnce.Do(func() { close(entered) })
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.pauseCalls++
	s.paused = true
	s.ops = append(s.ops, "pause")
	s.mu.Unlock()
	return nil
}

func (s *pauseIntegrationSink) Resume(ctx context.Context) error {
	s.mu.Lock()
	gate := s.resumeGate
	entered := s.resumeEntered
	err := s.resumeErr
	s.mu.Unlock()
	if entered != nil {
		select {
		case <-entered:
		default:
			close(entered)
		}
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.resumeCalls++
	s.paused = false
	s.ops = append(s.ops, "resume")
	s.mu.Unlock()
	return nil
}

type pauseSinkSnapshot struct {
	ops         []string
	openCalls   int
	writeCalls  int
	writes      int
	pauseCalls  int
	resumeCalls int
	drainCalls  int
	cancelCalls int
	closeCalls  int
	paused      bool
}

func (s *pauseIntegrationSink) snapshot() pauseSinkSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return pauseSinkSnapshot{
		ops:         append([]string(nil), s.ops...),
		openCalls:   s.openCalls,
		writeCalls:  s.writeCalls,
		writes:      s.writes,
		pauseCalls:  s.pauseCalls,
		resumeCalls: s.resumeCalls,
		drainCalls:  s.drainCalls,
		cancelCalls: s.cancelCalls,
		closeCalls:  s.closeCalls,
		paused:      s.paused,
	}
}

func (s *pauseIntegrationSink) writeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writes
}

// plainIntegrationSink implements only the required Plugin methods (no
// PauseController) to exercise the arbiter's host fallback path end to end.
type plainIntegrationSink struct {
	mu sync.Mutex

	name        string
	ops         []string
	openCalls   int
	writeCalls  int
	writes      int
	drainCalls  int
	cancelCalls int
	closeCalls  int
	writeDelay  time.Duration
}

var _ apisink.Plugin = (*plainIntegrationSink)(nil)

func newPlainIntegrationSink(name string) *plainIntegrationSink {
	return &plainIntegrationSink{name: name}
}

func (s *plainIntegrationSink) Info() apisink.Info {
	return apisink.Info{Name: s.name, Caps: apisink.Caps{StreamConfigurable: true}}
}
func (s *plainIntegrationSink) SupportsStreamConfigurable() bool { return true }
func (s *plainIntegrationSink) Open(ctx context.Context, _ apisink.Config) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.openCalls++
	s.ops = append(s.ops, "open")
	s.mu.Unlock()
	return nil
}
func (s *plainIntegrationSink) Write(ctx context.Context, _ apisink.AudioChunk) error {
	s.mu.Lock()
	s.writeCalls++
	delay := s.writeDelay
	s.mu.Unlock()
	if delay > 0 {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.writes++
	s.ops = append(s.ops, "write")
	s.mu.Unlock()
	return nil
}
func (s *plainIntegrationSink) Drain(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.drainCalls++
	s.ops = append(s.ops, "drain")
	s.mu.Unlock()
	return nil
}
func (s *plainIntegrationSink) Cancel(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.cancelCalls++
	s.ops = append(s.ops, "cancel")
	s.mu.Unlock()
	return nil
}
func (s *plainIntegrationSink) Close() error {
	s.mu.Lock()
	s.closeCalls++
	s.ops = append(s.ops, "close")
	s.mu.Unlock()
	return nil
}

func (s *plainIntegrationSink) snapshot() (ops []string, writeCalls, writes, cancelCalls int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.ops...), s.writeCalls, s.writes, s.cancelCalls
}

func (s *plainIntegrationSink) writeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writes
}

// ---- generic integration harness (custom engines + sinks) ----

type pauseEngineSpec struct {
	name     string
	load     enginehost.Load
	tomlBody string
	validate string // "", "warn", "strict"
}

type pauseHarnessOptions struct {
	defaultEngine string
	specs         []pauseEngineSpec
	// outputs maps output module name -> sink plugin. When empty a single
	// defaultOutput module backed by the null sink is configured.
	outputs       map[string]apisink.Plugin
	defaultOutput string
	dispatchCfg   dispatch.Config
}

var shortSocketSeq atomic.Uint64

// uniqueShortSocketPath gives each harness instance its own short AF_UNIX path
// even when one test creates several harnesses sequentially.
func uniqueShortSocketPath(t *testing.T, suffix string) string {
	t.Helper()
	return shortSocketPath(t, fmt.Sprintf("%s-%d", suffix, shortSocketSeq.Add(1)))
}

func startPauseHarness(t *testing.T, opts pauseHarnessOptions) *integrationHarness {
	t.Helper()
	if len(opts.specs) == 0 {
		t.Fatalf("startPauseHarness: at least one engine spec required")
	}
	if opts.defaultEngine == "" {
		opts.defaultEngine = opts.specs[0].name
	}
	if opts.defaultOutput == "" {
		opts.defaultOutput = "null"
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug}))

	dir := t.TempDir()
	src := buildStubBinary(t)
	hostSpecs := make([]enginehost.EngineSpec, 0, len(opts.specs))
	for _, s := range opts.specs {
		installPluginBinary(t, dir, src, "voicego-engine-"+s.name)
		load := s.load
		if load == 0 {
			load = enginehost.LoadEager
		}
		hostSpecs = append(hostSpecs, enginehost.EngineSpec{
			Name:       s.name,
			Load:       load,
			ConfigPath: writeStubTOML(t, s.tomlBody),
			Validate:   s.validate,
		})
	}

	sup, err := enginehost.New(enginehost.Config{
		Logger:           logger,
		RuntimeBase:      shortRuntimeBase(t),
		HealthInterval:   20 * time.Millisecond,
		HandshakeTimeout: 10 * time.Second,
		DrainTimeout:     2 * time.Second,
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
	defaultEngine := resolveEffectiveDefaultEngine(opts.defaultEngine, sup, logger)

	sinks := opts.outputs
	if len(sinks) == 0 {
		nullPlugin, err := sinkfactory.New("null", logger)
		if err != nil {
			t.Fatalf("build null sink: %v", err)
		}
		sinks = map[string]apisink.Plugin{"null": nullPlugin}
	}
	outputs := make(map[string]apisink.Config, len(sinks))
	for name := range sinks {
		outputs[name] = apisink.Config{Name: name}
	}
	cfg := opts.dispatchCfg
	if cfg.QueueSize == 0 {
		cfg.QueueSize = 8
	}
	if cfg.IdleTTL == 0 {
		cfg.IdleTTL = 2 * time.Second
	}
	disp, err := dispatch.New(
		routerAdapter{sup: sup},
		sinks,
		outputs,
		dispatch.Defaults{Engine: defaultEngine, OutputModule: opts.defaultOutput},
		cfg,
		logger,
	)
	if err != nil {
		t.Fatalf("dispatch.New: %v", err)
	}

	socketPath := uniqueShortSocketPath(t, "pause")
	defaults := configDefaults(defaultEngine)
	defaults.OutputModule = opts.defaultOutput
	srv, err := server.New(t.Context(), []server.Listener{
		server.NewListener(transport.NewUnix(socketPath), server.Policy{}),
	}, disp, types.NewAtomicIDSource(), logger, defaults, 0)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	srv.SetEngineDirectory(engineDirAdapter{sup: sup})
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(t.Context()) }()

	h := &integrationHarness{
		t: t, socketPath: socketPath, supervisor: sup,
		dispatcher: disp, server: srv, serveErr: serveErr,
	}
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
	return h
}

// ---- test synchronization + raw SSIP helpers ----

func pauseWaitFor(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s", timeout, what)
}

func pauseWaitPath(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	pauseWaitFor(t, "path "+path, timeout, func() bool {
		_, err := os.Stat(path)
		return err == nil
	})
}

// pauseNextFrame reads the next SSIP frame in strict wire order. Reply-vs-event
// ordering is unspecified by ADR-0008, so callers assert relative event order.
func pauseNextFrame(t *testing.T, c *ssipClient, timeout time.Duration) ssipFrame {
	t.Helper()
	select {
	case fr, ok := <-c.frames:
		if !ok {
			t.Fatal("SSIP connection closed while waiting for a frame")
		}
		return fr
	case <-time.After(timeout):
		t.Fatalf("timed out after %s waiting for next SSIP frame", timeout)
		return ssipFrame{}
	}
}

// pauseReadUntil reads frames in order until done returns true.
func pauseReadUntil(t *testing.T, c *ssipClient, timeout time.Duration, done func([]ssipFrame) bool) []ssipFrame {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var got []ssipFrame
	for !done(got) {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatalf("timed out waiting for frames; got=%v", frameCodes(got))
		}
		fr := pauseNextFrame(t, c, remaining)
		got = append(got, fr)
	}
	return got
}

// pauseCollectFor reads and returns any frames that arrive within d without
// failing when none do. Used to observe asynchronous events (or their absence)
// after a control reply.
func pauseCollectFor(t *testing.T, c *ssipClient, d time.Duration) []ssipFrame {
	t.Helper()
	timer := time.NewTimer(d)
	defer timer.Stop()
	var got []ssipFrame
	for {
		select {
		case fr, ok := <-c.frames:
			if !ok {
				return got
			}
			got = append(got, fr)
		case <-timer.C:
			return got
		}
	}
}

func pauseReadCode(t *testing.T, c *ssipClient, code int, timeout time.Duration) []ssipFrame {
	t.Helper()
	return pauseReadUntil(t, c, timeout, func(got []ssipFrame) bool {
		_, ok := pauseHasCode(got, code)
		return ok
	})
}

func pauseHasCode(frames []ssipFrame, code int) (ssipFrame, bool) {
	for _, fr := range frames {
		if fr.code == code {
			return fr, true
		}
	}
	return ssipFrame{}, false
}

func pauseFrameMatchesID(fr ssipFrame, id string) bool {
	return len(fr.body) > 0 && fr.body[0] == id
}

func frameCodes(frames []ssipFrame) []int {
	out := make([]int, 0, len(frames))
	for _, fr := range frames {
		out = append(out, fr.code)
	}
	return out
}

// pauseSpeak sends SPEAK + body and consumes the 230/225 admission frames,
// returning the message id. Any event frames that race in before 225 are
// impossible (225 admission precedes worker events), so the reads are strict.
func pauseSpeak(t *testing.T, c *ssipClient, text string) string {
	t.Helper()
	c.sendSpeak(t, text)
	first := pauseNextFrame(t, c, 3*time.Second)
	if first.code != 230 {
		t.Fatalf("SPEAK first frame = %d body=%v, want 230 RECEIVING DATA", first.code, first.body)
	}
	q := pauseNextFrame(t, c, 3*time.Second)
	if q.code != 225 || len(q.body) == 0 {
		t.Fatalf("SPEAK reply = %d body=%v, want 225 with message id", q.code, q.body)
	}
	return q.body[0]
}

func pauseSetNotification(t *testing.T, c *ssipClient, event, state string) {
	t.Helper()
	c.send(t, "SET self NOTIFICATION "+event+" "+state)
	fr := pauseNextFrame(t, c, 2*time.Second)
	if fr.code != 220 {
		t.Fatalf("SET NOTIFICATION %s %s reply = %d body=%v, want 220", event, state, fr.code, fr.body)
	}
}

// pauseEventsFilter returns the codes of interest (700..705) in wire order.
func pauseEventsFilter(frames []ssipFrame, codes ...int) []int {
	want := make(map[int]bool, len(codes))
	for _, code := range codes {
		want[code] = true
	}
	var out []int
	for _, fr := range frames {
		if want[fr.code] {
			out = append(out, fr.code)
		}
	}
	return out
}

// pauseWaitClosed waits for a client's reader channel to close.
func pauseWaitClosed(t *testing.T, c *ssipClient, timeout time.Duration) {
	t.Helper()
	select {
	case _, ok := <-c.frames:
		if ok {
			t.Fatal("unexpected frame while waiting for connection close")
		}
	case <-time.After(timeout):
		t.Fatal("timed out waiting for connection close")
	}
}

// pauseSinkOpIndexes finds the first index of each named op in the sink log.
func pauseSinkOpIndexes(ops []string, names ...string) map[string]int {
	out := make(map[string]int, len(names))
	for _, name := range names {
		out[name] = -1
	}
	for i, op := range ops {
		for _, name := range names {
			if out[name] < 0 && (op == name || strings.HasPrefix(op, name+":")) {
				out[name] = i
			}
		}
	}
	return out
}
