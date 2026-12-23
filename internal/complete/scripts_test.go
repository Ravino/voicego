package complete

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestShellsAndScripts(t *testing.T) {
	if got := Shells(); !reflect.DeepEqual(got, []string{"bash", "fish", "zsh"}) {
		t.Fatalf("Shells() = %v", got)
	}
	for _, sh := range Shells() {
		s, ok := Script(sh)
		if !ok || s == "" {
			t.Fatalf("Script(%q) missing", sh)
		}
	}
	if _, ok := Script("sh"); ok {
		t.Fatal("Script(sh) unexpectedly present")
	}
	if _, ok := Script("../bash"); ok {
		t.Fatal("Script traversal unexpectedly present")
	}
}

func TestScriptSyntax(t *testing.T) {
	checks := []struct {
		shell string
		bin   string
		args  func(path string) []string
	}{
		{"bash", "bash", func(p string) []string { return []string{"-n", p} }},
		{"zsh", "zsh", func(p string) []string { return []string{"-n", p} }},
		{"fish", "fish", func(p string) []string { return []string{"--no-execute", p} }},
	}
	for _, c := range checks {
		t.Run(c.shell, func(t *testing.T) {
			bin, err := exec.LookPath(c.bin)
			if err != nil {
				t.Skipf("%s not installed", c.bin)
			}
			script, ok := Script(c.shell)
			if !ok {
				t.Fatalf("no embedded script")
			}
			path := filepath.Join(t.TempDir(), "voicego."+c.shell)
			if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
				t.Fatal(err)
			}
			out, err := exec.Command(bin, c.args(path)...).CombinedOutput()
			if err != nil {
				t.Fatalf("%s syntax check failed: %v\n%s", c.bin, err, out)
			}
		})
	}
}

const stubVoicego = `#!/bin/bash
{
  printf 'CALL\n'
  for a in "$@"; do printf 'ARG=<%s>\n' "$a"; done
} >> "$VOICEGO_STUB_LOG"
if [[ -n "${VOICEGO_STUB_ERR:-}" ]]; then
  printf '%s\n' "$VOICEGO_STUB_ERR" >&2
fi
if [[ -n "${VOICEGO_STUB_FILE:-}" && -f "$VOICEGO_STUB_FILE" ]]; then
  cat "$VOICEGO_STUB_FILE"
fi
exit "${VOICEGO_STUB_EXIT:-0}"
`

const bashDriver = `source "$VOICEGO_SCRIPT" || exit 1
: > "$VOICEGO_STUB_LOG"
emit() {
  printf 'CASE %s\n' "$1"
  local x
  for x in "${COMPREPLY[@]}"; do
    printf 'REPLY=<%s>\n' "$x"
  done
  while IFS= read -r x; do
    printf 'LOG %s\n' "$x"
  done < "$VOICEGO_STUB_LOG"
  : > "$VOICEGO_STUB_LOG"
  printf 'END\n'
}

export VOICEGO_STUB_FILE="$FIX_DIR/sub.txt"
COMP_WORDS=(voicego c)
COMP_CWORD=1
_voicego_complete
emit sub

export VOICEGO_STUB_FILE="$FIX_DIR/inline.txt"
COMP_WORDS=(voicego ctl endpoint add --kind = al)
COMP_CWORD=6
_voicego_complete
emit inline_value

COMP_WORDS=(voicego ctl endpoint add --kind =)
COMP_CWORD=5
_voicego_complete
emit inline_empty

export VOICEGO_STUB_FILE="$FIX_DIR/term.txt"
COMP_WORDS=(voicego ctl set -- "")
COMP_CWORD=4
_voicego_complete
emit term_committed

COMP_WORDS=(voicego ctl set --)
COMP_CWORD=3
_voicego_complete
emit term_current

export VOICEGO_STUB_FILE="$FIX_DIR/file.txt"
COMP_WORDS=(voicego ctl engine add --config "$SP_PREFIX")
COMP_CWORD=5
_voicego_complete
emit file_plain

COMP_WORDS=(voicego ctl engine add --config = "$SP_PREFIX")
COMP_CWORD=6
_voicego_complete
emit file_inline

export VOICEGO_STUB_FILE="$FIX_DIR/inline.txt"
COMP_WORDS=(voicego --config=al)
COMP_CWORD=1
_voicego_complete
emit inline_unsplit

export VOICEGO_STUB_FILE="$FIX_DIR/bad.txt"
COMP_WORDS=(voicego c)
COMP_CWORD=1
_voicego_complete
emit bad_header

export VOICEGO_STUB_FILE="$FIX_DIR/sub.txt"
export VOICEGO_STUB_EXIT=1
export VOICEGO_STUB_ERR=stub-stderr-marker
COMP_WORDS=(voicego c)
COMP_CWORD=1
_voicego_complete
emit failure
`

type bashCase struct {
	replies []string
	log     []string
}

func parseBashOutput(t *testing.T, out string) map[string]bashCase {
	t.Helper()
	cases := map[string]bashCase{}
	name := ""
	cur := bashCase{}
	inCase := false
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(line, "CASE "):
			name = strings.TrimPrefix(line, "CASE ")
			cur = bashCase{}
			inCase = true
		case line == "END" && inCase:
			cases[name] = cur
			inCase = false
		case strings.HasPrefix(line, "REPLY=<") && strings.HasSuffix(line, ">"):
			cur.replies = append(cur.replies, strings.TrimSuffix(strings.TrimPrefix(line, "REPLY=<"), ">"))
		case strings.HasPrefix(line, "LOG ") && inCase:
			cur.log = append(cur.log, strings.TrimPrefix(line, "LOG "))
		}
	}
	if inCase {
		t.Fatalf("unterminated case %q in output:\n%s", name, out)
	}
	return cases
}

func hasLog(logs []string, want string) bool {
	for _, l := range logs {
		if l == want {
			return true
		}
	}
	return false
}

func TestBashCompletionBehavior(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not installed")
	}
	script, _ := Script("bash")
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stubPath := filepath.Join(binDir, "voicego")
	if err := os.WriteFile(stubPath, []byte(stubVoicego), 0o755); err != nil {
		t.Fatal(err)
	}
	fixDir := filepath.Join(dir, "fixtures")
	if err := os.MkdirAll(fixDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fixtures := map[string]string{
		"sub.txt":    "# vgc1 none\ncompletion\tPrint completion script\nctl\tControl commands\n",
		"inline.txt": "# vgc1 none\n--kind=alsa\tALSA endpoint\n--kind=null\tNull endpoint\n",
		"term.txt":   "# vgc1 none\n--deep\tDeep mode\nserver.log_level\tLog level\n",
		"file.txt":   "# vgc1 file\n",
		"bad.txt":    "not a protocol header\n--deep\n",
	}
	for name, body := range fixtures {
		if err := os.WriteFile(filepath.Join(fixDir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	spaceDir := filepath.Join(dir, "sp ace")
	if err := os.MkdirAll(spaceDir, 0o755); err != nil {
		t.Fatal(err)
	}
	spaceFile := filepath.Join(spaceDir, "fixture.txt")
	if err := os.WriteFile(spaceFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	spacePrefix := filepath.Join(spaceDir, "fi")
	scriptPath := filepath.Join(dir, "voicego.bash")
	if err := os.WriteFile(scriptPath, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	driverPath := filepath.Join(dir, "driver.sh")
	if err := os.WriteFile(driverPath, []byte(bashDriver), 0o600); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "stub.log")
	if err := os.WriteFile(logPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(bash, driverPath)
	cmd.Env = append(os.Environ(),
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"VOICEGO_SCRIPT="+scriptPath,
		"VOICEGO_STUB_LOG="+logPath,
		"FIX_DIR="+fixDir,
		"SP_PREFIX="+spacePrefix,
	)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("bash driver failed: %v\nstderr: %s\nstdout: %s", err, stderr.String(), out)
	}
	if strings.Contains(stderr.String(), "stub-stderr-marker") {
		t.Fatalf("stub stderr leaked: %s", stderr.String())
	}

	got := parseBashOutput(t, string(out))
	check := func(name string, wantReplies []string, wantLogs ...string) bashCase {
		t.Helper()
		c, ok := got[name]
		if !ok {
			t.Fatalf("missing case %q in output:\n%s", name, out)
		}
		if !reflect.DeepEqual(c.replies, wantReplies) {
			t.Errorf("%s replies = %v, want %v", name, c.replies, wantReplies)
		}
		for _, l := range wantLogs {
			if !hasLog(c.log, l) {
				t.Errorf("%s log missing %q:\n%v", name, l, c.log)
			}
		}
		return c
	}

	c := check("sub", []string{"completion", "ctl"},
		"ARG=<__complete>", "ARG=<--shell=bash>", "ARG=<--current=c>", "ARG=<-->")
	if len(c.log) != 5 { // CALL + 4 args
		t.Errorf("sub log = %v, want exactly 4 args", c.log)
	}
	check("inline_value", []string{"alsa", "null"},
		"ARG=<--current=--kind=al>", "ARG=<ctl>", "ARG=<endpoint>", "ARG=<add>")
	check("inline_empty", []string{"alsa", "null"},
		"ARG=<--current=--kind=>", "ARG=<ctl>", "ARG=<endpoint>", "ARG=<add>")
	check("term_committed", []string{"--deep", "server.log_level"},
		"ARG=<--current=>", "ARG=<ctl>", "ARG=<set>", "ARG=<-->")
	check("term_current", []string{"--deep", "server.log_level"},
		"ARG=<--current=-->", "ARG=<ctl>", "ARG=<set>")
	check("file_plain", []string{spaceFile},
		"ARG=<--current="+spacePrefix+">", "ARG=<ctl>", "ARG=<engine>", "ARG=<add>", "ARG=<--config>")
	check("file_inline", []string{spaceFile},
		"ARG=<--current=--config="+spacePrefix+">", "ARG=<ctl>", "ARG=<engine>", "ARG=<add>")
	// Unsplit `=` in COMP_WORDS keeps the full --flag=value token.
	check("inline_unsplit", []string{"--kind=alsa", "--kind=null"}, "ARG=<--current=--config=al>")
	check("bad_header", nil, "ARG=<__complete>")
	check("failure", nil, "ARG=<__complete>")
}
