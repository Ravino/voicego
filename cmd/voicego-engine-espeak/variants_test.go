package main

import (
	"strings"
	"testing"

	apitypes "voicego/pkg/api/types"
)

func TestExpandWithVariants_NoVariants(t *testing.T) {
	bases := []voiceInfo{
		{Name: "russian", Language: "ru", Gender: "male"},
		{Name: "default", Language: "en", Gender: "male"},
	}
	got := expandWithVariants(bases, nil)
	if len(got) != 2 {
		t.Fatalf("expected 2 entries with nil variants, got %d", len(got))
	}
	if got[0].Name != "russian" || got[1].Name != "default" {
		t.Errorf("base order broken: %+v", got)
	}
	for _, b := range got {
		if b.Variant != "" {
			t.Errorf("base voice %q has unexpected Variant=%q", b.Name, b.Variant)
		}
	}
}

func TestExpandWithVariants_CrossProduct_CleanNames(t *testing.T) {
	// Clean-name contract (2026-06-07): variant entries carry the CLEAN
	// variant name in BOTH Name and Variant fields. No "<base>+<variant>"
	// concatenation in Name. The engine's resolveVoice reconstructs the
	// SetVoiceByName form ("<lang>+<variant>") from Variant + Language.
	bases := []voiceInfo{
		{Name: "russian", Language: "ru", Gender: "male"},
		{Name: "default", Language: "en", Gender: "male"},
	}
	variants := []voiceInfo{
		{Name: "f3", Language: variantLangTag, Gender: "female"},
		{Name: "klatt", Language: variantLangTag, Gender: "male"},
	}
	got := expandWithVariants(bases, variants)
	if len(got) != 6 {
		t.Fatalf("expected 6 entries, got %d (%+v)", len(got), got)
	}
	if got[0].Name != "russian" || got[1].Name != "default" {
		t.Errorf("bases not at the head: %q, %q", got[0].Name, got[1].Name)
	}
	for _, v := range got {
		if strings.Contains(v.Name, "+") {
			t.Errorf("variant Name contains '+' (clean-name contract violated): %q", v.Name)
		}
	}
	var ruF3 *voiceInfo
	for i := range got {
		if got[i].Language == "ru" && got[i].Variant == "f3" {
			ruF3 = &got[i]
			break
		}
	}
	if ruF3 == nil {
		t.Fatal("missing (ru, f3) entry")
	}
	if ruF3.Name != "f3" {
		t.Errorf("(ru, f3) Name = %q, want %q (clean variant name)", ruF3.Name, "f3")
	}
	if ruF3.Gender != "female" {
		t.Errorf("(ru, f3) Gender = %q, want female", ruF3.Gender)
	}
}

func TestExpandWithVariants_SkipsVariantTaggedBases(t *testing.T) {
	bases := []voiceInfo{
		{Name: "russian", Language: "ru", Gender: "male"},
		{Name: "Storm", Language: variantLangTag, Gender: "male"},
	}
	variants := []voiceInfo{
		{Name: "f3", Language: variantLangTag, Gender: "female"},
	}
	got := expandWithVariants(bases, variants)
	if len(got) != 3 {
		t.Fatalf("expected 3 entries, got %d (%+v)", len(got), got)
	}
	for _, v := range got {
		if v.Language == variantLangTag && v.Variant != "" {
			t.Errorf("variant×variant should not be emitted: %+v", v)
		}
	}
}

func TestExpandWithVariants_DedupesPerCanonicalLanguage(t *testing.T) {
	// Classic espeak reports two Persian bases under `fa`; the variant overlay
	// set must be emitted once for that language, not once per base. The same
	// applies to language tags differing only by case (canonical collision).
	bases := []voiceInfo{
		{Name: "Persian+English-UK", Language: "fa", Gender: "male"},
		{Name: "Persian+English-US", Language: "fa", Gender: "male"},
		{Name: "russian", Language: "ru", Gender: "male"},
		{Name: "Russian (Classic)", Language: "RU", Gender: "male"},
	}
	variants := []voiceInfo{
		{Name: "female2", Language: variantLangTag, Gender: "female"},
	}
	got := expandWithVariants(bases, variants)
	// 4 bases + one variant set for fa + one variant set for canonical ru = 6.
	if len(got) != 6 {
		t.Fatalf("expected 6 entries (4 bases + 2 deduped variant sets), got %d (%+v)", len(got), got)
	}
	counts := map[string]int{}
	for _, v := range got {
		if v.Variant == "female2" {
			counts[apitypes.NormalizeLanguageTag(v.Language)]++
		}
	}
	if counts["fa"] != 1 {
		t.Errorf("fa variant entries = %d, want 1 (same-language duplicate regression)", counts["fa"])
	}
	if counts["ru"] != 1 {
		t.Errorf("canonical ru variant entries = %d, want 1", counts["ru"])
	}
}
