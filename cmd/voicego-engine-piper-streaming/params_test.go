package main

import (
	"math"
	"testing"

	enginev1 "voicego/pkg/api/engine/v1"
)

func TestMapParams_RateAndVolume(t *testing.T) {
	cases := []struct {
		wire int32
		min  float64
		def  float64
		max  float64
		want float64
	}{
		{-200, 0.5, 1, 2, 0.5},
		{-100, 0.5, 1, 2, 0.5},
		{-50, 0.5, 1, 2, 0.75},
		{0, 0.5, 1, 2, 1},
		{50, 0.5, 1, 2, 1.5},
		{100, 0.5, 1, 2, 2},
		{200, 0.5, 1, 2, 2},
	}
	for _, c := range cases {
		if got := mapSignedFloatStreaming(c.wire, c.min, c.def, c.max); math.Abs(got-c.want) > 1e-9 {
			t.Errorf("mapSigned(%d) = %v, want %v", c.wire, got, c.want)
		}
	}
	// Volume domain: -100 maps to 0, +100 to 2, 0 to 1.
	if got := mapSignedFloatStreaming(-100, streamingGainMin, streamingGainDef, streamingGainMax); got != 0 {
		t.Errorf("volume -100 = %v, want 0", got)
	}
	if got := mapSignedFloatStreaming(100, streamingGainMin, streamingGainDef, streamingGainMax); got != 2 {
		t.Errorf("volume +100 = %v, want 2", got)
	}
	np := mapParams(50, 0, -50)
	if np.Speed != 1.5 || math.Abs(float64(np.Gain-0.5)) > 1e-6 || np.PitchSeen {
		t.Errorf("mapParams = %+v", np)
	}
	if np := mapParams(0, 30, 0); !np.PitchSeen || np.Speed != 1 || np.Gain != 1 {
		t.Errorf("pitch latch params = %+v", np)
	}
}

func TestStreamingKindText(t *testing.T) {
	text := int32(enginev1.UtteranceKind_UTTERANCE_KIND_TEXT)
	char := int32(enginev1.UtteranceKind_UTTERANCE_KIND_CHAR)
	key := int32(enginev1.UtteranceKind_UTTERANCE_KIND_KEY)
	icon := int32(enginev1.UtteranceKind_UTTERANCE_KIND_SOUND_ICON)
	cases := []struct {
		in   string
		kind int32
		want string
	}{
		{"hello", text, "hello"},
		{" ", text, " "},
		{" ", char, "space"},
		{"\t", char, "tab"},
		{"_", key, "underscore"},
		{`"`, key, "double-quote"},
		{"a", key, "a"},
		{" ", icon, " "},
	}
	for _, c := range cases {
		if got := streamingKindText(c.in, c.kind); got != c.want {
			t.Errorf("streamingKindText(%q, %d) = %q, want %q", c.in, c.kind, got, c.want)
		}
	}
}
