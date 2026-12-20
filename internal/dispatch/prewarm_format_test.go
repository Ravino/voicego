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
	enginev1 "voicego/pkg/api/engine/v1"
	apisink "voicego/pkg/api/sink"
	apitypes "voicego/pkg/api/types"
)

// formatRecordingDevice models a StreamConfigurable sink family that records
// the PCM format requested at every Open and counts Writes.
type formatRecordingDevice struct {
	mu     sync.Mutex
	opens  []apitypes.PCMFormat
	writes int
}

func (d *formatRecordingDevice) newSink() *formatRecordingSink {
	return &formatRecordingSink{dev: d}
}

func (d *formatRecordingDevice) openedFormats() []apitypes.PCMFormat {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]apitypes.PCMFormat, len(d.opens))
	copy(out, d.opens)
	return out
}

func (d *formatRecordingDevice) writeCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.writes
}

type formatRecordingSink struct {
	dev *formatRecordingDevice
}

func (s *formatRecordingSink) Info() apisink.Info {
	return apisink.Info{Name: testSinkName, Caps: apisink.Caps{StreamConfigurable: true, Pausable: true}}
}
func (s *formatRecordingSink) SupportsStreamConfigurable() bool { return true }
func (s *formatRecordingSink) Open(_ context.Context, cfg apisink.Config) error {
	s.dev.mu.Lock()
	s.dev.opens = append(s.dev.opens, cfg.Format)
	s.dev.mu.Unlock()
	return nil
}
func (s *formatRecordingSink) Write(_ context.Context, _ apisink.AudioChunk) error {
	s.dev.mu.Lock()
	s.dev.writes++
	s.dev.mu.Unlock()
	return nil
}
func (s *formatRecordingSink) Drain(context.Context) error  { return nil }
func (s *formatRecordingSink) Cancel(context.Context) error { return nil }
func (s *formatRecordingSink) Close() error                 { return nil }

var _ apisink.Plugin = (*formatRecordingSink)(nil)

func expectSpeakEnd(t *testing.T, ev *dispatchtest.RecordingEvents) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	seenBegin, seenEnd := false, false
	for !seenEnd {
		select {
		case e := <-ev.Ch:
			switch e.Kind {
			case "error":
				t.Fatalf("SPEAK failed: %v", e.Err)
			case "begin":
				seenBegin = true
			case "end":
				seenEnd = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for SPEAK end (begin seen=%t)", seenBegin)
		}
	}
	if !seenBegin {
		t.Fatal("SPEAK reached end without begin")
	}
}

func expectSpeakError(t *testing.T, ev *dispatchtest.RecordingEvents) error {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case e := <-ev.Ch:
			switch e.Kind {
			case "error":
				return e.Err
			case "end":
				t.Fatal("SPEAK unexpectedly ended with 702")
			case "begin":
				// An invalid first chunk should fail before BEGIN; keep scanning
				// so the test reports the actual error if a regression emits both.
			}
		case <-deadline:
			t.Fatal("timed out waiting for SPEAK error")
		}
	}
}

func newFormatRecordingDispatcher(t *testing.T, dev *formatRecordingDevice, client *FakeSynthClient) *Dispatcher {
	t.Helper()
	router := NewFakeRouter().AddEngine(testEngineName, client)
	d, err := New(
		router,
		map[string]apisink.Plugin{testSinkName: dev.newSink()},
		map[string]apisink.Config{testSinkName: {Name: testSinkName}},
		Defaults{Engine: testEngineName, OutputModule: testSinkName},
		Config{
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

// A prewarmed mono handle opened at the engine's DefaultFormat (S16LE or
// F32LE) is reused by the first matching SPEAK with no second Open.
func TestPrewarmMonoHandleReusedForDefaultFormat(t *testing.T) {
	cases := []struct {
		name  string
		pcm   apitypes.PCMFormat
		chunk *enginev1.AudioChunk
	}{
		{
			name: "S16LE",
			pcm:  apitypes.PCMFormat{SampleRate: 22050, Channels: 1, SampleFormat: apitypes.FormatS16LE},
			chunk: &enginev1.AudioChunk{
				Pcm: make([]byte, 8), SampleRate: 22050, Channels: 1,
				Format: enginev1.PCMFormat_PCM_S16LE,
			},
		},
		{
			name: "F32LE",
			pcm:  apitypes.PCMFormat{SampleRate: 24000, Channels: 1, SampleFormat: apitypes.FormatF32LE},
			chunk: &enginev1.AudioChunk{
				Pcm: make([]byte, 16), SampleRate: 24000, Channels: 1,
				Format: enginev1.PCMFormat_PCM_F32LE,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dev := &formatRecordingDevice{}
			client := &FakeSynthClient{Chunks: []*enginev1.AudioChunk{tc.chunk}}
			d := newFormatRecordingDispatcher(t, dev, client)
			if err := d.PrewarmSink(t.Context(), testSinkName, tc.pcm); err != nil {
				t.Fatalf("PrewarmSink: %v", err)
			}
			events := dispatchtest.NewRecordingEvents(16)
			if err := d.Enqueue(t.Context(), Request{
				ClientID: 1, Priority: types.PriorityText, Engine: testEngineName, Voice: "v",
				OutputMod: testSinkName, Text: "hi", Events: events, MessageID: 1,
			}); err != nil {
				t.Fatalf("Enqueue: %v", err)
			}
			expectSpeakEnd(t, events)
			opens := dev.openedFormats()
			if len(opens) != 1 || opens[0] != tc.pcm {
				t.Fatalf("opens = %+v, want exactly one prewarm at %+v", opens, tc.pcm)
			}
			if dev.writeCount() != 1 {
				t.Fatalf("write count = %d, want 1", dev.writeCount())
			}
		})
	}
}

// A prewarmed mono handle whose declared encoding differs from the actual
// first chunk is discarded and the sink opens lazily at the requested format
// (arbiter drop/reopen defense, ADR-0007 §2.5).
func TestPrewarmMonoHandleLazilyReopensOnFormatMismatch(t *testing.T) {
	prewarmPCM := apitypes.PCMFormat{SampleRate: 24000, Channels: 1, SampleFormat: apitypes.FormatF32LE}
	chunk := &enginev1.AudioChunk{
		Pcm: make([]byte, 8), SampleRate: 22050, Channels: 1,
		Format: enginev1.PCMFormat_PCM_S16LE,
	}
	want := apitypes.PCMFormat{SampleRate: 22050, Channels: 1, SampleFormat: apitypes.FormatS16LE}

	dev := &formatRecordingDevice{}
	client := &FakeSynthClient{Chunks: []*enginev1.AudioChunk{chunk}}
	d := newFormatRecordingDispatcher(t, dev, client)

	if err := d.PrewarmSink(t.Context(), testSinkName, prewarmPCM); err != nil {
		t.Fatalf("PrewarmSink: %v", err)
	}
	events := dispatchtest.NewRecordingEvents(16)
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: testEngineName, Voice: "v",
		OutputMod: testSinkName, Text: "mismatch", Events: events, MessageID: 1,
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	expectSpeakEnd(t, events)

	opens := dev.openedFormats()
	if len(opens) != 2 {
		t.Fatalf("Open count = %d (%+v), want 2 (prewarm + lazy reopen)", len(opens), opens)
	}
	if opens[0] != prewarmPCM {
		t.Fatalf("prewarm opened format = %+v, want %+v", opens[0], prewarmPCM)
	}
	if opens[1] != want {
		t.Fatalf("lazy reopen format = %+v, want %+v", opens[1], want)
	}
	if dev.writeCount() == 0 {
		t.Fatal("SPEAK completed without any sink Write")
	}
}

// A stereo engine chunk is rejected by host strict PCM validation before any
// sink open/Write: the prewarmed handle is untouched and the SPEAK fails with
// the format-error class (text 703 / binary id-carrying 502).
func TestPrewarmStereoChunkRejectedBeforeSinkOpen(t *testing.T) {
	prewarmPCM := apitypes.PCMFormat{SampleRate: 22050, Channels: 1, SampleFormat: apitypes.FormatS16LE}
	stereo := &enginev1.AudioChunk{
		Pcm: make([]byte, 8), SampleRate: 22050, Channels: 2,
		Format: enginev1.PCMFormat_PCM_S16LE,
	}
	dev := &formatRecordingDevice{}
	client := &FakeSynthClient{Chunks: []*enginev1.AudioChunk{stereo}}
	d := newFormatRecordingDispatcher(t, dev, client)

	if err := d.PrewarmSink(t.Context(), testSinkName, prewarmPCM); err != nil {
		t.Fatalf("PrewarmSink: %v", err)
	}
	events := dispatchtest.NewRecordingEvents(16)
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: testEngineName, Voice: "v",
		OutputMod: testSinkName, Text: "stereo", Events: events, MessageID: 1,
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	gotErr := expectSpeakError(t, events)
	if !errors.Is(gotErr, ErrInvalidPCM) {
		t.Fatalf("error = %v, want ErrInvalidPCM", gotErr)
	}
	if ErrorClassOf(gotErr) != metrics.ErrorFormatMismatch {
		t.Fatalf("error class = %v, want format mismatch", ErrorClassOf(gotErr))
	}
	opens := dev.openedFormats()
	if len(opens) != 1 || opens[0] != prewarmPCM {
		t.Fatalf("opens = %+v, want only the prewarm handle (no lazy open)", opens)
	}
	if dev.writeCount() != 0 {
		t.Fatalf("write count = %d, want 0 (invalid PCM must never reach the sink)", dev.writeCount())
	}
}

// A SPEAK arriving while the prewarm Open is still in flight shares the open;
// when that open completes at the prewarm format, the live waiter's
// incompatible mono encoding still triggers a lazy reopen instead of a
// mismatch.
func TestPrewarmInFlightThenMismatchedSpeakSucceeds(t *testing.T) {
	dev := &device{hold: make(chan struct{})}
	m := metrics.New()
	mismatchedClient := &FakeSynthClient{Chunks: []*enginev1.AudioChunk{{
		Pcm: make([]byte, 8), SampleRate: 22050, Channels: 1,
		Format: enginev1.PCMFormat_PCM_S16LE,
	}}}
	d := newDeviceMetricsDispatcher(t, dev, m, mismatchedClient)

	prewarmPCM := apitypes.PCMFormat{SampleRate: 24000, Channels: 1, SampleFormat: apitypes.FormatF32LE}
	pwDone := make(chan error, 1)
	go func() {
		pwDone <- d.PrewarmSink(t.Context(), testSinkName, prewarmPCM)
	}()
	waitFor(t, 2*time.Second, func() bool { return dev.openCalls.Load() >= 1 })

	events := dispatchtest.NewRecordingEvents(16)
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: testEngineName, Voice: "v",
		OutputMod: testSinkName, Text: "late mono", Events: events, MessageID: 1,
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	waitFor(t, 2*time.Second, func() bool { return d.arbiters[testSinkName].waitersCount() == 1 })

	close(dev.hold)
	select {
	case err := <-pwDone:
		if err != nil {
			t.Fatalf("PrewarmSink: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("PrewarmSink did not complete after releasing Open")
	}
	expectSpeakEnd(t, events)
	if got := dev.opens.Load(); got != 2 {
		t.Fatalf("successful opens = %d, want 2 (prewarm + lazy reopen)", got)
	}
	if got := dev.writes.Load(); got == 0 {
		t.Fatal("SPEAK completed without any sink Write")
	}
}
