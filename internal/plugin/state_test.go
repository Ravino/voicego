package enginehost

import "testing"

func TestStateString(t *testing.T) {
	cases := []struct {
		state State
		want  string
	}{
		{StateRegistered, "REGISTERED"},
		{StateDiscovered, "DISCOVERED"},
		{StateHandshaking, "HANDSHAKING"},
		{StateReady, "READY"},
		{StateBusy, "BUSY"},
		{StateCrashed, "CRASHED"},
		{StateRestarting, "RESTARTING"},
		{StateDead, "DEAD"},
		{StateExcluded, "EXCLUDED"},
		{State(999), "UNKNOWN"},
		{State(-1), "UNKNOWN"},
	}
	for _, tc := range cases {
		if got := tc.state.String(); got != tc.want {
			t.Errorf("State(%d).String() = %q, want %q", int(tc.state), got, tc.want)
		}
	}
}

func TestLoadString(t *testing.T) {
	if got := LoadEager.String(); got != "eager" {
		t.Errorf("LoadEager.String() = %q, want eager", got)
	}
	if got := LoadLazy.String(); got != "lazy" {
		t.Errorf("LoadLazy.String() = %q, want lazy", got)
	}
	if got := Load(42).String(); got != "unknown" {
		t.Errorf("Load(42).String() = %q, want unknown", got)
	}
}

func TestParseLoad(t *testing.T) {
	cases := []struct {
		in   string
		want Load
	}{
		{"", LoadEager},
		{"eager", LoadEager},
		{"lazy", LoadLazy},
		{"LAZY", LoadEager},
		{" lazy", LoadEager},
		{"unknown", LoadEager},
	}
	for _, tc := range cases {
		if got := ParseLoad(tc.in); got != tc.want {
			t.Errorf("ParseLoad(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}
