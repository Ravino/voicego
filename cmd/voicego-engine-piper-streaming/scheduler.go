package main

import (
	"math"
	"time"
)

// Streaming decode schedule constants from ADR-0020 and the Phase 0
// libpiper-matched spike.
const (
	scheduleCtx       = 12
	scheduleFirst     = 32
	scheduleMinChunk  = 24
	scheduleMaxChunk  = 256
	scheduleShare     = 0.5
	scheduleMaxActive = scheduleCtx
)

// VITS frame geometry: one predicted frame decodes to exactly 256 PCM samples.
const hopLength = 256

// Hybrid whole-graph decode threshold (2026-12-25 latency model). Encoded
// utterances at or below the effective threshold are decoded in one window (no
// seams); longer ones use the adaptive windowed scheduler.
//
// 1.0 s is the latency-minimax boundary across the r5/fresh/spike calibration
// and both common voice rates (16 and 22.05 kHz). The guard rail [0.8, 1.5] s
// keeps any future override inside the analytically safe band: below 0.8 s
// whole decode wins first-PCM on the shortest utterances, above 1.5 s the
// worst-case first-PCM over the 0.5–2.5 s horizon regresses. The threshold is
// an internal constant in plugin 1.0.x (ADR-0020); if it is ever exposed as a
// config key, normalize() must route it through clampHybridThresholdSeconds.
const (
	defaultHybridThresholdSeconds = 1.0
	hybridThresholdMinSeconds     = 0.8
	hybridThresholdMaxSeconds     = 1.5
)

// clampHybridThresholdSeconds enforces the [0.8, 1.5] s guard rail. NaN
// falls back to the default (defensive; config parsing rejects non-finite
// values by the same convention as saneFloat elsewhere).
func clampHybridThresholdSeconds(seconds float64) float64 {
	if math.IsNaN(seconds) {
		return defaultHybridThresholdSeconds
	}
	if seconds < hybridThresholdMinSeconds {
		return hybridThresholdMinSeconds
	}
	if seconds > hybridThresholdMaxSeconds {
		return hybridThresholdMaxSeconds
	}
	return seconds
}

// hybridThresholdSeconds is the effective whole-decode threshold after the
// guard-rail clamp. It defaults to 1.0 s (previously 2.5 s).
var hybridThresholdSeconds = clampHybridThresholdSeconds(defaultHybridThresholdSeconds)

// decodeState is the per-utterance scheduler state (mirrors libpiper's state
// dict in the Phase 0 spike).
type decodeState struct {
	started      bool
	secPerFrame  float64
	startTime    time.Time
	audioSeconds float64
}

// nextFrames returns the number of new frames to decode in the next window.
// It mirrors piper1-gpl libpiper's adaptive schedule:
//
//	if not started or sec_per_frame <= 0: return first (32)
//	budget = share * (audio_seconds - elapsed) / sec_per_frame
//	n = int(budget) - 2*ctx
//	return clamp(n, min_chunk, max_chunk)
//
// elapsed is measured from the completion time of the first decode window.
func (s *decodeState) nextFrames(now time.Time) int {
	if !s.started || s.secPerFrame <= 0 {
		return scheduleFirst
	}
	elapsed := now.Sub(s.startTime).Seconds()
	if elapsed < 0 {
		elapsed = 0
	}
	buffered := s.audioSeconds - elapsed
	budget := scheduleShare * buffered / s.secPerFrame
	n := int(budget) - 2*scheduleCtx
	if n < scheduleMinChunk {
		return scheduleMinChunk
	}
	if n > scheduleMaxChunk {
		return scheduleMaxChunk
	}
	return n
}

// update records the decode duration and emitted audio for a window.
// ctxFrames is the number of frames actually passed to the decoder (including
// context); emittedFrames is the number of new frames (without context).
// firstDone is the wall-clock completion time of the decoder call used as the
// scheduler's start_time when this is the first window.
func (s *decodeState) update(ctxFrames int, decodeDur time.Duration, emittedFrames int, sampleRate uint32, firstDone time.Time) {
	if ctxFrames < 1 {
		ctxFrames = 1
	}
	s.secPerFrame = decodeDur.Seconds() / float64(ctxFrames)
	if emittedFrames > 0 && sampleRate > 0 {
		s.audioSeconds += float64(emittedFrames*hopLength) / float64(sampleRate)
	}
	if !s.started {
		s.started = true
		s.startTime = firstDone
	}
}

// window is one decoder call plan: frames [ctxStart, ctxEnd) are decoded and
// frames [start, end) are emitted after trimming context.
type window struct {
	start    int
	end      int
	ctxStart int
	ctxEnd   int
}

func planWindow(state *decodeState, now time.Time, start, total int) window {
	n := state.nextFrames(now)
	end := start + n
	if end > total {
		end = total
	}
	ctxStart := start - scheduleCtx
	if ctxStart < 0 {
		ctxStart = 0
	}
	ctxEnd := end + scheduleCtx
	if ctxEnd > total {
		ctxEnd = total
	}
	return window{start: start, end: end, ctxStart: ctxStart, ctxEnd: ctxEnd}
}

// emitSliceSamples returns the PCM slice size used when writing a decoded
// window to the sink, targeting roughly 20 ms but always at least one sample.
// Slicing keeps cancellation responsive under sink backpressure and bounds
// per-write latency.
func emitSliceSamples(sampleRate uint32) int {
	if sampleRate == 0 {
		return 1
	}
	n := int(sampleRate / 50)
	if n < 1 {
		n = 1
	}
	return n
}

// useWholeDecode reports whether an encoded frame count fits the whole-graph
// short path. Threshold comparison is <= to keep the boundary deterministic.
func useWholeDecode(frames int, sampleRate uint32) bool {
	if sampleRate == 0 {
		return true
	}
	dur := float64(frames*hopLength) / float64(sampleRate)
	return dur <= hybridThresholdSeconds+1e-12
}

// validateScheduleBudget rejects a split model whose context requirement
// exceeds the scheduler budget (ADR-0020: context_frames must fit 12).
func validateScheduleBudget(contextFrames int) error {
	if contextFrames < 0 || contextFrames > scheduleMaxActive {
		return errScheduleContext
	}
	return nil
}

type scheduleError string

func (e scheduleError) Error() string { return string(e) }

const errScheduleContext = scheduleError("split.json context_frames exceeds piper-streaming scheduler budget (12)")

// saneFloat rejects NaN/Inf from untrusted sidecars.
func saneFloat(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }
