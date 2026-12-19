package types

import "testing"

func TestNormalizeLanguageTag(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"":           "",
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
		"gmw/en":     "gmw/en",
		"en--US":     "en--us",
		"123":        "123",
	}
	for in, want := range cases {
		got := NormalizeLanguageTag(in)
		if got != want {
			t.Errorf("NormalizeLanguageTag(%q)=%q want %q", in, got, want)
		}
		if again := NormalizeLanguageTag(got); again != got {
			t.Errorf("NormalizeLanguageTag not idempotent for %q: %q -> %q", in, got, again)
		}
	}
}

func TestMatchLanguage(t *testing.T) {
	t.Parallel()
	cases := []struct {
		a, b string
		want bool
	}{
		{"en", "en", true},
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
	}
	for _, tc := range cases {
		if got := MatchLanguage(tc.a, tc.b); got != tc.want {
			t.Errorf("MatchLanguage(%q,%q)=%v want %v", tc.a, tc.b, got, tc.want)
		}
		if got := MatchLanguage(tc.b, tc.a); got != tc.want {
			t.Errorf("MatchLanguage(%q,%q)=%v want %v (symmetric)", tc.b, tc.a, got, tc.want)
		}
	}
}

func TestParseNotifyEvent(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in     string
		want   NotifyMask
		wantOK bool
	}{
		{"begin", NotifyBegin, true},
		{"END", NotifyEnd, true},
		{"index_marks", NotifyIndexMarks, true},
		{"Pause", NotifyPause, true},
		{"resume", NotifyResume, true},
		{"cancel", NotifyCancel, true},
		{"all", NotifyAll, true},
		{"bogus", 0, false},
		{"", 0, false},
	}
	for _, tc := range cases {
		got, ok := ParseNotifyEvent(tc.in)
		if ok != tc.wantOK || got != tc.want {
			t.Errorf("ParseNotifyEvent(%q)=(%v,%v) want (%v,%v)", tc.in, got, ok, tc.want, tc.wantOK)
		}
	}
}
