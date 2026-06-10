package pluginutil

import (
	"slices"
	"testing"
)

func TestReadInt(t *testing.T) {
	m := map[string]any{
		"int":    7,
		"int64":  int64(8),
		"int32":  int32(9),
		"uint":   uint(10),
		"uint64": uint64(11),
		"uint32": uint32(12),
		"str":    "nope",
		"flt":    1.5,
		"nil":    nil,
	}
	cases := []struct {
		key   string
		want  int
		wantK bool
	}{
		{"int", 7, true},
		{"int64", 8, true},
		{"int32", 9, true},
		{"uint", 10, true},
		{"uint64", 11, true},
		{"uint32", 12, true},
		{"str", 0, false},
		{"flt", 0, false},
		{"nil", 0, false},
		{"missing", 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.key, func(t *testing.T) {
			got, ok := ReadInt(m, tc.key)
			if ok != tc.wantK || got != tc.want {
				t.Errorf("ReadInt(%q)=(%d,%v) want (%d,%v)", tc.key, got, ok, tc.want, tc.wantK)
			}
		})
	}
}

func TestReadString(t *testing.T) {
	m := map[string]any{
		"s":   "hello",
		"i":   1,
		"nil": nil,
	}
	if v, ok := ReadString(m, "s"); !ok || v != "hello" {
		t.Errorf("ReadString s = %q,%v", v, ok)
	}
	if _, ok := ReadString(m, "i"); ok {
		t.Errorf("ReadString i should fail")
	}
	if _, ok := ReadString(m, "missing"); ok {
		t.Errorf("ReadString missing should fail")
	}
	if _, ok := ReadString(m, "nil"); ok {
		t.Errorf("ReadString nil should fail")
	}
}

func TestReadStringSlice(t *testing.T) {
	t.Run("direct-string-slice", func(t *testing.T) {
		m := map[string]any{"k": []string{"a", "b"}}
		got, ok := ReadStringSlice(m, "k")
		if !ok || !slices.Equal(got, []string{"a", "b"}) {
			t.Errorf("got=%v ok=%v", got, ok)
		}
	})
	t.Run("any-slice-homogeneous", func(t *testing.T) {
		m := map[string]any{"k": []any{"a", "b", "c"}}
		got, ok := ReadStringSlice(m, "k")
		if !ok || !slices.Equal(got, []string{"a", "b", "c"}) {
			t.Errorf("got=%v ok=%v", got, ok)
		}
	})
	t.Run("any-slice-mixed", func(t *testing.T) {
		m := map[string]any{"k": []any{"a", 2}}
		_, ok := ReadStringSlice(m, "k")
		if ok {
			t.Errorf("mixed types should fail")
		}
	})
	t.Run("missing", func(t *testing.T) {
		m := map[string]any{}
		_, ok := ReadStringSlice(m, "k")
		if ok {
			t.Errorf("missing key should fail")
		}
	})
	t.Run("wrong-type", func(t *testing.T) {
		m := map[string]any{"k": 42}
		_, ok := ReadStringSlice(m, "k")
		if ok {
			t.Errorf("non-slice should fail")
		}
	})
}
