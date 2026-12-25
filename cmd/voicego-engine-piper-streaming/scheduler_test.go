package main

import (
	"errors"
	"math"
	"testing"
	"time"
)

func TestDecodeState_FirstWindowIsScheduleFirst(t *testing.T) {
	var s decodeState
	if got := s.nextFrames(time.Now()); got != scheduleFirst {
		t.Fatalf("unstarted nextFrames = %d, want %d", got, scheduleFirst)
	}
	s.started = true
	if got := s.nextFrames(time.Now()); got != scheduleFirst {
		t.Fatalf("zero secPerFrame nextFrames = %d, want %d", got, scheduleFirst)
	}
}

func TestDecodeState_AdaptiveBudgetAndClamps(t *testing.T) {
	t0 := time.Unix(1000, 0)
	// 22050 Hz: 256 samples/frame => 86.1328125 frames/s.
	// secPerFrame=0.002 => 500 frames/s decoder speed.
	// First window emitted 32 frames => 32/86.1328125 = 0.3715 s audio.
	fps := 22050.0 / float64(hopLength)
	firstAudio := float64(scheduleFirst) / fps
	var s decodeState
	s.update(scheduleFirst, 64*time.Millisecond, scheduleFirst, 22050, t0)
	if s.secPerFrame != 0.002 {
		t.Fatalf("secPerFrame = %v, want 0.002", s.secPerFrame)
	}
	if math.Abs(s.audioSeconds-firstAudio) > 1e-9 {
		t.Fatalf("audioSeconds = %v, want %v", s.audioSeconds, firstAudio)
	}
	if !s.started || !s.startTime.Equal(t0) {
		t.Fatalf("started=%v startTime=%v want true/%v", s.started, s.startTime, t0)
	}

	// At t0 (elapsed 0), buffered = firstAudio; budget = 0.5*0.3715/0.002 = 92.9
	// frames; n = int(budget) - 24 = 68.
	if got := s.nextFrames(t0); got != 68 {
		t.Fatalf("nextFrames(t0) = %d, want 68", got)
	}
	// Long stall: buffered drops below zero; clamp to min chunk.
	if got := s.nextFrames(t0.Add(10 * time.Second)); got != scheduleMinChunk {
		t.Fatalf("stalled nextFrames = %d, want %d", got, scheduleMinChunk)
	}
	// Very fast decoder with lots of buffered audio clamps to max chunk.
	s2 := decodeState{started: true, secPerFrame: 1e-6, startTime: t0, audioSeconds: 100}
	if got := s2.nextFrames(t0); got != scheduleMaxChunk {
		t.Fatalf("fast nextFrames = %d, want %d", got, scheduleMaxChunk)
	}
	// Negative clock skew must be treated as elapsed 0, not inflate the budget.
	s3 := decodeState{started: true, secPerFrame: 0.002, startTime: t0, audioSeconds: 1}
	if got := s3.nextFrames(t0.Add(-time.Second)); got != int(0.5*1/0.002)-2*scheduleCtx {
		t.Fatalf("negative elapsed nextFrames = %d, want %d", got, int(0.5*1/0.002)-2*scheduleCtx)
	}
}

func TestDecodeState_UpdateOnlySetsStartTimeOnce(t *testing.T) {
	t0 := time.Unix(100, 0)
	t1 := t0.Add(time.Second)
	var s decodeState
	s.update(10, 20*time.Millisecond, 8, 22050, t0)
	audio1 := s.audioSeconds
	s.update(20, 40*time.Millisecond, 12, 22050, t1)
	if !s.startTime.Equal(t0) {
		t.Fatalf("startTime changed on second update: %v", s.startTime)
	}
	wantDelta := float64(12*hopLength) / 22050.0
	if math.Abs(s.audioSeconds-(audio1+wantDelta)) > 1e-9 {
		t.Fatalf("audioSeconds = %v, want %v", s.audioSeconds, audio1+wantDelta)
	}
	if s.secPerFrame != 0.002 {
		t.Fatalf("secPerFrame = %v, want 0.002", s.secPerFrame)
	}
	// Degenerate inputs must not panic or divide by zero.
	var z decodeState
	z.update(0, time.Millisecond, 0, 0, t1)
	if z.secPerFrame <= 0 {
		t.Fatalf("update(0) secPerFrame = %v, want positive", z.secPerFrame)
	}
}

func TestPlanWindow_ClipsBoundariesAndContext(t *testing.T) {
	// Make buffered audio large enough that nextFrames reaches max chunk.
	now := time.Unix(2000, 0)
	state := &decodeState{started: true, secPerFrame: 1e-6, startTime: now, audioSeconds: 1000}

	// First chunk from 0: leading context clipped to 0, trailing context present.
	w := planWindow(state, now, 0, 1000)
	if w.start != 0 || w.end != scheduleMaxChunk || w.ctxStart != 0 || w.ctxEnd != scheduleMaxChunk+scheduleCtx {
		t.Fatalf("window at start = %+v", w)
	}
	// Middle chunk has both contexts.
	w = planWindow(state, now, 300, 1000)
	if w.ctxStart != 300-scheduleCtx || w.ctxEnd != w.end+scheduleCtx {
		t.Fatalf("middle window = %+v", w)
	}
	// Final chunk clips end and trailing context.
	state2 := &decodeState{started: true, secPerFrame: 1e-6, startTime: now, audioSeconds: 1000}
	w = planWindow(state2, now, 950, 1000)
	if w.end != 1000 || w.ctxEnd != 1000 || w.ctxStart != 950-scheduleCtx {
		t.Fatalf("final window = %+v", w)
	}
	// Whole-utterance window when total is smaller than first chunk.
	state3 := &decodeState{}
	w = planWindow(state3, now, 0, 10)
	if w.start != 0 || w.end != 10 || w.ctxStart != 0 || w.ctxEnd != 10 {
		t.Fatalf("small window = %+v", w)
	}
	// First window with leading context on a continuation after a weird start.
	state4 := &decodeState{}
	w = planWindow(state4, now, 5, 100)
	if w.ctxStart != 0 || w.start != 5 || w.end != 37 {
		t.Fatalf("first continuation window = %+v", w)
	}
}

func TestHybridThresholdDefaultAndClamp(t *testing.T) {
	if defaultHybridThresholdSeconds != 1.0 {
		t.Fatalf("default hybrid threshold = %v s, want 1.0 s", defaultHybridThresholdSeconds)
	}
	if hybridThresholdSeconds != 1.0 {
		t.Fatalf("effective hybrid threshold = %v s, want 1.0 s", hybridThresholdSeconds)
	}
	if hybridThresholdMinSeconds != 0.8 || hybridThresholdMaxSeconds != 1.5 {
		t.Fatalf("guard rail = [%v, %v] s, want [0.8, 1.5] s",
			hybridThresholdMinSeconds, hybridThresholdMaxSeconds)
	}
	cases := []struct {
		name string
		in   float64
		want float64
	}{
		{"below-min-negative", -1, 0.8},
		{"below-min-zero", 0, 0.8},
		{"below-min", 0.79, 0.8},
		{"min-boundary", 0.8, 0.8},
		{"default", 1.0, 1.0},
		{"above-default", 1.3, 1.3},
		{"max-boundary", 1.5, 1.5},
		{"above-max", 1.51, 1.5},
		{"old-default-2.5", 2.5, 1.5},
		{"neg-inf", math.Inf(-1), 0.8},
		{"pos-inf", math.Inf(1), 1.5},
		{"nan-falls-back-to-default", math.NaN(), 1.0},
	}
	for _, tc := range cases {
		if got := clampHybridThresholdSeconds(tc.in); got != tc.want {
			t.Errorf("%s: clampHybridThresholdSeconds(%v) = %v, want %v", tc.name, tc.in, got, tc.want)
		}
	}
}

func TestUseWholeDecode_ThresholdBoundary(t *testing.T) {
	const rate = 22050
	// 1.0 s * 25600 / 256 = exactly 100 frames.
	const r2 = 25600
	if !useWholeDecode(100, r2) {
		t.Fatal("exactly 1.0 s should use whole decode")
	}
	if useWholeDecode(101, r2) {
		t.Fatal("1.01 s should use windowed decode")
	}
	// The old 2.5 s default must now route to the windowed scheduler.
	if useWholeDecode(250, r2) {
		t.Fatal("2.5 s should now use windowed decode (threshold lowered to 1.0 s)")
	}
	if !useWholeDecode(0, rate) {
		t.Fatal("zero frames should use whole decode")
	}
	if !useWholeDecode(1000, 0) {
		t.Fatal("unknown sample rate should default to whole decode")
	}
	if useWholeDecode(250, 0) == false {
		t.Fatal("zero rate must stay on whole path")
	}
	// At 22050 Hz, 86 frames = 0.9983 s is inside the threshold; one frame
	// more (87 = 1.0099 s) must route to windowed.
	if !useWholeDecode(86, rate) {
		t.Fatal("86 frames at 22050 Hz (~0.998 s) should use whole decode")
	}
	framesOver := int(math.Floor(hybridThresholdSeconds*float64(rate)/float64(hopLength))) + 1
	if useWholeDecode(framesOver, rate) {
		t.Fatalf("frames %d at %d Hz should be windowed", framesOver, rate)
	}
}

func TestValidateScheduleBudget(t *testing.T) {
	for _, ok := range []int{0, 1, scheduleMaxActive} {
		if err := validateScheduleBudget(ok); err != nil {
			t.Errorf("validateScheduleBudget(%d) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []int{-1, scheduleMaxActive + 1, 100} {
		if err := validateScheduleBudget(bad); !errors.Is(err, errScheduleContext) {
			t.Errorf("validateScheduleBudget(%d) = %v, want errScheduleContext", bad, err)
		}
	}
}

func TestEmitSliceSamples(t *testing.T) {
	if got := emitSliceSamples(22050); got != 441 {
		t.Fatalf("emitSliceSamples(22050) = %d, want 441", got)
	}
	if got := emitSliceSamples(0); got != 1 {
		t.Fatalf("emitSliceSamples(0) = %d, want 1", got)
	}
	if got := emitSliceSamples(10); got != 1 {
		t.Fatalf("emitSliceSamples(10) = %d, want 1", got)
	}
}

func TestSaneFloat(t *testing.T) {
	if !saneFloat(0) || !saneFloat(-1.5) || !saneFloat(math.MaxFloat64) {
		t.Fatal("finite values must be sane")
	}
	if saneFloat(math.NaN()) || saneFloat(math.Inf(1)) || saneFloat(math.Inf(-1)) {
		t.Fatal("NaN/Inf must be rejected")
	}
}
