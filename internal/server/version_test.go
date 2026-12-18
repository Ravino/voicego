package server

import (
	"runtime/debug"
	"strings"
	"testing"
)

func TestDetectVersion(t *testing.T) {
	cases := []struct {
		name     string
		override string
		bi       *debug.BuildInfo
		want     string
	}{
		{
			name:     "ldflags override wins",
			override: "v2.1.0",
			bi:       &debug.BuildInfo{Main: debug.Module{Version: "v2.0.4"}},
			want:     "v2.1.0",
		},
		{
			name: "module version",
			bi:   &debug.BuildInfo{Main: debug.Module{Version: "v2.0.4"}},
			want: "v2.0.4",
		},
		{
			name: "devel vcs revision clean",
			bi: &debug.BuildInfo{
				Main: debug.Module{Version: "(devel)"},
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "0123456789abcdef0123"},
					{Key: "vcs.modified", Value: "false"},
				},
			},
			want: "devel-0123456789ab",
		},
		{
			name: "devel vcs revision dirty",
			bi: &debug.BuildInfo{
				Main: debug.Module{Version: "(devel)"},
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "0123456789abcdef0123"},
					{Key: "vcs.modified", Value: "true"},
				},
			},
			want: "devel-0123456789ab-dirty",
		},
		{
			name: "no build info",
			bi:   nil,
			want: "devel",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := detectVersion(tc.override, tc.bi); got != tc.want {
				t.Errorf("detectVersion = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestVersionNotStale: the advertised version is derived from build info (or
// ldflags), never the stale hard-coded 0.3.7 literal.
func TestVersionNotStale(t *testing.T) {
	if Version == "" {
		t.Fatal("Version is empty")
	}
	if Version == "0.3.7" {
		t.Fatal("Version is still the stale hard-coded 0.3.7")
	}
	if strings.ContainsAny(Version, " \t\r\n") {
		t.Fatalf("Version %q contains whitespace", Version)
	}
}
