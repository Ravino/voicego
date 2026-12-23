package complete

import (
	"context"
	"strings"
)

// Complete walks the committed words against root and returns the candidates
// for current. It never panics on malformed provider output: provider panics,
// failures and context cancellation all collapse to empty candidates.
func Complete(ctx context.Context, root *Node, words []string, current string) Result {
	if ctx == nil {
		ctx = context.Background()
	}
	if root == nil || ctx.Err() != nil {
		return Result{Directive: DirectiveNone}
	}

	st := &walkState{
		node: root,
		used: map[string]bool{},
	}
	for _, w := range words {
		st.consume(w)
	}
	return st.complete(ctx, current)
}

type walkState struct {
	node    *Node
	cmdPath []string
	pos     []string
	used    map[string]bool
	pending *Flag
	termin  bool
	config  string // last applicable global --config value
	dead    bool
}

func (st *walkState) consume(w string) {
	if st.pending != nil {
		if st.pending.GlobalConfig {
			st.config = w
		}
		st.pending = nil
		return
	}
	if st.termin {
		st.consumePositional(w)
		return
	}
	if w == "--" {
		if st.node.NoTerminator {
			st.dead = true
			return
		}
		st.termin = true
		return
	}
	if w != "" && w != "-" && strings.HasPrefix(w, "-") {
		st.consumeFlag(w)
		return
	}
	st.consumePositional(w)
}

func (st *walkState) consumeFlag(w string) {
	if w == "-h" {
		w = "--help"
	}
	if !strings.HasPrefix(w, "--") {
		st.dead = true
		return
	}
	name := strings.TrimPrefix(w, "--")
	inline := ""
	hasInline := false
	if idx := strings.IndexByte(name, '='); idx >= 0 {
		inline = name[idx+1:]
		name = name[:idx]
		hasInline = true
	}
	f := st.lookupFlag(name)
	if f == nil {
		st.dead = true
		return
	}
	st.used[f.Name] = true
	if f.TakesValue {
		if !hasInline {
			st.pending = f
			return
		}
		if f.GlobalConfig {
			st.config = inline
		}
		return
	}
	if hasInline {
		switch strings.ToLower(inline) {
		case "true", "1", "yes", "false", "0", "no":
		default:
			st.dead = true
		}
	}
}

func (st *walkState) lookupFlag(name string) *Flag {
	for i := range st.node.Flags {
		f := &st.node.Flags[i]
		if f.Name == name {
			return f
		}
		for _, a := range f.Aliases {
			if a == name {
				return f
			}
		}
	}
	return nil
}

func (st *walkState) lookupChild(name string) *Node {
	for _, c := range st.node.Children {
		if c.Name == name {
			return c
		}
		for _, a := range c.Aliases {
			if a == name {
				return c
			}
		}
	}
	return nil
}

func (st *walkState) descend(child *Node) {
	st.node = child
	st.cmdPath = append(st.cmdPath, child.Name)
	st.pos = nil
	st.termin = false
}

func (st *walkState) consumePositional(w string) {
	if len(st.node.Children) > 0 {
		if child := st.lookupChild(w); child != nil {
			st.descend(child)
			return
		}
		if len(st.node.Positionals) == 0 {
			st.dead = true
			return
		}
	}
	st.pos = append(st.pos, w)
}

func (st *walkState) complete(ctx context.Context, current string) Result {
	if st.dead {
		return Result{Directive: DirectiveNone}
	}

	// A committed value-taking flag consumes the current word even when it
	// looks like a flag or the terminator.
	if st.pending != nil {
		return st.completeValue(ctx, st.pending.Value, current, "", 0, st.pending.Name)
	}

	// Inline --flag=value on the current word returns full --flag=value tokens.
	if !st.termin && strings.HasPrefix(current, "--") {
		if idx := strings.IndexByte(current, '='); idx >= 0 {
			name := current[2:idx]
			f := st.lookupFlag(name)
			if f == nil || !f.TakesValue {
				return Result{Directive: DirectiveNone}
			}
			return st.completeValue(ctx, f.Value, current[idx+1:], current[:idx+1], 0, f.Name)
		}
	}

	var raw []Candidate
	directive := DirectiveNone
	dash := !st.termin && strings.HasPrefix(current, "-")

	// Command children are still resolved after -- at dispatch nodes.
	if len(st.node.Children) > 0 {
		for _, c := range st.node.Children {
			raw = append(raw, Candidate{Value: c.Name, Description: c.Description})
			if c.AdvertiseAliases {
				for _, a := range c.Aliases {
					raw = append(raw, Candidate{Value: a, Description: c.Description})
				}
			}
		}
	}

	// Positionals, unless the current word is flag-like or arity is exhausted.
	if !dash && len(st.node.Positionals) > 0 {
		if slot, p := positionalAt(st.node, len(st.pos)); p != nil {
			res := st.completeValue(ctx, &p.Value, current, "", slot, "")
			raw = append(raw, res.Candidates...)
			if res.Directive == DirectiveFile {
				directive = DirectiveFile
			}
		}
	}

	// Flags accepted at this node, suppressed once used.
	if !st.termin {
		for i := range st.node.Flags {
			f := &st.node.Flags[i]
			if st.used[f.Name] {
				continue
			}
			raw = append(raw, Candidate{Value: "--" + f.Name, Description: f.Description})
		}
	}

	return Result{Directive: directive, Candidates: finalize(raw, current)}
}

// completeValue completes a flag or positional value. tokenPrefix is set for
// inline --flag=value completion; prefix is the part to match against for
// filtering (the value part for inline values).
func (st *walkState) completeValue(ctx context.Context, v *Value, prefix, tokenPrefix string, slot int, flag string) Result {
	if v == nil {
		return Result{Directive: DirectiveNone}
	}
	directive := DirectiveNone
	if v.File {
		directive = DirectiveFile
	}
	raw := make([]Candidate, 0, len(v.Candidates))
	for _, c := range v.Candidates {
		raw = append(raw, Candidate{Value: tokenPrefix + c.Value, Description: c.Description})
	}
	if v.Provider != nil {
		call := Call{
			ConfigPath:  st.config,
			Command:     append([]string(nil), st.cmdPath...),
			Positionals: append([]string(nil), st.pos...),
			Slot:        slot,
			Flag:        flag,
		}
		res := invokeProvider(ctx, v.Provider, call)
		if res.Directive == DirectiveFile {
			directive = DirectiveFile
		}
		for _, c := range res.Candidates {
			raw = append(raw, Candidate{Value: tokenPrefix + c.Value, Description: c.Description})
		}
	}
	return Result{Directive: directive, Candidates: finalize(raw, tokenPrefix+prefix)}
}

// positionalAt returns the positional definition covering posCount committed
// positional words, or nil when arity is exhausted.
func positionalAt(node *Node, posCount int) (int, *Positional) {
	remaining := posCount
	for i := range node.Positionals {
		p := &node.Positionals[i]
		max := p.Max
		if max == 0 {
			max = 1
		}
		if max < 0 {
			return i, p
		}
		if remaining < max {
			return i, p
		}
		remaining -= max
	}
	return 0, nil
}

// invokeProvider runs a provider with panic containment and a dynamic
// candidate cap. Any panic, cancellation or nil result becomes empty.
func invokeProvider(ctx context.Context, p Provider, call Call) (res Result) {
	if ctx.Err() != nil {
		return Result{}
	}
	defer func() {
		if recover() != nil {
			res = Result{}
		}
	}()
	res = p(ctx, call)
	if ctx.Err() != nil {
		return Result{}
	}
	if res.Directive != DirectiveFile {
		res.Directive = DirectiveNone
	}
	if len(res.Candidates) > maxDynamicCandidates {
		res.Candidates = res.Candidates[:maxDynamicCandidates]
	}
	return res
}
