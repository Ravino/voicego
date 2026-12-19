package types

import "testing"

func BenchmarkNormalizeLanguageTag_Canonical(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if NormalizeLanguageTag("zh-Hans-CN") != "zh-Hans-CN" {
			b.Fatal("unexpected normalization")
		}
	}
}

func BenchmarkNormalizeLanguageTag_Transform(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if NormalizeLanguageTag("ZH_hans_cn") != "zh-Hans-CN" {
			b.Fatal("unexpected normalization")
		}
	}
}

func BenchmarkMatchLanguage_Canonical(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		// Both inputs are already canonical, exercising the zero-alloc path.
		if !MatchLanguage("zh-Hans-CN", "zh-Hans-CN") {
			b.Fatal("expected match")
		}
	}
}
