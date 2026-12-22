package tomlspan

import (
	"fmt"
	"reflect"
	"sort"

	"github.com/BurntSushi/toml"
)

// DecodeMap decodes TOML bytes into a generic map using the canonical
// BurntSushi decoder.
func DecodeMap(data []byte) (map[string]any, error) {
	var m map[string]any
	if _, err := toml.Decode(string(data), &m); err != nil {
		return nil, err
	}
	if m == nil {
		m = map[string]any{}
	}
	return m, nil
}

// ChangeKind classifies a semantic leaf change.
type ChangeKind string

const (
	ChangeAdded   ChangeKind = "added"
	ChangeRemoved ChangeKind = "removed"
	ChangeChanged ChangeKind = "changed"
)

// SemanticChange is one leaf-level difference between two decoded documents.
// Path uses dotted keys (quote-aware) with [index] suffix for array elements,
// e.g. engines.engine[0].load.
type SemanticChange struct {
	Path string
	Kind ChangeKind
	Old  any
	New  any
}

// SemanticDiff computes the canonical leaf diff between two TOML documents.
func SemanticDiff(original, candidate []byte) ([]SemanticChange, error) {
	before, err := DecodeMap(original)
	if err != nil {
		return nil, fmt.Errorf("decode original: %w", err)
	}
	after, err := DecodeMap(candidate)
	if err != nil {
		return nil, fmt.Errorf("decode candidate: %w", err)
	}
	return DiffMaps(before, after), nil
}

// DiffMaps computes the canonical leaf diff between two decoded maps.
func DiffMaps(before, after map[string]any) []SemanticChange {
	flatBefore := make(map[string]any)
	flatAfter := make(map[string]any)
	flattenValue("", before, flatBefore)
	flattenValue("", after, flatAfter)
	seen := make(map[string]struct{}, len(flatBefore)+len(flatAfter))
	for k := range flatBefore {
		seen[k] = struct{}{}
	}
	for k := range flatAfter {
		seen[k] = struct{}{}
	}
	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []SemanticChange
	for _, k := range keys {
		oldV, hadOld := flatBefore[k]
		newV, hasNew := flatAfter[k]
		switch {
		case hadOld && !hasNew:
			out = append(out, SemanticChange{Path: k, Kind: ChangeRemoved, Old: oldV})
		case !hadOld && hasNew:
			out = append(out, SemanticChange{Path: k, Kind: ChangeAdded, New: newV})
		case !reflect.DeepEqual(oldV, newV):
			out = append(out, SemanticChange{Path: k, Kind: ChangeChanged, Old: oldV, New: newV})
		}
	}
	return out
}

func flattenValue(prefix string, v any, out map[string]any) {
	switch x := v.(type) {
	case map[string]any:
		if len(x) == 0 {
			out[prefix] = map[string]any{}
			return
		}
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			child := k
			if prefix != "" {
				child = prefix + "." + FormatKey(k)
			} else {
				child = FormatKey(k)
			}
			flattenValue(child, x[k], out)
		}
	case []map[string]any:
		if len(x) == 0 {
			out[prefix] = x
			return
		}
		for i, e := range x {
			flattenValue(fmt.Sprintf("%s[%d]", prefix, i), e, out)
		}
	case []any:
		if len(x) == 0 || !containsMap(x) {
			out[prefix] = x
			return
		}
		for i, e := range x {
			flattenValue(fmt.Sprintf("%s[%d]", prefix, i), e, out)
		}
	default:
		out[prefix] = v
	}
}

func containsMap(xs []any) bool {
	for _, e := range xs {
		switch e.(type) {
		case map[string]any, []map[string]any:
			return true
		}
	}
	return false
}

// VerifySemantics performs the mandatory round-trip proof: the computed
// semantic diff between original and candidate must equal intended (same
// paths, same kinds, and where intended.New is non-nil the same new value).
// Any decode error or mismatch is returned as an error.
func VerifySemantics(original, candidate []byte, intended []SemanticChange) error {
	diff, err := SemanticDiff(original, candidate)
	if err != nil {
		return fmt.Errorf("round-trip proof: %w", err)
	}
	want := append([]SemanticChange(nil), intended...)
	sortChanges(want)
	if len(diff) != len(want) {
		return fmt.Errorf("round-trip proof failed: semantic diff has %d change(s), intended %d: %s",
			len(diff), len(want), describeChanges(diff))
	}
	for i := range want {
		got, exp := diff[i], want[i]
		if got.Path != exp.Path || got.Kind != exp.Kind {
			return fmt.Errorf("round-trip proof failed: change %d is %s %s, intended %s %s",
				i, got.Kind, got.Path, exp.Kind, exp.Path)
		}
		if exp.New != nil && !reflect.DeepEqual(got.New, exp.New) {
			return fmt.Errorf("round-trip proof failed: %s %s new value %#v, intended %#v",
				got.Kind, got.Path, got.New, exp.New)
		}
	}
	return nil
}

func sortChanges(cs []SemanticChange) {
	sort.Slice(cs, func(i, j int) bool {
		if cs[i].Path != cs[j].Path {
			return cs[i].Path < cs[j].Path
		}
		return cs[i].Kind < cs[j].Kind
	})
}

func describeChanges(cs []SemanticChange) string {
	if len(cs) == 0 {
		return "(none)"
	}
	s := ""
	for i, c := range cs {
		if i > 0 {
			s += ", "
		}
		s += string(c.Kind) + " " + c.Path
	}
	return s
}

// EqualMaps reports whether two decoded TOML maps are semantically equal.
func EqualMaps(a, b map[string]any) bool { return reflect.DeepEqual(a, b) }
