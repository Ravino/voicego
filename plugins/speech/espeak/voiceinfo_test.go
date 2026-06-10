package espeak

import "testing"

func TestPrimaryLanguage(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{"priority byte stripped", "\x05en", "en"},
		{"us english", "\x02en-us", "en-us"},
		{"russian", "\x05ru", "ru"},
		{"already clean", "de", "de"},
		{"empty", "", ""},
		{"only priority byte", "\x05", ""},
		{"multiple control bytes", "\x00\x05fr", "fr"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := primaryLanguage(tt.raw); got != tt.want {
				t.Errorf("primaryLanguage(%q) = %q, want %q", tt.raw, got, tt.want)
			}
		})
	}
}
