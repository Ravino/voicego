package main

import (
	"strings"
	"testing"

	apitypes "voicego/pkg/api/types"
)

func TestExpandWithVariants_NoVariants(t *testing.T) {
	bases := []voiceInfo{
		{Name: "Russian", Language: "ru", Gender: "male"},
		{Name: "English_(America)", Language: "en-us", Gender: "male"},
	}
	got := expandWithVariants(bases, nil)
	if len(got) != 2 {
		t.Fatalf("expected 2 entries with nil variants, got %d", len(got))
	}
	if got[0].Name != "Russian" || got[1].Name != "English_(America)" {
		t.Errorf("base order broken: %+v", got)
	}
	// Bases must NOT carry a Variant — they are the language default.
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
		{Name: "Russian", Language: "ru", Gender: "male"},
		{Name: "English_(America)", Language: "en-us", Gender: "male"},
	}
	variants := []voiceInfo{
		{Name: "f3", Language: variantLangTag, Gender: "female"},
		{Name: "Alex", Language: variantLangTag, Gender: "male"},
	}
	got := expandWithVariants(bases, variants)
	// 2 bases + 2*2 cross = 6
	if len(got) != 6 {
		t.Fatalf("expected 6 entries, got %d (%+v)", len(got), got)
	}
	// Bases come first with their internal names; variants follow with CLEAN
	// names (no "+" concatenation).
	if got[0].Name != "Russian" || got[1].Name != "English_(America)" {
		t.Errorf("bases not at the head: %q, %q", got[0].Name, got[1].Name)
	}
	for _, v := range got {
		if strings.Contains(v.Name, "+") {
			t.Errorf("variant Name contains '+' (clean-name contract violated): %q", v.Name)
		}
	}
	// Locate the (ru, Alex) cross entry: lang=ru, Variant=Alex, Name=Alex.
	var ruAlex *voiceInfo
	for i := range got {
		if got[i].Language == "ru" && got[i].Variant == "Alex" {
			ruAlex = &got[i]
			break
		}
	}
	if ruAlex == nil {
		t.Fatal("missing (ru, Alex) entry")
	}
	if ruAlex.Name != "Alex" {
		t.Errorf("(ru, Alex) Name = %q, want %q (clean variant name)", ruAlex.Name, "Alex")
	}
	if ruAlex.Gender != "male" {
		t.Errorf("(ru, Alex) Gender = %q, want male", ruAlex.Gender)
	}
	// Locate the (en-us, f3) cross entry.
	var enF3 *voiceInfo
	for i := range got {
		if got[i].Language == "en-us" && got[i].Variant == "f3" {
			enF3 = &got[i]
			break
		}
	}
	if enF3 == nil {
		t.Fatal("missing (en-us, f3) entry")
	}
	if enF3.Name != "f3" {
		t.Errorf("(en-us, f3) Name = %q, want %q (clean variant name)", enF3.Name, "f3")
	}
	if enF3.Gender != "female" {
		t.Errorf("(en-us, f3) Gender = %q, want female", enF3.Gender)
	}
}

func TestExpandWithVariants_SkipsVariantTaggedBases(t *testing.T) {
	// espeak-ng's variant-tagged entries should NOT be treated as bases for
	// cross-multiplication (avoid variant×variant noise).
	bases := []voiceInfo{
		{Name: "Russian", Language: "ru", Gender: "male"},
		{Name: "Storm", Language: variantLangTag, Gender: "male"},
	}
	variants := []voiceInfo{
		{Name: "f3", Language: variantLangTag, Gender: "female"},
	}
	got := expandWithVariants(bases, variants)
	// 2 bases + 1 cross ((ru, f3); Storm is skipped). Total 3.
	if len(got) != 3 {
		t.Fatalf("expected 3 entries, got %d (%+v)", len(got), got)
	}
	for _, v := range got {
		// No variant×variant entries: a Storm cross would either have
		// Language=="variant" + Variant=="f3" (Storm-as-base) or Variant=="Storm"
		// itself; neither must appear.
		if v.Language == variantLangTag && v.Variant != "" {
			t.Errorf("variant×variant should not be emitted: %+v", v)
		}
	}
	// Confirm (ru, f3) is present with clean name.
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
		t.Errorf("(ru, f3) Name = %q, want %q", ruF3.Name, "f3")
	}
}

// makeRealishVariantSet returns a slice that mirrors the SHAPE of the variant
// list espeak-ng emits on Debian 13: 104 entries with the names that ship in
// /usr/lib/x86_64-linux-gnu/espeak-ng-data/voices/!v/. Used by curated-filter
// tests so the membership assertions are honest about which inputs survive.
func makeRealishVariantSet() []voiceInfo {
	// Captured 2026-06-07 on the owner's host.
	names := []string{
		"adam", "Alex", "Alicia", "Andrea", "Andy", "anika", "anikaRobot",
		"Annie", "announcer", "antonio", "AnxiousAndy", "aunty", "belinda",
		"benjamin", "boris", "caleb", "croak", "david", "Demonic", "Denis",
		"Diogo", "ed", "edward", "edward2", "f1", "f2", "f3", "f4", "f5",
		"fast", "Gene", "Gene2", "grandma", "grandpa", "gustave", "Henrique",
		"Hugo", "ian", "iven", "iven2", "iven3", "iven4", "Jacky", "john",
		"kaukovalta", "klatt", "klatt2", "klatt3", "klatt4", "klatt5", "klatt6",
		"Lee", "linda", "m1", "m2", "m3", "m4", "m5", "m6", "m7", "m8",
		"marcelo", "Marco", "Mario", "max", "Michael", "michel", "miguel",
		"Mike", "mike2", "Mr serious", "Nguyen", "norbert", "pablo", "paul",
		"pedro", "quincy", "Reed", "RicishayMax", "RicishayMax2",
		"RicishayMax3", "rob", "robert", "robosoft", "robosoft2", "robosoft3",
		"robosoft4", "robosoft5", "robosoft6", "robosoft7", "robosoft8",
		"sandro", "shelby", "steph", "steph2", "steph3", "Storm", "travis",
		"Tweaky", "UniRobot", "victor", "whisper", "whisperf", "zac",
	}
	out := make([]voiceInfo, 0, len(names))
	for _, n := range names {
		out = append(out, voiceInfo{Name: n, Language: variantLangTag})
	}
	return out
}

func TestCuratedVariantsAllowlistSize(t *testing.T) {
	// Pin the allowlist size so an accidental edit shows up in CI. Spec
	// directive: ~20 entries; the implementation ships 19 variants per
	// language (X-VOICES total = 1 base + 19 = 20 entries).
	const want = 19
	if got := len(curatedVariants); got != want {
		t.Errorf("len(curatedVariants) = %d, want %d", got, want)
	}
}

func TestCuratedVariantsAllowlistMembership(t *testing.T) {
	// Each name in the allowlist MUST exist on a stock Debian 13 espeak-ng
	// install (verified against the captured snapshot). A typo here would
	// silently drop a curated entry on real hardware while passing the
	// size test.
	stock := make(map[string]struct{})
	for _, v := range makeRealishVariantSet() {
		stock[v.Name] = struct{}{}
	}
	for name := range curatedVariants {
		if _, ok := stock[name]; !ok {
			t.Errorf("curatedVariants[%q] is not in the stock espeak-ng !v/ tree", name)
		}
	}
	// Sample of must-be-present families — flags a regression that drops
	// the "m"/"f" timbres or the klatt set.
	for _, must := range []string{"m1", "m7", "f1", "f5", "klatt", "klatt4", "whisper", "whisperf", "Storm"} {
		if _, ok := curatedVariants[must]; !ok {
			t.Errorf("curatedVariants missing required variant %q", must)
		}
	}
}

func TestFilterCuratedVariants_PassthroughWhenFull(t *testing.T) {
	in := makeRealishVariantSet()
	out := filterCuratedVariants(in, false)
	// Pass-through: same underlying slice (we do not allocate in the full
	// path) and same length.
	if len(out) != len(in) {
		t.Errorf("full pass-through: len(out)=%d, len(in)=%d", len(out), len(in))
	}
}

func TestFilterCuratedVariants_TrimsToAllowlist(t *testing.T) {
	in := makeRealishVariantSet()
	out := filterCuratedVariants(in, true)
	if len(out) != len(curatedVariants) {
		t.Errorf("curated filter: len(out)=%d, want %d", len(out), len(curatedVariants))
	}
	// Every survivor must be in the allowlist; no duplicates beyond the
	// stock set's count (the stock snapshot has 104 unique names).
	seen := make(map[string]int)
	for _, v := range out {
		if _, ok := curatedVariants[v.Name]; !ok {
			t.Errorf("survivor %q is not in curatedVariants", v.Name)
		}
		seen[v.Name]++
	}
	for n, k := range seen {
		if k != 1 {
			t.Errorf("survivor %q appeared %d times", n, k)
		}
	}
	// Order preservation: the survivors appear in input order. Build the
	// expected sub-sequence by walking the input.
	var want []string
	for _, v := range in {
		if _, ok := curatedVariants[v.Name]; ok {
			want = append(want, v.Name)
		}
	}
	if len(want) != len(out) {
		t.Fatalf("expected %d survivors, got %d", len(want), len(out))
	}
	for i := range want {
		if want[i] != out[i].Name {
			t.Errorf("filter order changed at %d: want %q got %q", i, want[i], out[i].Name)
		}
	}
}

func TestFilterCuratedVariants_EmptyInput(t *testing.T) {
	if got := filterCuratedVariants(nil, true); got != nil {
		t.Errorf("nil input curated=true: got %+v, want nil", got)
	}
	if got := filterCuratedVariants(nil, false); got != nil {
		t.Errorf("nil input curated=false: got %+v, want nil", got)
	}
}

func TestExpandWithVariants_FullCountUnderRealishInput(t *testing.T) {
	// End-to-end shape: 1 base × 104 variants + 1 base = 105 entries
	// (the BASE is always emitted; variants ride on top). This pins the
	// "full" mode's per-language entry count documented in the curated
	// fix's commit body.
	bases := []voiceInfo{{Name: "Russian", Language: "ru"}}
	variants := makeRealishVariantSet()
	got := expandWithVariants(bases, variants)
	want := 1 + len(variants)
	if len(got) != want {
		t.Errorf("full per-language entries = %d, want %d", len(got), want)
	}
}

func TestExpandWithVariants_CuratedCountUnderRealishInput(t *testing.T) {
	// The curated filter runs BEFORE expandWithVariants in the real
	// backend; verify the resulting per-language entry count matches the
	// ~20 directive: 1 base + len(curatedVariants).
	bases := []voiceInfo{{Name: "Russian", Language: "ru"}}
	variants := filterCuratedVariants(makeRealishVariantSet(), true)
	got := expandWithVariants(bases, variants)
	want := 1 + len(curatedVariants)
	if len(got) != want {
		t.Errorf("curated per-language entries = %d, want %d", len(got), want)
	}
}

func TestExpandWithVariants_SkipsEmptyLangBases(t *testing.T) {
	bases := []voiceInfo{
		{Name: "Russian", Language: "ru", Gender: "male"},
		{Name: "weird", Language: "", Gender: ""},
	}
	variants := []voiceInfo{
		{Name: "f3", Language: variantLangTag, Gender: "female"},
	}
	got := expandWithVariants(bases, variants)
	if len(got) != 3 { // 2 bases + 1 cross (ru, f3)
		t.Fatalf("expected 3 entries, got %d (%+v)", len(got), got)
	}
	// No cross for the empty-language base.
	for _, v := range got {
		if v.Language == "" && v.Variant != "" {
			t.Errorf("empty-language base should not produce variant rows: %+v", v)
		}
	}
}

func TestExpandWithVariants_DedupesPerCanonicalLanguage(t *testing.T) {
	// espeak-ng reports two Cantonese bases under `yue`; the variant overlay
	// set must be emitted once for that language, not once per base. The same
	// applies to language tags differing only by case (canonical collision).
	bases := []voiceInfo{
		{Name: "Chinese (Cantonese)", Language: "yue", Gender: "male"},
		{Name: "Chinese (Cantonese, latin as Jyutping)", Language: "yue", Gender: "male"},
		{Name: "Russian", Language: "ru", Gender: "male"},
		{Name: "Russian (Classic)", Language: "RU", Gender: "male"},
	}
	variants := []voiceInfo{
		{Name: "Alex", Language: variantLangTag, Gender: "male"},
	}
	got := expandWithVariants(bases, variants)
	// 4 bases + one variant set for yue + one variant set for canonical ru = 6.
	if len(got) != 6 {
		t.Fatalf("expected 6 entries (4 bases + 2 deduped variant sets), got %d (%+v)", len(got), got)
	}
	counts := map[string]int{}
	for _, v := range got {
		if v.Variant == "Alex" {
			counts[apitypes.NormalizeLanguageTag(v.Language)]++
		}
	}
	if counts["yue"] != 1 {
		t.Errorf("yue variant entries = %d, want 1 (same-language duplicate regression)", counts["yue"])
	}
	if counts["ru"] != 1 {
		t.Errorf("canonical ru variant entries = %d, want 1", counts["ru"])
	}
}
