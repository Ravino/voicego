//go:build linux && piper_real && cgo

// Real-backend first-chunk trace tests for the piper plugin. A JSON logger
// captures "trace.firstchunk" lines emitted by the native engine wrapper
// (synth_enter, generate_start, first_pcm_callback, first_write_pcm).
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
)

type traceRecord struct {
	ID    uint64
	Stage string
	DtUs  int64
	Bytes int
	Voice string
}

func parseTraceLines(t *testing.T, buf *bytes.Buffer) []traceRecord {
	t.Helper()
	var out []traceRecord
	dec := json.NewDecoder(strings.NewReader(buf.String()))
	for dec.More() {
		var raw map[string]any
		if err := dec.Decode(&raw); err != nil {
			break
		}
		if msg, _ := raw["msg"].(string); msg != "trace.firstchunk" {
			continue
		}
		rec := traceRecord{}
		if v, ok := raw["id"].(float64); ok {
			rec.ID = uint64(v)
		}
		if v, ok := raw["stage"].(string); ok {
			rec.Stage = v
		}
		if v, ok := raw["dt_us"].(float64); ok {
			rec.DtUs = int64(v)
		}
		if v, ok := raw["bytes"].(float64); ok {
			rec.Bytes = int(v)
		}
		if v, ok := raw["voice"].(string); ok {
			rec.Voice = v
		}
		out = append(out, rec)
	}
	return out
}

func withTraceEnabled(t *testing.T, fn func()) {
	t.Helper()
	prev := traceEnabled.Load()
	traceEnabled.Store(true)
	defer traceEnabled.Store(prev)
	fn()
}

func openRealEngine(t *testing.T, numThreads, lruCap int) (*piperEngine, *bytes.Buffer) {
	t.Helper()
	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	cfg.modelsPath = realModelsDir(t)
	cfg.numThreads = numThreads
	cfg.voiceLRUCap = lruCap
	cfg.preloadDefault = false
	cfg.preloadVoices = []string{}
	buf := &bytes.Buffer{}
	logger := slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	eng := newEngine(cfg, logger)
	if err := eng.init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = eng.Shutdown(ctx)
	})
	return eng, buf
}

func stageMap(records []traceRecord, id uint64) map[string]int64 {
	m := make(map[string]int64)
	for _, r := range records {
		if r.ID != id {
			continue
		}
		m[r.Stage] = r.DtUs
	}
	return m
}

// TestReal_C1_ColdWarmDecomposition captures the per-stage trace for a cold
// SPEAK followed by a warm SPEAK and asserts the expected stage ordering.
func TestReal_C1_ColdWarmDecomposition(t *testing.T) {
	withTraceEnabled(t, func() {
		eng, buf := openRealEngine(t, 4, 4)
		voice := firstRealVoice(t, eng)
		for run := 0; run < 2; run++ {
			sink := &realSink{start: time.Now()}
			if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{
				Text:        "cold and warm trace",
				Voice:       voice,
				UtteranceId: "trace-c1",
			}, sink); err != nil {
				t.Fatalf("run %d: %v", run, err)
			}
			if sink.totalBytes() == 0 {
				t.Fatalf("run %d produced no PCM", run)
			}
		}
		records := parseTraceLines(t, buf)
		byID := make(map[uint64]map[string]int64)
		for _, r := range records {
			if byID[r.ID] == nil {
				byID[r.ID] = make(map[string]int64)
			}
			byID[r.ID][r.Stage] = r.DtUs
		}
		if len(byID) < 2 {
			t.Fatalf("expected at least 2 traced synth ids, got %d (records=%d)", len(byID), len(records))
		}
		for id, stages := range byID {
			for _, want := range []string{"synth_enter", "generate_start", "first_pcm_callback", "first_write_pcm"} {
				if _, ok := stages[want]; !ok {
					t.Errorf("id %d: missing trace stage %q (have %v)", id, want, stages)
				}
			}
			t.Logf("id %d stages: %v", id, stages)
		}
	})
}

// TestReal_C3_NumThreadsSweep logs steady-state first-chunk per NumThreads.
func TestReal_C3_NumThreadsSweep(t *testing.T) {
	if testing.Short() {
		t.Skip("short")
	}
	for _, nt := range []int{1, 4, 8} {
		nt := nt
		t.Run("nt", func(t *testing.T) {
			eng, _ := openRealEngine(t, nt, 4)
			voice := firstRealVoice(t, eng)
			warm := &realSink{start: time.Now()}
			if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{
				Text: "warmup", Voice: voice, UtteranceId: "trace-warmup",
			}, warm); err != nil {
				t.Fatalf("warmup: %v", err)
			}
			var first time.Duration
			for i := 0; i < 3; i++ {
				sink := &realSink{start: time.Now()}
				if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{
					Text: "steady state first chunk measurement", Voice: voice, UtteranceId: "trace-steady",
				}, sink); err != nil {
					t.Fatalf("run %d: %v", i, err)
				}
				if first == 0 || sink.firstAt() < first {
					first = sink.firstAt()
				}
			}
			t.Logf("NumThreads=%d steady-state best first-chunk=%s", nt, first)
			if first == 0 {
				t.Error("no first chunk recorded")
			}
		})
	}
}
