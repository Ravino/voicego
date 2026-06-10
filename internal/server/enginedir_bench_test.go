package server

import (
	"strconv"
	"testing"

	enginev1 "voicego/pkg/api/engine/v1"
)

// makeFullSnapshot approximates the deployed shape of espeak-ng under
// voice_set="full": 140 languages × ~105 entries per language (1 base + 104
// variants) ≈ 14 700 voices. Used to ground EngineCatalogSnapshot.hasVoice's
// perf claim — pprof on 2026-06-07 attributed 12 % cum CPU on gorca's
// lang_switch path to the prior O(N) scan over this slice. The plugin-side
// catalog.nameSet fix landed earlier but the SERVER-side snapshot was still
// scanning the same data on every SET SYNTHESIS_VOICE.
//
// withIndexes mirrors what cmd/voicegod's engineDirAdapter forwards from the
// supervisor: nil = the pre-fix linear-scan shape, populated = the O(1) shape.
func makeFullSnapshot(withIndexes bool) EngineCatalogSnapshot {
	langs := make([]*enginev1.Language, 0, 140)
	voices := make([]*enginev1.Voice, 0, 140*105)
	for li := 0; li < 140; li++ {
		lang := "lang-" + strconv.Itoa(li)
		langs = append(langs, &enginev1.Language{Code: lang})
		voices = append(voices, &enginev1.Voice{
			Name:     "base-" + strconv.Itoa(li),
			Language: lang,
		})
		for vi := 0; vi < 104; vi++ {
			voices = append(voices, &enginev1.Voice{
				Name:     "v-" + strconv.Itoa(li) + "-" + strconv.Itoa(vi),
				Language: lang,
				Variant:  "v" + strconv.Itoa(vi),
			})
		}
	}
	snap := EngineCatalogSnapshot{
		Languages: langs,
		Voices:    voices,
	}
	if withIndexes {
		nameSet := make(map[string]struct{}, len(voices))
		langsByName := make(map[string]map[string]struct{}, len(voices))
		nameToLang := make(map[string]string, len(voices))
		langSet := make(map[string]struct{}, len(langs)+len(voices))
		for _, l := range langs {
			langSet[l.GetCode()] = struct{}{}
		}
		for _, v := range voices {
			name := v.GetName()
			lang := v.GetLanguage()
			nameSet[name] = struct{}{}
			if _, ok := nameToLang[name]; !ok {
				nameToLang[name] = lang
			}
			m, ok := langsByName[name]
			if !ok {
				m = make(map[string]struct{}, 1)
				langsByName[name] = m
			}
			m[lang] = struct{}{}
			langSet[lang] = struct{}{}
		}
		snap.VoiceNameSet = nameSet
		snap.VoiceLangsByName = langsByName
		snap.VoiceNameToLang = nameToLang
		snap.LanguageSet = langSet
	}
	return snap
}

// BenchmarkSnapshotHasVoice_HitLast_Indexed is the FIXED hot path: the
// hasVoice(name, "") call cmd hits the O(1) VoiceNameSet directly. Expected
// constant-time at 10–30 ns regardless of catalog size.
func BenchmarkSnapshotHasVoice_HitLast_Indexed(b *testing.B) {
	snap := makeFullSnapshot(true)
	last := snap.Voices[len(snap.Voices)-1].GetName()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !snap.hasVoice(last, "") {
			b.Fatal("expected hit")
		}
	}
}

// BenchmarkSnapshotHasVoice_HitLast_Linear is the PRE-FIX shape (no indexes),
// which is exactly what pprof attributed 12 % cum CPU to on 2026-06-07. The
// loop walks every voice in catalogue order before returning true at the last
// entry.
func BenchmarkSnapshotHasVoice_HitLast_Linear(b *testing.B) {
	snap := makeFullSnapshot(false)
	last := snap.Voices[len(snap.Voices)-1].GetName()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !snap.hasVoice(last, "") {
			b.Fatal("expected hit")
		}
	}
}

// BenchmarkSnapshotHasVoice_Miss_Indexed times the indexed miss — Orca's
// typeahead through a voice list will hit unknown names mid-stroke; this is
// the case where the linear scan walked ALL 14 700 entries before returning
// false.
func BenchmarkSnapshotHasVoice_Miss_Indexed(b *testing.B) {
	snap := makeFullSnapshot(true)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if snap.hasVoice("nope-not-a-real-voice", "") {
			b.Fatal("unexpected hit")
		}
	}
}

// BenchmarkSnapshotHasVoice_Miss_Linear pins the pre-fix worst case.
func BenchmarkSnapshotHasVoice_Miss_Linear(b *testing.B) {
	snap := makeFullSnapshot(false)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if snap.hasVoice("nope-not-a-real-voice", "") {
			b.Fatal("unexpected hit")
		}
	}
}

// BenchmarkSnapshotHasVoice_WithLang_Indexed exercises the (name, lang)
// composite-lookup path — the second cascade case in session.go's voice
// cascade (cat.hasVoice(voice, lang) before cat.hasVoice(voice, "")).
func BenchmarkSnapshotHasVoice_WithLang_Indexed(b *testing.B) {
	snap := makeFullSnapshot(true)
	last := snap.Voices[len(snap.Voices)-1]
	name := last.GetName()
	lang := last.GetLanguage()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !snap.hasVoice(name, lang) {
			b.Fatal("expected hit")
		}
	}
}

// BenchmarkSnapshotHasLanguage_Indexed exercises the LanguageSet path —
// hasLanguage gates the lang-stage substitution in session.go and runs on
// every SET LANGUAGE / SET SYNTHESIS_VOICE.
func BenchmarkSnapshotHasLanguage_Indexed(b *testing.B) {
	snap := makeFullSnapshot(true)
	last := snap.Languages[len(snap.Languages)-1].GetCode()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !snap.hasLanguage(last) {
			b.Fatal("expected hit")
		}
	}
}
