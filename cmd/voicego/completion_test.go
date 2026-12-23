package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"voicego/internal/complete"
	"voicego/internal/configedit"
	"voicego/internal/ctl"
)

func cmdWrite(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir parent %s: %v", path, err)
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
}

func cmdMkdir(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(path, mode); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
}

func cmdQuoteTOML(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// cmdCompletionFixture is an isolated HOME/XDG tree with a valid root config,
// an included endpoint, one configured engine, a ledger entry and a fake
// engine binary that must never be executed by completion.
type cmdCompletionFixture struct {
	t          *testing.T
	base       string
	paths      configedit.Paths
	rootPath   string
	outPath    string
	pluginDir  string
	markerPath string
	env        map[string]string
	uid        int
}

func newCmdCompletionFixture(t *testing.T) *cmdCompletionFixture {
	t.Helper()
	base := t.TempDir()
	cmdMkdir(t, base, 0o700)
	runtimeBase, err := os.MkdirTemp("", "vgcm-")
	if err != nil {
		t.Fatalf("MkdirTemp runtime: %v", err)
	}
	if err := os.Chmod(runtimeBase, 0o700); err != nil {
		_ = os.RemoveAll(runtimeBase)
		t.Fatalf("chmod runtime: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runtimeBase) })

	paths := configedit.Paths{
		Home:        filepath.Join(base, "home"),
		ConfigHome:  filepath.Join(base, "config"),
		DataHome:    filepath.Join(base, "data"),
		StateHome:   filepath.Join(base, "state"),
		CacheHome:   filepath.Join(base, "cache"),
		RuntimeBase: runtimeBase,
	}
	for _, d := range []string{paths.Home, paths.ConfigHome, paths.DataHome, paths.StateHome, paths.CacheHome, paths.RuntimeBase} {
		cmdMkdir(t, d, 0o700)
	}
	env := map[string]string{
		"HOME":            paths.Home,
		"XDG_CONFIG_HOME": paths.ConfigHome,
		"XDG_DATA_HOME":   paths.DataHome,
		"XDG_STATE_HOME":  paths.StateHome,
		"XDG_CACHE_HOME":  paths.CacheHome,
		"XDG_RUNTIME_DIR": paths.RuntimeBase,
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
	for _, k := range []string{"VOICEGO_CONFIG", "VISUAL", "EDITOR", "NO_COLOR"} {
		t.Setenv(k, "")
	}

	f := &cmdCompletionFixture{
		t:          t,
		base:       base,
		paths:      paths,
		rootPath:   filepath.Join(paths.ConfigDir(), "voicego.toml"),
		outPath:    filepath.Join(paths.ConfigDir(), "output-null.toml"),
		pluginDir:  filepath.Join(base, "plugins"),
		markerPath: filepath.Join(base, "engine-executed.marker"),
		env:        env,
		uid:        os.Geteuid(),
	}
	cmdMkdir(t, f.pluginDir, 0o700)
	cmdKind := paths.EngineConfigPath("alpha")
	cmdMkdir(t, filepath.Dir(cmdKind), 0o700)
	engineScript := "#!/bin/sh\nprintf 'executed\\n' > '" + f.markerPath + "'\nexit 0\n"
	cmdWrite(t, filepath.Join(f.pluginDir, "voicego-engine-alpha"), []byte(engineScript), 0o755)
	cmdWrite(t, cmdKind, []byte("voice = \"en\"\n"), 0o600)
	cmdWrite(t, f.outPath, []byte("name = \"null\"\nendpoint = \"null\"\n"), 0o600)

	root := f.rootConfigText("alpha", cmdKind)
	cmdWrite(t, f.rootPath, []byte(root), 0o600)
	cmdWrite(t, filepath.Join(paths.LedgerDir(), "beta.json"), []byte("{}\n"), 0o600)
	return f
}

func (f *cmdCompletionFixture) rootConfigText(engineName, engineConfigPath string) string {
	return "# completion fixture\n" +
		"[transports.unix]\n" +
		"enabled = true\n" +
		"path = " + cmdQuoteTOML(filepath.Join(f.paths.RuntimeBase, "vg.sock")) + "\n" +
		"\n" +
		"[server]\n" +
		"log_level = \"info\"\n" +
		"\n" +
		"[engines]\n" +
		"plugin_dir = " + cmdQuoteTOML(f.pluginDir) + "\n" +
		"\n" +
		"[defaults]\n" +
		"engine = " + cmdQuoteTOML(engineName) + "\n" +
		"output_module = \"null\"\n" +
		"\n" +
		"[[include.output]]\n" +
		"path = " + cmdQuoteTOML(f.outPath) + "\n" +
		"\n" +
		"[[engines.engine]]\n" +
		"name = " + cmdQuoteTOML(engineName) + "\n" +
		"enabled = true\n" +
		"config = " + cmdQuoteTOML(engineConfigPath) + "\n"
}

// writeRootFile creates another valid root config containing a single engine
// named engineName under base/relPath and returns its path.
func (f *cmdCompletionFixture) writeRootFile(relPath, engineName string) string {
	f.t.Helper()
	engineCfg := f.paths.EngineConfigPath(engineName)
	cmdWrite(f.t, engineCfg, []byte("voice = \"en\"\n"), 0o600)
	rootPath := filepath.Join(f.base, relPath)
	cmdWrite(f.t, rootPath, []byte(f.rootConfigText(engineName, engineCfg)), 0o600)
	return rootPath
}

func (f *cmdCompletionFixture) options() (ctl.Options, *bytes.Buffer, *bytes.Buffer) {
	out := &bytes.Buffer{}
	errBuf := &bytes.Buffer{}
	env := f.env
	opts := ctl.Options{
		In:       strings.NewReader(""),
		Out:      out,
		Err:      errBuf,
		Getenv:   func(k string) string { return env[k] },
		Now:      func() time.Time { return time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC) },
		EUID:     f.uid,
		SetEUID:  true,
		Version:  "2.7.0",
		ProcRoot: filepath.Join(f.base, "proc"),
	}
	return opts, out, errBuf
}

func (f *cmdCompletionFixture) runWith(mod func(*ctl.Options), args ...string) (int, string, string) {
	f.t.Helper()
	opts, out, errBuf := f.options()
	if mod != nil {
		mod(&opts)
	}
	code := runMain(context.Background(), args, opts)
	return code, out.String(), errBuf.String()
}

func (f *cmdCompletionFixture) run(args ...string) (int, string, string) {
	return f.runWith(nil, args...)
}

func hiddenCompleteArgs(shell, current string, committed ...string) []string {
	args := []string{"__complete", "--shell=" + shell, "--current=" + current, "--"}
	return append(args, committed...)
}

func (f *cmdCompletionFixture) completeWith(mod func(*ctl.Options), shell, current string, committed ...string) (int, string, string) {
	f.t.Helper()
	return f.runWith(mod, hiddenCompleteArgs(shell, current, committed...)...)
}

func (f *cmdCompletionFixture) complete(shell, current string, committed ...string) (int, string, string) {
	f.t.Helper()
	return f.completeWith(nil, shell, current, committed...)
}

func parseCmdProtocol(t *testing.T, out string) complete.Result {
	t.Helper()
	if out == "" {
		t.Fatalf("empty completion response")
	}
	if !strings.HasSuffix(out, "\n") {
		t.Fatalf("completion response does not end in newline: %q", out)
	}
	res, err := complete.Decode(strings.NewReader(out))
	if err != nil {
		t.Fatalf("decode completion response %q: %v", out, err)
	}
	for i := 1; i < len(res.Candidates); i++ {
		prev, cur := res.Candidates[i-1].Value, res.Candidates[i].Value
		if prev == cur {
			t.Fatalf("duplicate candidate %q in %q", cur, out)
		}
		if prev > cur {
			t.Fatalf("candidates not sorted: %q before %q in %q", prev, cur, out)
		}
	}
	if strings.Contains(out, "\r") {
		t.Fatalf("completion response contains CR: %q", out)
	}
	return res
}

func candidateValues(res complete.Result) []string {
	vals := make([]string, 0, len(res.Candidates))
	for _, c := range res.Candidates {
		vals = append(vals, c.Value)
	}
	return vals
}

func nonFlagCandidateValues(res complete.Result) []string {
	vals := make([]string, 0, len(res.Candidates))
	for _, c := range res.Candidates {
		if !strings.HasPrefix(c.Value, "-") {
			vals = append(vals, c.Value)
		}
	}
	return vals
}

func candidateDescription(res complete.Result, value string) (string, bool) {
	for _, c := range res.Candidates {
		if c.Value == value {
			return c.Description, true
		}
	}
	return "", false
}

func hasCandidate(res complete.Result, value string) bool {
	_, ok := candidateDescription(res, value)
	return ok
}

func mustCompleteFixture(t *testing.T, f *cmdCompletionFixture, mod func(*ctl.Options), shell, current string, committed ...string) complete.Result {
	t.Helper()
	code, out, errOut := f.completeWith(mod, shell, current, committed...)
	if code != 0 || errOut != "" || !strings.HasPrefix(out, "# vgc1 ") {
		t.Fatalf("complete %v current %q = code %d out %q err %q", committed, current, code, out, errOut)
	}
	return parseCmdProtocol(t, out)
}

func TestCompletionScriptsAndCLIContract(t *testing.T) {
	for _, shell := range complete.Shells() {
		want, ok := complete.Script(shell)
		if !ok {
			t.Fatalf("missing embedded script for %s", shell)
		}
		code, out, errOut := runMainTest("completion", shell)
		if code != 0 || errOut != "" {
			t.Fatalf("completion %s = code %d err %q", shell, code, errOut)
		}
		if out != want {
			t.Fatalf("completion %s output differs from embedded script", shell)
		}
		if !strings.HasSuffix(out, "\n") || strings.HasSuffix(out, "\n\n") || strings.Contains(out, "\r") {
			t.Fatalf("completion %s line endings are not LF with one trailing newline", shell)
		}
		if strings.Contains(out, "\x1b[") {
			t.Fatalf("completion %s output contains ANSI escapes", shell)
		}
	}

	// Leading global options are accepted and ignored by the completion command.
	globals := [][]string{
		{"--json", "completion", "bash"},
		{"--quiet", "completion", "zsh"},
		{"--color=never", "completion", "fish"},
		{"--no-color", "completion", "bash"},
		{"--config", "/nonexistent/completion.toml", "completion", "zsh"},
		{"--json", "--quiet", "--no-color", "--config", "/nonexistent/x.toml", "completion", "fish"},
	}
	for _, args := range globals {
		code, out, errOut := runMainTest(args...)
		shell := args[len(args)-1]
		want, _ := complete.Script(shell)
		if code != 0 || errOut != "" || out != want {
			t.Fatalf("%v = code %d err %q (script match %v)", args, code, errOut, out == want)
		}
	}

	// Help anywhere before the separator prints usage to stdout and exits 0.
	helpArgs := [][]string{
		{"completion", "--help"},
		{"completion", "-h"},
		{"completion", "bash", "--help"},
		{"completion", "--help", "zsh"},
		{"completion", "-h", "fish"},
		{"completion", "bash", "-h", "zsh"},
		{"help", "completion"},
		{"--quiet", "help", "completion"},
	}
	for _, args := range helpArgs {
		code, out, errOut := runMainTest(args...)
		if code != 0 || errOut != "" {
			t.Fatalf("%v = code %d err %q", args, code, errOut)
		}
		if !strings.Contains(out, "Usage: voicego completion <shell>") || !strings.Contains(out, "bash") {
			t.Fatalf("%v usage output missing header/shells:\n%s", args, out)
		}
		if strings.Contains(out, "__complete") {
			t.Fatalf("%v usage leaks __complete:\n%s", args, out)
		}
	}

	// Usage errors: one error line plus a usage hint on stderr, empty stdout, exit 2.
	errCases := []struct {
		args []string
		want string
	}{
		{[]string{"completion"}, "missing shell argument"},
		{[]string{"completion", "pwsh"}, `error: unknown shell "pwsh" (want bash, zsh or fish)`},
		{[]string{"completion", "BASH"}, `error: unknown shell "BASH" (want bash, zsh or fish)`},
		{[]string{"completion", "bash", "zsh"}, `unexpected argument "zsh"`},
		{[]string{"completion", "--bogus", "bash"}, `unknown flag "--bogus"`},
		{[]string{"completion", "-x"}, `unknown flag "-x"`},
		{[]string{"completion", "--", "bash"}, `unknown flag "--"`},
		{[]string{"completion", "bash", "--bogus"}, `unknown flag "--bogus"`},
		{[]string{"completion", "-"}, `unknown shell "-"`},
	}
	for _, tc := range errCases {
		code, out, errOut := runMainTest(tc.args...)
		if code != 2 || out != "" {
			t.Fatalf("%v = code %d out %q", tc.args, code, out)
		}
		if !strings.Contains(errOut, tc.want) {
			t.Fatalf("%v stderr missing %q: %q", tc.args, tc.want, errOut)
		}
		lines := strings.Split(strings.TrimSuffix(errOut, "\n"), "\n")
		if len(lines) != 2 || !strings.HasPrefix(lines[0], "error: ") || lines[1] != "usage: voicego completion bash|zsh|fish" {
			t.Fatalf("%v stderr is not error + usage hint: %q", tc.args, errOut)
		}
	}

	// A stdout write failure exits 1 with a stderr diagnostic.
	opts, _, errBuf := testMainOptions()
	opts.Out = failingWriter{}
	code := runMain(context.Background(), []string{"completion", "bash"}, opts)
	if code != 1 || !strings.Contains(errBuf.String(), "error: write completion script") {
		t.Fatalf("completion write failure = code %d err %q", code, errBuf.String())
	}

	// Main usage lists completion and never exposes __complete.
	for _, args := range [][]string{{"--help"}, {"help"}} {
		code, out, errOut := runMainTest(args...)
		if code != 0 || errOut != "" {
			t.Fatalf("%v = code %d err %q", args, code, errOut)
		}
		if strings.Count(out, "completion <shell>") != 1 {
			t.Fatalf("%v main usage should list completion once:\n%s", args, out)
		}
		if strings.Contains(out, "__complete") {
			t.Fatalf("%v main usage leaks __complete:\n%s", args, out)
		}
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }

func TestHiddenCompleteProtocolValidationAndRecovery(t *testing.T) {
	// parseCompleteArgs: inline '=' required, duplicate options rejected, '--'
	// mandatory, and committed words preserve empty and literal '--' entries.
	shell, current, words, err := parseCompleteArgs([]string{
		"--current=--flag", "--shell=zsh", "--", "a", "", "--", "--x",
	})
	if err != nil || shell != "zsh" || current != "--flag" {
		t.Fatalf("parseCompleteArgs valid = shell %q current %q err %v", shell, current, err)
	}
	wantWords := []string{"a", "", "--", "--x"}
	if len(words) != len(wantWords) {
		t.Fatalf("parseCompleteArgs words = %#v, want %#v", words, wantWords)
	}
	for i := range wantWords {
		if words[i] != wantWords[i] {
			t.Fatalf("parseCompleteArgs words[%d] = %q, want %q", i, words[i], wantWords[i])
		}
	}
	shell, current, words, err = parseCompleteArgs([]string{"--shell=bash", "--current=", "--"})
	if err != nil || shell != "bash" || current != "" || len(words) != 0 {
		t.Fatalf("parseCompleteArgs empty = shell %q current %q words %#v err %v", shell, current, words, err)
	}

	badParses := []struct {
		args []string
		want string
	}{
		{[]string{}, "missing -- separator"},
		{[]string{"--shell=bash", "--current=x"}, "missing -- separator"},
		{[]string{"--current=x", "--"}, "missing --shell"},
		{[]string{"--shell=bash", "--"}, "missing --current"},
		{[]string{"--shell=bash", "--shell=zsh", "--current=x", "--"}, "duplicate --shell"},
		{[]string{"--shell=bash", "--current=x", "--current=y", "--"}, "duplicate --current"},
		{[]string{"--shell", "bash", "--current=x", "--"}, `invalid protocol option "--shell"`},
		{[]string{"--shell=bash", "--current", "x", "--"}, `invalid protocol option "--current"`},
		{[]string{"--bogus=1", "--shell=bash", "--current=x", "--"}, `invalid protocol option "--bogus=1"`},
		{[]string{"--shell=pwsh", "--current=x", "--"}, `unknown shell "pwsh"`},
		{[]string{"--shell=", "--current=x", "--"}, `unknown shell ""`},
	}
	for _, tc := range badParses {
		if _, _, _, err := parseCompleteArgs(tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("parseCompleteArgs(%q) = %v, want %q", tc.args, err, tc.want)
		}
	}

	// Every shell emits the same valid protocol header. Default tests have no
	// readable config; static grammar still completes.
	var baseline string
	for _, shell := range complete.Shells() {
		code, out, errOut := runMainTest("__complete", "--shell="+shell, "--current=c", "--")
		if code != 0 || errOut != "" {
			t.Fatalf("__complete %s = code %d err %q", shell, code, errOut)
		}
		if baseline == "" {
			baseline = out
		} else if out != baseline {
			t.Fatalf("__complete %s output differs: %q vs %q", shell, out, baseline)
		}
		res := parseCmdProtocol(t, out)
		if res.Directive != complete.DirectiveNone {
			t.Fatalf("root directive = %q", res.Directive)
		}
		for _, want := range []string{"completion", "ctl"} {
			if !hasCandidate(res, want) {
				t.Fatalf("root candidates missing %q: %v", want, candidateValues(res))
			}
		}
		if hasCandidate(res, "__complete") {
			t.Fatalf("root candidates expose __complete")
		}
	}

	// Malformed hidden requests are usage errors: stdout empty, stderr
	// diagnostic, exit 2.
	badInvocations := [][]string{
		{},
		{"--shell=bash", "--current=x"},
		{"--current=x", "--"},
		{"--shell=bash", "--"},
		{"--shell=bash", "--shell=zsh", "--current=x", "--"},
		{"--shell=bash", "--current=x", "--current=y", "--"},
		{"--shell", "bash", "--current=x", "--"},
		{"--shell=bash", "--current", "x", "--"},
		{"--bogus=1", "--shell=bash", "--current=x", "--"},
		{"--shell=pwsh", "--current=x", "--"},
		{"--", "--shell=bash"},
	}
	for _, args := range badInvocations {
		code, out, errOut := runMainTest(append([]string{"__complete"}, args...)...)
		if code != 2 || out != "" {
			t.Fatalf("__complete %q = code %d out %q", args, code, out)
		}
		if !strings.Contains(errOut, "error: invalid completion request:") {
			t.Fatalf("__complete %q stderr = %q", args, errOut)
		}
		if strings.Contains(errOut, "goroutine ") || strings.Contains(errOut, "panic:") {
			t.Fatalf("__complete %q leaked panic/stack: %q", args, errOut)
		}
	}

	// A valid invocation with an explicit bad config still returns the protocol
	// header with exit 0 and silent stderr; static grammar remains available.
	code, out, errOut := runMainTest(hiddenCompleteArgs("bash", "--j", "--config", "/nonexistent/vgc.toml")...)
	if code != 0 || errOut != "" {
		t.Fatalf("__complete bad config = code %d err %q", code, errOut)
	}
	res := parseCmdProtocol(t, out)
	if !hasCandidate(res, "--json") {
		t.Fatalf("static flag completion lost on bad config: %v", candidateValues(res))
	}

	// A valid invocation writes nothing to stderr and exits 0 even if stdout
	// fails, so the shell wrapper stays quiet.
	opts, _, errBuf := testMainOptions()
	opts.Out = failingWriter{}
	code = runHiddenComplete(context.Background(), []string{"--shell=bash", "--current=c", "--"}, opts)
	if code != 0 || errBuf.String() != "" {
		t.Fatalf("hidden completion write failure = code %d err %q", code, errBuf.String())
	}

	// Cancellation is bounded and yields an empty protocol response.
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	cancelOpts, cancelOut, cancelErr := testMainOptions()
	code = runHiddenComplete(cancelCtx, []string{"--shell=bash", "--current=c", "--"}, cancelOpts)
	if code != 0 || cancelErr.String() != "" || cancelOut.String() != "# vgc1 none\n" {
		t.Fatalf("canceled hidden completion = code %d out %q err %q", code, cancelOut.String(), cancelErr.String())
	}

	// A panicking completion node builder is contained locally: header only,
	// exit 0, empty stderr and no stack trace.
	t.Run("builder panic", func(t *testing.T) {
		const name = "zzpanicbuild"
		registerCommand(name, func(context.Context, []string, ctl.Options) int { return 0 })
		registerCompletionNode(name, func(ctl.Options) *complete.Node {
			panic("completion builder boom")
		})
		defer delete(customCommands, name)
		defer delete(completionNodeBuilders, name)

		code, out, errOut := runMainTest("__complete", "--shell=bash", "--current=c", "--")
		if code != 0 || errOut != "" || out != "# vgc1 none\n" {
			t.Fatalf("builder panic = code %d out %q err %q", code, out, errOut)
		}
		if strings.Contains(out+errOut, "boom") || strings.Contains(out+errOut, "goroutine ") {
			t.Fatalf("builder panic leaked details: out %q err %q", out, errOut)
		}
	})

	// A panicking provider yields empty candidates, not a stack trace.
	t.Run("provider panic", func(t *testing.T) {
		const name = "zzpanicprov"
		registerCompletionNode(name, func(ctl.Options) *complete.Node {
			return &complete.Node{
				Name:        name,
				Description: "Panicking provider",
				Positionals: []complete.Positional{{
					Name: "arg", Min: 1, Max: 1,
					Value: complete.Value{Provider: func(context.Context, complete.Call) complete.Result {
						panic("provider boom")
					}},
				}},
			}
		})
		defer delete(completionNodeBuilders, name)

		code, out, errOut := runMainTest(hiddenCompleteArgs("zsh", "a", name)...)
		if code != 0 || errOut != "" || out != "# vgc1 none\n" {
			t.Fatalf("provider panic = code %d out %q err %q", code, out, errOut)
		}
	})

	// A provider blocked on context is cut off by the completion timeout or an
	// earlier parent deadline; the request still returns promptly.
	t.Run("provider deadline", func(t *testing.T) {
		const name = "zzslowprov"
		registerCompletionNode(name, func(ctl.Options) *complete.Node {
			return &complete.Node{
				Name:        name,
				Description: "Slow provider",
				Positionals: []complete.Positional{{
					Name: "arg", Min: 1, Max: 1,
					Value: complete.Value{Provider: func(ctx context.Context, _ complete.Call) complete.Result {
						<-ctx.Done()
						return complete.Result{Candidates: []complete.Candidate{{Value: "late"}}}
					}},
				}},
			}
		})
		defer delete(completionNodeBuilders, name)

		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
		defer cancel()
		opts, out, errBuf := testMainOptions()
		start := time.Now()
		code := runMain(ctx, hiddenCompleteArgs("bash", "l", name), opts)
		elapsed := time.Since(start)
		if code != 0 || errBuf.String() != "" || out.String() != "# vgc1 none\n" {
			t.Fatalf("slow provider = code %d out %q err %q", code, out.String(), errBuf.String())
		}
		if elapsed > 200*time.Millisecond {
			t.Fatalf("slow provider elapsed %v, want promptly bounded", elapsed)
		}
	})
}

func TestCustomCommandsCompletionRegistration(t *testing.T) {
	// Every production custom command exposes a completion node.
	for name := range customCommands {
		if _, ok := completionNodeBuilders[name]; !ok {
			t.Errorf("custom command %q has no completion node", name)
		}
	}
	if completionNodeBuilders["plugin"] == nil {
		t.Fatalf("plugin completion node was not registered in init")
	}

	// Empty/nil registrations are ignored.
	before := len(completionNodeBuilders)
	registerCompletionNode("", func(ctl.Options) *complete.Node { return &complete.Node{} })
	registerCompletionNode("zzignored", nil)
	if len(completionNodeBuilders) != before {
		t.Fatalf("empty/nil completion registration mutated builders map")
	}

	const (
		withNode    = "zzwithnode"
		builderOnly = "zzbuilderonly"
		bare        = "zzbare"
	)
	defer delete(customCommands, withNode)
	defer delete(customCommands, builderOnly)
	defer delete(customCommands, bare)
	defer delete(completionNodeBuilders, withNode)
	defer delete(completionNodeBuilders, builderOnly)

	registerCommand(withNode, func(context.Context, []string, ctl.Options) int { return 0 })
	registerCompletionNode(withNode, func(ctl.Options) *complete.Node {
		return &complete.Node{
			Name:        withNode,
			Description: "Command with node",
			Flags:       []complete.Flag{{Name: "verbose", Description: "Verbose mode"}},
			Children:    []*complete.Node{{Name: "alpha", Description: "Alpha child"}},
		}
	})
	registerCompletionNode(builderOnly, func(ctl.Options) *complete.Node {
		return &complete.Node{Name: builderOnly, Description: "Builder only node"}
	})
	registerCommand(bare, func(context.Context, []string, ctl.Options) int { return 0 })

	code, out, errOut := runMainTest("__complete", "--shell=bash", "--current=zz", "--")
	if code != 0 || errOut != "" {
		t.Fatalf("custom root completion = code %d err %q", code, errOut)
	}
	res := parseCmdProtocol(t, out)
	for _, name := range []string{withNode, builderOnly, bare} {
		if !hasCandidate(res, name) {
			t.Fatalf("root missing custom command %q: %v", name, candidateValues(res))
		}
	}
	if desc, _ := candidateDescription(res, bare); desc != "voicego command" {
		t.Fatalf("bare custom command description = %q", desc)
	}
	if desc, _ := candidateDescription(res, withNode); desc != "Command with node" {
		t.Fatalf("custom command node description = %q", desc)
	}

	code, out, errOut = runMainTest(hiddenCompleteArgs("bash", "--v", withNode)...)
	if code != 0 || errOut != "" {
		t.Fatalf("custom flag completion = code %d err %q", code, errOut)
	}
	res = parseCmdProtocol(t, out)
	if !hasCandidate(res, "--verbose") {
		t.Fatalf("custom node flag missing: %v", candidateValues(res))
	}
	code, out, errOut = runMainTest(hiddenCompleteArgs("bash", "a", withNode)...)
	if code != 0 || errOut != "" {
		t.Fatalf("custom child completion = code %d err %q", code, errOut)
	}
	res = parseCmdProtocol(t, out)
	if !hasCandidate(res, "alpha") {
		t.Fatalf("custom node child missing: %v", candidateValues(res))
	}

	// A command with no node still completes as an empty node.
	code, out, errOut = runMainTest(hiddenCompleteArgs("bash", "--", bare)...)
	if code != 0 || errOut != "" || out != "# vgc1 none\n" {
		t.Fatalf("bare custom command completion = code %d out %q err %q", code, out, errOut)
	}
}

func sortedFlagNames(flags []complete.Flag) []string {
	names := make([]string, 0, len(flags))
	for _, f := range flags {
		names = append(names, f.Name)
	}
	return names
}

func TestPluginCompletionSpecsAndBehavior(t *testing.T) {
	specs := []pluginFlagSpec{
		pluginGlobalSpec(), pluginSearchSpec, pluginListSpec, pluginInfoSpec,
		pluginInstallSpec, pluginUpdateSpec, pluginRemoveSpec, pluginRollbackSpec,
		pluginAssetListSpec, pluginAssetInstallSpec, pluginAssetUpdateSpec,
		pluginAssetRemoveSpec, pluginAssetVerifySpec,
	}
	used := map[string]bool{}
	for _, spec := range specs {
		wantNames := make([]string, 0, len(spec))
		for name := range spec {
			wantNames = append(wantNames, name)
			used[name] = true
			if _, ok := pluginCompletionPresentations[name]; !ok {
				t.Errorf("plugin flag %q has no completion presentation", name)
			}
		}
		sort.Strings(wantNames)
		flags := pluginCompletionFlags(spec)
		gotNames := sortedFlagNames(flags)
		if len(gotNames) != len(wantNames) {
			t.Fatalf("plugin flags = %v, want %v", gotNames, wantNames)
		}
		for i := range wantNames {
			if gotNames[i] != wantNames[i] {
				t.Fatalf("plugin flags = %v, want sorted %v", gotNames, wantNames)
			}
		}
		for _, f := range flags {
			p := pluginCompletionPresentations[f.Name]
			if f.Description == "" || complete.SanitizeDescription(f.Description) != f.Description {
				t.Errorf("flag %q description %q is empty or unsanitized", f.Name, f.Description)
			}
			takes := spec[f.Name]
			if f.TakesValue != takes {
				t.Errorf("flag %q TakesValue = %v, want %v", f.Name, f.TakesValue, takes)
			}
			if f.Name == "help" {
				if f.Short != "h" {
					t.Errorf("help flag short = %q, want h", f.Short)
				}
			} else if f.Short != "" {
				t.Errorf("flag %q unexpected short %q", f.Name, f.Short)
			}
			if f.GlobalConfig != (f.Name == "config") {
				t.Errorf("flag %q GlobalConfig = %v", f.Name, f.GlobalConfig)
			}
			if !takes {
				if f.Value != nil {
					t.Errorf("bool flag %q has Value %+v", f.Name, f.Value)
				}
				continue
			}
			if f.Value == nil {
				t.Errorf("value flag %q has nil Value", f.Name)
				continue
			}
			switch p.kind {
			case pluginCompletionFile:
				if !f.Value.File || len(f.Value.Candidates) != 0 || f.Value.Provider != nil {
					t.Errorf("file flag %q Value = %+v", f.Name, f.Value)
				}
			case pluginCompletionColor:
				var got []string
				for _, c := range f.Value.Candidates {
					got = append(got, c.Value)
				}
				sort.Strings(got)
				if strings.Join(got, ",") != "always,auto,never" {
					t.Errorf("color flag %q candidates = %v", f.Name, got)
				}
				if f.Value.File || f.Value.Provider != nil {
					t.Errorf("color flag %q Value = %+v", f.Name, f.Value)
				}
			default:
				if f.Value.File || len(f.Value.Candidates) != 0 || f.Value.Provider != nil {
					t.Errorf("string flag %q Value = %+v", f.Name, f.Value)
				}
			}
		}
	}
	for name := range pluginCompletionPresentations {
		if !used[name] {
			t.Errorf("plugin completion presentation %q is not used by any spec", name)
		}
	}

	// The plugin completion tree matches the handler's advertised verbs.
	node := pluginCompletionNode(ctl.Options{})
	children := map[string]*complete.Node{}
	for _, ch := range node.Children {
		children[ch.Name] = ch
	}
	for _, name := range []string{"search", "list", "info", "install", "update", "remove", "rollback", "asset", "help"} {
		if children[name] == nil {
			t.Fatalf("plugin completion node missing child %q", name)
		}
	}
	if remove := children["remove"]; remove == nil || !remove.AdvertiseAliases ||
		len(remove.Aliases) != 1 || remove.Aliases[0] != "uninstall" {
		t.Fatalf("plugin remove alias metadata incomplete: %+v", remove)
	}

	f := newCmdCompletionFixture(t)
	// Advertised verbs are accepted by the real parser with --help.
	for _, verb := range []string{"search", "list", "info", "install", "update", "remove", "uninstall", "rollback"} {
		code, out, errOut := f.runWith(func(o *ctl.Options) {
			o.EUID = 1000
			o.SetEUID = true
		}, "plugin", verb, "--help")
		if code != 0 || errOut != "" || !strings.Contains(strings.ToLower(out), "usage") {
			t.Fatalf("plugin %s --help = code %d out %q err %q", verb, code, out, errOut)
		}
	}
	for _, verb := range []string{"list", "install", "update", "remove", "verify", "help"} {
		code, out, errOut := f.runWith(func(o *ctl.Options) {
			o.EUID = 1000
			o.SetEUID = true
		}, "plugin", "asset", verb, "--help")
		if code != 0 || errOut != "" || !strings.Contains(strings.ToLower(out), "usage") {
			t.Fatalf("plugin asset %s --help = code %d out %q err %q", verb, code, out, errOut)
		}
	}

	// Plugin completion offers advertised verbs, including uninstall, and
	// dynamic names from configured engines and the plugin ledger.
	res := mustCompleteFixture(t, f, nil, "bash", "", "plugin")
	for _, want := range []string{"remove", "uninstall", "rollback", "install", "help"} {
		if !hasCandidate(res, want) {
			t.Fatalf("plugin candidates missing %q: %v", want, candidateValues(res))
		}
	}
	for _, args := range [][]string{
		{"plugin", "info"},
		{"plugin", "update"},
		{"plugin", "remove"},
		{"plugin", "uninstall"},
		{"plugin", "rollback"},
	} {
		res := mustCompleteFixture(t, f, nil, "bash", "", args...)
		got := strings.Join(nonFlagCandidateValues(res), ",")
		if got != "alpha,beta" {
			t.Fatalf("%v name candidates = %q, want alpha,beta", args, got)
		}
	}

	// Plugin --config is a global root config flag and feeds the name provider.
	gammaRoot := f.writeRootFile("gamma-root.toml", "gamma")
	res = mustCompleteFixture(t, f, nil, "bash", "", "plugin", "remove", "--config", gammaRoot)
	if got := strings.Join(nonFlagCandidateValues(res), ","); got != "beta,gamma" {
		t.Fatalf("plugin remove with --config = %q, want beta,gamma", got)
	}

	// Plugin flag value sources: enum color and file picker.
	res = mustCompleteFixture(t, f, nil, "bash", "--color=", "plugin", "list")
	got := strings.Join(candidateValues(res), ",")
	if got != "--color=always,--color=auto,--color=never" {
		t.Fatalf("plugin --color= candidates = %q", got)
	}
	res = mustCompleteFixture(t, f, nil, "zsh", "--trust-key=", "plugin", "install")
	if res.Directive != complete.DirectiveFile || len(res.Candidates) != 0 {
		t.Fatalf("plugin --trust-key= = directive %q candidates %v", res.Directive, candidateValues(res))
	}
	res = mustCompleteFixture(t, f, nil, "fish", "--file=", "plugin", "install")
	if res.Directive != complete.DirectiveFile || len(res.Candidates) != 0 {
		t.Fatalf("plugin --file= = directive %q candidates %v", res.Directive, candidateValues(res))
	}
}

func TestCtlCompletionConfigResolutionAndDynamicProviders(t *testing.T) {
	f := newCmdCompletionFixture(t)

	// Configured engine alpha plus ledger plugin beta are offered by ctl verbs.
	for _, args := range [][]string{
		{"ctl", "engine", "enable"},
		{"ctl", "engine", "disable"},
		{"ctl", "engine", "remove"},
		{"ctl", "engine", "add"},
		{"ctl", "voices"},
	} {
		res := mustCompleteFixture(t, f, nil, "bash", "", args...)
		got := strings.Join(nonFlagCandidateValues(res), ",")
		if got != "alpha,beta" {
			t.Fatalf("%v candidates = %q, want alpha,beta", args, got)
		}
	}

	// ctl endpoint add accepts --kind=al and exposes schema enum values.
	res := mustCompleteFixture(t, f, nil, "bash", "--kind=al", "ctl", "endpoint", "add")
	if !hasCandidate(res, "--kind=alsa") {
		t.Fatalf("--kind=al candidates = %v", candidateValues(res))
	}
	res = mustCompleteFixture(t, f, nil, "bash", "al", "ctl", "endpoint", "add", "--kind")
	if got := strings.Join(candidateValues(res), ","); got != "alsa" {
		t.Fatalf("endpoint --kind al candidates = %q", got)
	}
	res = mustCompleteFixture(t, f, nil, "bash", "", "ctl", "endpoint", "add", "--kind")
	if got := strings.Join(candidateValues(res), ","); got != "alsa,jack2,null,pipewire" {
		t.Fatalf("endpoint --kind candidates = %q", got)
	}

	// '--' terminates flags for ordinary nodes, and NoTerminator groups treat
	// a committed '--' as dead; engine --help still completes engine verbs.
	code, out, errOut := f.complete("bash", "l", "ctl", "engine", "--")
	if code != 0 || errOut != "" {
		t.Fatalf("engine terminator = code %d err %q", code, errOut)
	}
	if got := candidateValues(parseCmdProtocol(t, out)); len(got) != 0 {
		t.Fatalf("ctl engine -- l should be dead, got %v", got)
	}
	res = mustCompleteFixture(t, f, nil, "bash", "l", "ctl", "engine", "--help")
	if !hasCandidate(res, "list") || hasCandidate(res, "version") {
		t.Fatalf("engine --help l candidates = %v", candidateValues(res))
	}

	// ctl get selector provider walks schema and engine/endpoint names.
	res = mustCompleteFixture(t, f, nil, "bash", "server.log_", "ctl", "get")
	for _, want := range []string{"server.log_file", "server.log_level"} {
		if !hasCandidate(res, want) {
			t.Fatalf("ctl get selector missing %q: %v", want, candidateValues(res))
		}
	}
	// Value completion follows the selected schema key.
	res = mustCompleteFixture(t, f, nil, "bash", "", "ctl", "set", "server.log_level")
	if got := strings.Join(nonFlagCandidateValues(res), ","); got != "debug,error,info,warn" {
		t.Fatalf("log_level values = %q", got)
	}
	res = mustCompleteFixture(t, f, nil, "bash", "", "ctl", "set", "server.sink_prewarm")
	if got := strings.Join(nonFlagCandidateValues(res), ","); got != "false,true" {
		t.Fatalf("bool values = %q", got)
	}
	res = mustCompleteFixture(t, f, nil, "bash", "", "ctl", "set", "server.log_file")
	if res.Directive != complete.DirectiveFile {
		t.Fatalf("path selector directive = %q", res.Directive)
	}

	// Explicit --config at the root targets that root config.
	gammaRoot := f.writeRootFile("gamma.toml", "gamma")
	res = mustCompleteFixture(t, f, nil, "bash", "", "--config", gammaRoot, "ctl", "engine", "enable")
	if got := strings.Join(nonFlagCandidateValues(res), ","); got != "beta,gamma" {
		t.Fatalf("root --config gamma candidates = %q", got)
	}

	// --config after the root command is tracked too (ctl leaf global).
	res = mustCompleteFixture(t, f, nil, "bash", "", "ctl", "engine", "enable", "--config", gammaRoot)
	if got := strings.Join(nonFlagCandidateValues(res), ","); got != "beta,gamma" {
		t.Fatalf("leaf --config gamma candidates = %q", got)
	}

	// Repeated --config uses the last value.
	res = mustCompleteFixture(t, f, nil, "bash", "", "--config", f.rootPath, "--config", gammaRoot, "ctl", "engine", "enable")
	if got := strings.Join(nonFlagCandidateValues(res), ","); got != "beta,gamma" {
		t.Fatalf("last --config candidates = %q", got)
	}

	// VOICEGO_CONFIG acts as explicit config and explicit --config overrides it.
	altRoot := f.writeRootFile("alt/voicego.toml", "enveng")
	envMod := func(o *ctl.Options) {
		oldGetenv := o.Getenv
		o.Getenv = func(k string) string {
			if k == "VOICEGO_CONFIG" {
				return altRoot
			}
			return oldGetenv(k)
		}
	}
	res = mustCompleteFixture(t, f, envMod, "bash", "", "ctl", "engine", "enable")
	if got := strings.Join(nonFlagCandidateValues(res), ","); got != "beta,enveng" {
		t.Fatalf("VOICEGO_CONFIG candidates = %q", got)
	}
	res = mustCompleteFixture(t, f, envMod, "bash", "", "--config", f.rootPath, "ctl", "engine", "enable")
	if got := strings.Join(nonFlagCandidateValues(res), ","); got != "alpha,beta" {
		t.Fatalf("explicit over VOICEGO_CONFIG candidates = %q", got)
	}

	// ctl engine add --config is the engine config path, not a root config.
	localRoot := f.writeRootFile("local-root.toml", "gamma")
	res = mustCompleteFixture(t, f, nil, "bash", "g", "ctl", "engine", "add", "--config", localRoot)
	if got := candidateValues(res); len(got) != 0 {
		t.Fatalf("engine add --config leaked root engine names: %v", got)
	}
	// The same file before ctl is a root config and offers gamma.
	res = mustCompleteFixture(t, f, nil, "bash", "g", "--config", localRoot, "ctl", "engine", "enable")
	if got := strings.Join(nonFlagCandidateValues(res), ","); got != "gamma" {
		t.Fatalf("root --config local-root candidates = %q", got)
	}

	// Explicit invalid config yields no dynamic candidates and no fallback,
	// while static grammar still completes.
	res = mustCompleteFixture(t, f, nil, "bash", "--j", "--config", filepath.Join(f.base, "missing.toml"))
	if !hasCandidate(res, "--json") {
		t.Fatalf("static flags missing with explicit missing config: %v", candidateValues(res))
	}
	res = mustCompleteFixture(t, f, nil, "bash", "", "--config", filepath.Join(f.base, "missing.toml"), "ctl", "engine", "remove")
	if got := strings.Join(nonFlagCandidateValues(res), ","); got != "beta" {
		t.Fatalf("missing explicit config dynamic names = %q, want ledger only beta", got)
	}
	badRoot := filepath.Join(f.base, "bad-root.toml")
	cmdWrite(t, badRoot, []byte("this is = not valid toml\n"), 0o600)
	res = mustCompleteFixture(t, f, nil, "bash", "", "--config", badRoot, "ctl", "engine", "remove")
	if got := strings.Join(nonFlagCandidateValues(res), ","); got != "beta" {
		t.Fatalf("invalid explicit config dynamic names = %q, want ledger only beta", got)
	}
	res = mustCompleteFixture(t, f, nil, "bash", "--j", "--config", badRoot)
	if !hasCandidate(res, "--json") {
		t.Fatalf("static flags missing with invalid config: %v", candidateValues(res))
	}

	// EUID 0 without an explicit config yields no dynamic candidates, but
	// explicit --config or VOICEGO_CONFIG still enables them.
	rootOpts := func(o *ctl.Options) {
		o.EUID = 0
		o.SetEUID = true
	}
	res = mustCompleteFixture(t, f, rootOpts, "bash", "", "ctl", "engine", "remove")
	if got := nonFlagCandidateValues(res); len(got) != 0 {
		t.Fatalf("root without explicit config returned dynamic names: %v", got)
	}
	res = mustCompleteFixture(t, f, rootOpts, "bash", "--j", "--config", filepath.Join(f.base, "missing.toml"))
	if !hasCandidate(res, "--json") {
		t.Fatalf("root static flags missing: %v", candidateValues(res))
	}
	res = mustCompleteFixture(t, f, rootOpts, "bash", "", "--config", f.rootPath, "ctl", "engine", "remove")
	if got := strings.Join(nonFlagCandidateValues(res), ","); got != "alpha,beta" {
		t.Fatalf("root explicit config candidates = %q", got)
	}
	rootEnvMod := func(o *ctl.Options) {
		envMod(o)
		rootOpts(o)
	}
	res = mustCompleteFixture(t, f, rootEnvMod, "bash", "", "ctl", "engine", "remove")
	if got := strings.Join(nonFlagCandidateValues(res), ","); got != "beta,enveng" {
		t.Fatalf("root VOICEGO_CONFIG candidates = %q", got)
	}
}

func cmdHashTree(t *testing.T, roots ...string) string {
	t.Helper()
	h := sha256.New()
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			fmt.Fprintf(h, "root=%s path=%s mode=%o\n", root, rel, info.Mode())
			if info.Mode().IsRegular() {
				b, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				sum := sha256.Sum256(b)
				fmt.Fprintf(h, "sha256=%s\n", hex.EncodeToString(sum[:]))
			}
			return nil
		})
		if err != nil {
			t.Fatalf("hash tree %s: %v", root, err)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func TestCompletionReadOnlyDeterministicAndLocal(t *testing.T) {
	f := newCmdCompletionFixture(t)

	beforeHash := cmdHashTree(t, f.base, f.paths.RuntimeBase)
	beforeGoroutines := goruntime.NumGoroutine()

	queries := [][]string{
		{"ctl", "get", "s"},
		{"ctl", "set", "server.log_level"},
		{"ctl", "unset", "e"},
		{"ctl", "edit", "s"},
		{"ctl", "engine", "enable"},
		{"ctl", "engine", "remove"},
		{"ctl", "endpoint", "show"},
		{"ctl", "endpoint", "add", "--kind", "p"},
		{"ctl", "voices"},
		{"plugin", "remove"},
		{"plugin", "update"},
		{"plugin", "info"},
		{"--config", f.rootPath, "ctl", "engine", "enable"},
		{"--config", filepath.Join(f.base, "missing.toml"), "ctl", "engine", "enable"},
	}
	for _, args := range queries {
		for i := 0; i < 4; i++ {
			res := mustCompleteFixture(t, f, nil, "bash", "", args...)
			_ = res
		}
	}

	// Invalid config/provider errors stay silent and still return a header.
	code, out, errOut := f.complete("bash", "", "--config", filepath.Join(f.base, "missing.toml"), "ctl", "engine", "enable")
	if code != 0 || errOut != "" || !strings.HasPrefix(out, "# vgc1 none\n") {
		t.Fatalf("missing config hidden completion = code %d out %q err %q", code, out, errOut)
	}

	// Requests are deterministic byte-for-byte.
	req := hiddenCompleteArgs("bash", "", "ctl", "engine", "enable")
	code1, out1, err1 := f.run(req...)
	code2, out2, err2 := f.run(req...)
	if code1 != 0 || code2 != 0 || err1 != "" || err2 != "" || out1 != out2 {
		t.Fatalf("determinism: (%d,%q,%q) vs (%d,%q,%q)", code1, out1, err1, code2, out2, err2)
	}

	// No config, ledger, runtime or fixture file changed, and no engine
	// subprocess was started.
	afterHash := cmdHashTree(t, f.base, f.paths.RuntimeBase)
	if afterHash != beforeHash {
		t.Fatalf("completion mutated fixture files: hash %s -> %s", beforeHash, afterHash)
	}
	if _, err := os.Stat(f.markerPath); !os.IsNotExist(err) {
		t.Fatalf("engine binary was executed during completion (marker stat err %v)", err)
	}

	// Completion does not leak background goroutines.
	time.Sleep(10 * time.Millisecond)
	afterGoroutines := goruntime.NumGoroutine()
	if afterGoroutines > beforeGoroutines+1 {
		t.Fatalf("goroutines grew from %d to %d after completions", beforeGoroutines, afterGoroutines)
	}
}

func commandLatencyStats(durations []time.Duration) (p95, max time.Duration) {
	sorted := append([]time.Duration(nil), durations...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	idx := (95*len(sorted)+99)/100 - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx], sorted[len(sorted)-1]
}

func TestCompletionLatencyTargets(t *testing.T) {
	f := newCmdCompletionFixture(t)
	ctx := context.Background()
	measure := func(name string, req []string, n int) []time.Duration {
		t.Helper()
		opts, out, errBuf := f.options()
		durations := make([]time.Duration, 0, n)
		for i := 0; i < n; i++ {
			out.Reset()
			errBuf.Reset()
			start := time.Now()
			code := runMain(ctx, req, opts)
			elapsed := time.Since(start)
			if code != 0 || errBuf.String() != "" {
				t.Fatalf("%s completion = code %d err %q", name, code, errBuf.String())
			}
			if !strings.HasPrefix(out.String(), "# vgc1 ") {
				t.Fatalf("%s completion missing header: %q", name, out.String())
			}
			durations = append(durations, elapsed)
		}
		return durations
	}

	// Warm up node construction and embedded data.
	staticReq := hiddenCompleteArgs("bash", "--j", "ctl")
	dynReq := hiddenCompleteArgs("bash", "", "plugin", "remove")
	_ = measure("warmup-static", staticReq, 5)
	_ = measure("warmup-dynamic", dynReq, 5)

	staticDur := measure("static", staticReq, 100)
	dynamicDur := measure("dynamic", dynReq, 40)

	sp95, smax := commandLatencyStats(staticDur)
	dp95, dmax := commandLatencyStats(dynamicDur)
	t.Logf("completion latency: static p95=%v max=%v (%d samples), dynamic p95=%v max=%v (%d samples)",
		sp95, smax, len(staticDur), dp95, dmax, len(dynamicDur))
	if smax >= 50*time.Millisecond {
		t.Fatalf("static completion max latency %v >= 50ms (p95 %v)", smax, sp95)
	}
	if dp95 > 100*time.Millisecond || dmax > 150*time.Millisecond {
		t.Fatalf("dynamic completion latency p95=%v max=%v exceeds p95<=100ms max<=150ms", dp95, dmax)
	}
}

const cmdBashStub = `#!/bin/bash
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

const cmdBashDriver = `source "$VOICEGO_SCRIPT" || exit 1
: > "$VOICEGO_STUB_LOG"
compopt() { printf 'COMPOPT %s\n' "$*" >> "$VOICEGO_STUB_LOG"; }
emit() {
  printf 'CASE %s\n' "$1"
  local x
  for x in "${COMPREPLY[@]}"; do printf 'REPLY=<%s>\n' "$x"; done
  while IFS= read -r x; do printf 'LOG %s\n' "$x"; done < "$VOICEGO_STUB_LOG"
  : > "$VOICEGO_STUB_LOG"
  printf 'END\n'
}

export VOICEGO_STUB_FILE="$FIX_DIR/sub.txt"
COMP_WORDS=(voicego c)
COMP_CWORD=1
_voicego_complete
emit sub

export VOICEGO_STUB_FILE="$FIX_DIR/flag.txt"
COMP_WORDS=(voicego --j)
COMP_CWORD=1
_voicego_complete
emit flag

export VOICEGO_STUB_FILE="$FIX_DIR/kind.txt"
COMP_WORDS=(voicego ctl endpoint add --kind = al)
COMP_CWORD=6
_voicego_complete
emit kind_al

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

COMP_WORDS=(voicego ctl engine add "--config=$SP_PREFIX")
COMP_CWORD=4
_voicego_complete
emit file_inline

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

type cmdBashCase struct {
	replies []string
	log     []string
}

func parseCmdBashOutput(t *testing.T, out string) map[string]cmdBashCase {
	t.Helper()
	cases := map[string]cmdBashCase{}
	name := ""
	cur := cmdBashCase{}
	inCase := false
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(line, "CASE "):
			name = strings.TrimPrefix(line, "CASE ")
			cur = cmdBashCase{}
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

func cmdHasLog(logs []string, want string) bool {
	for _, l := range logs {
		if l == want {
			return true
		}
	}
	return false
}

func writeCompletionStub(t *testing.T) (binDir, stubLog string) {
	t.Helper()
	dir := t.TempDir()
	binDir = filepath.Join(dir, "bin")
	cmdMkdir(t, binDir, 0o755)
	cmdWrite(t, filepath.Join(binDir, "voicego"), []byte(cmdBashStub), 0o755)
	stubLog = filepath.Join(dir, "stub.log")
	cmdWrite(t, stubLog, nil, 0o600)
	return binDir, stubLog
}

func writeEmittedScript(t *testing.T, shell, dir string) (scriptPath, script string) {
	t.Helper()
	code, out, errOut := runMainTest("completion", shell)
	if code != 0 || errOut != "" {
		t.Fatalf("completion %s = code %d err %q", shell, code, errOut)
	}
	scriptPath = filepath.Join(dir, "voicego."+shell)
	cmdWrite(t, scriptPath, []byte(out), 0o600)
	return scriptPath, out
}

func TestCompletionBashBehaviorFromEmittedScript(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not installed")
	}
	dir := t.TempDir()
	scriptPath, _ := writeEmittedScript(t, "bash", dir)
	binDir, stubLog := writeCompletionStub(t)

	fixDir := filepath.Join(dir, "fixtures")
	cmdMkdir(t, fixDir, 0o755)
	fixtures := map[string]string{
		"sub.txt":  "# vgc1 none\ncompletion\tPrint completion script\nctl\tControl commands\n",
		"flag.txt": "# vgc1 none\n--json\tJSON output\n",
		"kind.txt": "# vgc1 none\n--kind=alsa\tALSA endpoint\n--kind=null\tNull endpoint\n",
		"term.txt": "# vgc1 none\n--deep\tDeep mode\nserver.log_level\tLog level\n",
		"file.txt": "# vgc1 file\n",
		"bad.txt":  "not a protocol header\n--deep\n",
	}
	for name, body := range fixtures {
		cmdWrite(t, filepath.Join(fixDir, name), []byte(body), 0o644)
	}
	spaceDir := filepath.Join(dir, "sp ace")
	cmdMkdir(t, spaceDir, 0o755)
	spaceFile := filepath.Join(spaceDir, "fixture.txt")
	cmdWrite(t, spaceFile, []byte("x"), 0o644)
	spacePrefix := filepath.Join(spaceDir, "fi")

	driverPath := filepath.Join(dir, "driver.sh")
	cmdWrite(t, driverPath, []byte(cmdBashDriver), 0o600)

	cmd := exec.Command(bash, driverPath)
	cmd.Env = append(os.Environ(),
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"VOICEGO_SCRIPT="+scriptPath,
		"VOICEGO_STUB_LOG="+stubLog,
		"FIX_DIR="+fixDir,
		"SP_PREFIX="+spacePrefix,
	)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("bash driver failed: %v\nstderr: %s\nstdout: %s", err, stderr.String(), out)
	}
	if strings.Contains(stderr.String(), "stub-stderr-marker") || strings.TrimSpace(stderr.String()) != "" {
		t.Fatalf("bash driver stderr not silent: %q", stderr.String())
	}

	got := parseCmdBashOutput(t, string(out))
	check := func(name string, wantReplies []string) cmdBashCase {
		t.Helper()
		c, ok := got[name]
		if !ok {
			t.Fatalf("missing bash case %q in output:\n%s", name, out)
		}
		if len(wantReplies) == 0 {
			if len(c.replies) != 0 {
				t.Errorf("%s replies = %v, want none", name, c.replies)
			}
		} else if strings.Join(c.replies, "\x00") != strings.Join(wantReplies, "\x00") {
			t.Errorf("%s replies = %v, want %v", name, c.replies, wantReplies)
		}
		for _, r := range c.replies {
			if strings.Contains(r, "\t") {
				t.Errorf("%s reply %q contains a description tab", name, r)
			}
		}
		return c
	}

	c := check("sub", []string{"completion", "ctl"})
	if len(c.log) != 5 { // CALL + 4 args
		t.Errorf("sub log = %v, want exactly 4 args", c.log)
	}
	for _, want := range []string{"ARG=<__complete>", "ARG=<--shell=bash>", "ARG=<--current=c>", "ARG=<-->"} {
		if !cmdHasLog(c.log, want) {
			t.Errorf("sub log missing %q: %v", want, c.log)
		}
	}
	c = check("flag", []string{"--json"})
	for _, want := range []string{"ARG=<--current=--j>", "ARG=<-->", "ARG=<--shell=bash>"} {
		if !cmdHasLog(c.log, want) {
			t.Errorf("flag log missing %q: %v", want, c.log)
		}
	}
	c = check("kind_al", []string{"alsa", "null"})
	for _, want := range []string{"ARG=<--current=--kind=al>", "ARG=<ctl>", "ARG=<endpoint>", "ARG=<add>"} {
		if !cmdHasLog(c.log, want) {
			t.Errorf("kind_al log missing %q: %v", want, c.log)
		}
	}
	c = check("term_committed", []string{"--deep", "server.log_level"})
	for _, want := range []string{"ARG=<--current=>", "ARG=<ctl>", "ARG=<set>", "ARG=<-->"} {
		if !cmdHasLog(c.log, want) {
			t.Errorf("term_committed log missing %q: %v", want, c.log)
		}
	}
	c = check("term_current", []string{"--deep", "server.log_level"})
	for _, want := range []string{"ARG=<--current=-->", "ARG=<ctl>", "ARG=<set>"} {
		if !cmdHasLog(c.log, want) {
			t.Errorf("term_current log missing %q: %v", want, c.log)
		}
	}
	c = check("file_plain", []string{spaceFile})
	for _, want := range []string{
		"ARG=<--current=" + spacePrefix + ">",
		"ARG=<ctl>", "ARG=<engine>", "ARG=<add>", "ARG=<--config>",
		"COMPOPT -o filenames",
	} {
		if !cmdHasLog(c.log, want) {
			t.Errorf("file_plain log missing %q: %v", want, c.log)
		}
	}
	c = check("file_inline", []string{"--config=" + spaceFile})
	for _, want := range []string{
		"ARG=<--current=--config=" + spacePrefix + ">",
		"ARG=<ctl>", "ARG=<engine>", "ARG=<add>",
		"COMPOPT -o filenames",
	} {
		if !cmdHasLog(c.log, want) {
			t.Errorf("file_inline log missing %q: %v", want, c.log)
		}
	}
	check("bad_header", nil)
	check("failure", nil)
}

func TestCompletionZshBehaviorFromEmittedScript(t *testing.T) {
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh not installed")
	}
	dir := t.TempDir()
	scriptPath, _ := writeEmittedScript(t, "zsh", dir)
	binDir, stubLog := writeCompletionStub(t)
	fixFile := filepath.Join(dir, "response.txt")
	cmdWrite(t, fixFile, []byte("# vgc1 none\ncompletion\tPrint completion script\nctl\tControl commands\n"), 0o600)
	driverPath := filepath.Join(dir, "driver.zsh")
	driver := `source "$VOICEGO_SCRIPT" || exit 1
compdef() { :; }
compadd() {
  print -r -- "COMPADD"
  local v
  for v in "${values[@]}"; do print -r -- "VALUE ${v}"; done
  for v in "${displays[@]}"; do print -r -- "DISPLAY ${v}"; done
}
words=(voicego c)
CURRENT=2
PREFIX=c
_voicego
`
	cmdWrite(t, driverPath, []byte(driver), 0o600)
	cmd := exec.Command(zsh, "-f", driverPath)
	cmd.Env = append(os.Environ(),
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"VOICEGO_SCRIPT="+scriptPath,
		"VOICEGO_STUB_LOG="+stubLog,
		"VOICEGO_STUB_FILE="+fixFile,
	)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("zsh driver failed: %v\nstderr: %s\nstdout: %s", err, stderr.String(), out)
	}
	if strings.TrimSpace(stderr.String()) != "" {
		t.Fatalf("zsh driver stderr not silent: %q", stderr.String())
	}
	text := string(out)
	for _, want := range []string{"VALUE completion", "VALUE ctl", "DISPLAY completion -- Print completion script"} {
		if !strings.Contains(text, want) {
			t.Fatalf("zsh output missing %q:\n%s", want, text)
		}
	}
	logBytes, err := os.ReadFile(stubLog)
	if err != nil {
		t.Fatalf("read zsh stub log: %v", err)
	}
	log := string(logBytes)
	for _, want := range []string{"ARG=<__complete>", "ARG=<--shell=zsh>", "ARG=<--current=c>", "ARG=<-->"} {
		if !strings.Contains(log, want) {
			t.Fatalf("zsh stub log missing %q:\n%s", want, log)
		}
	}
}

func TestCompletionZshPtyMultiWordAndInlineFiles(t *testing.T) {
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh not installed")
	}
	if err := exec.Command(zsh, "-f", "-c", "zmodload zsh/zpty zsh/zselect").Run(); err != nil {
		t.Skipf("zsh zpty/zselect unavailable: %v", err)
	}
	dir := t.TempDir()
	scriptPath, _ := writeEmittedScript(t, "zsh", dir)
	binDir, stubLog := writeCompletionStub(t)
	workDir := filepath.Join(dir, "work")
	cmdMkdir(t, workDir, 0o755)
	cmdWrite(t, filepath.Join(workDir, "alpha.txt"), []byte("a"), 0o644)
	cmdWrite(t, filepath.Join(workDir, "beta.txt"), []byte("b"), 0o644)
	respFile := filepath.Join(dir, "response.txt")
	cmdWrite(t, respFile, []byte("# vgc1 none\n"), 0o600)
	zdot := filepath.Join(dir, "zdot")
	cmdMkdir(t, zdot, 0o755)
	zshrc := "PS1='READY> '\nsetopt no_beep\nautoload -Uz compinit\ncompinit -u -d \"$COMPDUMP\"\nsource \"$VOICEGO_SCRIPT\"\n"
	cmdWrite(t, filepath.Join(zdot, ".zshrc"), []byte(zshrc), 0o600)
	compdump := filepath.Join(dir, "zcompdump")
	driverPath := filepath.Join(dir, "driver.zsh")
	driver := `zmodload zsh/zpty zsh/zselect || exit 3
wait_text() {
  local needle=$1 i chunk
  local acc=""
  for ((i=0; i<500; i++)); do
    if zpty -r inner chunk 2>/dev/null; then
      acc+=$chunk
      [[ $acc == *"$needle"* ]] && return 0
    fi
    zselect -t 2 2>/dev/null || true
  done
  return 1
}
wait_calls() {
  local want=$1 i n
  for ((i=0; i<500; i++)); do
    n=$(grep -c '^CALL$' "$VOICEGO_STUB_LOG" 2>/dev/null)
    [[ -n $n ]] || n=0
    (( n >= want )) && return 0
    zselect -t 2 2>/dev/null || true
  done
  return 1
}
zpty -b inner 'zsh -i' || exit 4
wait_text 'READY>' || { print 'ERR_INIT'; zpty -d inner; exit 5; }

# Multi-word command: committed words must stay separate arguments.
print -r -- $'# vgc1 none\nalpha\tAlpha\n' > "$VOICEGO_STUB_FILE"
: > "$VOICEGO_STUB_LOG"
zpty -w -n inner $'voicego ctl endpoint add --kind al\t'
wait_calls 1 || { print 'ERR_CASE1_COMPLETE'; zpty -d inner; exit 6; }
zpty -w -n inner $'\n'
wait_text 'READY>' || { print 'ERR_CASE1_PROMPT'; zpty -d inner; exit 7; }
print 'CASE1_BEGIN'
cat "$VOICEGO_STUB_LOG"
print 'CASE1_END'

# Inline file value: --config=al<Tab> must complete alpha.txt in place.
print -r -- $'# vgc1 file\n' > "$VOICEGO_STUB_FILE"
: > "$VOICEGO_STUB_LOG"
zpty -w -n inner $'voicego ctl engine add --config=al\t'
wait_calls 1 || { print 'ERR_CASE2_COMPLETE'; zpty -d inner; exit 8; }
zpty -w -n inner $'\n'
wait_text 'READY>' || { print 'ERR_CASE2_PROMPT'; zpty -d inner; exit 9; }
print 'CASE2_BEGIN'
cat "$VOICEGO_STUB_LOG"
print 'CASE2_END'
zpty -w -n inner $'exit\n'
zpty -d inner
`
	cmdWrite(t, driverPath, []byte(driver), 0o600)
	cmd := exec.Command(zsh, "-f", driverPath)
	cmd.Dir = workDir
	cmd.Env = append(os.Environ(),
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"VOICEGO_SCRIPT="+scriptPath,
		"VOICEGO_STUB_LOG="+stubLog,
		"VOICEGO_STUB_FILE="+respFile,
		"COMPDUMP="+compdump,
		"ZDOTDIR="+zdot,
	)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("zsh pty driver failed: %v\nstderr: %s\nstdout: %s", err, stderr.String(), out)
	}
	if strings.TrimSpace(stderr.String()) != "" {
		t.Fatalf("zsh pty driver stderr not silent: %q", stderr.String())
	}
	text := string(out)
	caseLog := func(name string) string {
		t.Helper()
		begin := "CASE" + name + "_BEGIN\n"
		end := "CASE" + name + "_END\n"
		i := strings.Index(text, begin)
		if i < 0 {
			t.Fatalf("missing case %s begin in zsh pty output:\n%s", name, text)
		}
		rest := text[i+len(begin):]
		j := strings.Index(rest, end)
		if j < 0 {
			t.Fatalf("missing case %s end in zsh pty output:\n%s", name, text)
		}
		return rest[:j]
	}
	c1 := caseLog("1")
	for _, want := range []string{
		"ARG=<__complete>", "ARG=<--shell=zsh>", "ARG=<--current=al>", "ARG=<-->",
		"ARG=<ctl>", "ARG=<endpoint>", "ARG=<add>", "ARG=<--kind>", "ARG=<alpha>",
	} {
		if !strings.Contains(c1, want) {
			t.Errorf("zsh pty multi-word log missing %q:\n%s", want, c1)
		}
	}
	if strings.Contains(c1, "ARG=<ctl endpoint add --kind>") {
		t.Errorf("zsh pty multi-word committed tokens collapsed:\n%s", c1)
	}
	if strings.Contains(c1, "ARG=<al>") {
		t.Errorf("zsh pty multi-word completion did not apply alpha:\n%s", c1)
	}
	c2 := caseLog("2")
	for _, want := range []string{
		"ARG=<__complete>", "ARG=<--shell=zsh>", "ARG=<--current=--config=al>",
		"ARG=<-->", "ARG=<ctl>", "ARG=<engine>", "ARG=<add>", "ARG=<--config=alpha.txt>",
	} {
		if !strings.Contains(c2, want) {
			t.Errorf("zsh pty inline file log missing %q:\n%s", want, c2)
		}
	}
	if strings.Contains(c2, "ARG=<--config=al>") {
		t.Errorf("zsh pty inline file did not complete alpha.txt:\n%s", c2)
	}
}

func TestCompletionFishBehaviorFromEmittedScript(t *testing.T) {
	fish, err := exec.LookPath("fish")
	if err != nil {
		t.Skip("fish not installed")
	}
	dir := t.TempDir()
	scriptPath, _ := writeEmittedScript(t, "fish", dir)
	binDir, stubLog := writeCompletionStub(t)
	fixFile := filepath.Join(dir, "response.txt")
	cmdWrite(t, fixFile, []byte("# vgc1 none\ncompletion\tPrint completion script\nctl\tControl commands\n"), 0o600)

	cmd := exec.Command(fish, "--no-config", "-c",
		fmt.Sprintf("source %q; complete -C 'voicego c'", scriptPath))
	cmd.Env = append(os.Environ(),
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"VOICEGO_STUB_LOG="+stubLog,
		"VOICEGO_STUB_FILE="+fixFile,
	)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("fish driver failed: %v\nstderr: %s\nstdout: %s", err, stderr.String(), out)
	}
	if strings.TrimSpace(stderr.String()) != "" {
		t.Fatalf("fish driver stderr not silent: %q", stderr.String())
	}
	values := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		value, _, _ := strings.Cut(line, "\t")
		values[value] = true
	}
	if !values["completion"] || !values["ctl"] || len(values) != 2 {
		t.Fatalf("fish candidates = %v, want completion and ctl only (output %q)", values, out)
	}
	logBytes, err := os.ReadFile(stubLog)
	if err != nil {
		t.Fatalf("read fish stub log: %v", err)
	}
	log := string(logBytes)
	for _, want := range []string{"ARG=<__complete>", "ARG=<--shell=fish>", "ARG=<--current=c>", "ARG=<-->"} {
		if !strings.Contains(log, want) {
			t.Fatalf("fish stub log missing %q:\n%s", want, log)
		}
	}
}
