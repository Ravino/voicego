package ctl

import (
	"context"
	"errors"
	"strings"
	"testing"

	"voicego/internal/configedit"
	"voicego/internal/ctlrt"
	"voicego/internal/ssipclient"
)

func TestParseGlobalArgs(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantRest []string
		wantHelp bool
		wantG    Global
		wantErr  int
	}{
		{
			name:     "no flags",
			args:     []string{"show", "defaults"},
			wantRest: []string{"show", "defaults"},
			wantG:    Global{Color: "auto"},
		},
		{
			name:     "json quiet color config",
			args:     []string{"--json", "--quiet", "--color=always", "--config", "/tmp/x.toml", "status"},
			wantRest: []string{"status"},
			wantG:    Global{JSON: true, Quiet: true, Color: "always", ConfigPath: "/tmp/x.toml"},
		},
		{
			name:     "no-color and color never",
			args:     []string{"--no-color", "status"},
			wantRest: []string{"status"},
			wantG:    Global{Color: "never"},
		},
		{
			name:     "inline config",
			args:     []string{"--config=/tmp/c.toml", "validate"},
			wantRest: []string{"validate"},
			wantG:    Global{Color: "auto", ConfigPath: "/tmp/c.toml"},
		},
		{
			name:     "bool inline false",
			args:     []string{"--json=false", "--quiet=no", "show"},
			wantRest: []string{"show"},
			wantG:    Global{Color: "auto"},
		},
		{
			name:     "help short",
			args:     []string{"-h", "show"},
			wantRest: []string{"show"},
			wantHelp: true,
			wantG:    Global{Color: "auto"},
		},
		{
			name:     "help long",
			args:     []string{"--help"},
			wantHelp: true,
			wantG:    Global{Color: "auto"},
		},
		{
			name:     "double dash stops parsing",
			args:     []string{"--", "--json", "show"},
			wantRest: []string{"--json", "show"},
			wantG:    Global{Color: "auto"},
		},
		{
			name:     "unknown flag",
			args:     []string{"--bogus", "show"},
			wantErr:  configedit.ExitUsage,
			wantRest: nil,
		},
		{
			name:    "invalid color",
			args:    []string{"--color=purple", "show"},
			wantErr: configedit.ExitUsage,
		},
		{
			name:    "missing color value",
			args:    []string{"--color"},
			wantErr: configedit.ExitUsage,
		},
		{
			name:    "missing config value",
			args:    []string{"--config"},
			wantErr: configedit.ExitUsage,
		},
		{
			name:    "invalid bool inline",
			args:    []string{"--json=maybe", "show"},
			wantErr: configedit.ExitUsage,
		},
		{
			name:     "first positional stops globals",
			args:     []string{"show", "--json"},
			wantRest: []string{"show", "--json"},
			wantG:    Global{Color: "auto"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := Global{Color: "auto"}
			rest, help, err := ParseGlobalArgs(tc.args, &g)
			if tc.wantErr != 0 {
				if err == nil {
					t.Fatalf("expected error, got rest=%v help=%v", rest, help)
				}
				if got := ExitCode(err); got != tc.wantErr {
					t.Fatalf("exit code = %d, want %d (err=%v)", got, tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if help != tc.wantHelp {
				t.Fatalf("help = %v, want %v", help, tc.wantHelp)
			}
			if strings.Join(rest, "\x00") != strings.Join(tc.wantRest, "\x00") {
				t.Fatalf("rest = %q, want %q", rest, tc.wantRest)
			}
			if g != tc.wantG {
				t.Fatalf("global = %+v, want %+v", g, tc.wantG)
			}
		})
	}
	if _, _, err := ParseGlobalArgs([]string{"show"}, nil); err == nil {
		t.Fatal("nil global must error")
	}
}

func TestParseArgs(t *testing.T) {
	spec := flagSpec{
		"flag": true,
		"bool": false,
		"help": false,
	}
	aliases := aliasMap{"f": "flag", "h": "help"}

	p, err := parseArgs([]string{"pos1", "--f", "v", "-h", "--bool=no", "--", "--flag", "pos2"}, spec, aliases)
	if err != nil {
		t.Fatalf("parseArgs: %v", err)
	}
	if got := p.str("flag"); got != "v" {
		t.Fatalf("flag = %q", got)
	}
	if !p.bool("help") {
		t.Fatal("expected help from -h")
	}
	if p.bool("bool") {
		t.Fatal("expected bool false from =no")
	}
	if !p.has("bool") || !p.has("flag") || !p.has("help") {
		t.Fatalf("seen flags missing: %v", p.seen)
	}
	wantPos := []string{"pos1", "--flag", "pos2"}
	if strings.Join(p.positionals, "\x00") != strings.Join(wantPos, "\x00") {
		t.Fatalf("positionals = %q, want %q", p.positionals, wantPos)
	}

	p, err = parseArgs([]string{"--bool=true", "--flag=inline"}, spec, nil)
	if err != nil {
		t.Fatalf("parseArgs inline: %v", err)
	}
	if !p.bool("bool") || p.str("flag") != "inline" {
		t.Fatalf("inline parse: %+v %+v", p.values, p.seen)
	}

	badCases := [][]string{
		{"-x"},
		{"--unknown"},
		{"--flag"},
		{"--bool=maybe"},
		{"--bool="},
	}
	for _, args := range badCases {
		_, err := parseArgs(args, spec, aliases)
		if err == nil {
			t.Fatalf("parseArgs(%v) expected error", args)
		}
		if ExitCode(err) != configedit.ExitUsage {
			t.Fatalf("parseArgs(%v) exit = %d, want 2", args, ExitCode(err))
		}
	}
}

func TestSplitEditorCommand(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"vim", []string{"vim"}},
		{"vim -f", []string{"vim", "-f"}},
		{"  code\t--wait ", []string{"code", "--wait"}},
		{`sh -c "echo hi"`, []string{"sh", "-c", "echo hi"}},
		{`ed 'file name'`, []string{"ed", "file name"}},
		{`vim -c set\ nu`, []string{"vim", "-c", "set nu"}},
		{`a\\b`, []string{`a\b`}},
	}
	for _, tc := range cases {
		got, err := splitEditorCommand(tc.in)
		if err != nil {
			t.Fatalf("split %q: %v", tc.in, err)
		}
		if strings.Join(got, "\x00") != strings.Join(tc.want, "\x00") {
			t.Fatalf("split %q = %q, want %q", tc.in, got, tc.want)
		}
	}
	for _, bad := range []string{`"unterminated`, `'unterminated`, `trailing\`} {
		if _, err := splitEditorCommand(bad); err == nil {
			t.Fatalf("split %q expected error", bad)
		} else if ExitCode(err) != configedit.ExitUsage {
			t.Fatalf("split %q exit = %d, want 2", bad, ExitCode(err))
		}
	}
}

func TestEditorCommandSelection(t *testing.T) {
	f := newTestFixture(t)
	mk := func(env map[string]string) *runner {
		opts := f.options()
		base := f.options().Getenv
		opts.Getenv = func(k string) string {
			if v, ok := env[k]; ok {
				return v
			}
			return base(k)
		}
		r := newRunner(opts)
		return r
	}

	r := mk(map[string]string{"VISUAL": " nano ", "EDITOR": "vi"})
	if got, err := r.editorCommand(); err != nil || got != "nano" {
		t.Fatalf("editor = %q, %v; want nano", got, err)
	}
	r = mk(map[string]string{"EDITOR": "vi"})
	if got, err := r.editorCommand(); err != nil || got != "vi" {
		t.Fatalf("editor = %q, %v; want vi", got, err)
	}
	r = mk(map[string]string{})
	if _, err := r.editorCommand(); err == nil || ExitCode(err) != configedit.ExitUsage {
		t.Fatalf("unset editor err = %v, want usage", err)
	}
	for _, bad := range []string{"xclip -selection clipboard", "wl-copy", "code --wait"} {
		r = mk(map[string]string{"VISUAL": bad})
		_, err := r.editorCommand()
		if bad == "code --wait" {
			if err != nil {
				// GUI editors are not on the clipboard denylist.
				t.Fatalf("editor %q rejected: %v", bad, err)
			}
			continue
		}
		if err == nil || ExitCode(err) != configedit.ExitUsage {
			t.Fatalf("editor %q err = %v, want usage refusal", bad, err)
		}
	}
}

func TestExitCodeMapping(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"nil", nil, 0},
		{"configedit operational", &configedit.Error{Code: configedit.ExitOperational}, 1},
		{"configedit usage", &configedit.Error{Code: configedit.ExitUsage}, 2},
		{"configedit validation", &configedit.Error{Code: configedit.ExitValidation}, 3},
		{"configedit runtime", &configedit.Error{Code: configedit.ExitRuntime}, 4},
		{"configedit conflict", &configedit.Error{Code: configedit.ExitConflict}, 5},
		{"configedit zero code falls back", &configedit.Error{}, 1},
		{"ctlrt runtime", &ctlrt.Error{Code: configedit.ExitRuntime}, 4},
		{"ctlrt conflict", &ctlrt.Error{Code: configedit.ExitConflict}, 5},
		{"ctlrt zero code falls back", &ctlrt.Error{}, 1},
		{"ssip unavailable", &ssipclient.Error{Kind: ssipclient.ErrUnavailable}, 4},
		{"ssip timeout", &ssipclient.Error{Kind: ssipclient.ErrTimeout}, 4},
		{"ssip protocol", &ssipclient.Error{Kind: ssipclient.ErrProtocol}, 1},
		{"ssip not allowed", &ssipclient.Error{Kind: ssipclient.ErrNotAllowed}, 1},
		{"wrapped unavailable", errors.Join(errors.New("ctx"), &ssipclient.Error{Kind: ssipclient.ErrUnavailable}), 4},
		{"silent exit", &silentExit{Code: 3}, 3},
		{"plain", errors.New("x"), 1},
	}
	for _, tc := range cases {
		if got := ExitCode(tc.err); got != tc.want {
			t.Errorf("%s: ExitCode = %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestEditPathForSelector(t *testing.T) {
	f := newTestFixture(t)
	r := newRunner(f.options())
	v, loaded, err := r.loadView(context.Background(), nil)
	if err != nil {
		t.Fatalf("loadView: %v", err)
	}
	cases := []struct {
		selector string
		want     string
		wantCode int
	}{
		{"defaults.engine", f.rootPath, 0},
		{"server.log_level", f.rootPath, 0},
		{"transports.unix.path", f.rootPath, 0},
		{"engines.engine.alpha.enabled", f.rootPath, 0},
		{"engines.engine.alpha", f.rootPath, 0},
		{"engine.alpha.voice", f.enginePath, 0},
		{"endpoint.null.endpoint", f.outPath, 0},
		{"live.rate", "", configedit.ExitValidation},
		{"voices.alpha", "", configedit.ExitValidation},
		{"status.valid", "", configedit.ExitValidation},
		{"include.output.path", "", configedit.ExitValidation},
		{"engines.engine.alpha.name", "", configedit.ExitValidation},
		{"engine.missing.voice", "", configedit.ExitValidation},
		{"endpoint.missing.key", "", configedit.ExitValidation},
		{"engine.alpha", "", configedit.ExitValidation},
		{"endpoint.null", f.outPath, 0},
		{"bogus.key", "", configedit.ExitValidation},
		{"bad selector", "", configedit.ExitValidation},
	}
	for _, tc := range cases {
		got, err := editPathForSelector(v, loaded, tc.selector)
		if tc.wantCode != 0 {
			if err == nil {
				t.Errorf("%s: expected error, got path %q", tc.selector, got)
			} else if ExitCode(err) != tc.wantCode {
				t.Errorf("%s: exit = %d, want %d (err=%v)", tc.selector, ExitCode(err), tc.wantCode, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: unexpected error %v", tc.selector, err)
			continue
		}
		if got != tc.want {
			t.Errorf("%s: path = %q, want %q", tc.selector, got, tc.want)
		}
	}
}

func TestParseWaitFlag(t *testing.T) {
	for _, good := range []string{"1s", "250ms", "1m30s"} {
		if d, err := parseWaitFlag(good); err != nil || d <= 0 {
			t.Fatalf("parseWaitFlag(%q) = %v, %v", good, d, err)
		}
	}
	for _, bad := range []string{"", "abc", "0s", "-1s", "5"} {
		if _, err := parseWaitFlag(bad); err == nil || ExitCode(err) != configedit.ExitUsage {
			t.Fatalf("parseWaitFlag(%q) err = %v, want usage", bad, err)
		}
	}
}
