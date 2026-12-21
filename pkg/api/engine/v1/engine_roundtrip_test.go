package enginev1_test

import (
	"testing"

	"google.golang.org/protobuf/proto"

	enginev1 "voicego/pkg/api/engine/v1"
)

// roundtrip marshals m, unmarshals into a fresh message of the same dynamic
// type, and returns the decoded copy. It fails the test on any (un)marshal
// error. This is the core contract check: every message survives the wire.
func roundtrip[T proto.Message](t *testing.T, m T, fresh T) T {
	t.Helper()
	wire, err := proto.Marshal(m)
	if err != nil {
		t.Fatalf("Marshal(%T): %v", m, err)
	}
	if err := proto.Unmarshal(wire, fresh); err != nil {
		t.Fatalf("Unmarshal(%T): %v", m, err)
	}
	if !proto.Equal(m, fresh) {
		t.Fatalf("roundtrip mismatch for %T:\n got: %v\nwant: %v", m, fresh, m)
	}
	return fresh
}

func TestRoundtrip_EngineInfo(t *testing.T) {
	in := &enginev1.EngineInfo{
		Name:               "espeak-ng",
		PluginVersion:      "2.1.0",
		LibraryVersion:     "espeak-ng 1.52",
		ProtocolVersion:    enginev1.ProtocolVersion,
		ProtocolMinor:      enginev1.ProtocolMinor,
		SdkVersion:         "sdk-1.0.0",
		DefaultFormat:      enginev1.PCMFormat_PCM_S16LE,
		DefaultPunctuation: "some",
		Caps: &enginev1.Capabilities{
			SupportsCancel:     true,
			SupportsIndexMarks: true,
			SupportsSsml:       true,
			SupportsProgress:   false,
			ReentrantSynthesis: false,
			SharingMode:        enginev1.SharingMode_SHARING_SHARED,
		},
	}
	out := roundtrip(t, in, &enginev1.EngineInfo{})
	if out.GetProtocolVersion() != enginev1.ProtocolVersion {
		t.Errorf("protocol_version = %d, want %d", out.GetProtocolVersion(), enginev1.ProtocolVersion)
	}
	if out.GetCaps().GetSharingMode() != enginev1.SharingMode_SHARING_SHARED {
		t.Errorf("sharing_mode lost in roundtrip")
	}
	if out.GetDefaultPunctuation() != "some" {
		t.Errorf("default_punctuation = %q, want %q", out.GetDefaultPunctuation(), "some")
	}
}

func TestRoundtrip_EngineInfoDefaultPunctuation(t *testing.T) {
	// ProtocolMinor 3 additive field 11: default_punctuation must survive the
	// wire verbatim; empty remains empty for plugins with no configured default.
	for _, token := range []string{"", "none", "some", "most", "all"} {
		in := &enginev1.EngineInfo{
			Name:               "eng",
			ProtocolVersion:    enginev1.ProtocolVersion,
			ProtocolMinor:      enginev1.ProtocolMinor,
			DefaultPunctuation: token,
		}
		out := roundtrip(t, in, &enginev1.EngineInfo{})
		if out.GetDefaultPunctuation() != token {
			t.Errorf("default_punctuation = %q, want %q", out.GetDefaultPunctuation(), token)
		}
	}
	// Zero-value EngineInfo reports the empty token.
	if got := (&enginev1.EngineInfo{}).GetDefaultPunctuation(); got != "" {
		t.Errorf("zero EngineInfo.GetDefaultPunctuation() = %q, want empty", got)
	}
}

func TestRoundtrip_SynthRequest_WireScale(t *testing.T) {
	// The load-bearing contract: rate/pitch/volume are the SSIP wire scale
	// (-100..100) passed VERBATIM (SPEC_V2 §1.5/§1.7). Verify the int32 fields
	// carry the full negative..positive range without coercion.
	cases := []struct {
		name             string
		rate, pitch, vol int32
	}{
		{"min", -100, -100, -100},
		{"zero", 0, 0, 0},
		{"max", 100, 100, 100},
		{"mixed", -100, 0, 100},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := &enginev1.SynthRequest{
				Text:        "testing one two three",
				Voice:       "en",
				Language:    "en-US",
				Rate:        tc.rate,
				Pitch:       tc.pitch,
				Volume:      tc.vol,
				Ssml:        false,
				UtteranceId: "utt-42",
				Punctuation: "some",
				Spelling:    false,
			}
			out := roundtrip(t, in, &enginev1.SynthRequest{})
			if out.GetRate() != tc.rate || out.GetPitch() != tc.pitch || out.GetVolume() != tc.vol {
				t.Errorf("wire-scale params changed: got (%d,%d,%d) want (%d,%d,%d)",
					out.GetRate(), out.GetPitch(), out.GetVolume(), tc.rate, tc.pitch, tc.vol)
			}
			if out.GetUtteranceId() != "utt-42" {
				t.Errorf("utterance_id lost: %q", out.GetUtteranceId())
			}
		})
	}
}

func TestRoundtrip_AudioChunk_PCMOnly(t *testing.T) {
	in := &enginev1.AudioChunk{
		Pcm:         []byte{0x01, 0x02, 0x03, 0x04},
		SampleRate:  22050,
		Channels:    1,
		Format:      enginev1.PCMFormat_PCM_S16LE,
		TimestampUs: 1_234_567,
	}
	out := roundtrip(t, in, &enginev1.AudioChunk{})
	if out.GetEvent() != nil {
		t.Errorf("PCM-only chunk decoded with an event: %v", out.GetEvent())
	}
	if out.GetSampleRate() != 22050 {
		t.Errorf("sample_rate = %d, want 22050", out.GetSampleRate())
	}
}

func TestRoundtrip_AudioChunk_OneofIndexMark(t *testing.T) {
	// A pure-event chunk: empty PCM, an IndexMark in the oneof (SPEC_V2 §1.5).
	in := &enginev1.AudioChunk{
		SampleRate: 22050,
		Channels:   1,
		Format:     enginev1.PCMFormat_PCM_S16LE,
		Event: &enginev1.AudioChunk_Mark{
			Mark: &enginev1.IndexMark{Name: "m1", PcmOffset: 0},
		},
	}
	out := roundtrip(t, in, &enginev1.AudioChunk{})
	mark, ok := out.GetEvent().(*enginev1.AudioChunk_Mark)
	if !ok {
		t.Fatalf("oneof decoded as %T, want *AudioChunk_Mark", out.GetEvent())
	}
	if mark.Mark.GetName() != "m1" {
		t.Errorf("mark name = %q, want m1", mark.Mark.GetName())
	}
	if out.GetMark() == nil || out.GetProgress() != nil {
		t.Errorf("oneof accessors wrong: mark=%v progress=%v", out.GetMark(), out.GetProgress())
	}
}

func TestRoundtrip_AudioChunk_OneofProgress(t *testing.T) {
	in := &enginev1.AudioChunk{
		Pcm:        []byte{0xAA, 0xBB},
		SampleRate: 24000,
		Channels:   1,
		Format:     enginev1.PCMFormat_PCM_F32LE,
		Event:      &enginev1.AudioChunk_Progress{Progress: &enginev1.Progress{Percent: 50}},
	}
	out := roundtrip(t, in, &enginev1.AudioChunk{})
	prog, ok := out.GetEvent().(*enginev1.AudioChunk_Progress)
	if !ok {
		t.Fatalf("oneof decoded as %T, want *AudioChunk_Progress", out.GetEvent())
	}
	if prog.Progress.GetPercent() != 50 {
		t.Errorf("progress percent = %d, want 50", prog.Progress.GetPercent())
	}
	// A chunk may carry BOTH PCM and an event (SPEC_V2 §1.5).
	if len(out.GetPcm()) != 2 {
		t.Errorf("PCM lost on an event chunk that also carried PCM: %v", out.GetPcm())
	}
}

func TestRoundtrip_Catalogs(t *testing.T) {
	langs := &enginev1.LanguageList{Languages: []*enginev1.Language{
		{Code: "en-US", Name: "English (US)"},
		{Code: "de", Name: "German"},
	}}
	roundtrip(t, langs, &enginev1.LanguageList{})

	voices := &enginev1.VoiceList{Voices: []*enginev1.Voice{
		{Name: "en", Language: "en-US", Variant: "", Gender: "male", SampleRate: 22050},
		{Name: "alan", Language: "en", SampleRate: 0}, // 0 = engine default
	}}
	out := roundtrip(t, voices, &enginev1.VoiceList{})
	if out.GetVoices()[0].GetSampleRate() != 22050 {
		t.Errorf("per-voice sample_rate lost: %d", out.GetVoices()[0].GetSampleRate())
	}
}

func TestRoundtrip_Validate(t *testing.T) {
	req := &enginev1.ValidateRequest{Voice: "en", Language: "en-US"}
	roundtrip(t, req, &enginev1.ValidateRequest{})

	res := &enginev1.ValidationResult{
		Valid:   false,
		Detail:  "data path not found",
		Missing: []string{"data_path /usr/share/RHVoice not found"},
	}
	out := roundtrip(t, res, &enginev1.ValidationResult{})
	if out.GetValid() {
		t.Errorf("valid flipped to true in roundtrip")
	}
	if len(out.GetMissing()) != 1 {
		t.Errorf("missing list lost: %v", out.GetMissing())
	}
}

func TestRoundtrip_CancelAndEmpty(t *testing.T) {
	roundtrip(t, &enginev1.CancelRequest{UtteranceId: "utt-42"}, &enginev1.CancelRequest{})
	roundtrip(t, &enginev1.CancelResult{Accepted: true}, &enginev1.CancelResult{})
	roundtrip(t, &enginev1.Empty{}, &enginev1.Empty{})
	roundtrip(t, &enginev1.ListVoicesRequest{Language: "en"}, &enginev1.ListVoicesRequest{})
}

func TestRoundtrip_SynthRequest_ParamWave(t *testing.T) {
	// ProtocolMinor 2 additive fields: pitch_range / cap_let_recogn /
	// voice_type / kind must survive the wire verbatim.
	in := &enginev1.SynthRequest{
		Text:         "hello",
		Punctuation:  "most",
		Spelling:     true,
		PitchRange:   75,
		CapLetRecogn: "spell",
		VoiceType:    "female2",
		Kind:         enginev1.UtteranceKind_UTTERANCE_KIND_SOUND_ICON,
	}
	out := roundtrip(t, in, &enginev1.SynthRequest{})
	if out.GetPitchRange() != 75 || out.GetCapLetRecogn() != "spell" ||
		out.GetVoiceType() != "female2" ||
		out.GetKind() != enginev1.UtteranceKind_UTTERANCE_KIND_SOUND_ICON {
		t.Errorf("param wave fields lost: %+v", out)
	}
	// Negative pitch_range (wire -100..100) must round-trip signed.
	in2 := &enginev1.SynthRequest{PitchRange: -100, Kind: enginev1.UtteranceKind_UTTERANCE_KIND_CHAR}
	out2 := roundtrip(t, in2, &enginev1.SynthRequest{})
	if out2.GetPitchRange() != -100 {
		t.Errorf("pitch_range = %d, want -100", out2.GetPitchRange())
	}
}

func TestRoundtrip_CapabilitiesParamBits(t *testing.T) {
	caps := &enginev1.Capabilities{
		SupportsCancel:       true,
		SupportsPunctuation:  true,
		SupportsCapLetRecogn: true,
		SupportsPitchRange:   true,
		SupportsVoiceType:    true,
		SupportsSpelling:     true,
	}
	out := roundtrip(t, caps, &enginev1.Capabilities{})
	if !out.GetSupportsPunctuation() || !out.GetSupportsCapLetRecogn() ||
		!out.GetSupportsPitchRange() || !out.GetSupportsVoiceType() ||
		!out.GetSupportsSpelling() {
		t.Errorf("capability bits lost: %+v", out)
	}
}

func TestUtteranceKindEnumValues(t *testing.T) {
	// Pin the wire values (ProtocolMinor 2): TEXT=0, CHAR=1, KEY=2, SOUND_ICON=3.
	cases := []struct {
		got  enginev1.UtteranceKind
		want int32
	}{
		{enginev1.UtteranceKind_UTTERANCE_KIND_TEXT, 0},
		{enginev1.UtteranceKind_UTTERANCE_KIND_CHAR, 1},
		{enginev1.UtteranceKind_UTTERANCE_KIND_KEY, 2},
		{enginev1.UtteranceKind_UTTERANCE_KIND_SOUND_ICON, 3},
	}
	for _, tc := range cases {
		if int32(tc.got) != tc.want {
			t.Errorf("UtteranceKind %v = %d, want %d", tc.got, int32(tc.got), tc.want)
		}
	}
}

func TestProtocolConstants(t *testing.T) {
	// The proto package is voicego.engine.v1, so MAJOR is 1.
	if enginev1.ProtocolVersion != 1 {
		t.Errorf("ProtocolVersion = %d, want 1 (proto package is v1)", enginev1.ProtocolVersion)
	}
	// ProtocolMinor 3 carries the v1.3 default_punctuation field and normative
	// capability-bit semantics (ADR-0014).
	if enginev1.ProtocolMinor != 3 {
		t.Errorf("ProtocolMinor = %d, want 3 (v1.3 contract)", enginev1.ProtocolMinor)
	}
	if enginev1.MagicCookieKey == "" || enginev1.MagicCookieValue == "" {
		t.Error("magic cookie key/value must be non-empty")
	}
	if enginev1.PluginConfigEnv != "VOICEGO_PLUGIN_CONFIG" {
		t.Errorf("PluginConfigEnv = %q, want VOICEGO_PLUGIN_CONFIG", enginev1.PluginConfigEnv)
	}
}

func TestPCMFormatEnumValues(t *testing.T) {
	// Pin the wire values (SPEC_V2 §1.4): S16LE=0, F32LE=1.
	if enginev1.PCMFormat_PCM_S16LE != 0 {
		t.Errorf("PCM_S16LE = %d, want 0", enginev1.PCMFormat_PCM_S16LE)
	}
	if enginev1.PCMFormat_PCM_F32LE != 1 {
		t.Errorf("PCM_F32LE = %d, want 1", enginev1.PCMFormat_PCM_F32LE)
	}
}
