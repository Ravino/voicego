package enginetest

import (
	"context"
	"strings"
	"testing"
	"unicode"

	enginev1 "voicego/pkg/api/engine/v1"
	enginesdk "voicego/pkg/sdk/engine"
)

func hasCyrillic(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Cyrillic, r) {
			return true
		}
	}
	return false
}

// russianOnlyEngine mimics a native Russian-only frontend: it emits PCM only
// when the text contains Cyrillic, and silently returns no audio for Latin.
func russianOnlyEngine() *fakeEngine {
	f := goodFakeEngine()
	f.infoFn = func(context.Context) (*enginev1.EngineInfo, error) {
		info := f.defaultInfo()
		info.DefaultVoice = "ru-test"
		info.DefaultLanguage = "ru"
		return info, nil
	}
	f.langsFn = func(context.Context) ([]*enginev1.Language, error) {
		return []*enginev1.Language{{Code: "ru", Name: "Russian"}}, nil
	}
	f.voicesFn = func(context.Context, string) ([]*enginev1.Voice, error) {
		return []*enginev1.Voice{{Name: "ru-test", Language: "ru", SampleRate: 22050}}, nil
	}
	f.synthFn = func(ctx context.Context, req *enginev1.SynthRequest, sink enginesdk.Sink) error {
		if !hasCyrillic(req.GetText()) {
			return nil // no PCM, like the native frontends on Latin text
		}
		return goodSynth(ctx, req, sink)
	}
	return f
}

// TestCheckEngineRussianOnlyLanguageAwareProbe verifies that the kit selects
// a Cyrillic probe from the voice/language catalog, so a Russian-only native
// engine passes conformance without --no-check.
func TestCheckEngineRussianOnlyLanguageAwareProbe(t *testing.T) {
	CheckEngine(t, russianOnlyEngine())
}

func TestProbesForLanguage(t *testing.T) {
	ru := probesForLanguage("", "ru-RU", "", nil)
	if !hasCyrillic(ru.hello) || !hasCyrillic(ru.cancel) || !hasCyrillic(ru.after) {
		t.Fatalf("ru probes not Cyrillic: %+v", ru)
	}
	if strings.Count(ru.cancel, "проверка синтеза речи") != 40 {
		t.Fatalf("ru cancel probe repeats = %d, want 40", strings.Count(ru.cancel, "проверка синтеза речи"))
	}
	// Language fallback: empty voice lowercase code plus default language.
	ruDefault := probesForLanguage("", "", "ru", nil)
	if !hasCyrillic(ruDefault.hello) {
		t.Fatalf("default_language fallback did not select Cyrillic probe: %q", ruDefault.hello)
	}
	ruCatalog := probesForLanguage("", "", "", []*enginev1.Language{{Code: "ru-RU"}})
	if !hasCyrillic(ruCatalog.hello) {
		t.Fatalf("catalog fallback did not select Cyrillic probe: %q", ruCatalog.hello)
	}
	en := probesForLanguage("", "en-US", "en-US", []*enginev1.Language{{Code: "en-US"}})
	if en.hello != "voicego enginetest hello" || en.after != "voicego enginetest after cancel" ||
		en.cancel != strings.Repeat("voicego enginetest cancel ", 40) {
		t.Fatalf("English probes changed: %+v", en)
	}
	override := probesForLanguage("custom phrase", "ru", "", nil)
	if override.hello != "custom phrase" || override.after != "custom phrase" ||
		override.cancel != strings.Repeat("custom phrase ", 40) {
		t.Fatalf("override probes = %+v", override)
	}
}

func TestVoiceLanguageFallback(t *testing.T) {
	info := &enginev1.EngineInfo{DefaultLanguage: "ru-RU"}
	if got := voiceLanguage("", info, nil); got != "ru-RU" {
		t.Fatalf("voiceLanguage empty = %q, want ru-RU", got)
	}
	if got := voiceLanguage("", nil, []*enginev1.Language{{Code: "ru"}}); got != "ru" {
		t.Fatalf("voiceLanguage catalog fallback = %q, want ru", got)
	}
}
