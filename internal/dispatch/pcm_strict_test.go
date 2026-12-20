package dispatch

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"voicego/internal/metrics"
	enginev1 "voicego/pkg/api/engine/v1"
	apisink "voicego/pkg/api/sink"
	apitypes "voicego/pkg/api/types"
)

// TestParseChunkFormat covers every invalid wire-format class from ADR-0007
// §2.5: unknown enum, non-mono, zero rate, misaligned payloads.
func TestParseChunkFormat(t *testing.T) {
	valid := []struct {
		name  string
		chunk *enginev1.AudioChunk
	}{
		{"S16LE mono 22050", &enginev1.AudioChunk{
			Pcm: repeatByte(0x11, 4), SampleRate: 22050, Channels: 1,
			Format: enginev1.PCMFormat_PCM_S16LE,
		}},
		{"F32LE mono 48000", &enginev1.AudioChunk{
			Pcm: repeatByte(0x22, 8), SampleRate: 48000, Channels: 1,
			Format: enginev1.PCMFormat_PCM_F32LE,
		}},
	}
	for _, tc := range valid {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			f, err := parseChunkFormat(tc.chunk)
			if err != nil {
				t.Fatalf("parseChunkFormat: %v", err)
			}
			if f.SampleRate != int(tc.chunk.SampleRate) || f.Channels != 1 {
				t.Fatalf("format = %+v, want rate %d mono", f, tc.chunk.SampleRate)
			}
		})
	}

	invalid := []struct {
		name    string
		chunk   *enginev1.AudioChunk
		wantSub string
	}{
		{"unknown enum", &enginev1.AudioChunk{
			Pcm: repeatByte(0x11, 4), SampleRate: 22050, Channels: 1,
			Format: enginev1.PCMFormat(7),
		}, "unknown format enum"},
		{"stereo", &enginev1.AudioChunk{
			Pcm: repeatByte(0x11, 8), SampleRate: 22050, Channels: 2,
			Format: enginev1.PCMFormat_PCM_S16LE,
		}, "channels=2"},
		{"zero channels", &enginev1.AudioChunk{
			Pcm: repeatByte(0x11, 4), SampleRate: 22050, Channels: 0,
			Format: enginev1.PCMFormat_PCM_S16LE,
		}, "channels=0"},
		{"zero rate", &enginev1.AudioChunk{
			Pcm: repeatByte(0x11, 4), SampleRate: 0, Channels: 1,
			Format: enginev1.PCMFormat_PCM_S16LE,
		}, "sample_rate must be > 0"},
		{"misaligned S16LE", &enginev1.AudioChunk{
			Pcm: repeatByte(0x11, 3), SampleRate: 22050, Channels: 1,
			Format: enginev1.PCMFormat_PCM_S16LE,
		}, "not aligned"},
		{"misaligned F32LE", &enginev1.AudioChunk{
			Pcm: repeatByte(0x11, 6), SampleRate: 48000, Channels: 1,
			Format: enginev1.PCMFormat_PCM_F32LE,
		}, "not aligned"},
	}
	for _, tc := range invalid {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			_, err := parseChunkFormat(tc.chunk)
			if !errors.Is(err, ErrInvalidPCM) {
				t.Fatalf("err = %v, want ErrInvalidPCM", err)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("err = %q, want substring %q", err, tc.wantSub)
			}
		})
	}
}

func TestValidateChunkFormatPinsOncePerSynthesize(t *testing.T) {
	first := chunkWithByte(0x11, 4)
	var pinned apitypes.PCMFormat
	has := false
	f, err := validateChunkFormat(first, &pinned, &has)
	if err != nil || !has {
		t.Fatalf("first chunk: f=%+v err=%v has=%t", f, err, has)
	}
	if f != pinned || f.SampleRate != 22050 || f.SampleFormat != apitypes.FormatS16LE {
		t.Fatalf("pinned format = %+v, want 22050/S16LE", pinned)
	}
	if _, err := validateChunkFormat(chunkWithByte(0x22, 4), &pinned, &has); err != nil {
		t.Fatalf("matching second chunk: %v", err)
	}
	changedRate := chunkWithByte(0x33, 4)
	changedRate.SampleRate = 16000
	if _, err := validateChunkFormat(changedRate, &pinned, &has); !errors.Is(err, ErrInvalidPCM) {
		t.Fatalf("rate change err = %v, want ErrInvalidPCM", err)
	}
	changedFormat := &enginev1.AudioChunk{
		Pcm: repeatByte(0x44, 4), SampleRate: 22050, Channels: 1,
		Format: enginev1.PCMFormat_PCM_F32LE,
	}
	if _, err := validateChunkFormat(changedFormat, &pinned, &has); !errors.Is(err, ErrInvalidPCM) {
		t.Fatalf("format change err = %v, want ErrInvalidPCM", err)
	}
}

// TestStrictPCMInvalidFirstChunkRejectedBeforeSink verifies each invalid
// class is rejected before any sink Open/Write, emits a single terminal error
// with ErrorFormatMismatch class, and never emits BEGIN.
func TestStrictPCMInvalidFirstChunkRejectedBeforeSink(t *testing.T) {
	cases := []struct {
		name    string
		chunk   *enginev1.AudioChunk
		wantSub string
	}{
		{"unknown enum", &enginev1.AudioChunk{
			Pcm: repeatByte(0x11, 4), SampleRate: 22050, Channels: 1,
			Format: enginev1.PCMFormat(9),
		}, "unknown format enum"},
		{"stereo", &enginev1.AudioChunk{
			Pcm: repeatByte(0x11, 8), SampleRate: 22050, Channels: 2,
			Format: enginev1.PCMFormat_PCM_S16LE,
		}, "channels=2"},
		{"zero rate", &enginev1.AudioChunk{
			Pcm: repeatByte(0x11, 4), SampleRate: 0, Channels: 1,
			Format: enginev1.PCMFormat_PCM_S16LE,
		}, "sample_rate must be > 0"},
		{"misaligned S16LE", &enginev1.AudioChunk{
			Pcm: repeatByte(0x11, 3), SampleRate: 22050, Channels: 1,
			Format: enginev1.PCMFormat_PCM_S16LE,
		}, "not aligned"},
		{"misaligned F32LE", &enginev1.AudioChunk{
			Pcm: repeatByte(0x11, 6), SampleRate: 48000, Channels: 1,
			Format: enginev1.PCMFormat_PCM_F32LE,
		}, "not aligned"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sink := newPauseSink()
			client := &FakeSynthClient{Chunks: []*enginev1.AudioChunk{tc.chunk}}
			d, _ := newPauseTestDispatcher(t, sink, client, Config{})
			rec := newPauseEventRecorder()
			if err := enqueuePause(t, d, Request{ClientID: 1, MessageID: 1, Events: rec}); err != nil {
				t.Fatalf("Enqueue: %v", err)
			}
			rec.waitTerminal(t, 1)

			if got, want := rec.kindsFor(1), []string{"error"}; !reflect.DeepEqual(got, want) {
				t.Fatalf("events = %v, want %v (no BEGIN for rejected PCM)", got, want)
			}
			errs := rec.errorsFor(1)
			if len(errs) != 1 {
				t.Fatalf("errors = %v, want exactly 1 terminal error", errs)
			}
			if !errors.Is(errs[0], ErrInvalidPCM) {
				t.Fatalf("error = %v, want ErrInvalidPCM", errs[0])
			}
			if !strings.Contains(errs[0].Error(), tc.wantSub) {
				t.Fatalf("error = %q, want substring %q", errs[0], tc.wantSub)
			}
			if cls := ErrorClassOf(errs[0]); cls != metrics.ErrorFormatMismatch {
				t.Fatalf("error class = %v, want ErrorFormatMismatch", cls)
			}
			ops, writes, _, _, cancelCalls, _, opens, _ := sink.snapshot()
			if writes != 0 || opens != 0 || cancelCalls != 0 || len(ops) != 0 {
				t.Fatalf("sink touched on invalid PCM: ops=%v writes=%d opens=%d cancels=%d",
					ops, writes, opens, cancelCalls)
			}
		})
	}
}

// TestStrictPCMMidUtteranceChangeRejectsBeforeSecondWrite covers a format
// change or invalid chunk after valid audio already reached the sink: the
// second chunk is rejected without a Write, the existing lease is cancelled,
// and exactly one terminal error follows BEGIN.
func TestStrictPCMMidUtteranceChangeRejectsBeforeSecondWrite(t *testing.T) {
	cases := []struct {
		name    string
		second  *enginev1.AudioChunk
		wantSub string
	}{
		{"rate change", &enginev1.AudioChunk{
			Pcm: repeatByte(0x22, 4), SampleRate: 16000, Channels: 1,
			Format: enginev1.PCMFormat_PCM_S16LE,
		}, "format changed"},
		{"sample format change", &enginev1.AudioChunk{
			Pcm: repeatByte(0x22, 4), SampleRate: 22050, Channels: 1,
			Format: enginev1.PCMFormat_PCM_F32LE,
		}, "format changed"},
		{"channels change", &enginev1.AudioChunk{
			Pcm: repeatByte(0x22, 8), SampleRate: 22050, Channels: 2,
			Format: enginev1.PCMFormat_PCM_S16LE,
		}, "channels=2"},
		{"misaligned second chunk", &enginev1.AudioChunk{
			Pcm: repeatByte(0x22, 3), SampleRate: 22050, Channels: 1,
			Format: enginev1.PCMFormat_PCM_S16LE,
		}, "not aligned"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sink := newPauseSink()
			client := &FakeSynthClient{Chunks: []*enginev1.AudioChunk{
				chunkWithByte(0x11, 4), tc.second,
			}}
			d, _ := newPauseTestDispatcher(t, sink, client, Config{})
			rec := newPauseEventRecorder()
			if err := enqueuePause(t, d, Request{ClientID: 1, MessageID: 1, Events: rec}); err != nil {
				t.Fatalf("Enqueue: %v", err)
			}
			rec.waitTerminal(t, 1)
			waitFor(t, 3*time.Second, func() bool {
				_, _, _, _, cc, _, _, _ := sink.snapshot()
				return cc >= 1
			})

			if got, want := rec.kindsFor(1), []string{"begin", "error"}; !reflect.DeepEqual(got, want) {
				t.Fatalf("events = %v, want %v", got, want)
			}
			errs := rec.errorsFor(1)
			if len(errs) != 1 {
				t.Fatalf("errors = %v, want exactly 1", errs)
			}
			if !errors.Is(errs[0], ErrInvalidPCM) {
				t.Fatalf("error = %v, want ErrInvalidPCM", errs[0])
			}
			if !strings.Contains(errs[0].Error(), tc.wantSub) {
				t.Fatalf("error = %q, want substring %q", errs[0], tc.wantSub)
			}
			if cls := ErrorClassOf(errs[0]); cls != metrics.ErrorFormatMismatch {
				t.Fatalf("error class = %v, want ErrorFormatMismatch", cls)
			}
			_, writes, _, _, _, _, opens, _ := sink.snapshot()
			if writes != 1 {
				t.Fatalf("writes = %d, want 1 (second chunk rejected before sink)", writes)
			}
			if opens != 1 {
				t.Fatalf("opens = %d, want 1", opens)
			}
		})
	}
}

// TestStrictPCMValidMonoFormatsReachSink verifies valid mono S16LE/F32LE
// chunks reach the sink with the exact format and payload.
func TestStrictPCMValidMonoFormatsReachSink(t *testing.T) {
	cases := []struct {
		name   string
		chunk  *enginev1.AudioChunk
		format string
	}{
		{"S16LE 22050", chunkWithByte(0x11, 4), "22050Hz/1ch/s16le"},
		{"F32LE 48000", &enginev1.AudioChunk{
			Pcm: repeatByte(0x22, 8), SampleRate: 48000, Channels: 1,
			Format: enginev1.PCMFormat_PCM_F32LE,
		}, "48000Hz/1ch/f32le"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sink := newPauseSink()
			var mu sync.Mutex
			var gotFormat, gotPCM string
			sink.writeFn = func(_ context.Context, chunk apisink.AudioChunk) error {
				mu.Lock()
				gotFormat = chunk.Format.String()
				gotPCM = string(chunk.PCM)
				mu.Unlock()
				return nil
			}
			client := &FakeSynthClient{Chunks: []*enginev1.AudioChunk{tc.chunk}}
			d, _ := newPauseTestDispatcher(t, sink, client, Config{})
			rec := newPauseEventRecorder()
			if err := enqueuePause(t, d, Request{ClientID: 1, MessageID: 1, Events: rec}); err != nil {
				t.Fatalf("Enqueue: %v", err)
			}
			rec.waitTerminal(t, 1)
			if got, want := rec.kindsFor(1), []string{"begin", "end"}; !reflect.DeepEqual(got, want) {
				t.Fatalf("events = %v, want %v", got, want)
			}
			mu.Lock()
			f, p := gotFormat, gotPCM
			mu.Unlock()
			if !strings.Contains(f, tc.format) {
				t.Fatalf("sink format = %q, want contains %q", f, tc.format)
			}
			if p != string(tc.chunk.Pcm) {
				t.Fatalf("sink PCM len=%d, want %d bytes", len(p), len(tc.chunk.Pcm))
			}
		})
	}
}

func TestUtteranceIDAttemptUnique(t *testing.T) {
	if got, want := utteranceID(1, 7, 1), "u-1-7-1"; got != want {
		t.Fatalf("utteranceID = %q, want %q", got, want)
	}
	ids := map[string]bool{}
	for attempt := uint64(1); attempt <= 3; attempt++ {
		id := utteranceID(42, 99, attempt)
		if ids[id] {
			t.Fatalf("duplicate utterance id %q", id)
		}
		ids[id] = true
		if !strings.HasPrefix(id, "u-42-99-") {
			t.Fatalf("utterance id %q lacks u-<client>-<msg>- prefix", id)
		}
	}
}

// Segments of one message must use distinct attempt-unique utterance IDs.
func TestAttemptIDsUniqueAcrossSegments(t *testing.T) {
	t.Setenv("VOICEGO_SEGMENT_SPEAK", "1")
	sink := newPauseSink()
	client := &FakeSynthClient{Chunks: []*enginev1.AudioChunk{chunkWithByte(0x11, 4)}}
	d, _ := newPauseTestDispatcher(t, sink, client, Config{})
	rec := newPauseEventRecorder()
	req := Request{
		ClientID: 3, MessageID: 5, Events: rec,
		Text: "First sentence is definitely long enough to stand alone as its own segment here. " +
			"Second sentence is also definitely long enough to stand alone as its own segment too.",
	}
	if err := enqueuePause(t, d, req); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	rec.waitTerminal(t, 5)
	ids := client.SynthIDs()
	if len(ids) < 2 {
		t.Fatalf("synth IDs = %v, want >= 2 segments", ids)
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			t.Fatalf("utterance ID reused across segments: %v", ids)
		}
		seen[id] = true
		if !strings.HasPrefix(id, "u-3-5-") {
			t.Fatalf("utterance ID %q lacks u-3-5- prefix", id)
		}
	}
	if g, w := rec.kindsFor(5), []string{"begin", "end"}; !reflect.DeepEqual(g, w) {
		t.Fatalf("events = %v, want %v", g, w)
	}
}
