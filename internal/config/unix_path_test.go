package config

import (
	"strings"
	"testing"
)

func TestValidateUnixSocketPath(t *testing.T) {
	longOK := "/" + strings.Repeat("a", 99)   // 100 bytes
	longBad := "/" + strings.Repeat("a", 100) // 101 bytes

	cases := []struct {
		name    string
		path    string
		wantSub string // "" means valid
	}{
		{"empty", "", "non-empty"},
		{"relative", "run/voicego.sock", "absolute"},
		{"uncleaned double slash", "/run//voicego.sock", "cleaned"},
		{"uncleaned dotdot", "/run/voicego/../voicego.sock", "cleaned"},
		{"trailing slash", "/run/voicego/", "cleaned"},
		{"NUL byte", "/run/voicego\x00.sock", "NUL"},
		{"over 100 bytes", longBad, "at most 100"},
		{"exactly 100 bytes", longOK, ""},
		{"normal absolute", "/run/user/1000/voicego.sock", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			errs := &ConfigError{}
			validateTransports(TransportsSection{
				Unix: UnixTransportSection{Enabled: true, Path: tc.path},
			}, errs)
			err := errs.asError()
			if tc.wantSub == "" {
				if err != nil {
					t.Fatalf("unexpected error for %q: %v", tc.path, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("path %q accepted, want error containing %q", tc.path, tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Errorf("error for %q = %v, want substring %q", tc.path, err, tc.wantSub)
			}
		})
	}
}
