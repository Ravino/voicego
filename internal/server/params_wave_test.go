package server

import (
	"io"
	"strings"
	"testing"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
)

// TestSession_ParamWaveForwarding asserts the SET PUNCTUATION / CAP_LET_RECOGN
// / PITCH_RANGE / VOICE_TYPE / SPELLING snapshots reach the engine plugin on
// the SynthRequest with the contract's presence/default semantics.
func TestSession_ParamWaveForwarding(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	// Before any SET, punctuation forwards "" so the plugin TOML default
	// stays in effect; GET still reports the effective session value "none".
	f.sendLine("SPEAK")
	if _, err := io.WriteString(f.client, "one\r\n.\r\n"); err != nil {
		t.Fatalf("write SPEAK: %v", err)
	}
	req := f.waitSynthSeen(t, 1, 2*time.Second)
	if got := req.GetPunctuation(); got != "" {
		t.Errorf("default Punctuation = %q, want \"\" (plugin config default)", got)
	}
	if req.GetPitchRange() != 0 || req.GetCapLetRecogn() != "" || req.GetVoiceType() != "" {
		t.Errorf("unexpected default new fields: %+v", req)
	}
	f.sendLine("GET PUNCTUATION")
	fr := expectCode(t, frames, time.Second, 251)
	if len(fr.body) == 0 || fr.body[0] != "none" {
		t.Errorf("GET PUNCTUATION = %v, want [none]", fr.body)
	}

	// Explicit values forward verbatim (canonical lowercase tokens).
	f.sendLine("SET self PUNCTUATION all")
	expectCode(t, frames, time.Second, 205)
	f.sendLine("SET self CAP_LET_RECOGN icon")
	expectCode(t, frames, time.Second, 206)
	f.sendLine("SET self PITCH_RANGE 100")
	expectCode(t, frames, time.Second, 263)
	f.sendLine("SET self SPELLING on")
	expectCode(t, frames, time.Second, 207)
	f.sendLine("SET self VOICE_TYPE FEMALE2")
	expectCode(t, frames, time.Second, 209)

	f.sendLine("SPEAK")
	if _, err := io.WriteString(f.client, "two\r\n.\r\n"); err != nil {
		t.Fatalf("write SPEAK: %v", err)
	}
	req2 := f.waitSynthSeen(t, 2, 2*time.Second)
	if req2.GetPunctuation() != "all" || req2.GetCapLetRecogn() != "icon" ||
		req2.GetPitchRange() != 100 || !req2.GetSpelling() ||
		req2.GetVoiceType() != "female2" || req2.GetKind() != enginev1.UtteranceKind_UTTERANCE_KIND_TEXT {
		t.Errorf("forwarded SynthRequest wrong: %+v", req2)
	}
	// G5: with VOICE_TYPE active and Voice empty the host must not substitute
	// defaults.Voice ("default") or a catalog voice name.
	if req2.GetVoice() != "" {
		t.Errorf("Voice = %q, want empty while VOICE_TYPE selects the voice", req2.GetVoice())
	}
	f.sendLine("GET VOICE_TYPE")
	fr = expectCode(t, frames, time.Second, 251)
	if len(fr.body) == 0 || fr.body[0] != "FEMALE2" {
		t.Errorf("GET VOICE_TYPE = %v, want [FEMALE2]", fr.body)
	}

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_ParamSnapshotAtAdmission proves a setting change after SPEAK
// admission does not alter the queued message's parameters.
func TestSession_ParamSnapshotAtAdmission(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())
	f.router.client.gate.gate(true)
	defer f.router.client.gate.releaseAll()

	f.sendLine("SPEAK")
	if _, err := io.WriteString(f.client, "first\r\n.\r\n"); err != nil {
		t.Fatalf("write SPEAK: %v", err)
	}
	first := f.waitSynthSeen(t, 1, 2*time.Second)
	if first.GetPunctuation() != "" {
		t.Fatalf("first Punctuation = %q, want unset", first.GetPunctuation())
	}
	// Change settings while the first utterance is still held in the stream.
	f.sendLine("SET self PUNCTUATION none")
	expectCode(t, frames, time.Second, 205)
	f.sendLine("SET self PITCH_RANGE -50")
	expectCode(t, frames, time.Second, 263)

	f.router.client.gate.releaseAll()
	f.sendLine("SPEAK")
	if _, err := io.WriteString(f.client, "second\r\n.\r\n"); err != nil {
		t.Fatalf("write SPEAK: %v", err)
	}
	second := f.waitSynthSeen(t, 2, 2*time.Second)
	if second.GetPunctuation() != "none" || second.GetPitchRange() != -50 {
		t.Errorf("second request missing updated settings: %+v", second)
	}
	// The first snapshot's captured request was never mutated.
	if first.GetPunctuation() != "" || first.GetPitchRange() != 0 {
		t.Errorf("first request mutated after SET: %+v", first)
	}
	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_KindsAndSpaceMapping covers G13 server-side: first-arg payload,
// CHAR/KEY "space" → " ", kind snapshot, and invalid UTF-8 → 501.
func TestSession_KindsAndSpaceMapping(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	cases := []struct {
		line string
		text string
		kind enginev1.UtteranceKind
	}{
		{"CHAR space", " ", enginev1.UtteranceKind_UTTERANCE_KIND_CHAR},
		{"CHAR a b", "a", enginev1.UtteranceKind_UTTERANCE_KIND_CHAR},
		{"KEY space", " ", enginev1.UtteranceKind_UTTERANCE_KIND_KEY},
		{"KEY Up", "Up", enginev1.UtteranceKind_UTTERANCE_KIND_KEY},
		{"SOUND_ICON bell", "bell", enginev1.UtteranceKind_UTTERANCE_KIND_SOUND_ICON},
	}
	for i, tc := range cases {
		f.sendLine(tc.line)
		req := f.waitSynthSeen(t, i+1, 2*time.Second)
		if req.GetText() != tc.text {
			t.Errorf("%s: text=%q want %q", tc.line, req.GetText(), tc.text)
		}
		if req.GetKind() != tc.kind {
			t.Errorf("%s: kind=%v want %v", tc.line, req.GetKind(), tc.kind)
		}
		if req.GetSsml() {
			t.Errorf("%s: Ssml=true, CHAR/KEY/SOUND_ICON must force plain text", tc.line)
		}
	}

	// Invalid UTF-8 payload -> canonical 501 ERR INVALID ENCODING.
	if _, err := io.WriteString(f.client, "CHAR \xff\r\n"); err != nil {
		t.Fatalf("write invalid CHAR: %v", err)
	}
	fr := expectCode(t, frames, time.Second, 501)
	if len(fr.body) == 0 || !strings.Contains(fr.body[0], "INVALID ENCODING") {
		t.Errorf("invalid UTF-8 reply = %d %v, want 501 ERR INVALID ENCODING", fr.code, fr.body)
	}
	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}

// TestSession_VoiceTypeFallsBackWhenEngineCannotResolve pins the G5 host-side
// gating: VOICE_TYPE skips host voice substitution only when the plugin
// advertises ProtocolMinor >= 2 AND Capabilities.supports_voice_type. Older
// plugins and engines without voice-type support fall through to the
// language-default tier instead of landing on the plugin's English default.
func TestSession_VoiceTypeFallsBackWhenEngineCannotResolve(t *testing.T) {
	cases := []struct {
		name       string
		minor      uint32
		caps       *enginev1.Capabilities
		wantVoice  string
		wantTypeFw bool
	}{
		{
			name:       "minor2-supports-voice-type-delegates",
			minor:      2,
			caps:       &enginev1.Capabilities{SupportsVoiceType: true},
			wantVoice:  "",
			wantTypeFw: true,
		},
		{
			name:      "minor2-no-voice-type-cap-uses-language-default",
			minor:     2,
			caps:      &enginev1.Capabilities{SupportsVoiceType: false},
			wantVoice: "ru-voice",
		},
		{
			name:      "minor1-old-plugin-uses-language-default",
			minor:     1,
			caps:      &enginev1.Capabilities{SupportsVoiceType: true},
			wantVoice: "ru-voice",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defs := defaultSettings()
			defs.Voice = "" // model piper's empty [defaults].voice; plugin default is English
			defs.Language = "en"
			f := newSessionFixture(t, defs)
			f.dir.cats["fake"] = EngineCatalogSnapshot{
				Languages: []*enginev1.Language{{Code: "en-US"}, {Code: "ru-RU"}},
				Voices: []*enginev1.Voice{
					{Name: "en-voice", Language: "en-US", Gender: "female"},
					{Name: "ru-voice", Language: "ru-RU", Gender: "female"},
				},
				DefaultVoice:    "en-voice",
				DefaultLanguage: "en-US",
				ProtocolMinor:   tc.minor,
				Caps:            tc.caps,
			}
			done := f.startSessionLoop()
			frames := f.readFrames(t.Context())

			f.sendLine("SET self LANGUAGE ru-RU")
			expectCode(t, frames, time.Second, 201)
			f.sendLine("SET self VOICE_TYPE FEMALE2")
			expectCode(t, frames, time.Second, 209)
			f.sendLine("SPEAK")
			if _, err := io.WriteString(f.client, "test\r\n.\r\n"); err != nil {
				t.Fatalf("write SPEAK: %v", err)
			}
			req := f.waitSynthSeen(t, 1, 2*time.Second)
			if req.GetVoice() != tc.wantVoice {
				t.Errorf("Voice = %q, want %q", req.GetVoice(), tc.wantVoice)
			}
			if tc.wantTypeFw && req.GetVoiceType() != "female2" {
				t.Errorf("VoiceType = %q, want female2", req.GetVoiceType())
			}
			if tc.wantVoice != "" && req.GetLanguage() != "ru-RU" {
				t.Errorf("Language = %q, want ru-RU", req.GetLanguage())
			}
			f.sendLine("QUIT")
			expectCode(t, frames, time.Second, 231)
			waitClosed(t, done, time.Second)
		})
	}
}
