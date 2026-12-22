package testutil

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// fileState is the metadata snapshot of one protected path entry. Contents are
// never read.
type fileState struct {
	mode    os.FileMode
	size    int64
	modTime time.Time
	link    string
}

// canary records metadata for protected paths (and their immediate children for
// directories) and reports any change. It is intentionally limited to paths a
// live production daemon does not rewrite (configuration, installed plugins,
// binaries); logs and runtime/state files are excluded.
type canary struct {
	paths []string
	snap  map[string]fileState
}

func newCanary(paths []string) *canary {
	c := &canary{paths: append([]string(nil), paths...)}
	c.snap = snapshot(c.paths)
	return c
}

func snapshot(paths []string) map[string]fileState {
	out := make(map[string]fileState)
	for _, p := range paths {
		recordTree(out, p, 1)
	}
	return out
}

func recordTree(out map[string]fileState, p string, depth int) {
	fi, err := os.Lstat(p)
	if err != nil {
		return // absent or unreadable: nothing to snapshot
	}
	st := fileState{mode: fi.Mode(), size: fi.Size(), modTime: fi.ModTime()}
	if fi.Mode()&os.ModeSymlink != 0 {
		if target, rerr := os.Readlink(p); rerr == nil {
			st.link = target
		}
	}
	out[p] = st
	if depth <= 0 || !fi.IsDir() {
		return
	}
	entries, err := os.ReadDir(p)
	if err != nil {
		return
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	for _, name := range names {
		child := filepath.Join(p, name)
		cfi, cerr := os.Lstat(child)
		if cerr != nil {
			continue
		}
		cst := fileState{mode: cfi.Mode(), size: cfi.Size(), modTime: cfi.ModTime()}
		if cfi.Mode()&os.ModeSymlink != 0 {
			if target, rerr := os.Readlink(child); rerr == nil {
				cst.link = target
			}
		}
		out[child] = cst
	}
}

// diff returns a human-readable description of every change since the snapshot.
func (c *canary) diff() []string {
	now := snapshot(c.paths)
	keys := make(map[string]struct{}, len(c.snap)+len(now))
	for k := range c.snap {
		keys[k] = struct{}{}
	}
	for k := range now {
		keys[k] = struct{}{}
	}
	ordered := make([]string, 0, len(keys))
	for k := range keys {
		ordered = append(ordered, k)
	}
	sort.Strings(ordered)
	var changes []string
	for _, p := range ordered {
		before, hadBefore := c.snap[p]
		after, hasAfter := now[p]
		switch {
		case !hadBefore && hasAfter:
			changes = append(changes, fmt.Sprintf("created %s", p))
		case hadBefore && !hasAfter:
			changes = append(changes, fmt.Sprintf("removed %s", p))
		case before != after:
			changes = append(changes, fmt.Sprintf("modified %s (mode %s->%s size %d->%d mtime %s->%s link %q->%q)",
				p, before.mode, after.mode, before.size, after.size,
				before.modTime.Format(time.RFC3339Nano), after.modTime.Format(time.RFC3339Nano),
				before.link, after.link))
		}
	}
	return changes
}

func checkCanary(t testing.TB, c *canary) {
	t.Helper()
	if c == nil {
		return
	}
	if changes := c.diff(); len(changes) > 0 {
		t.Errorf("production-path canary tripped: test modified protected paths:\n  %s",
			strings.Join(changes, "\n  "))
	}
}
