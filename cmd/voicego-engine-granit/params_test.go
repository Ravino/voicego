package main

import (
	"bytes"
	"log/slog"
	"math"
	"strings"
	"testing"
)

func almostEqual(t *testing.T, got, want float64, tol float64, what string) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Fatalf("%s = %v, want %v (±%v)", what, got, want, tol)
	}
}

func TestMapParamsRate(t *testing.T) {
	cases := []struct {
		wire int32
		want float64
	}{
		{-100, 0.5}, {-50, 0.75}, {0, 1.0}, {50, 1.75}, {100, 2.5},
		{-250, 0.5}, {250, 2.5},
	}
	for _, tc := range cases {
		got := mapParams(tc.wire, 0, 0)
		almostEqual(t, float64(got.Rate), tc.want, 1e-6, "rate")
		if got.PitchSet {
			t.Fatalf("wire pitch 0 set PitchSet for rate=%d", tc.wire)
		}
	}
}

func TestMapParamsVolume(t *testing.T) {
	cases := []struct {
		wire int32
		want float64
	}{
		{-100, 0.0}, {-50, 0.5}, {0, 1.0}, {25, 1.25}, {50, 1.5}, {100, 2.0},
		{-200, 0.0}, {200, 2.0},
	}
	for _, tc := range cases {
		got := mapParams(0, 0, tc.wire)
		almostEqual(t, float64(got.Volume), tc.want, 1e-6, "volume")
	}
}

func TestMapParamsPitch(t *testing.T) {
	if got := mapParams(0, 0, 0); got.PitchSet || got.Pitch != 0 {
		t.Fatalf("pitch 0 = %+v, want unset", got)
	}
	cases := []struct {
		wire int32
		want float64
	}{
		{-100, math.Exp2(-0.5)}, {-50, math.Exp2(-0.25)}, {50, math.Exp2(0.25)}, {100, math.Exp2(0.5)},
		{-250, math.Exp2(-0.5)}, {250, math.Exp2(0.5)},
	}
	for _, tc := range cases {
		got := mapParams(0, tc.wire, 0)
		if !got.PitchSet {
			t.Fatalf("wire pitch %d did not set PitchSet", tc.wire)
		}
		almostEqual(t, float64(got.Pitch), tc.want, 1e-6, "pitch")
	}
}

func TestPresetNames(t *testing.T) {
	if len(presetNames) != 11 {
		t.Fatalf("presetNames has %d entries, want 11", len(presetNames))
	}
	for _, name := range []string{"neutral", "warm", "open", "young", "older", "female"} {
		if !validPreset(name) {
			t.Fatalf("validPreset(%q) = false", name)
		}
	}
	if validPreset("shout") || validPreset("") {
		t.Fatal("validPreset accepted unknown name")
	}
}

func TestUnsupportedKnobWarnerOnce(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	var w unsupportedKnobWarner
	w.warnIfSeen(logger, "all", "spell", 50, "male1", true)
	first := buf.String()
	for _, want := range []string{"PUNCTUATION", "CAP_LET_RECOGN", "PITCH_RANGE", "VOICE_TYPE", "SPELLING"} {
		if !strings.Contains(first, want) {
			t.Fatalf("log missing %s:\n%s", want, first)
		}
	}
	buf.Reset()
	w.warnIfSeen(logger, "all", "spell", 50, "male1", true)
	if buf.Len() != 0 {
		t.Fatalf("second call logged again: %s", buf.String())
	}
}
