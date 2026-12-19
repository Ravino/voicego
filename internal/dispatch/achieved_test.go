package dispatch

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"voicego/internal/dispatch/dispatchtest"
	"voicego/internal/types"
	apisink "voicego/pkg/api/sink"
)

// resampleSinkPlugin is a pkg/api/sink.Plugin whose Info().Achieved reports a
// SampleRate intentionally differing from the requested rate; used to prove
// the output arbiter emits the WARN log line per DESIGN_PHASE2.md §1.3.
type resampleSinkPlugin struct {
	achievedRate    int
	backendResample bool
	period          int
	buffer          int
	channels        int

	achieved apisink.AchievedParams
}

func (*resampleSinkPlugin) Name() string { return "resample" }

func (p *resampleSinkPlugin) Info() apisink.Info {
	return apisink.Info{Name: "resample", Achieved: p.achieved}
}

func (*resampleSinkPlugin) SupportsStreamConfigurable() bool { return false }

func (p *resampleSinkPlugin) Open(_ context.Context, cfg apisink.Config) error {
	ch := p.channels
	if ch == 0 {
		ch = cfg.Format.Channels
	}
	p.achieved = apisink.AchievedParams{
		PeriodFrames:    p.period,
		BufferFrames:    p.buffer,
		SampleRate:      p.achievedRate,
		Channels:        ch,
		BackendResample: p.backendResample,
	}
	return nil
}

func (*resampleSinkPlugin) Write(context.Context, apisink.AudioChunk) error { return nil }
func (*resampleSinkPlugin) Drain(context.Context) error                     { return nil }
func (*resampleSinkPlugin) Cancel(context.Context) error                    { return nil }
func (*resampleSinkPlugin) Close() error                                    { return nil }

// TestAchievedParamsLoggedInfo asserts that on first sink open the cache
// emits an INFO line carrying the achieved-params fields.
func TestAchievedParamsLoggedInfo(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)} // chunk rate = 22050
	router := NewFakeRouter().AddEngine("fake", client)
	plugin := &dispatchtest.CountingPlugin{NameVal: "rec"}

	d, err := New(
		router,
		map[string]apisink.Plugin{"rec": plugin},
		map[string]apisink.Config{"rec": {Name: "rec"}},
		Defaults{Engine: "fake", OutputModule: "rec"},
		Config{},
		logger,
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		_ = shutdownDispatcher(d, ctx)
	})

	events := dispatchtest.NewRecordingEvents(16)
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: "fake", Voice: "v",
		OutputMod: "rec", Text: "hi", Events: events, MessageID: 1,
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	// Wait for end so the open path has definitely run.
	<-events.Ch
	<-events.Ch

	out := buf.String()
	if !strings.Contains(out, "sink opened") {
		t.Fatalf("INFO 'sink opened' line not found; log:\n%s", out)
	}
	if !strings.Contains(out, "module=rec") {
		t.Fatalf("INFO line missing module=rec; log:\n%s", out)
	}
	if !strings.Contains(out, "rate=22050") {
		t.Fatalf("INFO line missing rate=22050; log:\n%s", out)
	}
	if !strings.Contains(out, "backend_resample=false") {
		t.Fatalf("INFO line missing backend_resample=false; log:\n%s", out)
	}
	// No WARN should have fired because requested == achieved.
	if strings.Contains(out, "level=WARN") {
		t.Fatalf("unexpected WARN line in matched-rate case; log:\n%s", out)
	}
}

// TestAchievedParamsLoggedWarnOnMismatch asserts the WARN line fires when
// the backend negotiates a different rate than the engine requested.
func TestAchievedParamsLoggedWarnOnMismatch(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)} // chunk rate = 22050
	router := NewFakeRouter().AddEngine("fake", client)
	// Backend snaps 22050 -> 48000, with backend doing the resample.
	plugin := &resampleSinkPlugin{
		achievedRate:    48000,
		backendResample: true,
		period:          480,
		buffer:          1920,
	}

	d, err := New(
		router,
		map[string]apisink.Plugin{"resample": plugin},
		map[string]apisink.Config{"resample": {Name: "resample"}},
		Defaults{Engine: "fake", OutputModule: "resample"},
		Config{},
		logger,
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		_ = shutdownDispatcher(d, ctx)
	})

	events := dispatchtest.NewRecordingEvents(16)
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: "fake", Voice: "v",
		OutputMod: "resample", Text: "hi", Events: events, MessageID: 1,
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	<-events.Ch
	<-events.Ch

	out := buf.String()
	if !strings.Contains(out, "level=WARN") {
		t.Fatalf("expected WARN level line on rate mismatch; log:\n%s", out)
	}
	if !strings.Contains(out, "requested_rate=22050") {
		t.Fatalf("WARN line missing requested_rate=22050; log:\n%s", out)
	}
	if !strings.Contains(out, "achieved_rate=48000") {
		t.Fatalf("WARN line missing achieved_rate=48000; log:\n%s", out)
	}
}
