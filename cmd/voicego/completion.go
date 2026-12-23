package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"voicego/internal/complete"
	"voicego/internal/ctl"
)

const completionTimeout = 250 * time.Millisecond

// completionNodeBuilder constructs a registered custom command's completion
// node. Commands register both a handler and (optionally) a node in init().
type completionNodeBuilder func(ctl.Options) *complete.Node

var completionNodeBuilders = map[string]completionNodeBuilder{}

// registerCompletionNode installs a completion builder for a custom command.
func registerCompletionNode(name string, build completionNodeBuilder) {
	if name == "" || build == nil {
		return
	}
	completionNodeBuilders[name] = build
}

func completionCommandNode() *complete.Node {
	shells := complete.Shells()
	cands := make([]complete.Candidate, 0, len(shells))
	for _, sh := range shells {
		cands = append(cands, complete.Candidate{Value: sh})
	}
	return &complete.Node{
		Name:         "completion",
		Description:  "Print a shell completion script",
		Flags:        []complete.Flag{{Name: "help", Short: "h", Description: "Show help"}},
		NoTerminator: true,
		Positionals: []complete.Positional{{
			Name:        "shell",
			Description: "Target shell: bash, zsh or fish",
			Min:         1,
			Max:         1,
			Value:       complete.Value{Candidates: cands},
		}},
	}
}

func completionRoot(opts ctl.Options) *complete.Node {
	root := &complete.Node{
		Name:        "voicego",
		Description: "Control voicego configuration, plugins and daemon",
		Flags:       ctl.CompletionGlobalFlags(true),
		Children: []*complete.Node{
			ctl.CompletionNode(opts),
		},
	}
	builtins := map[string]bool{
		"ctl": true, "completion": true, "version": true, "help": true,
	}
	names := map[string]struct{}{}
	for name := range customCommands {
		if !builtins[name] {
			names[name] = struct{}{}
		}
	}
	for name := range completionNodeBuilders {
		if !builtins[name] {
			names[name] = struct{}{}
		}
	}
	ordered := make([]string, 0, len(names))
	for name := range names {
		ordered = append(ordered, name)
	}
	sort.Strings(ordered)
	for _, name := range ordered {
		if build, ok := completionNodeBuilders[name]; ok && build != nil {
			root.Children = append(root.Children, build(opts))
			continue
		}
		root.Children = append(root.Children, &complete.Node{
			Name:        name,
			Description: "voicego command",
		})
	}
	root.Children = append(root.Children,
		completionCommandNode(),
		&complete.Node{Name: "version", Description: "Print version"},
		&complete.Node{Name: "help", Description: "Show this help"},
	)
	return root
}

func runCompletion(_ context.Context, args []string, opts ctl.Options) int {
	if opts.Out == nil {
		opts.Out = os.Stdout
	}
	if opts.Err == nil {
		opts.Err = os.Stderr
	}
	for _, a := range args {
		if a == "-h" || a == "--help" {
			writeCompletionUsage(opts.Out)
			return 0
		}
	}
	shells := make([]string, 0)
	for _, a := range args {
		if strings.HasPrefix(a, "-") && a != "-" {
			return completionUsageError(opts, "unknown flag %q", a)
		}
		shells = append(shells, a)
	}
	if len(shells) == 0 {
		return completionUsageError(opts, "missing shell argument (want bash, zsh or fish)")
	}
	if len(shells) > 1 {
		return completionUsageError(opts, "unexpected argument %q (want exactly one shell: bash, zsh or fish)", shells[1])
	}
	shell := shells[0]
	if !validCompletionShell(shell) {
		return completionUsageError(opts, "unknown shell %q (want bash, zsh or fish)", shell)
	}
	script, ok := complete.Script(shell)
	if !ok {
		return completionUsageError(opts, "unknown shell %q (want bash, zsh or fish)", shell)
	}
	if _, err := io.WriteString(opts.Out, script); err != nil {
		fmt.Fprintf(opts.Err, "error: write completion script: %v\n", err)
		return 1
	}
	return 0
}

func validCompletionShell(shell string) bool {
	for _, sh := range complete.Shells() {
		if sh == shell {
			return true
		}
	}
	return false
}

func completionUsageError(opts ctl.Options, format string, args ...any) int {
	fmt.Fprintf(opts.Err, "error: %s\n", fmt.Sprintf(format, args...))
	fmt.Fprintln(opts.Err, "usage: voicego completion bash|zsh|fish")
	return 2
}

func writeCompletionUsage(w io.Writer) {
	fmt.Fprint(w, `Usage: voicego completion <shell>

Print the shell completion script for voicego to stdout.

Shells:
  bash
  zsh
  fish

Examples:
  source <(voicego completion bash)
  eval "$(voicego completion zsh)"
  voicego completion fish | source

Persistent installation:
  bash: ~/.local/share/bash-completion/completions/voicego
  zsh:  save the output as _voicego in a directory on $fpath
  fish: ~/.config/fish/completions/voicego.fish

Run 'voicego help' for the command list.
`)
}

// parseCompleteArgs validates the hidden protocol invocation:
//
//	--shell=<bash|zsh|fish> --current=<prefix> -- <word>...
//
// Protocol options require the inline '=' form and end at the mandatory '--'.
func parseCompleteArgs(args []string) (shell, current string, words []string, err error) {
	var haveShell, haveCurrent, haveSep bool
	i := 0
	for ; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			haveSep = true
			i++
			break
		}
		switch {
		case strings.HasPrefix(a, "--shell="):
			if haveShell {
				return "", "", nil, errors.New("duplicate --shell option")
			}
			shell = strings.TrimPrefix(a, "--shell=")
			haveShell = true
		case strings.HasPrefix(a, "--current="):
			if haveCurrent {
				return "", "", nil, errors.New("duplicate --current option")
			}
			current = strings.TrimPrefix(a, "--current=")
			haveCurrent = true
		default:
			return "", "", nil, fmt.Errorf("invalid protocol option %q", a)
		}
	}
	if !haveSep {
		return "", "", nil, errors.New("missing -- separator")
	}
	if !haveShell {
		return "", "", nil, errors.New("missing --shell option")
	}
	if !haveCurrent {
		return "", "", nil, errors.New("missing --current option")
	}
	if !validCompletionShell(shell) {
		return "", "", nil, fmt.Errorf("unknown shell %q (want bash, zsh or fish)", shell)
	}
	words = append([]string(nil), args[i:]...)
	return shell, current, words, nil
}

func safeComplete(ctx context.Context, opts ctl.Options, words []string, current string) (res complete.Result) {
	res = complete.Result{Directive: complete.DirectiveNone}
	defer func() {
		if recover() != nil {
			res = complete.Result{Directive: complete.DirectiveNone}
		}
	}()
	if ctx == nil {
		ctx = context.Background()
	}
	cctx, cancel := context.WithTimeout(ctx, completionTimeout)
	defer cancel()
	root := completionRoot(opts)
	res = complete.Complete(cctx, root, words, current)
	return res
}

func runHiddenComplete(ctx context.Context, args []string, opts ctl.Options) int {
	if opts.Out == nil {
		opts.Out = os.Stdout
	}
	if opts.Err == nil {
		opts.Err = os.Stderr
	}
	_, current, words, err := parseCompleteArgs(args)
	if err != nil {
		fmt.Fprintf(opts.Err, "error: invalid completion request: %v\n", err)
		return 2
	}
	res := safeComplete(ctx, opts, words, current)
	// A valid invocation always exits 0 and emits a protocol response, even
	// when generation failed or the output stream closed.
	_ = complete.Encode(opts.Out, res)
	return 0
}
