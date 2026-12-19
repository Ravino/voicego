package dispatch

import (
	"context"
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
	return apisink.Info{Name: testSinkName, Caps: apisink.Caps{StreamConfigurable: true}}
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

// A device handle prewarmed at mono S16LE must not turn a first SPEAK whose
// chunks carry a different channel count or sample encoding into a format
// mismatch: the unused prewarmed handle is discarded and the sink opens lazily
// at the requested format, matching pre-prewarm behavior.
func TestPrewarmMonoHandleLazilyReopensForStereoAndF32LE(t *testing.T) {
	cases := []struct {
		name  string
		chunk *enginev1.AudioChunk
		want  apitypes.PCMFormat
	}{
		{
			name: "stereo S16LE",
			chunk: &enginev1.AudioChunk{
				Pcm: make([]byte, 8), SampleRate: 22050, Channels: 2,
				Format: enginev1.PCMFormat_PCM_S16LE,
			},
			want: apitypes.PCMFormat{SampleRate: 22050, Channels: 2, SampleFormat: apitypes.FormatS16LE},
		},
		{
			name: "mono F32LE",
			chunk: &enginev1.AudioChunk{
				Pcm: make([]byte, 8), SampleRate: 24000, Channels: 1,
				Format: enginev1.PCMFormat_PCM_F32LE,
			},
			want: apitypes.PCMFormat{SampleRate: 24000, Channels: 1, SampleFormat: apitypes.FormatF32LE},
		},
	}
	prewarmPCM := apitypes.PCMFormat{SampleRate: 22050, Channels: 1, SampleFormat: apitypes.FormatS16LE}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dev := &formatRecordingDevice{}
			client := &FakeSynthClient{Chunks: []*enginev1.AudioChunk{tc.chunk}}
			router := NewFakeRouter().AddEngine(testEngineName, client)
			m := metrics.New()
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
			expectSpeakEnd(t, events)

			opens := dev.openedFormats()
			if len(opens) != 2 {
				t.Fatalf("Open count = %d (%+v), want 2 (prewarm + lazy reopen)", len(opens), opens)
			}
			if opens[0] != prewarmPCM {
				t.Fatalf("prewarm opened format = %+v, want %+v", opens[0], prewarmPCM)
			}
			if opens[1] != tc.want {
				t.Fatalf("lazy reopen format = %+v, want %+v", opens[1], tc.want)
			}
			if dev.writeCount() == 0 {
				t.Fatal("SPEAK completed without any sink Write")
			}
			s := waitSnapshot(t, m, func(s metrics.Snapshot) bool { return s.Total.Count == 1 })
			if s.SinkPrewarmsOK != 1 || s.SinkPrewarmsFail != 0 {
				t.Fatalf("prewarm ok/fail = %d/%d, want 1/0", s.SinkPrewarmsOK, s.SinkPrewarmsFail)
			}
			if s.SinkOpensOK != 2 {
				t.Fatalf("sink opens ok = %d, want 2", s.SinkOpensOK)
			}
		})
	}
}

// A SPEAK arriving while the prewarm Open is still in flight shares the open;
// when that open completes at the prewarm format, the live waiter's
// incompatible format still triggers a lazy reopen instead of a mismatch.
func TestPrewarmInFlightThenStereoSpeakSucceeds(t *testing.T) {
	dev := &device{hold: make(chan struct{})}
	m := metrics.New()
	stereoClient := &FakeSynthClient{Chunks: []*enginev1.AudioChunk{{
		Pcm: make([]byte, 8), SampleRate: 22050, Channels: 2,
		Format: enginev1.PCMFormat_PCM_S16LE,
	}}}
	d := newDeviceMetricsDispatcher(t, dev, m, stereoClient)

	pwDone := make(chan error, 1)
	go func() {
		pwDone <- d.PrewarmSink(t.Context(), testSinkName, pcmFromCaps(prewarmCaps))
	}()
	waitFor(t, 2*time.Second, func() bool { return dev.openCalls.Load() >= 1 })

	events := dispatchtest.NewRecordingEvents(16)
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: testEngineName, Voice: "v",
		OutputMod: testSinkName, Text: "late stereo", Events: events, MessageID: 1,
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
		t.Fatalf("successful opens = %d, want 2 (prewarm + lazy stereo reopen)", got)
	}
	if got := dev.writes.Load(); got == 0 {
		t.Fatal("SPEAK completed without any sink Write")
	}
}
