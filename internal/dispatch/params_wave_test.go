package dispatch

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"voicego/internal/dispatch/dispatchtest"
	"voicego/internal/types"
	enginev1 "voicego/pkg/api/engine/v1"
	apisink "voicego/pkg/api/sink"
)

func waitForTerminalEvent(t *testing.T, ev *dispatchtest.RecordingEvents, id types.MessageID) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case e := <-ev.Ch:
			if e.MessageID != id {
				continue
			}
			if e.Kind == "end" || e.Kind == "error" || e.Kind == "cancel" {
				if e.Kind == "error" {
					t.Fatalf("unexpected error event: %v", e.Err)
				}
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for terminal event for msg %d", id)
		}
	}
}

func TestDispatcher_ForwardsParamWaveAtMinor2(t *testing.T) {
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	f := newFixtureWithClient(t, client, Config{})
	defer f.shutdown(t)

	req := makeReq(1, 7, types.PriorityText, f.events)
	req.Params = WireParams{Rate: 10, Pitch: -20, PitchRange: 100, Volume: 30}
	req.Punctuation = "all"
	req.Spelling = true
	req.CapLetRecogn = "spell"
	req.VoiceType = "female2"
	req.Kind = types.MsgSoundIcon
	if err := f.d.Enqueue(t.Context(), req); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	waitForTerminalEvent(t, f.events, 7)

	got := client.LastRequest()
	if got == nil {
		t.Fatal("no SynthRequest observed")
	}
	if got.GetPitchRange() != 100 || got.GetCapLetRecogn() != "spell" ||
		got.GetVoiceType() != "female2" ||
		got.GetKind() != enginev1.UtteranceKind_UTTERANCE_KIND_SOUND_ICON {
		t.Errorf("minor-2 fields not forwarded: %+v", got)
	}
	if got.GetPunctuation() != "all" || !got.GetSpelling() {
		t.Errorf("fields 9/10 not forwarded: punctuation=%q spelling=%v",
			got.GetPunctuation(), got.GetSpelling())
	}
}

func TestDispatcher_DegradesParamWaveForOldMinorWithWarn(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	router := NewFakeRouter().AddEngine(testEngineName, client)
	router.SetProtocolMinor(testEngineName, 1)
	plugin := &dispatchtest.CountingPlugin{NameVal: testSinkName}
	d, err := New(
		router,
		map[string]apisink.Plugin{testSinkName: plugin},
		map[string]apisink.Config{testSinkName: {Name: testSinkName}},
		Defaults{Engine: testEngineName, OutputModule: testSinkName},
		Config{},
		logger,
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() {
		ctx, cancel := contextWithTimeout(t, 5*time.Second)
		defer cancel()
		if err := shutdownDispatcher(d, ctx); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
	}()
	ev := dispatchtest.NewRecordingEvents(16)
	req := makeReq(1, 8, types.PriorityText, ev)
	req.Params.PitchRange = 50
	req.CapLetRecogn = "icon"
	req.VoiceType = "male1"
	req.Kind = types.MsgChar
	req.Punctuation = "some" // field 9 is minor-1 wire: still forwarded
	req.Spelling = true      // field 10 is minor-1 wire: still forwarded
	if err := d.Enqueue(t.Context(), req); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	waitForTerminalEvent(t, ev, 8)

	got := client.LastRequest()
	if got == nil {
		t.Fatal("no SynthRequest observed")
	}
	if got.GetPitchRange() != 0 || got.GetCapLetRecogn() != "" ||
		got.GetVoiceType() != "" || got.GetKind() != enginev1.UtteranceKind_UTTERANCE_KIND_TEXT {
		t.Errorf("minor-1 engine received minor-2 fields: %+v", got)
	}
	if got.GetPunctuation() != "some" || !got.GetSpelling() {
		t.Errorf("minor-1 fields 9/10 must still forward: %+v", got)
	}
	// A second request from a different client/voice worker targeting the same
	// engine must not repeat the per-feature warnings.
	req2 := makeReq(2, 9, types.PriorityText, ev)
	req2.Voice = "other"
	req2.Params.PitchRange = 50
	req2.CapLetRecogn = "icon"
	req2.VoiceType = "male1"
	req2.Kind = types.MsgChar
	req2.Punctuation = "some"
	req2.Spelling = true
	if err := d.Enqueue(t.Context(), req2); err != nil {
		t.Fatalf("Enqueue second: %v", err)
	}
	waitForTerminalEvent(t, ev, 9)

	// Exactly one WARN per (engine, dropped feature).
	features := warnFeatures(t, buf.String())
	for _, feature := range []string{"punctuation", "spelling", "pitch_range", "cap_let_recogn", "voice_type", "kind"} {
		if features[feature] != 1 {
			t.Errorf("feature %q WARN count = %d, want 1; features=%v", feature, features[feature], features)
		}
	}
}

// warnFeatures parses the JSON warning stream and returns feature -> count.
func warnFeatures(t *testing.T, logs string) map[string]int {
	t.Helper()
	out := map[string]int{}
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		if line == "" {
			continue
		}
		var rec struct {
			Level   string `json:"level"`
			Msg     string `json:"msg"`
			Feature string `json:"feature"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("bad log record %q: %v", line, err)
		}
		if rec.Level != "WARN" || rec.Msg != "dispatch: parameter not forwarded; engine speaks older protocol minor" {
			t.Fatalf("unexpected log record %q", line)
		}
		out[rec.Feature]++
	}
	return out
}

// TestDispatcher_OldMinorWarnsExplicitNoneAndOncePerEngine covers the explicit
// CAP_LET_RECOGN=none / PUNCTUATION=none / SPELLING requests on a minor-1
// plugin: each warns once per engine, including across workers.
func TestDispatcher_OldMinorWarnsExplicitNoneAndOncePerEngine(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	router := NewFakeRouter().AddEngine(testEngineName, client)
	router.SetProtocolMinor(testEngineName, 1)
	plugin := &dispatchtest.CountingPlugin{NameVal: testSinkName}
	d, err := New(
		router,
		map[string]apisink.Plugin{testSinkName: plugin},
		map[string]apisink.Config{testSinkName: {Name: testSinkName}},
		Defaults{Engine: testEngineName, OutputModule: testSinkName},
		Config{},
		logger,
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() {
		ctx, cancel := contextWithTimeout(t, 5*time.Second)
		defer cancel()
		if err := shutdownDispatcher(d, ctx); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
	}()
	ev := dispatchtest.NewRecordingEvents(16)
	for i, clientID := range []types.ClientID{1, 2} {
		req := makeReq(clientID, types.MessageID(20+i), types.PriorityText, ev)
		req.Voice = "voice" + string(rune('a'+i))
		req.CapLetRecogn = "none"
		req.Punctuation = "none"
		req.Spelling = true
		if err := d.Enqueue(t.Context(), req); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
		waitForTerminalEvent(t, ev, req.MessageID)
	}
	features := warnFeatures(t, buf.String())
	for _, feature := range []string{"punctuation", "spelling", "cap_let_recogn"} {
		if features[feature] != 1 {
			t.Errorf("feature %q WARN count = %d, want 1; features=%v", feature, features[feature], features)
		}
	}
	if len(features) != 3 {
		t.Errorf("unexpected warnings for default fields: %v", features)
	}
}

// TestDispatcher_SpaceTokenOldAndNewMinor pins the CHAR/KEY "space" wire
// contract across protocol minors: minor-1 plugins receive the pre-minor-2
// literal "space" (no Kind handling -> bare space would be silent), while
// minor-2 plugins receive " " plus the Kind enum.
func TestDispatcher_SpaceTokenOldAndNewMinor(t *testing.T) {
	cases := []struct {
		kind     types.MessageKind
		wantKind enginev1.UtteranceKind
	}{
		{types.MsgChar, enginev1.UtteranceKind_UTTERANCE_KIND_CHAR},
		{types.MsgKey, enginev1.UtteranceKind_UTTERANCE_KIND_KEY},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("old-minor-%d", tc.kind), func(t *testing.T) {
			client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
			f := newFixtureWithClient(t, client, Config{})
			defer f.shutdown(t)
			f.router.SetProtocolMinor(testEngineName, 1)
			req := makeReq(1, 30, types.PriorityText, f.events)
			req.Text = " "
			req.Kind = tc.kind
			if err := f.d.Enqueue(t.Context(), req); err != nil {
				t.Fatalf("Enqueue: %v", err)
			}
			waitForTerminalEvent(t, f.events, 30)
			got := client.LastRequest()
			if got.GetText() != "space" {
				t.Errorf("minor-1 %d space text = %q, want %q", tc.kind, got.GetText(), "space")
			}
			if got.GetKind() != enginev1.UtteranceKind_UTTERANCE_KIND_TEXT {
				t.Errorf("minor-1 kind = %v, want TEXT", got.GetKind())
			}
		})
		t.Run(fmt.Sprintf("new-minor-%d", tc.kind), func(t *testing.T) {
			client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
			f := newFixtureWithClient(t, client, Config{})
			defer f.shutdown(t)
			req := makeReq(1, 31, types.PriorityText, f.events)
			req.Text = " "
			req.Kind = tc.kind
			if err := f.d.Enqueue(t.Context(), req); err != nil {
				t.Fatalf("Enqueue: %v", err)
			}
			waitForTerminalEvent(t, f.events, 31)
			got := client.LastRequest()
			if got.GetText() != " " {
				t.Errorf("minor-2 %d space text = %q, want %q", tc.kind, got.GetText(), " ")
			}
			if got.GetKind() != tc.wantKind {
				t.Errorf("minor-2 kind = %v, want %v", got.GetKind(), tc.wantKind)
			}
		})
	}
}
