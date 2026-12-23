// Package complete implements the pure grammar walker, protocol and shell
// scripts for voicego shell completion. It has no dependency on ctl, config
// or plugin packages: callers supply a declarative command tree whose dynamic
// providers are local, read-only closures.
package complete

import "context"

// Directive tells the shell whether native path completion is also valid.
type Directive string

const (
	// DirectiveNone means only the listed candidates are valid.
	DirectiveNone Directive = "none"
	// DirectiveFile means native shell path completion is also valid.
	DirectiveFile Directive = "file"
)

// Candidate is one completion value with an optional one-line description.
type Candidate struct {
	Value       string
	Description string
}

// Result is a set of candidates and a file-completion directive.
type Result struct {
	Directive  Directive
	Candidates []Candidate
}

// Call is the read-only context handed to a value provider. ConfigPath is
// the last applicable global --config value committed before the current
// word (empty when the provider must resolve VOICEGO_CONFIG, runtime, user
// and system config paths itself).
type Call struct {
	ConfigPath  string
	Command     []string
	Positionals []string
	Slot        int
	Flag        string
}

// Provider returns dynamic candidates for one completion slot. Providers must
// be local and read-only; errors are swallowed by the engine into empty
// candidates.
type Provider func(ctx context.Context, call Call) Result

// Value describes candidates for a flag value or positional slot.
type Value struct {
	Candidates []Candidate
	Provider   Provider
	// File requests native shell path completion at this value.
	File bool
}

// Flag describes a long option accepted at a node.
type Flag struct {
	Name         string // canonical long name without leading --
	Aliases      []string
	Short        string // single-letter alias without leading - (for -h)
	Description  string
	TakesValue   bool
	Value        *Value
	GlobalConfig bool // this flag's value is the root config path
}

// Positional describes one positional slot.
type Positional struct {
	Name        string
	Description string
	Min         int // 0 optional, 1 required
	Max         int // 1 single, -1 unbounded
	Value       Value
}

// Node is one command or grammar level. Flags are listed exactly where the
// real parser accepts them; no implicit inheritance is added by the walker.
type Node struct {
	Name             string
	Aliases          []string
	AdvertiseAliases bool
	Description      string
	Children         []*Node
	Flags            []Flag
	Positionals      []Positional
	// NoTerminator marks a dispatch node that inspects args[0] directly and
	// therefore does not accept -- before its verb (ctl engine, ctl endpoint).
	NoTerminator bool
}
