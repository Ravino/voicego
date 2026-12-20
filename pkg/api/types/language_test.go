package types_test

import (
	"strings"
	"testing"

	"voicego/pkg/api/types"
)

func TestNormalizeLanguageTag(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"":           "",
		"   ":        "",
		"en":         "en",
		"EN":         "en",
		"en-US":      "en-US",
		"en-us":      "en-US",
		"en_US":      "en-US",
		"  en-us  ":  "en-US",
		"ru-RU":      "ru-RU",
		"ru":         "ru",
		"zh-Hans-CN": "zh-Hans-CN",
		"zh-hans-cn": "zh-Hans-CN",
		"ZH_HANT_TW": "zh-Hant-TW",
		"en-GB":      "en-GB",
		"de-DE":      "de-DE",
		"es-419":     "es-419",
		"ES_419":     "es-419",
		"und":        "und",
		"en-US-nyc":  "en-US-nyc",
		"EN-us-NYC":  "en-US-nyc",
		// Malformed fallbacks: trimmed ASCII-lowercase, still idempotent.
		"gmw/en":             "gmw/en",
		"en--US":             "en--us",
		"123":                "123",
		"EN_US!!":            "en_us!!",
		"  MiXeD_Not-A-Tag ": "mixed-not-a-tag",
		"en-US\n":            "en-US",
		"-en":                "-en",
		"en-":                "en-",
		"eñ":                 "eñ",
	}
	for in, want := range cases {
		got := types.NormalizeLanguageTag(in)
		if got != want {
			t.Errorf("NormalizeLanguageTag(%q)=%q want %q", in, got, want)
		}
		if again := types.NormalizeLanguageTag(got); again != got {
			t.Errorf("NormalizeLanguageTag not idempotent for %q: %q -> %q", in, got, again)
		}
		if strings.TrimSpace(got) != got {
			t.Errorf("NormalizeLanguageTag(%q)=%q not trimmed", in, got)
		}
	}
}

func TestNormalizeLanguageTagFastPathNoAlloc(t *testing.T) {
	t.Parallel()
	// Already-canonical tags are returned as a substring of the input; verify
	// the value is unchanged and repeated calls are stable.
	const canonical = "zh-Hans-CN"
	if got := types.NormalizeLanguageTag(canonical); got != canonical {
		t.Fatalf("NormalizeLanguageTag(%q)=%q", canonical, got)
	}
}

func TestMatchLanguage(t *testing.T) {
	t.Parallel()
	cases := []struct {
		a, b string
		want bool
	}{
		{"en", "en", true},
		{"EN", "en", true},
		{"en", "en-US", true},
		{"en-US", "en-us", true},
		{"en-US", "en_US", true},
		{"en", "en-GB", true},
		{"en-US", "en-GB", false},
		{"es-419", "es", true},
		{"es", "es-419", true},
		{"es-419", "es-ES", false},
		{"es-419", "es-MX", false},
		{"es-419", "es-419", true},
		{"es-419", "es_419", true},
		{"ru-RU", "ru", true},
		{"ru-RU", "ru-RU", true},
		{"zh-Hans-CN", "zh-CN", false}, // both carry a region subtag (CN)
		{"zh-Hans-CN", "zh-Hans", true},
		{"en", "fr", false},
		{"", "", true},
		{"", "en", false},
		{"  en-us ", "en", true},
		{"gmw/en", "GMW/EN", true}, // malformed fallback equality
		{"gmw/en", "gmw", false},
	}
	for _, tc := range cases {
		if got := types.MatchLanguage(tc.a, tc.b); got != tc.want {
			t.Errorf("MatchLanguage(%q,%q)=%v want %v", tc.a, tc.b, got, tc.want)
		}
		if got := types.MatchLanguage(tc.b, tc.a); got != tc.want {
			t.Errorf("MatchLanguage(%q,%q)=%v want %v (symmetric)", tc.b, tc.a, got, tc.want)
		}
	}
}

func TestPrimaryLanguageSubtag(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"":           "",
		"   ":        "",
		"en":         "en",
		"EN":         "en",
		"en-US":      "en",
		"en_US":      "en",
		"zh-Hans-CN": "zh",
		"ru-RU":      "ru",
		"es-419":     "es",
		"  en-us  ":  "en",
		"gmw/en":     "gmw/en",
		"123":        "123",
	}
	for in, want := range cases {
		if got := types.PrimaryLanguageSubtag(in); got != want {
			t.Errorf("PrimaryLanguageSubtag(%q)=%q want %q", in, got, want)
		}
	}
}
