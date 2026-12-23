package ctl

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	goruntime "runtime"
	"sort"
	"strings"
	"testing"

	"voicego/internal/complete"
	"voicego/internal/config/schema"
	vgruntime "voicego/internal/runtime"
)

type completionSpecFixture struct {
	name        string
	spec        flagSpec
	allowConfig bool
}

func completionSpecFixtures() []completionSpecFixture {
	return []completionSpecFixture{
		{"ctl", ctlDispatchSpec, true},
		{"ctl console", ctlConsoleSpec, false},
		{"ctl show", ctlShowSpec, true},
		{"ctl get", ctlGetSpec, true},
		{"ctl set", ctlSetSpec, true},
		{"ctl unset", ctlUnsetSpec, true},
		{"ctl validate", ctlValidateSpec, true},
		{"ctl diff", ctlDiffSpec, true},
		{"ctl edit", ctlEditSpec, true},
		{"ctl engine list", ctlEngineListSpec, true},
		{"ctl engine add", ctlEngineAddSpec, false},
		{"ctl engine toggle", ctlEngineToggleSpec, true},
		{"ctl engine remove", ctlEngineRemoveSpec, true},
		{"ctl endpoint list", ctlEndpointListSpec, true},
		{"ctl endpoint show", ctlEndpointShowSpec, true},
		{"ctl endpoint set", ctlEndpointSetSpec, true},
		{"ctl endpoint add", ctlEndpointAddSpec, true},
		{"ctl endpoint remove", ctlEndpointRemoveSpec, true},
		{"ctl voices", ctlVoicesSpec, true},
		{"ctl status", ctlStatusSpec, true},
		{"ctl reload", ctlReloadSpec, true},
		{"ctl backups", ctlBackupsSpec, true},
		{"ctl revert", ctlRevertSpec, true},
	}
}

func TestCompletionFlagPresentationBijection(t *testing.T) {
	seen := map[string]bool{}
	for _, fx := range completionSpecFixtures() {
		combined := addGlobalFlags(fx.spec, fx.allowConfig)
		for key := range combined {
			seen[key] = true
			p, ok := completionFlagPresentations[key]
			if !ok {
				t.Fatalf("%s: parser flag %q has no completion presentation", fx.name, key)
			}
			if strings.TrimSpace(p.description) == "" {
				t.Fatalf("%s: flag %q has empty description", fx.name, key)
			}
		}
	}
	for key := range completionFlagPresentations {
		if !seen[key] {
			t.Fatalf("completion presentation %q is not used by any ctl parser spec", key)
		}
	}

	// Every presentation kind is exercised and produces the expected shape.
	env := completionEnv{getenv: func(string) string { return "" }, euid: 1000}
	color := completionFlagValue(env, completionFlagPresentations["color"])
	if got := completionCandidateValues(color); !reflect.DeepEqual(got, []string{"always", "auto", "never"}) {
		t.Fatalf("color values = %v", got)
	}
	section := completionFlagValue(env, completionFlagPresentations["section"])
	if got := completionCandidateValues(section); !reflect.DeepEqual(got, sortedCopy(showSections)) {
		t.Fatalf("section values = %v", got)
	}
	if got := completionCandidateValues(completionFlagValue(env, completionFlagPresentations["load"])); len(got) == 0 {
		t.Fatal("load values empty")
	}
	if got := completionCandidateValues(completionFlagValue(env, completionFlagPresentations["validate"])); len(got) == 0 {
		t.Fatal("validate values empty")
	}
	if got := completionCandidateValues(completionFlagValue(env, completionFlagPresentations["kind"])); !reflect.DeepEqual(got, schema.OutputKinds()) {
		t.Fatalf("kind values = %v", got)
	}
	if !completionFlagValue(env, completionFlagPresentations["path"]).File {
		t.Fatal("path flag must request file completion")
	}

	globals := CompletionGlobalFlags(true)
	names := completionFlagNames(globals)
	if !reflect.DeepEqual(names, []string{"color", "config", "help", "json", "no-color", "quiet"}) {
		t.Fatalf("global flag names = %v", names)
	}
	for _, f := range globals {
		if f.Name == "config" && !f.GlobalConfig {
			t.Fatal("global config flag must be marked GlobalConfig")
		}
		if f.Name == "help" && f.Short != "h" {
			t.Fatalf("help short = %q", f.Short)
		}
	}
	noConfig := completionFlagNames(CompletionGlobalFlags(false))
	if reflect.DeepEqual(noConfig, names) || completionHasFlag(noConfig, "config") {
		t.Fatalf("CompletionGlobalFlags(false) = %v", noConfig)
	}

	// Local config on engine add is an engine config path, not root config.
	flags := completionFlagsFromSpec(ctlEngineAddSpec, false, env, map[string]string{"output_module": "output-module"})
	var addConfig, addOutput *complete.Flag
	for i := range flags {
		switch flags[i].Name {
		case "config":
			addConfig = &flags[i]
		case "output-module":
			addOutput = &flags[i]
		}
	}
	if addConfig == nil || addConfig.GlobalConfig || !addConfig.Value.File {
		t.Fatalf("engine add --config = %+v", addConfig)
	}
	if addOutput == nil || !reflect.DeepEqual(addOutput.Aliases, []string{"output_module"}) {
		t.Fatalf("engine add --output-module = %+v", addOutput)
	}
	for i, f := range flags {
		if f.Name == "output_module" {
			t.Fatalf("alias leaked as canonical flag: %+v", flags)
		}
		if i > 0 && flags[i-1].Name > f.Name {
			t.Fatalf("flags not sorted: %v", completionFlagNames(flags))
		}
	}
}

func completionCandidateValues(v *complete.Value) []string {
	if v == nil {
		return nil
	}
	out := make([]string, 0, len(v.Candidates))
	for _, c := range v.Candidates {
		out = append(out, c.Value)
	}
	sort.Strings(out)
	return out
}

func completionFlagNames(flags []complete.Flag) []string {
	out := make([]string, 0, len(flags))
	for _, f := range flags {
		out = append(out, f.Name)
	}
	return out
}

func completionHasFlag(names []string, want string) bool {
	for _, n := range names {
		if n == want {
			return true
		}
	}
	return false
}

func sortedCopy(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

func walkCompletionTree(n *complete.Node, path []string, fn func(path []string, n *complete.Node)) {
	cur := append(append([]string(nil), path...), n.Name)
	fn(cur, n)
	for _, c := range n.Children {
		walkCompletionTree(c, cur, fn)
	}
}

func TestCompletionTreeVerbsAndParserAcceptance(t *testing.T) {
	want := []string{
		"ctl",
		"ctl backups",
		"ctl console",
		"ctl diff",
		"ctl edit",
		"ctl endpoint",
		"ctl endpoint add",
		"ctl endpoint list",
		"ctl endpoint remove",
		"ctl endpoint set",
		"ctl endpoint show",
		"ctl engine",
		"ctl engine add",
		"ctl engine disable",
		"ctl engine enable",
		"ctl engine list",
		"ctl engine remove",
		"ctl get",
		"ctl help",
		"ctl reload",
		"ctl revert",
		"ctl set",
		"ctl show",
		"ctl status",
		"ctl unset",
		"ctl validate",
		"ctl voices",
	}
	f := newTestFixture(t)
	root := CompletionNode(f.options())
	var got []string
	walkCompletionTree(root, nil, func(path []string, _ *complete.Node) {
		got = append(got, strings.Join(path, " "))
	})
	sort.Strings(got)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("completion tree verbs = %v\nwant %v", got, want)
	}
	for _, path := range got {
		if path == "ctl version" {
			t.Fatal("nonexistent ctl version advertised")
		}
	}
	// Explicitly ensure ctl version is not offered by the walker.
	res := complete.Complete(context.Background(), root, nil, "ver")
	for _, c := range res.Candidates {
		if c.Value == "version" {
			t.Fatal("ctl version offered")
		}
	}

	// Every advertised verb/path must be accepted by the real dispatcher for
	// --help (or produce the group/root help), without touching config.
	for _, path := range want {
		fields := strings.Fields(path)
		var args []string
		if len(fields) == 1 {
			args = []string{"--help"}
		} else {
			args = append(append([]string(nil), fields[1:]...), "--help")
		}
		res := f.run(args...)
		if res.code != 0 {
			t.Fatalf("%s --help: code %d, err %q", path, res.code, res.err)
		}
		if res.err != "" {
			t.Fatalf("%s --help: stderr %q", path, res.err)
		}
		if !strings.Contains(strings.ToLower(res.out), "usage") {
			t.Fatalf("%s --help: output missing usage: %q", path, res.out)
		}
	}
}

func TestCompletionStaticGrammar(t *testing.T) {
	f := newTestFixture(t)
	root := CompletionNode(f.options())
	ctx := context.Background()

	res := complete.Complete(ctx, root, nil, "")
	top := candidateSet(res)
	for _, want := range []string{"console", "show", "get", "set", "unset", "validate", "diff", "edit", "engine", "endpoint", "voices", "status", "reload", "backups", "revert", "help"} {
		if _, ok := top[want]; !ok {
			t.Fatalf("top-level candidates missing %q: %v", want, top)
		}
	}
	if _, ok := top["version"]; ok {
		t.Fatal("ctl version must not be advertised")
	}
	if got := candidateValues(complete.Complete(ctx, root, nil, "--")); !completionHasFlag(got, "--json") || !completionHasFlag(got, "--config") || !completionHasFlag(got, "--help") {
		t.Fatalf("root flag candidates = %v", got)
	}
	// Inline file directive on root --config.
	res = complete.Complete(ctx, root, nil, "--config=")
	if len(res.Candidates) != 0 {
		t.Fatalf("unexpected file candidates: %v", res.Candidates)
	}
	if res.Directive != complete.DirectiveFile {
		t.Fatalf("--config= directive = %q", res.Directive)
	}

	// ctl console parser does not accept --config.
	console := complete.Complete(ctx, root, []string{"console"}, "--")
	if _, bad := candidateSet(console)["--config"]; bad {
		t.Fatal("console advertised --config")
	}
	if _, ok := candidateSet(console)["--help"]; !ok {
		t.Fatal("console missing --help")
	}

	// Group dispatchers inspect args[0] and reject flags before the verb.
	dead := complete.Complete(ctx, root, []string{"engine", "--json"}, "l")
	if len(dead.Candidates) != 0 {
		t.Fatalf("engine --json list candidates = %v", dead.Candidates)
	}
	dead = complete.Complete(ctx, root, []string{"engine", "--"}, "l")
	if len(dead.Candidates) != 0 {
		t.Fatalf("engine -- terminator candidates = %v", dead.Candidates)
	}
	// --help at a group is accepted and verbs still follow.
	group := candidateValues(complete.Complete(ctx, root, []string{"engine", "--help"}, "l"))
	if !reflect.DeepEqual(group, []string{"list"}) {
		t.Fatalf("engine --help l candidates = %v", group)
	}
	// Terminator after a leaf rejects flags but leaves positionals usable.
	afterTerm := complete.Complete(ctx, root, []string{"get", "--"}, "-")
	if len(afterTerm.Candidates) != 0 {
		t.Fatalf("get -- - candidates = %v", afterTerm.Candidates)
	}

	// Flag value candidates.
	if got := candidateValues(complete.Complete(ctx, root, []string{"show", "--section"}, "ser")); !reflect.DeepEqual(got, []string{"server"}) {
		t.Fatalf("--section ser = %v", got)
	}
	if got := candidateValues(complete.Complete(ctx, root, []string{"show"}, "--section=se")); !reflect.DeepEqual(got, []string{"--section=server"}) {
		t.Fatalf("--section=se = %v", got)
	}
	if got := candidateValues(complete.Complete(ctx, root, []string{"set", "--color"}, "nev")); !reflect.DeepEqual(got, []string{"never"}) {
		t.Fatalf("--color nev = %v", got)
	}
	if got := candidateValues(complete.Complete(ctx, root, []string{"endpoint", "add", "--kind"}, "al")); !reflect.DeepEqual(got, []string{"alsa"}) {
		t.Fatalf("--kind al = %v", got)
	}
	if got := candidateValues(complete.Complete(ctx, root, []string{"engine", "add", "--load"}, "la")); !reflect.DeepEqual(got, []string{"lazy"}) {
		t.Fatalf("--load la = %v", got)
	}
	if got := candidateValues(complete.Complete(ctx, root, []string{"engine", "add", "--validate"}, "st")); !reflect.DeepEqual(got, []string{"strict"}) {
		t.Fatalf("--validate st = %v", got)
	}
	for _, inline := range []struct {
		words   []string
		current string
	}{
		{[]string{"engine", "add"}, "--config="},
		{[]string{"endpoint", "add"}, "--path="},
	} {
		res := complete.Complete(ctx, root, inline.words, inline.current)
		if res.Directive != complete.DirectiveFile {
			t.Fatalf("%v %s directive = %q", inline.words, inline.current, res.Directive)
		}
	}
	// Parser alias output_module is accepted and continues the walk.
	if got := candidateValues(complete.Complete(ctx, root, []string{"engine", "add", "--output_module", "x"}, "--e")); !reflect.DeepEqual(got, []string{"--enabled"}) {
		t.Fatalf("after --output_module candidates = %v", got)
	}
	// show optional positional section.
	if got := candidateValues(complete.Complete(ctx, root, []string{"show"}, "en")); !reflect.DeepEqual(got, []string{"endpoints", "engines"}) {
		t.Fatalf("show en = %v", got)
	}
	// engine add config must not be treated as a root config for later
	// completion queries: no ctl leaf follows engine add, so verify the node.
	var engineAdd *complete.Node
	walkCompletionTree(root, nil, func(path []string, n *complete.Node) {
		if strings.Join(path, " ") == "ctl engine add" {
			engineAdd = n
		}
	})
	if engineAdd == nil {
		t.Fatal("engine add node missing")
	}
	for _, fl := range engineAdd.Flags {
		if fl.Name == "config" && fl.GlobalConfig {
			t.Fatal("engine add --config marked GlobalConfig")
		}
	}
}

func candidateSet(res complete.Result) map[string]complete.Candidate {
	out := make(map[string]complete.Candidate, len(res.Candidates))
	for _, c := range res.Candidates {
		out[c.Value] = c
	}
	return out
}

func candidateValues(res complete.Result) []string {
	out := make([]string, 0, len(res.Candidates))
	for _, c := range res.Candidates {
		out = append(out, c.Value)
	}
	sort.Strings(out)
	return out
}

func nonFlagValues(res complete.Result) []string {
	out := make([]string, 0, len(res.Candidates))
	for _, c := range res.Candidates {
		if strings.HasPrefix(c.Value, "--") {
			continue
		}
		out = append(out, c.Value)
	}
	sort.Strings(out)
	return out
}

func TestCompletionDynamicSelectorsAndValues(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()

	// Add a drop-in engine to verify get sees it and set/unset exclude it.
	dropInDir := f.paths.DropInDirs(f.rootPath)[0]
	testMkdir(t, dropInDir, 0o700)
	testWrite(t, filepath.Join(dropInDir, "dropin.toml"),
		[]byte("[[engines.engine]]\nname = \"dropin\"\n"), 0o600)

	opts := f.options()
	root := CompletionNode(opts)

	get := candidateSet(complete.Complete(ctx, root, []string{"get"}, ""))
	for _, want := range []string{
		"server.log_level",
		"defaults.engine",
		"include.output.path",
		"include.speech.path",
		"engines.engine.alpha.name",
		"engines.engine.alpha.enabled",
		"engines.engine.dropin.name",
		"endpoint.null.endpoint",
		"endpoint.null.name",
	} {
		if _, ok := get[want]; !ok {
			t.Fatalf("ctl get selector missing %q", want)
		}
	}
	if _, ok := get["engines"]; ok {
		t.Fatal("table key engines offered as selector")
	}
	if _, ok := get["engines.engine.name"]; ok {
		t.Fatal("per-stanza schema template offered as selector")
	}

	for _, verb := range []string{"set", "unset"} {
		sel := candidateSet(complete.Complete(ctx, root, []string{verb}, ""))
		for _, banned := range []string{"include.output.path", "include.speech.path", "engines.engine.alpha.name", "engines.engine.dropin.enabled"} {
			if _, ok := sel[banned]; ok {
				t.Fatalf("ctl %s offered %q", verb, banned)
			}
		}
		for _, want := range []string{"server.log_level", "engines.engine.alpha.enabled", "engines.engine.alpha.config", "endpoint.null.endpoint"} {
			if _, ok := sel[want]; !ok {
				t.Fatalf("ctl %s missing %q", verb, want)
			}
		}
	}

	edit := candidateSet(complete.Complete(ctx, root, []string{"edit"}, ""))
	for _, banned := range []string{"include.output.path", "endpoint.null.endpoint", "engines.engine.alpha.name", "engines.engine.dropin.name"} {
		if _, ok := edit[banned]; ok {
			t.Fatalf("ctl edit offered %q", banned)
		}
	}
	for _, want := range []string{"server.log_level", "include.speech.path", "engines.engine.alpha.enabled", "engines.engine.dropin.enabled"} {
		if _, ok := edit[want]; !ok {
			t.Fatalf("ctl edit missing %q", want)
		}
	}

	// Root set value directives: enum, boolean and path.
	if got := nonFlagValues(complete.Complete(ctx, root, []string{"set", "server.log_level"}, "")); !reflect.DeepEqual(got, []string{"debug", "error", "info", "warn"}) {
		t.Fatalf("log_level values = %v", got)
	}
	if got := nonFlagValues(complete.Complete(ctx, root, []string{"set", "server.sink_prewarm"}, "")); !reflect.DeepEqual(got, []string{"false", "true"}) {
		t.Fatalf("bool values = %v", got)
	}
	pathRes := complete.Complete(ctx, root, []string{"set", "server.log_file"}, "")
	if pathRes.Directive != complete.DirectiveFile {
		t.Fatalf("path selector directive = %q", pathRes.Directive)
	}
	// Unknown/invalid selector has no value candidates.
	if got := complete.Complete(ctx, root, []string{"set", "defaults.bogus"}, ""); len(nonFlagValues(got)) != 0 {
		t.Fatalf("unknown selector values = %v", got.Candidates)
	}
	// Only the active positional slot invokes its provider: completing the
	// first slot does not produce value candidates.
	first := complete.Complete(ctx, root, []string{"set"}, "server.log_level")
	if _, ok := candidateSet(first)["server.log_level"]; !ok {
		t.Fatal("selector slot did not complete")
	}
}

func TestCompletionDynamicEndpointsAndPipewireOutput(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()
	// Replace the null endpoint with a pipewire endpoint so enum keys exist.
	testWrite(t, f.outPath,
		[]byte("name = \"pipewire\"\nendpoint = \"pw\"\nformat = \"s16le\"\n"), 0o600)

	root := CompletionNode(f.options())
	show := candidateValues(complete.Complete(ctx, root, []string{"endpoint", "show"}, "p"))
	if !reflect.DeepEqual(show, []string{"pw"}) {
		t.Fatalf("endpoint show ids = %v", show)
	}
	remove := nonFlagValues(complete.Complete(ctx, root, []string{"endpoint", "remove"}, ""))
	if !reflect.DeepEqual(remove, []string{"pw"}) {
		t.Fatalf("endpoint remove ids = %v", remove)
	}
	force := candidateValues(complete.Complete(ctx, root, []string{"endpoint", "remove", "--force-default"}, ""))
	if !reflect.DeepEqual(force, []string{"pw"}) {
		t.Fatalf("--force-default ids = %v", force)
	}
	inlineForce := candidateValues(complete.Complete(ctx, root, []string{"endpoint", "remove"}, "--force-default=p"))
	if !reflect.DeepEqual(inlineForce, []string{"--force-default=pw"}) {
		t.Fatalf("--force-default=p = %v", inlineForce)
	}

	setSel := candidateSet(complete.Complete(ctx, root, []string{"endpoint", "set"}, ""))
	for _, want := range []string{
		"endpoint.pw.format",
		"endpoint.pw.name",
		"endpoint.pw.endpoint",
		"pw.format",
		"pw.name",
		"pw.endpoint",
		"pw.rate",
	} {
		if _, ok := setSel[want]; !ok {
			t.Fatalf("endpoint set selector missing %q", want)
		}
	}
	if _, ok := setSel["pw.headroom_db"]; ok {
		t.Fatal("pipewire endpoint selector unexpectedly includes alsa key")
	}
	if _, ok := setSel["endpoint.pw.period_us"]; ok {
		t.Fatal("pipewire endpoint selector unexpectedly includes alsa period_us")
	}

	// Canonical and bare selectors resolve the same enum values.
	for _, sel := range []string{"endpoint.pw.format", "pw.format"} {
		got := nonFlagValues(complete.Complete(ctx, root, []string{"endpoint", "set", sel}, ""))
		if !reflect.DeepEqual(got, []string{"f32le", "s16le"}) {
			t.Fatalf("endpoint set %s values = %v", sel, got)
		}
	}
	// Common path key returns file directive.
	fileRes := complete.Complete(ctx, root, []string{"endpoint", "set", "endpoint.pw.name"}, "")
	if fileRes.Directive == complete.DirectiveFile {
		t.Fatalf("string key unexpectedly requested file completion: %+v", fileRes)
	}
}

func TestCompletionDynamicEngineNamesAndLedger(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()
	testMkdir(t, f.paths.LedgerDir(), 0o700)
	testWrite(t, filepath.Join(f.paths.LedgerDir(), "beta.json"), []byte("{}\n"), 0o600)
	testWrite(t, filepath.Join(f.paths.LedgerDir(), "alpha.json"), []byte("{}\n"), 0o600)

	opts := f.options()
	root := CompletionNode(opts)
	want := []string{"alpha", "beta"}
	for _, words := range [][]string{
		{"engine", "enable"},
		{"engine", "disable"},
		{"engine", "remove"},
		{"engine", "add"},
		{"voices"},
	} {
		got := nonFlagValues(complete.Complete(ctx, root, words, ""))
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%v engine names = %v, want %v", words, got, want)
		}
	}

	// If the root config is invalid, engine names still come from the ledger.
	testWrite(t, f.rootPath, []byte("this is not = [valid toml\n"), 0o600)
	got := CompletionEngineNames(ctx, opts, "")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ledger-only names = %v, want %v", got, want)
	}
	// Selector provider fails closed to empty on invalid config.
	if res := complete.Complete(ctx, root, []string{"get"}, ""); len(nonFlagValues(res)) != 0 {
		t.Fatalf("selectors on invalid config = %v", res.Candidates)
	}
	// Static grammar still works on config failure.
	if flags := candidateValues(complete.Complete(ctx, root, []string{"get"}, "--j")); !reflect.DeepEqual(flags, []string{"--json"}) {
		t.Fatalf("static flags on invalid config = %v", flags)
	}
}

func TestCompletionConfigResolutionOrder(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()
	missing := filepath.Join(f.base, "missing.toml")

	// Explicit --config committed at ctl root or leaf is used.
	for _, words := range [][]string{
		{"--config", f.rootPath, "get"},
		{"get", "--config", f.rootPath},
	} {
		root := CompletionNode(f.options())
		if got := candidateValues(complete.Complete(ctx, root, words, "server.log_l")); !reflect.DeepEqual(got, []string{"server.log_level"}) {
			t.Fatalf("%v = %v", words, got)
		}
	}
	// Last applicable --config wins.
	root := CompletionNode(f.options())
	if got := candidateValues(complete.Complete(ctx, root, []string{"--config", missing, "--config", f.rootPath, "get"}, "server.log_l")); !reflect.DeepEqual(got, []string{"server.log_level"}) {
		t.Fatalf("last-wins = %v", got)
	}
	if got := complete.Complete(ctx, root, []string{"--config", f.rootPath, "--config", missing, "get"}, "server.log_l"); len(got.Candidates) != 0 {
		t.Fatalf("invalid last --config = %v", got.Candidates)
	}
	// Explicit invalid config does not fall back to the valid user root.
	if got := complete.Complete(ctx, root, []string{"--config", missing, "get"}, "server.log_l"); len(got.Candidates) != 0 {
		t.Fatalf("missing explicit fallback = %v", got.Candidates)
	}
	// Root static flags survive invalid config.
	if flags := candidateValues(complete.Complete(ctx, root, []string{"get"}, "--conf")); !reflect.DeepEqual(flags, []string{"--config"}) {
		t.Fatalf("flags on missing explicit = %v", flags)
	}

	// VOICEGO_CONFIG is the explicit fallback when no --config is committed.
	envOpts := f.options()
	baseGetenv := envOpts.Getenv
	envOpts.Getenv = func(k string) string {
		if k == "VOICEGO_CONFIG" {
			return f.rootPath
		}
		return baseGetenv(k)
	}
	envRoot := CompletionNode(envOpts)
	if got := candidateValues(complete.Complete(ctx, envRoot, []string{"get"}, "server.log_l")); !reflect.DeepEqual(got, []string{"server.log_level"}) {
		t.Fatalf("VOICEGO_CONFIG = %v", got)
	}
	// Explicit --config overrides VOICEGO_CONFIG.
	if got := complete.Complete(ctx, envRoot, []string{"--config", missing, "get"}, "server.log_l"); len(got.Candidates) != 0 {
		t.Fatalf("explicit over env = %v", got.Candidates)
	}

	// EUID 0 without explicit config yields no dynamic candidates even though
	// the user root config is present; static grammar remains.
	rootOpts := f.options()
	rootOpts.EUID = 0
	rootOpts.SetEUID = true
	rootTree := CompletionNode(rootOpts)
	if got := complete.Complete(ctx, rootTree, []string{"get"}, ""); len(nonFlagValues(got)) != 0 {
		t.Fatalf("root without explicit = %v", got.Candidates)
	}
	if got := candidateValues(complete.Complete(ctx, rootTree, []string{"get"}, "--j")); !reflect.DeepEqual(got, []string{"--json"}) {
		t.Fatalf("root static flags = %v", got)
	}
	if got := candidateValues(complete.Complete(ctx, rootTree, []string{"--config", f.rootPath, "get"}, "server.log_l")); !reflect.DeepEqual(got, []string{"server.log_level"}) {
		t.Fatalf("root explicit = %v", got)
	}
	// EUID 0 with VOICEGO_CONFIG is allowed.
	rootEnvOpts := envOpts
	rootEnvOpts.EUID = 0
	rootEnvOpts.SetEUID = true
	if got := candidateValues(complete.Complete(ctx, CompletionNode(rootEnvOpts), []string{"get"}, "server.log_l")); !reflect.DeepEqual(got, []string{"server.log_level"}) {
		t.Fatalf("root env explicit = %v", got)
	}
	// EUID 0 with no explicit and no readable user root yields none.
	noConfig := newTestFixture(t)
	if err := os.Remove(noConfig.rootPath); err != nil {
		t.Fatal(err)
	}
	if got := complete.Complete(ctx, CompletionNode(noConfig.options()), []string{"get"}, ""); len(nonFlagValues(got)) != 0 {
		t.Fatalf("no config selectors = %v", got.Candidates)
	}
}

func TestCompletionRuntimeConfigTarget(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()
	altPath := filepath.Join(f.base, "alt-voicego.toml")
	altText := strings.ReplaceAll(f.rootText, "alpha", "runtimeeng")
	testWrite(t, altPath, []byte(altText), 0o600)

	rt := f.runtimeRT(1)
	rt.ConfigPath = altPath
	if err := vgruntime.WriteRuntimeFile(f.paths.RuntimeFile(), rt); err != nil {
		t.Fatalf("WriteRuntimeFile: %v", err)
	}
	root := CompletionNode(f.options())
	got := candidateSet(complete.Complete(ctx, root, []string{"get"}, ""))
	if _, ok := got["engines.engine.runtimeeng.enabled"]; !ok {
		t.Fatalf("runtime config engine missing; selectors = %v", got)
	}
	if _, ok := got["engines.engine.alpha.enabled"]; ok {
		t.Fatalf("user config engine used despite runtime target")
	}

	// Unreadable runtime config_path falls through to user root config.
	if err := os.Remove(altPath); err != nil {
		t.Fatal(err)
	}
	got = candidateSet(complete.Complete(ctx, root, []string{"get"}, ""))
	if _, ok := got["engines.engine.alpha.enabled"]; !ok {
		t.Fatalf("fallback to user root missing; selectors = %v", got)
	}
}

func TestCompletionReadOnlyAndContext(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()
	testMkdir(t, f.paths.LedgerDir(), 0o700)
	testWrite(t, filepath.Join(f.paths.LedgerDir(), "beta.json"), []byte("{\"engine\":\"beta\"}\n"), 0o600)

	before := completionHashTree(t, f.base)
	beforeGoroutines := goruntime.NumGoroutine()
	opts := f.options()
	root := CompletionNode(opts)
	queries := [][]string{
		{"get"}, {"set"}, {"unset"}, {"edit"},
		{"engine", "enable"}, {"engine", "remove"},
		{"endpoint", "show"}, {"endpoint", "set"},
		{"voices"}, {"status"},
	}
	for i := 0; i < 12; i++ {
		for _, q := range queries {
			_ = complete.Complete(ctx, root, q, "")
		}
		_ = complete.Complete(ctx, root, []string{"set", "server.log_level"}, "")
		_ = complete.Complete(ctx, root, []string{"set", "server.log_file"}, "")
		_ = complete.Complete(ctx, root, []string{"endpoint", "set", "endpoint.null.endpoint"}, "")
	}
	after := completionHashTree(t, f.base)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("config/ledger tree changed during completion\nbefore=%v\nafter=%v", before, after)
	}
	afterGoroutines := goruntime.NumGoroutine()
	if afterGoroutines > beforeGoroutines+1 {
		t.Fatalf("goroutines grew from %d to %d during completion", beforeGoroutines, afterGoroutines)
	}

	// Canceled context yields no candidates and providers return empty.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	root = CompletionNode(opts)
	if got := complete.Complete(canceled, root, []string{"get"}, ""); len(got.Candidates) != 0 {
		t.Fatalf("canceled completion = %v", got.Candidates)
	}
	env := newCompletionEnv(opts)
	if got := env.selectorProvider(selectorGet)(canceled, complete.Call{}); len(got.Candidates) != 0 {
		t.Fatalf("canceled provider = %v", got.Candidates)
	}
	if got := env.engineNamesProvider()(canceled, complete.Call{}); len(got.Candidates) != 0 {
		t.Fatalf("canceled engine provider = %v", got.Candidates)
	}
	if got := env.endpointIDsProvider()(canceled, complete.Call{}); len(got.Candidates) != 0 {
		t.Fatalf("canceled endpoint provider = %v", got.Candidates)
	}
}

func completionHashTree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return rerr
		}
		if d.IsDir() {
			out[rel] = "dir"
			return nil
		}
		if !d.Type().IsRegular() {
			out[rel] = "other"
			return nil
		}
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		sum := sha256.Sum256(data)
		out[rel] = hex.EncodeToString(sum[:])
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return out
}
