//go:build !espeak_ng_real

package main

import (
	"strconv"
	"testing"
)

// makeFullCatalog approximates the deployed shape of espeak-ng under
// voice_set="full": 140 languages × ~105 entries per language (1 base + 104
// variants) ≈ 14700 voices. Used to ground hasVoice's perf claim: under the
// previous O(N) scan a Validate that misses (or matches near the end) traverses
// ~14k entries; the nameSet path is O(1).
func makeFullCatalog(b *testing.B) *catalog {
	b.Helper()
	infos := make([]voiceInfo, 0, 140*105)
	for li := 0; li < 140; li++ {
		lang := "lang-" + strconv.Itoa(li)
		// One base voice per language.
		baseName := "base-" + strconv.Itoa(li)
		infos = append(infos, voiceInfo{
			Name:     baseName,
			Language: lang,
		})
		// 104 variants per language (matches the Debian 13 !v/ tree count).
		for vi := 0; vi < 104; vi++ {
			infos = append(infos, voiceInfo{
				Name:     "v-" + strconv.Itoa(li) + "-" + strconv.Itoa(vi),
				Language: lang,
				Variant:  "v" + strconv.Itoa(vi),
			})
		}
	}
	return newCatalog(infos, 22050)
}

// BenchmarkHasVoice_Miss is the worst case for the previous linear scan: the
// requested name is not in the catalog, so the loop walked every entry. Under
// the nameSet index it's one map lookup. Reports ns/op for both shapes (the
// before/after delta is recoverable from the report committed alongside).
func BenchmarkHasVoice_Miss(b *testing.B) {
	c := makeFullCatalog(b)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if c.hasVoice("nope-not-a-real-voice") {
			b.Fatal("unexpected hit")
		}
	}
}

// BenchmarkHasVoice_HitLast is the worst-case hit: the name is the very last
// entry of allVoices, so the linear scan touched everything before finding it.
func BenchmarkHasVoice_HitLast(b *testing.B) {
	c := makeFullCatalog(b)
	last := c.allVoices[len(c.allVoices)-1].GetName()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !c.hasVoice(last) {
			b.Fatal("expected hit")
		}
	}
}

// BenchmarkHasVoice_HitFirst is the best case under the linear scan: stops
// immediately. Under nameSet it's still one map lookup; this bench mostly
// confirms the lookup cost is symmetric.
func BenchmarkHasVoice_HitFirst(b *testing.B) {
	c := makeFullCatalog(b)
	first := c.allVoices[0].GetName()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !c.hasVoice(first) {
			b.Fatal("expected hit")
		}
	}
}

// hasVoiceLinear is the legacy pre-nameSet implementation, preserved here as
// a BENCH-ONLY reference so the O(N) → O(1) delta is recoverable in CI without
// keeping the slow path on the hot read side. Compare nodes:
//
//	BenchmarkHasVoiceLegacyLinear_Miss vs BenchmarkHasVoice_Miss
//
// The legacy path is what shipped before the 2026-06-07 nameSet fix; the
// indexed path is what hasVoice returns today.
func hasVoiceLinear(c *catalog, voice string) bool {
	if c == nil {
		return false
	}
	for _, v := range c.allVoices {
		if v.GetName() == voice {
			return true
		}
	}
	return false
}

// BenchmarkHasVoiceLegacyLinear_Miss times the pre-fix O(N) scan against the
// same ~14k-entry catalog the nameSet bench uses. Together with
// BenchmarkHasVoice_Miss it documents the speedup the per-keystroke Validate
// gets from the fix.
func BenchmarkHasVoiceLegacyLinear_Miss(b *testing.B) {
	c := makeFullCatalog(b)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if hasVoiceLinear(c, "nope-not-a-real-voice") {
			b.Fatal("unexpected hit")
		}
	}
}

func BenchmarkHasVoiceLegacyLinear_HitLast(b *testing.B) {
	c := makeFullCatalog(b)
	last := c.allVoices[len(c.allVoices)-1].GetName()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !hasVoiceLinear(c, last) {
			b.Fatal("expected hit")
		}
	}
}

// BenchmarkNewCatalog_Full reports one-time catalog construction cost under the
// full ~14k entry shape. Called exactly once per plugin process (espeakEngine.init),
// so this is NOT a hot path — but the bench keeps a guard rail in case a refactor
// ever introduces a per-RPC catalog rebuild.
func BenchmarkNewCatalog_Full(b *testing.B) {
	infos := make([]voiceInfo, 0, 140*105)
	for li := 0; li < 140; li++ {
		lang := "lang-" + strconv.Itoa(li)
		infos = append(infos, voiceInfo{Name: "base-" + strconv.Itoa(li), Language: lang})
		for vi := 0; vi < 104; vi++ {
			infos = append(infos, voiceInfo{
				Name:     "v-" + strconv.Itoa(li) + "-" + strconv.Itoa(vi),
				Language: lang,
				Variant:  "v" + strconv.Itoa(vi),
			})
		}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = newCatalog(infos, 22050)
	}
}
