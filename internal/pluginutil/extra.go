// Package pluginutil holds tiny helpers shared between plugin packages
// where duplication would otherwise creep in. It is INTERNAL to voicego
// and not part of any stability surface; plugins outside the voicego
// tree must vendor what they need.
//
// Phase 2A established the alsa sink's extraConfig parsing pattern;
// Phase 2B's jack2 sink lifts the integer-reading helper here rather
// than copy it. Add helpers only when at least two plugins need them.
package pluginutil

// ReadInt extracts an integer value from an OutputConfig.Extra-style
// map[string]any. TOML decodes integer literals to int64 (via
// BurntSushi/toml); test code may construct plain int. Floats are
// deliberately not accepted — sink schemas are integer-only.
//
// Returns (0, false) when the key is absent, present-but-nil, or holds
// a non-integer type.
func ReadInt(m map[string]any, key string) (int, bool) {
	v, ok := m[key]
	if !ok {
		return 0, false
	}
	switch t := v.(type) {
	case int:
		return t, true
	case int64:
		return int(t), true
	case int32:
		return int(t), true
	case uint:
		return int(t), true
	case uint64:
		return int(t), true
	case uint32:
		return int(t), true
	}
	return 0, false
}

// ReadString extracts a string value from an OutputConfig.Extra-style
// map[string]any. Returns ("", false) when the key is absent or holds
// a non-string type.
func ReadString(m map[string]any, key string) (string, bool) {
	v, ok := m[key]
	if !ok {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}

// ReadStringSlice extracts a []string value from an OutputConfig.Extra-
// style map[string]any. Accepts either []string directly OR []any whose
// elements are all strings (TOML arrays decode to []any when the value
// type is mixed; even homogeneous string arrays land as []any with the
// BurntSushi decoder when the destination is map[string]any). Returns
// (nil, false) on type mismatch or when the key is absent.
func ReadStringSlice(m map[string]any, key string) ([]string, bool) {
	v, ok := m[key]
	if !ok {
		return nil, false
	}
	switch t := v.(type) {
	case []string:
		out := make([]string, len(t))
		copy(out, t)
		return out, true
	case []any:
		out := make([]string, 0, len(t))
		for _, elem := range t {
			s, ok := elem.(string)
			if !ok {
				return nil, false
			}
			out = append(out, s)
		}
		return out, true
	}
	return nil, false
}
