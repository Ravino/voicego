//go:build espeak_ng_real && voicego_ctest

package main

import (
	"context"
	"errors"
	"hash/fnv"
	"strings"
	"testing"

	enginev1 "voicego/pkg/api/engine/v1"
)

// hashSink records total PCM bytes and a deterministic FNV-1a hash of all
// samples so a real test can prove two parameter settings produced different
// audio without writing WAV files.
type hashSink struct {
	total int
	h     uint64
}

func (s *hashSink) WritePCM(pcm []byte, _, _ uint32, _ enginev1.PCMFormat) error {
	s.total += len(pcm)
	f := fnv.New64a()
	_, _ = f.Write(pcm)
	s.h ^= f.Sum64()
	return nil
}
func (s *hashSink) Mark(string) error     { return nil }
func (s *hashSink) Progress(uint32) error { return nil }

func synthHash(t *testing.T, e *espeakEngine, req *enginev1.SynthRequest) *hashSink {
	t.Helper()
	s := &hashSink{}
	if err := e.Synthesize(context.Background(), req, s); err != nil {
		t.Fatalf("Synthesize(%+v): %v", req, err)
	}
	if s.total == 0 {
		t.Fatalf("Synthesize(%+v) produced zero PCM", req)
	}
	return s
}

// TestReal_PunctuationCapitalsPitchRange proves the per-request SSIP
// punctuation / capitals / pitch-range parameters really reach libespeak-ng:
// espeak_GetParameter reports each mapped native value AND the synthesised PCM
// changes. espeak-ng's legacy SetParameter returns non-OK for
// PUNCTUATION/CAPITALS, so this pins that the value is applied anyway.
func TestC_Real_PunctuationCapitalsPitchRange(t *testing.T) {
	e := sharedRealEngine(t)
	const text = "Hello, world! Question?"
	base := &enginev1.SynthRequest{Text: text, Language: "en-US"}

	mk := func(punct, capLet string, pitchRange int32) *enginev1.SynthRequest {
		r := *base
		r.Punctuation = punct
		r.CapLetRecogn = capLet
		r.PitchRange = pitchRange
		r.UtteranceId = "real-param-wave"
		return &r
	}

	// Punctuation: none (0) vs all (1) vs most→some (2).
	none := synthHash(t, e, mk("none", "", 0))
	if got := ctGetParam(5, 1); got != 0 {
		t.Errorf("PUNCTUATION after none = %d, want 0", got)
	}
	all := synthHash(t, e, mk("all", "", 0))
	if got := ctGetParam(5, 1); got != 1 {
		t.Errorf("PUNCTUATION after all = %d, want 1", got)
	}
	some := synthHash(t, e, mk("most", "", 0))
	if got := ctGetParam(5, 1); got != 2 {
		t.Errorf("PUNCTUATION after most = %d, want 2", got)
	}
	if none.total == all.total && none.h == all.h {
		t.Errorf("punctuation none and all produced identical PCM (total=%d)", none.total)
	}
	if all.total == some.total && all.h == some.h {
		t.Errorf("punctuation all and most produced identical PCM")
	}
	// Restore plugin default (none).
	synthHash(t, e, mk("", "", 0))
	if got := ctGetParam(5, 1); got != 0 {
		t.Errorf("PUNCTUATION restored = %d, want 0", got)
	}

	// Capitals: config default 0 vs spell (2) vs icon (1) vs none→pitch-rise 800.
	capText := &enginev1.SynthRequest{Text: "Hello WORLD", Language: "en-US", UtteranceId: "real-caps"}
	def := synthHash(t, e, capText)
	if got := ctGetParam(6, 1); got != 0 {
		t.Errorf("CAPITALS default = %d, want 0", got)
	}
	spellReq := *capText
	spellReq.CapLetRecogn = "spell"
	spell := synthHash(t, e, &spellReq)
	if got := ctGetParam(6, 1); got != 2 {
		t.Errorf("CAPITALS spell = %d, want 2", got)
	}
	iconReq := *capText
	iconReq.CapLetRecogn = "icon"
	icon := synthHash(t, e, &iconReq)
	if got := ctGetParam(6, 1); got != 1 {
		t.Errorf("CAPITALS icon = %d, want 1", got)
	}
	noneCapReq := *capText
	noneCapReq.CapLetRecogn = "none"
	_ = synthHash(t, e, &noneCapReq)
	if got := ctGetParam(6, 1); got != 800 {
		t.Errorf("CAPITALS none = %d, want 800 (pitch rise)", got)
	}
	if def.total == spell.total && def.h == spell.h {
		t.Errorf("capitals off and spell produced identical PCM")
	}
	if spell.total == icon.total && spell.h == icon.h {
		t.Errorf("capitals spell and icon produced identical PCM")
	}
	// Restore config default ('' → cfg.capitals == 0).
	synthHash(t, e, capText)
	if got := ctGetParam(6, 1); got != 0 {
		t.Errorf("CAPITALS restored = %d, want 0", got)
	}

	// Pitch range: -100→0, 0→50, +100→100 and PCM changes.
	rngText := &enginev1.SynthRequest{Text: "Hello world testing range", Language: "en-US", UtteranceId: "real-range"}
	lowReq := *rngText
	lowReq.PitchRange = -100
	low := synthHash(t, e, &lowReq)
	if got := ctGetParam(4, 1); got != 0 {
		t.Errorf("RANGE for -100 = %d, want 0", got)
	}
	mid := synthHash(t, e, rngText)
	if got := ctGetParam(4, 1); got != 50 {
		t.Errorf("RANGE for 0 = %d, want 50", got)
	}
	highReq := *rngText
	highReq.PitchRange = 100
	high := synthHash(t, e, &highReq)
	if got := ctGetParam(4, 1); got != 100 {
		t.Errorf("RANGE for 100 = %d, want 100", got)
	}
	if low.h == mid.h || mid.h == high.h || low.h == high.h {
		t.Errorf("pitch-range 0/50/100 PCM hashes not distinct: %x %x %x", low.h, mid.h, high.h)
	}
	// Restore default baseline 50.
	synthHash(t, e, rngText)
	if got := ctGetParam(4, 1); got != 50 {
		t.Errorf("RANGE restored = %d, want 50", got)
	}
}

// TestReal_VoiceTypeMarkupAndSpelling exercises the G5 voice-type selector and
// the G6/G13 markup paths (SPELLING, CHAR, KEY) on the real library.
func TestC_Real_VoiceTypeMarkupAndSpelling(t *testing.T) {
	e := sharedRealEngine(t)
	male := &enginev1.SynthRequest{Text: "hi", Language: "en-US", VoiceType: "male2", UtteranceId: "real-vt-m2"}
	synthHash(t, e, male)
	maleID := ctCurrentVoiceID()
	female := &enginev1.SynthRequest{Text: "hi", Language: "en-US", VoiceType: "female2", UtteranceId: "real-vt-f2"}
	synthHash(t, e, female)
	femaleID := ctCurrentVoiceID()
	if maleID == "" || femaleID == "" || maleID == femaleID {
		t.Errorf("VOICE_TYPE selection ids = male %q female %q, want distinct non-empty", maleID, femaleID)
	}

	// Child voice types resolve to a real voice on this library. Upstream's
	// properties mapping on espeak-ng 1.52 yields the female2 variant for both
	// child_male and child_female (measured; see
	// docs/WIRE_DIVERGENCES.md §7.1) — pin only that a voice is selected and
	// the utterance synthesises.
	for _, vt := range []string{"child_male", "child_female"} {
		child := synthHash(t, e, &enginev1.SynthRequest{
			Text: "hi", Language: "en-US", VoiceType: vt, UtteranceId: "real-vt-" + vt,
		})
		if id := ctCurrentVoiceID(); id == "" || child.total == 0 {
			t.Errorf("VOICE_TYPE %s selected id=%q total=%d, want non-empty/id+audio", vt, id, child.total)
		}
	}

	// SPELLING rewrites every rune to tts:char markup: PCM must differ from
	// plain-text synthesis of the same string.
	plainABC := synthHash(t, e, &enginev1.SynthRequest{
		Text: "abc", Language: "en-US", Voice: "en-us", UtteranceId: "real-plain-abc",
	})
	spell := synthHash(t, e, &enginev1.SynthRequest{
		Text: "abc", Language: "en-US", Voice: "en-us", Spelling: true, UtteranceId: "real-spell",
	})
	if spell.total == 0 || (spell.total == plainABC.total && spell.h == plainABC.h) {
		t.Errorf("SPELLING abc produced identical PCM to plain text (total=%d)", spell.total)
	}

	// CHAR and KEY tts:char / tts:key markup must change the PCM relative to
	// plain text for the same token.
	plainA := synthHash(t, e, &enginev1.SynthRequest{
		Text: "a", Language: "en-US", Voice: "en-us", UtteranceId: "real-plain-a",
	})
	char := synthHash(t, e, &enginev1.SynthRequest{
		Text: "a", Language: "en-US", Voice: "en-us",
		Kind: enginev1.UtteranceKind_UTTERANCE_KIND_CHAR, UtteranceId: "real-char",
	})
	if char.total == 0 || (char.total == plainA.total && char.h == plainA.h) {
		t.Errorf("CHAR a produced identical PCM to plain text (total=%d)", char.total)
	}
	plainUp := synthHash(t, e, &enginev1.SynthRequest{
		Text: "Up", Language: "en-US", Voice: "en-us", UtteranceId: "real-plain-up",
	})
	key := synthHash(t, e, &enginev1.SynthRequest{
		Text: "Up", Language: "en-US", Voice: "en-us",
		Kind: enginev1.UtteranceKind_UTTERANCE_KIND_KEY, UtteranceId: "real-key",
	})
	if key.total == 0 || (key.total == plainUp.total && key.h == plainUp.h) {
		t.Errorf("KEY Up produced identical PCM to plain text (total=%d)", key.total)
	}

	// KEY " " must speak the mapped key token ("space"), not emit a silent
	// bare-space utterance (the M1 regression class).
	plainSpace := synthHash(t, e, &enginev1.SynthRequest{
		Text: " ", Language: "en-US", Voice: "en-us", UtteranceId: "real-plain-space",
	})
	keySpace := synthHash(t, e, &enginev1.SynthRequest{
		Text: " ", Language: "en-US", Voice: "en-us",
		Kind: enginev1.UtteranceKind_UTTERANCE_KIND_KEY, UtteranceId: "real-key-space",
	})
	if keySpace.total <= plainSpace.total || keySpace.h == plainSpace.h {
		t.Errorf("KEY space PCM (total=%d) must exceed plain space (total=%d)", keySpace.total, plainSpace.total)
	}

	// SOUND_ICON without a clip falls back to speaking the icon name as plain
	// text (the clip-markup path is pinned by TestMarkupHelpers).
	icon := synthHash(t, e, &enginev1.SynthRequest{
		Text: "bell", Language: "en-US", Voice: "en-us",
		Kind: enginev1.UtteranceKind_UTTERANCE_KIND_SOUND_ICON, UtteranceId: "real-icon",
	})
	if icon.total == 0 {
		t.Error("SOUND_ICON fallback produced no PCM")
	}

	// An unresolved VOICE_TYPE (unknown language -> legacy EE_NOT_FOUND=2) must
	// fall back instead of aborting, and the legacy code must classify as
	// ErrVoiceNotFound rather than a synth failure.
	if err := mapEspeakNgError(2, "test EE_NOT_FOUND"); !errors.Is(err, ErrVoiceNotFound) {
		t.Errorf("mapEspeakNgError(2) = %v, want ErrVoiceNotFound", err)
	}
	if got := synthHash(t, e, &enginev1.SynthRequest{
		Text: "hi", Language: "zz", VoiceType: "male1", UtteranceId: "real-vt-zz",
	}); got.total == 0 {
		t.Error("unresolved VOICE_TYPE produced no audio")
	}

	if strings.EqualFold(maleID, femaleID) {
		t.Errorf("case-insensitive voice ids equal: %q", maleID)
	}
}
