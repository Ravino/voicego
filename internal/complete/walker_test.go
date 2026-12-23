package complete

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"testing"
)

func values(r Result) []string {
	out := make([]string, 0, len(r.Candidates))
	for _, c := range r.Candidates {
		out = append(out, c.Value)
	}
	return out
}

func assertValues(t *testing.T, got Result, want ...string) {
	t.Helper()
	sort.Strings(want)
	gv := values(got)
	if len(want) == 0 && len(gv) != 0 {
		t.Fatalf("got %v, want no candidates", gv)
	}
	if len(want) > 0 && !reflect.DeepEqual(gv, want) {
		t.Fatalf("got %v, want %v", gv, want)
	}
}

func assertHas(t *testing.T, got Result, want string) {
	t.Helper()
	for _, v := range values(got) {
		if v == want {
			return
		}
	}
	t.Fatalf("got %v, want candidate %q", values(got), want)
}

func assertLacks(t *testing.T, got Result, unwanted string) {
	t.Helper()
	for _, v := range values(got) {
		if v == unwanted {
			t.Fatalf("got %v, did not want candidate %q", values(got), unwanted)
		}
	}
}

func globals(allowConfig bool) []Flag {
	flags := []Flag{
		{Name: "json", Description: "JSON output"},
		{Name: "quiet", Description: "Quiet output"},
		{Name: "color", TakesValue: true, Value: &Value{Candidates: []Candidate{{Value: "auto"}, {Value: "always"}, {Value: "never"}}}},
		{Name: "no-color"},
		{Name: "help", Short: "h"},
	}
	if allowConfig {
		flags = append(flags, Flag{Name: "config", TakesValue: true, Value: &Value{File: true}, GlobalConfig: true})
	}
	return flags
}

type capture struct {
	calls []Call
}

func testTree(calls *capture) *Node {
	record := func(res Result) Provider {
		return func(_ context.Context, call Call) Result {
			calls.calls = append(calls.calls, call)
			return res
		}
	}
	setSelector := func(_ context.Context, call Call) Result {
		calls.calls = append(calls.calls, call)
		return Result{Candidates: []Candidate{{Value: "server.log_level"}, {Value: "engines.engine.alpha"}}}
	}
	setValue := func(_ context.Context, call Call) Result {
		calls.calls = append(calls.calls, call)
		if len(call.Positionals) > 0 && call.Positionals[0] == "server.log_level" {
			return Result{Candidates: []Candidate{{Value: "debug"}, {Value: "info"}}}
		}
		return Result{Candidates: []Candidate{{Value: "value"}}}
	}
	engineAdd := &Node{
		Name:        "add",
		Description: "Add an engine",
		Flags: append(globals(false),
			Flag{Name: "load", TakesValue: true, Value: &Value{Candidates: []Candidate{{Value: "eager"}, {Value: "lazy"}}}},
			Flag{Name: "config", TakesValue: true, Value: &Value{File: true}},
			Flag{Name: "output-module", Aliases: []string{"output_module"}, TakesValue: true,
				Value: &Value{Candidates: []Candidate{{Value: "alsa"}, {Value: "null"}}}},
		),
		Positionals: []Positional{{Name: "name", Min: 1, Max: 1, Value: Value{
			Provider: record(Result{Candidates: []Candidate{{Value: "alpha"}}}),
		}}},
	}
	engineList := &Node{Name: "list", Flags: globals(true)}
	engine := &Node{
		Name:         "engine",
		NoTerminator: true,
		Flags:        []Flag{{Name: "help", Short: "h"}},
		Children:     []*Node{engineList, engineAdd},
	}
	ctlSet := &Node{
		Name: "set",
		Flags: append(globals(true),
			Flag{Name: "deep"},
			Flag{Name: "wait", TakesValue: true, Value: &Value{Provider: record(Result{Candidates: []Candidate{{Value: "done"}}})}},
		),
		Positionals: []Positional{
			{Name: "selector", Min: 1, Max: 1, Value: Value{Provider: setSelector}},
			{Name: "value", Min: 1, Max: 1, Value: Value{Provider: setValue}},
		},
	}
	ctlEndpoint := &Node{
		Name:         "endpoint",
		NoTerminator: true,
		Flags:        []Flag{{Name: "help", Short: "h"}},
		Children:     []*Node{{Name: "show", Flags: globals(true)}},
	}
	ctl := &Node{
		Name:     "ctl",
		Flags:    globals(true),
		Children: []*Node{ctlSet, engine, ctlEndpoint},
	}
	pluginRemove := &Node{Name: "remove", Aliases: []string{"uninstall"}, AdvertiseAliases: true, Flags: globals(true)}
	plugin := &Node{Name: "plugin", Flags: globals(true), Children: []*Node{pluginRemove}}
	completion := &Node{
		Name:        "completion",
		Description: "Print a shell completion script",
		Positionals: []Positional{{Name: "shell", Max: 1, Value: Value{Candidates: []Candidate{{Value: "bash"}, {Value: "fish"}, {Value: "zsh"}}}}},
	}
	return &Node{
		Name:     "voicego",
		Flags:    globals(true),
		Children: []*Node{ctl, plugin, completion},
	}
}

func TestCompleteGrammar(t *testing.T) {
	var calls capture
	tree := testTree(&calls)
	ctx := context.Background()

	assertValues(t, Complete(ctx, tree, nil, ""), "--color", "--config", "--help", "--json", "--no-color", "--quiet", "completion", "ctl", "plugin")
	assertValues(t, Complete(ctx, tree, nil, "c"), "completion", "ctl")
	assertValues(t, Complete(ctx, tree, []string{"ctl"}, ""), "--color", "--config", "--help", "--json", "--no-color", "--quiet", "endpoint", "engine", "set")
	assertValues(t, Complete(ctx, tree, []string{"ctl"}, "e"), "endpoint", "engine")
	assertValues(t, Complete(ctx, tree, []string{"ctl", "set"}, ""),
		"--color", "--config", "--deep", "--help", "--json", "--no-color", "--quiet", "--wait", "server.log_level", "engines.engine.alpha")
	assertValues(t, Complete(ctx, tree, []string{"ctl", "set"}, "-"), "--color", "--config", "--deep", "--help", "--json", "--no-color", "--quiet", "--wait")
	assertValues(t, Complete(ctx, tree, []string{"ctl", "set", "--deep"}, "-"), "--color", "--config", "--help", "--json", "--no-color", "--quiet", "--wait")
	assertValues(t, Complete(ctx, tree, []string{"ctl", "set", "--json", "--deep", "--config", "/x"}, "-"), "--color", "--help", "--no-color", "--quiet", "--wait")
	// Used root flags stay suppressed after descending into a subcommand.
	assertValues(t, Complete(ctx, tree, []string{"--json", "ctl"}, "-"), "--color", "--config", "--help", "--no-color", "--quiet")
	assertValues(t, Complete(ctx, tree, []string{"--json", "--config", "/x", "ctl"}, "-"), "--color", "--help", "--no-color", "--quiet")
	assertValues(t, Complete(ctx, tree, []string{"--json", "ctl", "engine", "list"}, "-"), "--color", "--config", "--help", "--no-color", "--quiet")
	assertValues(t, Complete(ctx, tree, []string{"ctl", "set", "server.log_level"}, ""),
		"--color", "--config", "--deep", "--help", "--json", "--no-color", "--quiet", "--wait", "debug", "info")
	assertValues(t, Complete(ctx, tree, []string{"ctl", "set", "a", "b"}, ""),
		"--color", "--config", "--deep", "--help", "--json", "--no-color", "--quiet", "--wait")
}

func TestCompleteFlagPlacement(t *testing.T) {
	var calls capture
	tree := testTree(&calls)
	ctx := context.Background()

	// Engine/endpoint groups do not accept globals between group and verb.
	assertValues(t, Complete(ctx, tree, []string{"ctl", "engine"}, "--j"))
	assertValues(t, Complete(ctx, tree, []string{"ctl", "engine"}, "--"), "--help")
	assertValues(t, Complete(ctx, tree, []string{"ctl", "engine"}, "-"), "--help")
	assertValues(t, Complete(ctx, tree, []string{"ctl", "engine", "list"}, "--j"), "--json")
	// Verb after the group resolves normally, and after verb globals are valid.
	assertValues(t, Complete(ctx, tree, []string{"ctl", "engine"}, "l"), "list")
	assertValues(t, Complete(ctx, tree, []string{"ctl", "engine", "list"}, ""),
		"--color", "--config", "--help", "--json", "--no-color", "--quiet")
	// Flags before the command are root flags, not ctl flags.
	assertValues(t, Complete(ctx, tree, []string{"ctl"}, ""), "--color", "--config", "--help", "--json", "--no-color", "--quiet", "endpoint", "engine", "set")
	// Engine add has a local --config, and no global --config.
	assertValues(t, Complete(ctx, tree, []string{"ctl", "engine", "add"}, "--c"), "--config", "--color")
}

func TestCompleteTerminator(t *testing.T) {
	var calls capture
	tree := testTree(&calls)
	ctx := context.Background()

	// A committed -- disables flags at the current level.
	assertValues(t, Complete(ctx, tree, []string{"ctl", "set", "--"}, "s"), "server.log_level")
	assertValues(t, Complete(ctx, tree, []string{"ctl", "set", "--"}, "-"))
	// The terminator does not propagate into a descended command.
	assertValues(t, Complete(ctx, tree, []string{"--", "ctl"}, "-"), "--color", "--config", "--help", "--json", "--no-color", "--quiet")
	assertValues(t, Complete(ctx, tree, nil, "--"), "--color", "--config", "--help", "--json", "--no-color", "--quiet")
	// Root still resolves children after --.
	assertValues(t, Complete(ctx, tree, []string{"--"}, "c"), "completion", "ctl")
	// Groups reject -- as a verb.
	assertValues(t, Complete(ctx, tree, []string{"ctl", "engine", "--"}, "l"))
	// A value-taking flag consumes the next word even when it is --.
	assertHas(t, Complete(ctx, tree, []string{"ctl", "set", "--wait", "--"}, "--d"), "--deep")
	// A value-taking flag consumes a dash-leading word.
	assertHas(t, Complete(ctx, tree, []string{"ctl", "set", "--wait", "-x"}, "--d"), "--deep")
	// A pending flag completes its own value when the current word arrives.
	assertValues(t, Complete(ctx, tree, []string{"ctl", "set", "--wait"}, "d"), "done")
}

func TestCompleteInlineAndAliases(t *testing.T) {
	var calls capture
	tree := testTree(&calls)
	ctx := context.Background()

	assertValues(t, Complete(ctx, tree, []string{"ctl", "engine", "add"}, "--load=e"), "--load=eager")
	assertValues(t, Complete(ctx, tree, []string{"ctl", "engine", "add"}, "--load="), "--load=eager", "--load=lazy")
	// Alias recognized on input and keeps the typed spelling for inline values.
	assertValues(t, Complete(ctx, tree, []string{"ctl", "engine", "add"}, "--output_module="), "--output_module=alsa", "--output_module=null")
	r := Complete(ctx, tree, []string{"ctl", "engine", "add", "--output_module", "alsa"}, "")
	assertHas(t, r, "--json")
	assertHas(t, r, "alpha")
	assertLacks(t, r, "--output-module")
	// -h is recognized as --help and suppresses the canonical suggestion.
	assertValues(t, Complete(ctx, tree, []string{"ctl", "set", "-h"}, "--h"))
	r = Complete(ctx, tree, []string{"ctl", "set", "-h"}, "--")
	assertHas(t, r, "--color")
	assertLacks(t, r, "--help")
	assertHas(t, Complete(ctx, tree, []string{"ctl", "set"}, "--h"), "--help")
	// Alias verbs are advertised when flagged and recognized during the walk.
	assertHas(t, Complete(ctx, tree, []string{"plugin"}, "u"), "uninstall")
	assertHas(t, Complete(ctx, tree, []string{"plugin", "uninstall"}, "--j"), "--json")
	// Unknown flags produce no suggestions.
	assertValues(t, Complete(ctx, tree, []string{"ctl", "set", "--bogus"}, ""))
	assertValues(t, Complete(ctx, tree, []string{"ctl", "set", "--bogus=1"}, ""))
	// Inline file values request file completion and return no generated values.
	r = Complete(ctx, tree, []string{"ctl", "engine", "add"}, "--config=/tmp/f")
	if r.Directive != DirectiveFile || len(r.Candidates) != 0 {
		t.Fatalf("got %+v, want file directive with no candidates", r)
	}
	// Separate-word file value.
	r = Complete(ctx, tree, []string{"ctl", "engine", "add", "--config"}, "/tmp/f")
	if r.Directive != DirectiveFile || len(r.Candidates) != 0 {
		t.Fatalf("got %+v, want file directive with no candidates", r)
	}
	// Global --config also requests file completion.
	r = Complete(ctx, tree, []string{"ctl"}, "--config=/tmp/f")
	if r.Directive != DirectiveFile {
		t.Fatalf("got %+v, want file directive", r)
	}
	// Bool inline values are accepted and unknown inline bool values dead-end.
	r = Complete(ctx, tree, []string{"ctl", "set", "--deep=true"}, "")
	assertHas(t, r, "--color")
	assertLacks(t, r, "--deep")
	assertValues(t, Complete(ctx, tree, []string{"ctl", "set", "--deep=maybe"}, ""))
}

func TestCompleteContextualConfig(t *testing.T) {
	var calls capture
	tree := testTree(&calls)
	ctx := context.Background()

	call := func(words ...string) Call {
		calls.calls = nil
		Complete(ctx, tree, words, "")
		if len(calls.calls) == 0 {
			t.Fatalf("provider not called for words %v", words)
		}
		return calls.calls[len(calls.calls)-1]
	}

	// Last root --config wins, including at ctl level.
	if got := call("--config", "/one", "ctl", "--config", "/two", "set").ConfigPath; got != "/two" {
		t.Fatalf("ConfigPath = %q, want /two", got)
	}
	if got := call("--config=/inline", "ctl", "set").ConfigPath; got != "/inline" {
		t.Fatalf("ConfigPath = %q, want /inline", got)
	}
	// ctl engine add --config is the engine config path, not the root path.
	if got := call("--config", "/root", "ctl", "engine", "add", "--config", "/engine").ConfigPath; got != "/root" {
		t.Fatalf("ConfigPath = %q, want /root", got)
	}
	if got := call("ctl", "engine", "add", "--config", "/engine").ConfigPath; got != "" {
		t.Fatalf("ConfigPath = %q, want empty", got)
	}
	// Positional slot metadata.
	c := call("ctl", "set", "server.log_level")
	if c.Slot != 1 || len(c.Positionals) != 1 || c.Positionals[0] != "server.log_level" {
		t.Fatalf("call = %+v", c)
	}
	if len(c.Command) != 2 || c.Command[0] != "ctl" || c.Command[1] != "set" {
		t.Fatalf("Command = %v", c.Command)
	}
	// Flag value call carries the canonical flag name.
	c = call("ctl", "set", "--wait")
	if c.Flag != "wait" || c.Slot != 0 {
		t.Fatalf("call = %+v", c)
	}
}

func TestCompleteProviderSafety(t *testing.T) {
	ctx := context.Background()
	panicTree := &Node{
		Name:  "root",
		Flags: []Flag{{Name: "flag"}},
		Positionals: []Positional{{Name: "x", Max: -1, Value: Value{Provider: func(context.Context, Call) Result {
			panic("boom")
		}}}},
	}
	// Panicking provider is swallowed; flags still work in other contexts.
	assertValues(t, Complete(ctx, panicTree, nil, ""), "--flag")

	bigTree := &Node{
		Name:  "root",
		Flags: []Flag{{Name: "flag"}},
		Positionals: []Positional{{Name: "x", Max: 1, Value: Value{Provider: func(context.Context, Call) Result {
			cands := make([]Candidate, 300)
			for i := range cands {
				cands[i] = Candidate{Value: fmt.Sprintf("v%03d", i)}
			}
			return Result{Candidates: cands}
		}}}},
	}
	r := Complete(ctx, bigTree, nil, "")
	if n := countPrefix(r, "v"); n != maxDynamicCandidates {
		t.Fatalf("dynamic candidates = %d, want %d", n, maxDynamicCandidates)
	}
	assertHas(t, r, "--flag")

	staticCands := make([]Candidate, 300)
	for i := range staticCands {
		staticCands[i] = Candidate{Value: fmt.Sprintf("s%03d", i)}
	}
	staticTree := &Node{
		Name:        "root",
		Positionals: []Positional{{Name: "x", Max: 1, Value: Value{Candidates: staticCands}}},
	}
	if n := countPrefix(Complete(ctx, staticTree, nil, ""), "s"); n != 300 {
		t.Fatalf("static candidates = %d, want 300", n)
	}

	// Context cancellation before and during provider calls yields no candidates.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if got := Complete(cctx, bigTree, nil, ""); len(got.Candidates) != 0 {
		t.Fatalf("canceled context returned %v", values(got))
	}
	cctx, cancel = context.WithCancel(ctx)
	tree2 := &Node{
		Name: "root",
		Positionals: []Positional{{Name: "x", Max: 1, Value: Value{Provider: func(ctx context.Context, _ Call) Result {
			cancel()
			return Result{Candidates: []Candidate{{Value: "late"}}}
		}}}},
	}
	if got := Complete(cctx, tree2, nil, ""); len(got.Candidates) != 0 {
		t.Fatalf("provider cancellation returned %v", values(got))
	}

	// Provider errors/dirty values are sanitized and dropped by the engine.
	dirty := &Node{
		Name: "root",
		Positionals: []Positional{{Name: "x", Max: -1, Value: Value{Provider: func(context.Context, Call) Result {
			return Result{Directive: DirectiveFile, Candidates: []Candidate{
				{Value: "good", Description: "line1\nline2\tbad"},
				{Value: "bad value"},
				{Value: "good", Description: "duplicate"},
			}}
		}}}},
	}
	r = Complete(ctx, dirty, nil, "")
	if r.Directive != DirectiveFile {
		t.Fatalf("directive = %q, want file", r.Directive)
	}
	if len(r.Candidates) != 1 || r.Candidates[0].Value != "good" || r.Candidates[0].Description != "line1 line2 bad" {
		t.Fatalf("candidates = %+v", r.Candidates)
	}
}

func countPrefix(r Result, prefix string) int {
	n := 0
	for _, c := range r.Candidates {
		if len(c.Value) >= len(prefix) && c.Value[:len(prefix)] == prefix {
			n++
		}
	}
	return n
}

func TestCompleteDeterministic(t *testing.T) {
	var calls capture
	tree := testTree(&calls)
	ctx := context.Background()
	words := []string{"ctl", "set", "server.log_level"}
	first := Complete(ctx, tree, words, "")
	for i := 0; i < 5; i++ {
		got := Complete(ctx, tree, words, "")
		if !reflect.DeepEqual(got, first) {
			t.Fatalf("run %d = %+v, first = %+v", i, got, first)
		}
	}
}
