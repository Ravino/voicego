package dispatch

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"voicego/internal/dispatch/dispatchtest"
	"voicego/internal/metrics"
	"voicego/internal/types"
	apisink "voicego/pkg/api/sink"
)

type diagSink struct {
	dev *diagDevice
	ur  atomic.Uint64
}

func (s *diagSink) Info() apisink.Info {
	return apisink.Info{Name: testSinkName, Caps: apisink.Caps{StreamConfigurable: true}}
}
func (s *diagSink) SupportsStreamConfigurable() bool { return true }
func (s *diagSink) Underruns() uint64                { return s.ur.Load() }

func (s *diagSink) Open(_ context.Context, _ apisink.Config) error {
	s.dev.mu.Lock()
	s.dev.current = s
	s.dev.mu.Unlock()
	s.dev.opens.Add(1)
	return nil
}

func (s *diagSink) Write(_ context.Context, _ apisink.AudioChunk) error {
	s.dev.mu.Lock()
	hook := s.dev.hook
	fail := s.dev.failWrite
	s.dev.mu.Unlock()
	if hook != nil {
		hook(s)
	}
	if fail {
		return errors.New("device gone")
	}
	return nil
}

func (s *diagSink) Drain(context.Context) error  { return nil }
func (s *diagSink) Cancel(context.Context) error { return nil }
func (s *diagSink) Close() error {
	s.dev.mu.Lock()
	add := s.dev.closeAdd
	s.dev.mu.Unlock()
	if add > 0 {
		s.ur.Add(add)
	}
	return nil
}

type diagDevice struct {
	mu        sync.Mutex
	hook      func(*diagSink)
	failWrite bool
	closeAdd  uint64
	current   *diagSink
	opens     atomic.Int64
}

func (d *diagDevice) setCloseUnderruns(add uint64) {
	d.mu.Lock()
	d.closeAdd = add
	d.mu.Unlock()
}

func (d *diagDevice) newSink() *diagSink { return &diagSink{dev: d} }

func (d *diagDevice) setHook(fn func(*diagSink)) {
	d.mu.Lock()
	d.hook = fn
	d.mu.Unlock()
}

func (d *diagDevice) setFailWrite(fail bool) {
	d.mu.Lock()
	d.failWrite = fail
	d.mu.Unlock()
}

func (d *diagDevice) setCurrentUnderruns(n uint64) {
	d.mu.Lock()
	s := d.current
	d.mu.Unlock()
	if s != nil {
		s.ur.Store(n)
	}
}

var _ apisink.Diagnostics = (*diagSink)(nil)

func newDiagDispatcher(t *testing.T, dev *diagDevice, m *metrics.Registry) *Dispatcher {
	t.Helper()
	return newDiagDispatcherFor(t, dev, m, testSinkName, testSinkName)
}

func newDiagDispatcherFor(t *testing.T, dev *diagDevice, m *metrics.Registry, module, kind string) *Dispatcher {
	t.Helper()
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	router := NewFakeRouter().AddEngine(testEngineName, client)
	d, err := New(
		router,
		map[string]apisink.Plugin{module: dev.newSink()},
		map[string]apisink.Config{module: {Name: kind, EndpointID: module}},
		Defaults{Engine: testEngineName, OutputModule: module},
		Config{
			Metrics:     m,
			SinkFactory: func(string) (apisink.Plugin, error) { return dev.newSink(), nil },
		},
		dispatchtest.DiscardLogger(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = shutdownDispatcher(d, ctx)
	})
	return d
}

func TestUnderrunDeltaAccountingAndFinalFlush(t *testing.T) {
	dev := &diagDevice{}
	m := metrics.New()
	d := newDiagDispatcher(t, dev, m)

	var writes atomic.Int64
	dev.setHook(func(s *diagSink) {
		switch writes.Add(1) {
		case 1:
			s.ur.Store(5)
		case 2:
			s.ur.Store(8)
		}
	})
	events := dispatchtest.NewRecordingEvents(16)
	for id := types.MessageID(1); id <= 2; id++ {
		if err := d.Enqueue(t.Context(), Request{
			ClientID: 1, Priority: types.PriorityText, Engine: testEngineName, Voice: "v",
			OutputMod: testSinkName, Text: "hi", Events: events, MessageID: id,
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", id, err)
		}
		waitEvent(t, events, "end")
		if id == 1 {
			s := waitSnapshot(t, m, func(s metrics.Snapshot) bool { return s.SinkUnderruns == 5 })
			if s.SinkUnderruns != 5 {
				t.Fatalf("underruns after first request = %d, want 5", s.SinkUnderruns)
			}
		}
	}
	s := waitSnapshot(t, m, func(s metrics.Snapshot) bool { return s.SinkUnderruns == 8 })
	if s.SinkUnderruns != 8 {
		t.Fatalf("underruns after second request = %d, want 8 (monotonic delta only)", s.SinkUnderruns)
	}

	// Advance the device counter without a request; closing the handle during
	// Shutdown must flush the final delta into the global counter.
	dev.setCurrentUnderruns(12)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := shutdownDispatcher(d, ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if got := m.Snapshot().SinkUnderruns; got != 12 {
		t.Fatalf("underruns after final flush = %d, want 12", got)
	}
}

func TestUnderrunBaselineResetsOnReopen(t *testing.T) {
	dev := &diagDevice{}
	m := metrics.New()
	d := newDiagDispatcher(t, dev, m)

	dev.setHook(func(s *diagSink) { s.ur.Store(10) })
	events := dispatchtest.NewRecordingEvents(16)
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: testEngineName, Voice: "v",
		OutputMod: testSinkName, Text: "one", Events: events, MessageID: 1,
	}); err != nil {
		t.Fatalf("Enqueue 1: %v", err)
	}
	waitEvent(t, events, "end")
	waitSnapshot(t, m, func(s metrics.Snapshot) bool { return s.SinkUnderruns == 10 })

	// Force a device-loss write failure on the open handle.
	dev.setFailWrite(true)
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: testEngineName, Voice: "v",
		OutputMod: testSinkName, Text: "loss", Events: events, MessageID: 2,
	}); err != nil {
		t.Fatalf("Enqueue 2: %v", err)
	}
	waitEvent(t, events, "error")

	// The reopened handle starts its counter at 0: its first sampled value 12
	// must add 12 (total 22), not 12-10=2.
	dev.setFailWrite(false)
	dev.setHook(func(s *diagSink) { s.ur.Store(12) })
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: testEngineName, Voice: "v",
		OutputMod: testSinkName, Text: "reopen", Events: events, MessageID: 3,
	}); err != nil {
		t.Fatalf("Enqueue 3: %v", err)
	}
	waitEvent(t, events, "end")
	s := waitSnapshot(t, m, func(s metrics.Snapshot) bool { return s.SinkUnderruns == 22 })
	if s.SinkUnderruns != 22 {
		t.Fatalf("underruns after reopen = %d, want 22 (baseline reset on new handle)", s.SinkUnderruns)
	}
	if got := dev.opens.Load(); got != 2 {
		t.Fatalf("opens = %d, want 2 (initial + reopen)", got)
	}
}

// A sink whose final drain happens inside Close (like JACK's monitor) must
// still contribute that last delta to sink_underruns_total at shutdown.
func TestUnderrunFinalDrainInsideCloseFlushed(t *testing.T) {
	dev := &diagDevice{}
	m := metrics.New()
	d := newDiagDispatcher(t, dev, m)
	dev.setHook(func(s *diagSink) { s.ur.Add(5) })

	events := dispatchtest.NewRecordingEvents(16)
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: testEngineName, Voice: "v",
		OutputMod: testSinkName, Text: "hi", Events: events, MessageID: 1,
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	waitEvent(t, events, "end")
	_ = waitSnapshot(t, m, func(s metrics.Snapshot) bool { return s.SinkUnderruns == 5 })

	// The monitor's final drain only happens while Close runs, i.e. after the
	// arbiter's pre-close sample.
	dev.setCloseUnderruns(7)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := shutdownDispatcher(d, ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if got := m.Snapshot().SinkUnderruns; got != 12 {
		t.Fatalf("underruns after Close-time final drain = %d, want 12 (5 sampled + 7 drained in Close)", got)
	}
}

// Underruns are attributed to the configured endpoint ID (module) and backend
// kind, including the Close-time final delta.
func TestUnderrunPerModuleAndKindLabels(t *testing.T) {
	dev := &diagDevice{}
	m := metrics.New()
	d := newDiagDispatcherFor(t, dev, m, "ep-main", "alsa")
	dev.setHook(func(s *diagSink) { s.ur.Add(5) })

	events := dispatchtest.NewRecordingEvents(16)
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: testEngineName, Voice: "v",
		OutputMod: "ep-main", Text: "hi", Events: events, MessageID: 1,
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	waitEvent(t, events, "end")
	s := waitSnapshot(t, m, func(s metrics.Snapshot) bool { return s.SinkUnderruns == 5 })
	if len(s.SinkUnderrunCounts) != 1 {
		t.Fatalf("SinkUnderrunCounts = %+v, want 1 series", s.SinkUnderrunCounts)
	}
	if got := s.SinkUnderrunCounts[0]; got.Module != "ep-main" || got.Kind != "alsa" || got.Count != 5 {
		t.Fatalf("series = %+v, want ep-main/alsa=5", got)
	}

	// The Close-time final delta must land on the same module/kind series.
	dev.setCloseUnderruns(7)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := shutdownDispatcher(d, ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	final := m.Snapshot()
	if final.SinkUnderruns != 12 {
		t.Fatalf("aggregate underruns = %d, want 12", final.SinkUnderruns)
	}
	if len(final.SinkUnderrunCounts) != 1 {
		t.Fatalf("SinkUnderrunCounts after close = %+v, want 1 series", final.SinkUnderrunCounts)
	}
	if got := final.SinkUnderrunCounts[0]; got.Module != "ep-main" || got.Kind != "alsa" || got.Count != 12 {
		t.Fatalf("series after close = %+v, want ep-main/alsa=12", got)
	}

	var b strings.Builder
	if err := m.WritePrometheus(&b); err != nil {
		t.Fatalf("WritePrometheus: %v", err)
	}
	out := b.String()
	for _, want := range []string{
		"voicegod_sink_underruns_total 12\n",
		`voicegod_sink_underruns_total{module="ep-main",kind="alsa"} 12`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("prometheus output missing %q\n%s", want, out)
		}
	}
}
