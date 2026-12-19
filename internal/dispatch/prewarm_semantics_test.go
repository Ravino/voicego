package dispatch

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"voicego/internal/dispatch/dispatchtest"
	"voicego/internal/metrics"
	"voicego/internal/types"
	apisink "voicego/pkg/api/sink"
	apitypes "voicego/pkg/api/types"
)

func newDeviceMetricsDispatcher(t *testing.T, dev *device, m *metrics.Registry, client *FakeSynthClient) *Dispatcher {
	t.Helper()
	if client == nil {
		client = &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	}
	router := NewFakeRouter().AddEngine(testEngineName, client)
	d, err := New(
		router,
		map[string]apisink.Plugin{testSinkName: dev.newSink()},
		map[string]apisink.Config{testSinkName: {Name: testSinkName}},
		Defaults{Engine: testEngineName, OutputModule: testSinkName},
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

// A prewarm-only Open failure must not arm the lazy-open backoff: the very
// next SPEAK opens the sink itself and completes.
func TestPrewarmFailureDoesNotArmBackoff(t *testing.T) {
	dev := &device{failOpen: 1}
	m := metrics.New()
	d := newDeviceMetricsDispatcher(t, dev, m, nil)

	if err := d.PrewarmSink(t.Context(), testSinkName, pcmFromCaps(prewarmCaps)); err == nil {
		t.Fatal("PrewarmSink with failing Open returned nil")
	}
	s := waitSnapshot(t, m, func(s metrics.Snapshot) bool {
		return s.SinkPrewarmsFail == 1 && s.SinkOpensFail == 1
	})
	if s.SinkOpensOK != 0 || s.SinkPrewarmsOK != 0 {
		t.Fatalf("unexpected ok counts after prewarm failure: opens_ok=%d prewarm_ok=%d",
			s.SinkOpensOK, s.SinkPrewarmsOK)
	}
	if s.SinkOpen.Count != 1 || s.FirstChunk.Count != 0 || s.SynthStart.Count != 0 {
		t.Fatalf("sink_open=%d first_chunk=%d synth_start=%d, want 1/0/0",
			s.SinkOpen.Count, s.FirstChunk.Count, s.SynthStart.Count)
	}

	events := dispatchtest.NewRecordingEvents(16)
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: testEngineName, Voice: "v",
		OutputMod: testSinkName, Text: "hello", Events: events, MessageID: 1,
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	progressed := false
	for i := 0; i < 2; i++ {
		select {
		case ev := <-events.Ch:
			if ev.Kind == "error" {
				t.Fatalf("SPEAK after prewarm failure failed instead of retrying Open: %v", ev.Err)
			}
			if ev.Kind == "end" {
				progressed = true
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for SPEAK after prewarm failure")
		}
	}
	if !progressed {
		t.Fatal("SPEAK after prewarm failure did not reach END")
	}
	if dev.openCalls.Load() != 2 || dev.opens.Load() != 1 || dev.openFails.Load() != 1 {
		t.Fatalf("openCalls=%d opens=%d openFails=%d, want 2/1/1",
			dev.openCalls.Load(), dev.opens.Load(), dev.openFails.Load())
	}
	s = waitSnapshot(t, m, func(s metrics.Snapshot) bool { return s.Total.Count == 1 })
	if s.SinkOpensFail != 1 || s.SinkOpensOK != 1 || s.SinkPrewarmsFail != 1 || s.SinkPrewarmsOK != 0 {
		t.Fatalf("metrics after retry: opens_fail=%d opens_ok=%d prewarm_fail=%d prewarm_ok=%d",
			s.SinkOpensFail, s.SinkOpensOK, s.SinkPrewarmsFail, s.SinkPrewarmsOK)
	}
	if s.SinkOpen.Count != 2 || s.SinkHandoff.Count != 1 || s.FirstChunk.Count != 1 {
		t.Fatalf("sink_open=%d handoff=%d first_chunk=%d, want 2/1/1",
			s.SinkOpen.Count, s.SinkHandoff.Count, s.FirstChunk.Count)
	}
}

// While the device stays down, the next SPEAK still attempts its own Open
// (normal lazy failure path), rather than failing fast inside a prewarm-armed
// backoff window.
func TestPrewarmFailureDeviceStillDownNextSpeakAttemptsOpen(t *testing.T) {
	dev := &device{openErr: errors.New("device down")}
	m := metrics.New()
	d := newDeviceMetricsDispatcher(t, dev, m, nil)
	d.arbiters[testSinkName].backoff = func(int) time.Duration { return time.Hour }

	if err := d.PrewarmSink(t.Context(), testSinkName, pcmFromCaps(prewarmCaps)); err == nil {
		t.Fatal("PrewarmSink returned nil while device down")
	}
	events := dispatchtest.NewRecordingEvents(16)
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: testEngineName, Voice: "v",
		OutputMod: testSinkName, Text: "hello", Events: events, MessageID: 1,
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	_ = waitEvent(t, events, "error")
	if got := dev.openCalls.Load(); got != 2 {
		t.Fatalf("Open attempts = %d, want 2 (prewarm + lazy SPEAK attempt; backoff must not block it)", got)
	}
	if got := m.Snapshot().SinkOpensFail; got != 2 {
		t.Fatalf("SinkOpensFail = %d, want 2", got)
	}
}

func TestPrewarmSuccessMetricsAndReuse(t *testing.T) {
	m := metrics.New()
	plugin := &dispatchtest.CountingPlugin{NameVal: testSinkName}
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(2, 4)}
	d := newMetricsDispatcher(t, plugin, client, m)

	if err := d.PrewarmSink(t.Context(), testSinkName, pcmFromCaps(prewarmCaps)); err != nil {
		t.Fatalf("PrewarmSink: %v", err)
	}
	s := waitSnapshot(t, m, func(s metrics.Snapshot) bool { return s.SinkOpen.Count == 1 })
	if s.SinkPrewarmsOK != 1 || s.SinkPrewarmsFail != 0 || s.SinkOpensOK != 1 {
		t.Fatalf("after prewarm: prewarm_ok=%d prewarm_fail=%d opens_ok=%d",
			s.SinkPrewarmsOK, s.SinkPrewarmsFail, s.SinkOpensOK)
	}

	events := dispatchtest.NewRecordingEvents(16)
	if err := d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityText, events)); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	waitEvent(t, events, "begin")
	waitEvent(t, events, "end")
	s = waitSnapshot(t, m, func(s metrics.Snapshot) bool { return s.Total.Count == 1 })
	if plugin.Opens() != 1 {
		t.Fatalf("Opens = %d, want 1 (prewarmed handle reused)", plugin.Opens())
	}
	if s.SinkOpen.Count != 1 || s.SinkPrewarmsOK != 1 {
		t.Fatalf("sink_open=%d prewarm_ok=%d, want 1/1 (no second open on SPEAK)",
			s.SinkOpen.Count, s.SinkPrewarmsOK)
	}
	if s.SynthStart.Count != 1 || s.SynthRPC.Count != 1 || s.SinkHandoff.Count != 1 || s.FirstChunk.Count != 1 {
		t.Fatalf("clock counts synth_start=%d synth_rpc=%d handoff=%d first_chunk=%d, want 1 each",
			s.SynthStart.Count, s.SynthRPC.Count, s.SinkHandoff.Count, s.FirstChunk.Count)
	}
}

func TestPrewarmExplicitReuseCountsOKAndMismatchFails(t *testing.T) {
	m := metrics.New()
	plugin := &dispatchtest.CountingPlugin{NameVal: testSinkName}
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	d := newMetricsDispatcher(t, plugin, client, m)

	if err := d.PrewarmSink(t.Context(), testSinkName, pcmFromCaps(prewarmCaps)); err != nil {
		t.Fatalf("PrewarmSink 1: %v", err)
	}
	if err := d.PrewarmSink(t.Context(), testSinkName, pcmFromCaps(prewarmCaps)); err != nil {
		t.Fatalf("PrewarmSink 2: %v", err)
	}
	other := apitypes.PCMFormat{SampleRate: 44100, Channels: 1, SampleFormat: apitypes.FormatS16LE}
	if err := d.PrewarmSink(t.Context(), testSinkName, other); err == nil {
		t.Fatal("PrewarmSink with mismatching format on non-stream-configurable sink returned nil")
	}
	s := m.Snapshot()
	if s.SinkPrewarmsOK != 2 || s.SinkPrewarmsFail != 1 || s.SinkOpensOK != 1 {
		t.Fatalf("prewarm ok/fail=%d/%d opens_ok=%d, want 2/1/1",
			s.SinkPrewarmsOK, s.SinkPrewarmsFail, s.SinkOpensOK)
	}
	if plugin.Opens() != 1 {
		t.Fatalf("Opens = %d, want 1", plugin.Opens())
	}
}

func TestPrewarmCancelledPrunedWithoutOpen(t *testing.T) {
	dev := &device{hold: make(chan struct{})}
	m := metrics.New()
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	d := newDeviceMetricsDispatcher(t, dev, m, client)
	var closeHold sync.Once
	closeHoldFn := func() { closeHold.Do(func() { close(dev.hold) }) }
	t.Cleanup(closeHoldFn)

	events := dispatchtest.NewRecordingEvents(16)
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: testEngineName, Voice: "v",
		OutputMod: testSinkName, Text: "hello", Events: events, MessageID: 1,
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	waitFor(t, 2*time.Second, func() bool { return dev.openCalls.Load() >= 1 })

	pwCtx, pwCancel := context.WithCancel(t.Context())
	pwDone := make(chan error, 1)
	go func() { pwDone <- d.PrewarmSink(pwCtx, testSinkName, pcmFromCaps(prewarmCaps)) }()
	arb := d.arbiters[testSinkName]
	waitFor(t, 2*time.Second, func() bool { return arb.prewarmsCount() == 1 })

	pwCancel()
	select {
	case err := <-pwDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("PrewarmSink err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled PrewarmSink did not return")
	}
	waitFor(t, 2*time.Second, func() bool { return arb.prewarmsCount() == 0 })

	closeHoldFn()
	waitEvent(t, events, "begin")
	waitEvent(t, events, "end")
	if got := dev.openCalls.Load(); got != 1 {
		t.Fatalf("Open attempts = %d, want 1 (cancelled prewarm must not start an Open)", got)
	}
}

func TestNextOpenFormatPrefersLiveWaiterAndPrunesCancelled(t *testing.T) {
	pcm44 := apitypes.PCMFormat{SampleRate: 44100, Channels: 1, SampleFormat: apitypes.FormatS16LE}
	pcm22 := apitypes.PCMFormat{SampleRate: 22050, Channels: 1, SampleFormat: apitypes.FormatS16LE}

	a := &outputArbiter{}
	pw := &prewarmWaiter{format: pcm44, seq: 1, ctx: context.Background(), done: make(chan error, 1)}
	w := &leaseWaiter{req: LeaseRequest{Format: pcm22}, seq: 2, ctx: context.Background(), done: make(chan arbReply, 1)}
	a.prewarms = []*prewarmWaiter{pw}
	a.waiters = []*leaseWaiter{w}
	got, ok := a.nextOpenFormat()
	if !ok || got != pcm22 {
		t.Fatalf("nextOpenFormat with live waiter = (%+v,%t), want %+v", got, ok, pcm22)
	}

	// With no live lease waiter, the prewarm format is used.
	a.waiters = nil
	got, ok = a.nextOpenFormat()
	if !ok || got != pcm44 {
		t.Fatalf("nextOpenFormat prewarm-only = (%+v,%t), want %+v", got, ok, pcm44)
	}

	// A cancelled prewarm is pruned and triggers no open.
	cancelled := &prewarmWaiter{
		format: pcm44, seq: 3, ctx: context.Background(),
		done: make(chan error, 1),
	}
	cancelled.cancelled.Store(true)
	a.prewarms = []*prewarmWaiter{cancelled}
	if _, ok := a.nextOpenFormat(); ok {
		t.Fatal("nextOpenFormat used a cancelled prewarm")
	}
	if len(a.prewarms) != 0 {
		t.Fatalf("cancelled prewarm not pruned: %d remain", len(a.prewarms))
	}
}

func TestPrewarmNonStreamConfigurableMismatchFailsSpeak(t *testing.T) {
	m := metrics.New()
	plugin := &dispatchtest.CountingPlugin{NameVal: testSinkName}
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	d := newMetricsDispatcher(t, plugin, client, m)

	other := apitypes.PCMFormat{SampleRate: 44100, Channels: 1, SampleFormat: apitypes.FormatS16LE}
	if err := d.PrewarmSink(t.Context(), testSinkName, other); err != nil {
		t.Fatalf("PrewarmSink: %v", err)
	}
	events := dispatchtest.NewRecordingEvents(16)
	if err := d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityText, events)); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	ev := waitEvent(t, events, "error")
	if got := ErrorClassOf(ev.Err); got != metrics.ErrorFormatMismatch {
		t.Fatalf("error class = %v, want format_mismatch (err=%v)", got, ev.Err)
	}
	if plugin.Opens() != 1 {
		t.Fatalf("Opens = %d, want 1", plugin.Opens())
	}
}

func TestPrewarmShutdownPendingBounded(t *testing.T) {
	dev := &device{hold: make(chan struct{}), ignoreCtx: true}
	m := metrics.New()
	d := newDeviceMetricsDispatcher(t, dev, m, nil)
	arb := d.arbiters[testSinkName]
	// Large enough that the open timeout cannot race the Shutdown-driven
	// settle; the test synchronises on the arbiter's prewarm queue instead.
	arb.openTimeout = 30 * time.Second

	pwDone := make(chan error, 1)
	go func() {
		pwDone <- d.PrewarmSink(context.Background(), testSinkName, pcmFromCaps(prewarmCaps))
	}()
	waitFor(t, 2*time.Second, func() bool { return dev.openCalls.Load() >= 1 })
	waitFor(t, 2*time.Second, func() bool { return arb.prewarmsCount() == 1 })

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	shDone := make(chan error, 1)
	go func() { shDone <- shutdownDispatcher(d, ctx) }()

	// Once the prewarm waiter queue is empty the arbiter has processed the
	// Close request and settled the pending prewarm with ErrShutdown.
	waitFor(t, 2*time.Second, func() bool { return arb.prewarmsCount() == 0 })
	select {
	case err := <-pwDone:
		if !errors.Is(err, ErrShutdown) && !errors.Is(err, context.Canceled) {
			t.Fatalf("pending prewarm err = %v, want ErrShutdown/ctx error", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pending PrewarmSink did not return after Shutdown")
	}

	// Release the in-flight Open so Shutdown can finish closing the arbiter.
	close(dev.hold)
	select {
	case err := <-shDone:
		if err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Shutdown did not return after releasing the in-flight Open")
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("Shutdown with pending prewarm took %s, want bounded", el)
	}
	if s := m.Snapshot(); s.SinkPrewarmsOK != 0 || s.SinkPrewarmsFail != 0 {
		t.Fatalf("shutdown-aborted prewarm counted as ok=%d fail=%d, want 0/0",
			s.SinkPrewarmsOK, s.SinkPrewarmsFail)
	}
}

func TestPrewarmShutdownAbortNotCountedAsFail(t *testing.T) {
	m := metrics.New()
	a := &outputArbiter{metrics: m, module: testSinkName}

	for _, tc := range []struct {
		name string
		err  error
	}{
		{"ErrShutdown", ErrShutdown},
		{"context.Canceled", context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pw := &prewarmWaiter{format: pcmFromCaps(prewarmCaps), ctx: context.Background(), done: make(chan error, 1)}
			a.replyPrewarm(pw, tc.err)
			if got := <-pw.done; !errors.Is(got, tc.err) {
				t.Fatalf("replyPrewarm err = %v, want %v", got, tc.err)
			}
			pw2 := &prewarmWaiter{format: pcmFromCaps(prewarmCaps), ctx: context.Background(), done: make(chan error, 1)}
			a.settlePrewarm(pw2, tc.err)
			if got := <-pw2.done; !errors.Is(got, tc.err) {
				t.Fatalf("settlePrewarm err = %v, want %v", got, tc.err)
			}
		})
	}
	if s := m.Snapshot(); s.SinkPrewarmsOK != 0 || s.SinkPrewarmsFail != 0 {
		t.Fatalf("aborted prewarms counted as ok=%d fail=%d, want 0/0",
			s.SinkPrewarmsOK, s.SinkPrewarmsFail)
	}

	realFail := errors.New("device busy")
	pw := &prewarmWaiter{format: pcmFromCaps(prewarmCaps), ctx: context.Background(), done: make(chan error, 1)}
	a.settlePrewarm(pw, realFail)
	if s := m.Snapshot(); s.SinkPrewarmsFail != 1 {
		t.Fatalf("real prewarm failure count = %d, want 1", s.SinkPrewarmsFail)
	}
}

func TestPrewarmDeviceLossReopensOnNextSpeak(t *testing.T) {
	dev := &device{}
	m := metrics.New()
	d := newDeviceMetricsDispatcher(t, dev, m, nil)
	if err := d.PrewarmSink(t.Context(), testSinkName, pcmFromCaps(prewarmCaps)); err != nil {
		t.Fatalf("PrewarmSink: %v", err)
	}
	if dev.opens.Load() != 1 {
		t.Fatalf("opens after prewarm = %d, want 1", dev.opens.Load())
	}
	dev.lose()
	events := dispatchtest.NewRecordingEvents(32)
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: testEngineName, Voice: "v",
		OutputMod: testSinkName, Text: "loss", Events: events, MessageID: 1,
	}); err != nil {
		t.Fatalf("Enqueue 1: %v", err)
	}
	ev := waitEvent(t, events, "error")
	if got := ErrorClassOf(ev.Err); got != metrics.ErrorSink {
		t.Fatalf("lost-device error class = %v, want sink", got)
	}
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: testEngineName, Voice: "v",
		OutputMod: testSinkName, Text: "after loss", Events: events, MessageID: 2,
	}); err != nil {
		t.Fatalf("Enqueue 2: %v", err)
	}
	waitEvent(t, events, "end")
	if got := dev.opens.Load(); got != 2 {
		t.Fatalf("opens after device loss = %d, want 2 (prewarm + lazy reopen)", got)
	}
}
