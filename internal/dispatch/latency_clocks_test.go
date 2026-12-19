package dispatch

import (
	"context"
	"testing"
	"time"

	"voicego/internal/dispatch/dispatchtest"
	"voicego/internal/metrics"
	"voicego/internal/types"
	apisink "voicego/pkg/api/sink"
)

func TestLatencyClocksSlowOpenSplit(t *testing.T) {
	m := metrics.New()
	const delay = 60 * time.Millisecond
	sink := &slowOpenPlugin{openDelay: delay}
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(2, 4)}
	events := dispatchtest.NewRecordingEvents(16)
	d := newMetricsDispatcher(t, sink, client, m)

	if err := d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityText, events)); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	waitEvent(t, events, "begin")
	waitEvent(t, events, "end")
	s := waitSnapshot(t, m, func(s metrics.Snapshot) bool { return s.Total.Count == 1 })

	if s.SynthStart.Count != 1 || s.SynthStart.Min >= 10*time.Millisecond {
		t.Errorf("synth_start count=%d min=%v, want 1 and < 10ms", s.SynthStart.Count, s.SynthStart.Min)
	}
	if s.SynthRPC.Count != 1 {
		t.Errorf("synth_rpc count=%d, want 1", s.SynthRPC.Count)
	}
	if s.SinkOpen.Count != 1 || s.SinkOpen.Min < delay {
		t.Errorf("sink_open count=%d min=%v, want 1 and >= %v", s.SinkOpen.Count, s.SinkOpen.Min, delay)
	}
	if s.SinkHandoff.Count != 1 || s.SinkHandoff.Min < delay {
		t.Errorf("sink_handoff count=%d min=%v, want 1 and >= %v", s.SinkHandoff.Count, s.SinkHandoff.Min, delay)
	}
	if s.FirstChunk.Count != 1 || s.FirstChunk.Min < delay {
		t.Errorf("first_chunk count=%d min=%v, want 1 and >= %v", s.FirstChunk.Count, s.FirstChunk.Min, delay)
	}
}

func TestLatencyClocksPrewarmedExcludesOpenDelay(t *testing.T) {
	m := metrics.New()
	const delay = 60 * time.Millisecond
	sink := &slowOpenPlugin{openDelay: delay}
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 4)}
	events := dispatchtest.NewRecordingEvents(16)
	d := newMetricsDispatcher(t, sink, client, m)

	if err := d.PrewarmSink(t.Context(), testSinkName, pcmFromCaps(prewarmCaps)); err != nil {
		t.Fatalf("PrewarmSink: %v", err)
	}
	s := waitSnapshot(t, m, func(s metrics.Snapshot) bool { return s.SinkOpen.Count == 1 })
	if s.SinkOpen.Min < delay || s.SinkPrewarmsOK != 1 {
		t.Fatalf("prewarm sink_open min=%v prewarm_ok=%d, want >=%v and 1",
			s.SinkOpen.Min, s.SinkPrewarmsOK, delay)
	}

	if err := d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityText, events)); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	waitEvent(t, events, "begin")
	waitEvent(t, events, "end")
	s = waitSnapshot(t, m, func(s metrics.Snapshot) bool { return s.Total.Count == 1 })
	if s.SinkOpen.Count != 1 {
		t.Errorf("sink_open count=%d, want 1 (no open on SPEAK path)", s.SinkOpen.Count)
	}
	if s.SynthStart.Count != 1 || s.SynthStart.Min >= delay/2 {
		t.Errorf("synth_start count=%d min=%v, want 1 and < %v", s.SynthStart.Count, s.SynthStart.Min, delay/2)
	}
	if s.SinkHandoff.Count != 1 || s.SinkHandoff.Min >= delay/2 {
		t.Errorf("sink_handoff count=%d min=%v, want 1 and < %v (prewarmed open excluded)",
			s.SinkHandoff.Count, s.SinkHandoff.Min, delay/2)
	}
	if s.FirstChunk.Count != 1 || s.FirstChunk.Min >= delay/2 {
		t.Errorf("first_chunk count=%d min=%v, want 1 and < %v (prewarmed open excluded)",
			s.FirstChunk.Count, s.FirstChunk.Min, delay/2)
	}
}

func TestLatencyClocksSegmentedRequestObservedOnce(t *testing.T) {
	t.Setenv("VOICEGO_SEGMENT_SPEAK", "1")
	m := metrics.New()
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(2, 4)}
	events := dispatchtest.NewRecordingEvents(64)
	d := newMetricsDispatcher(t, &slowOpenPlugin{}, client, m)

	req := makeReq(1, 1, types.PriorityText, events)
	req.Text = "First sentence is definitely long enough to stand alone as its own segment here. " +
		"Second sentence is also definitely long enough to stand alone as its own segment too."
	if err := d.Enqueue(t.Context(), req); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	s := waitSnapshot(t, m, func(s metrics.Snapshot) bool { return s.Total.Count == 1 })
	if got := client.SynthCount(); got < 2 {
		t.Fatalf("Synthesize calls = %d, want >= 2 segments", got)
	}
	if s.SynthStart.Count != 1 || s.SynthRPC.Count != 1 || s.SinkHandoff.Count != 1 || s.FirstChunk.Count != 1 {
		t.Fatalf("clock counts synth_start=%d synth_rpc=%d handoff=%d first_chunk=%d, want 1 each across segments",
			s.SynthStart.Count, s.SynthRPC.Count, s.SinkHandoff.Count, s.FirstChunk.Count)
	}
	if s.SinkOpen.Count != 1 {
		t.Fatalf("sink_open count = %d, want 1", s.SinkOpen.Count)
	}
}

func TestLatencyClocksCancelBeforePCM(t *testing.T) {
	m := metrics.New()
	gate := make(chan struct{})
	client := &FakeSynthClient{
		Chunks:   dispatchtest.SilenceChunks(1, 2),
		GateChan: gate,
	}
	events := dispatchtest.NewRecordingEvents(16)
	d := newMetricsDispatcher(t, &slowOpenPlugin{}, client, m)
	t.Cleanup(func() { close(gate) })

	if err := d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityText, events)); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	waitFor(t, 2*time.Second, func() bool { return client.SynthCount() >= 1 })
	d.CancelClient(1)
	waitEvent(t, events, "cancel")
	waitFor(t, 2*time.Second, func() bool { return m.Snapshot().QueueDwell.Count == 1 })

	s := m.Snapshot()
	if s.SynthStart.Count != 0 || s.SynthRPC.Count != 0 || s.SinkOpen.Count != 0 ||
		s.SinkHandoff.Count != 0 || s.FirstChunk.Count != 0 || s.Total.Count != 0 {
		t.Fatalf("cancel-before-PCM recorded samples: synth_start=%d synth_rpc=%d sink_open=%d handoff=%d first=%d total=%d",
			s.SynthStart.Count, s.SynthRPC.Count, s.SinkOpen.Count,
			s.SinkHandoff.Count, s.FirstChunk.Count, s.Total.Count)
	}
}

func TestLatencyClocksCancelAfterPCMBeforeWrite(t *testing.T) {
	m := metrics.New()
	openStarted := make(chan struct{})
	releaseOpen := make(chan struct{})
	sink := &hookSink{
		name:      testSinkName,
		streamCfg: true,
		openFn: func(ctx context.Context, _ apisink.Config) error {
			close(openStarted)
			select {
			case <-releaseOpen:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	}
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	events := dispatchtest.NewRecordingEvents(16)
	d := newMetricsDispatcher(t, sink, client, m)
	t.Cleanup(func() { close(releaseOpen) })

	if err := d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityText, events)); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	waitFor(t, 2*time.Second, func() bool {
		select {
		case <-openStarted:
			return true
		default:
			return false
		}
	})
	d.CancelClient(1)
	waitEvent(t, events, "cancel")

	s := m.Snapshot()
	if s.SynthStart.Count != 1 || s.SynthRPC.Count != 1 {
		t.Fatalf("synth clocks after PCM: synth_start=%d synth_rpc=%d, want 1/1",
			s.SynthStart.Count, s.SynthRPC.Count)
	}
	if s.FirstChunk.Count != 0 || s.SinkHandoff.Count != 0 {
		t.Fatalf("first_chunk=%d sink_handoff=%d, want 0 after cancel before write",
			s.FirstChunk.Count, s.SinkHandoff.Count)
	}
}

// blockingBeginEvents blocks the triple worker inside OnBegin so the test can
// observe which clocks were already recorded at PCM arrival.
type blockingBeginEvents struct {
	began   chan struct{}
	release chan struct{}
}

func (b *blockingBeginEvents) OnBegin(types.MessageID) {
	close(b.began)
	<-b.release
}
func (b *blockingBeginEvents) OnEnd(types.MessageID)               {}
func (b *blockingBeginEvents) OnCancel(types.MessageID)            {}
func (b *blockingBeginEvents) OnIndexMark(types.MessageID, string) {}
func (b *blockingBeginEvents) OnError(types.MessageID, error)      {}

// TestLatencyClocksSynthStartPrecedesBeginDelivery verifies synth_start and
// synth_rpc stop at PCM arrival before 701 BEGIN delivery: while OnBegin is
// blocked the synth clocks must already be recorded.
func TestLatencyClocksSynthStartPrecedesBeginDelivery(t *testing.T) {
	m := metrics.New()
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	events := &blockingBeginEvents{began: make(chan struct{}), release: make(chan struct{})}
	d := newMetricsDispatcher(t, &slowOpenPlugin{}, client, m)
	t.Cleanup(func() { close(events.release) })

	if err := d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityText, events)); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	select {
	case <-events.began:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnBegin delivery")
	}
	s := m.Snapshot()
	if s.SynthStart.Count != 1 || s.SynthRPC.Count != 1 {
		t.Fatalf("clocks while OnBegin blocked: synth_start=%d synth_rpc=%d, want 1/1 (stamped at PCM arrival, not after event delivery)",
			s.SynthStart.Count, s.SynthRPC.Count)
	}
}

func TestLatencyClocksEmptyUtterance(t *testing.T) {
	m := metrics.New()
	client := &FakeSynthClient{Chunks: nil}
	events := dispatchtest.NewRecordingEvents(16)
	d := newMetricsDispatcher(t, &slowOpenPlugin{}, client, m)
	req := makeReq(1, 1, types.PriorityText, events)
	req.Text = ""
	if err := d.Enqueue(t.Context(), req); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	waitEvent(t, events, "begin")
	waitEvent(t, events, "end")
	s := waitSnapshot(t, m, func(s metrics.Snapshot) bool { return s.Total.Count == 1 })
	if s.SynthStart.Count != 0 || s.SynthRPC.Count != 0 || s.FirstChunk.Count != 0 ||
		s.SinkHandoff.Count != 0 || s.SinkOpen.Count != 0 {
		t.Fatalf("empty utterance recorded audio clocks: synth_start=%d synth_rpc=%d first=%d handoff=%d sink_open=%d",
			s.SynthStart.Count, s.SynthRPC.Count, s.FirstChunk.Count,
			s.SinkHandoff.Count, s.SinkOpen.Count)
	}
}
