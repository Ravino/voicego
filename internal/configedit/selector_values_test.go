package configedit

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"voicego/internal/config/schema"
	enginehost "voicego/internal/plugin"
)

func TestParseSelectorGrammar(t *testing.T) {
	cases := []struct {
		raw    string
		segs   []string
		quoted []bool
	}{
		{"server", []string{"server"}, []bool{false}},
		{"server.log_level", []string{"server", "log_level"}, []bool{false, false}},
		{`engine.alpha."x.y"`, []string{"engine", "alpha", "x.y"}, []bool{false, false, true}},
		{`engine."alpha"."quoted \"key\""`, []string{"engine", "alpha", `quoted "key"`}, []bool{false, true, true}},
		{`"a.b".c`, []string{"a.b", "c"}, []bool{true, false}},
	}
	for _, tc := range cases {
		sel, err := ParseSelector(tc.raw)
		if err != nil {
			t.Errorf("ParseSelector(%q): %v", tc.raw, err)
			continue
		}
		if !reflect.DeepEqual(sel.Segments, tc.segs) {
			t.Errorf("%q segments = %#v, want %#v", tc.raw, sel.Segments, tc.segs)
		}
		if !reflect.DeepEqual(sel.Quoted, tc.quoted) {
			t.Errorf("%q quoted = %#v, want %#v", tc.raw, sel.Quoted, tc.quoted)
		}
		if sel.Raw != tc.raw {
			t.Errorf("Raw = %q, want %q", sel.Raw, tc.raw)
		}
	}

	bad := []string{
		"", "   ", ".server", "server.", "server..log", `engine."unterminated`,
		`engine.a b`, `engine.a"b`, "engine.ключ", `engine."bad\x"`,
	}
	for _, raw := range bad {
		_, err := ParseSelector(raw)
		if err == nil {
			t.Errorf("ParseSelector(%q) unexpectedly succeeded", raw)
			continue
		}
		wantExit(t, err, ExitValidation)
	}
}

func TestCoerceForKindAndValues(t *testing.T) {
	lo, hi := int64(-5), int64(10)
	one, hundred := int64(1), int64(100)

	if c, err := coerceForKind("hello", schema.KindString, nil, nil, nil); err != nil || c.Raw != `"hello"` {
		t.Errorf("string: %+v, %v", c, err)
	}
	if c, err := coerceForKind("abc", schema.KindPath, nil, nil, nil); err != nil || c.Raw != `"abc"` {
		t.Errorf("path: %+v, %v", c, err)
	}
	if c, err := coerceForKind("debug", schema.KindEnum, []string{"debug", "info"}, nil, nil); err != nil || c.Raw != `"debug"` {
		t.Errorf("enum: %+v, %v", c, err)
	}
	if _, err := coerceForKind("trace", schema.KindEnum, []string{"debug", "info"}, nil, nil); err == nil {
		t.Error("enum out of set accepted")
	}
	if _, err := coerceForKind(1, schema.KindEnum, []string{"1"}, nil, nil); err == nil {
		t.Error("non-string enum accepted")
	}

	if c, err := coerceForKind("10", schema.KindInteger, nil, &lo, &hi); err != nil || c.Go != int64(10) || c.Raw != "10" {
		t.Errorf("integer string: %+v, %v", c, err)
	}
	if c, err := coerceForKind(json.Number("7"), schema.KindInteger, nil, &lo, &hi); err != nil || c.Go != int64(7) {
		t.Errorf("json number: %+v, %v", c, err)
	}
	if _, err := coerceForKind(float64(1.5), schema.KindInteger, nil, nil, nil); err == nil {
		t.Error("fractional float accepted as integer")
	}
	if _, err := coerceForKind(11, schema.KindInteger, nil, &lo, &hi); err == nil {
		t.Error("integer above max accepted")
	}
	if _, err := coerceForKind(-6, schema.KindInteger, nil, &lo, &hi); err == nil {
		t.Error("integer below min accepted")
	}
	if _, err := coerceForKind("-", schema.KindInteger, nil, nil, nil); err == nil {
		t.Error("invalid integer string accepted")
	}

	if c, err := coerceForKind("1.5", schema.KindNumber, nil, &one, &hundred); err != nil || c.Go != 1.5 {
		t.Errorf("number: %+v, %v", c, err)
	}
	if _, err := coerceForKind("NaN", schema.KindNumber, nil, nil, nil); err == nil {
		t.Error("NaN accepted")
	}
	if _, err := coerceForKind("Inf", schema.KindNumber, nil, nil, nil); err == nil {
		t.Error("Inf accepted")
	}
	if _, err := coerceForKind(0.5, schema.KindNumber, nil, &one, &hundred); err == nil {
		t.Error("number below min accepted")
	}

	if c, err := coerceForKind(true, schema.KindBoolean, nil, nil, nil); err != nil || c.Raw != "true" {
		t.Errorf("bool: %+v, %v", c, err)
	}
	if c, err := coerceForKind("FALSE", schema.KindBoolean, nil, nil, nil); err != nil || c.Go != false {
		t.Errorf("bool string: %+v, %v", c, err)
	}
	if _, err := coerceForKind("yes", schema.KindBoolean, nil, nil, nil); err == nil {
		t.Error("invalid bool accepted")
	}

	if c, err := coerceForKind("a, b, c", schema.KindStringList, nil, nil, nil); err != nil {
		t.Fatalf("string list csv: %+v, %v", c, err)
	} else if c.Raw != `["a", "b", "c"]` {
		t.Errorf("string list raw = %q", c.Raw)
	}
	if c, err := coerceForKind(`["x", "y"]`, schema.KindStringList, nil, nil, nil); err != nil || c.Raw != `["x", "y"]` {
		t.Errorf("string list toml: %+v, %v", c, err)
	}
	if _, err := coerceForKind([]any{"a", 1}, schema.KindStringList, nil, nil, nil); err == nil {
		t.Error("mixed list accepted")
	}
	if _, err := coerceForKind([]string{"a", "b"}, schema.KindString, nil, nil, nil); err == nil {
		t.Error("list accepted as string")
	}

	dlo, dhi := int64(0), int64(time.Hour)
	if c, err := coerceForKind("5s", schema.KindDuration, nil, &dlo, &dhi); err != nil || c.Raw != `"5s"` {
		t.Errorf("duration: %+v, %v", c, err)
	}
	if c, err := coerceForKind(5*time.Second, schema.KindDuration, nil, &dlo, &dhi); err != nil || c.Raw != `"5s"` {
		t.Errorf("duration value: %+v, %v", c, err)
	}
	if _, err := coerceForKind("2h", schema.KindDuration, nil, &dlo, &dhi); err == nil {
		t.Error("duration above max accepted")
	}
	if _, err := coerceForKind("nope", schema.KindDuration, nil, nil, nil); err == nil {
		t.Error("invalid duration accepted")
	}
	if _, err := coerceForKind(map[string]any{}, schema.KindTable, nil, nil, nil); err == nil {
		t.Error("table accepted by scalar coercion")
	}
	if _, err := coerceForKind(nil, schema.KindString, nil, nil, nil); err == nil {
		t.Error("nil accepted")
	}
}

func TestCoerceGenericAndPluginFields(t *testing.T) {
	// New key type inference.
	if c, err := coerceGeneric("x", nil, false); err != nil || c.Raw != `"x"` {
		t.Errorf("infer string: %+v %v", c, err)
	}
	if c, err := coerceGeneric(12, nil, false); err != nil || c.Go != int64(12) {
		t.Errorf("infer int: %+v %v", c, err)
	}
	if c, err := coerceGeneric([]string{"a", "b"}, nil, false); err != nil || c.Raw != `["a", "b"]` {
		t.Errorf("infer list: %+v %v", c, err)
	}
	if c, err := coerceGeneric(map[string]string{"k": "v"}, nil, false); err != nil || !strings.Contains(c.Raw, `k = "v"`) {
		t.Errorf("infer table: %+v %v", c, err)
	}
	if _, err := coerceGeneric(struct{}{}, nil, false); err == nil {
		t.Error("unsupported new value accepted")
	}
	// Existing key catches type mismatches.
	if _, err := coerceGeneric(5, "old", true); err == nil {
		t.Error("string old accepted int")
	}
	if _, err := coerceGeneric("five", int64(1), true); err == nil {
		t.Error("int old accepted string")
	}
	if c, err := coerceGeneric("9", int64(1), true); err != nil || c.Go != int64(9) {
		t.Errorf("existing int: %+v %v", c, err)
	}
	if _, err := coerceGeneric([]int{1, 2}, []any{int64(1)}, true); err == nil {
		t.Error("non-interface list accepted")
	}
	if c, err := coerceGeneric([]any{"2", "3"}, []any{int64(1), int64(2)}, true); err != nil || !strings.Contains(c.Raw, "2") {
		t.Errorf("existing numeric array: %+v %v", c, err)
	}

	fields := []enginehost.PluginConfigField{
		{Key: "voice", Type: "string", Pattern: `[a-z]+-[a-z]+`},
		{Key: "rate", Type: "integer", Min: json.RawMessage("10"), Max: json.RawMessage("100")},
		{Key: "mode", Type: "string", Enum: json.RawMessage(`["fast","accurate"]`)},
		{Key: "gain", Type: "number", Min: json.RawMessage("0.0"), Max: json.RawMessage("2.0")},
		{Key: "flag", Type: "boolean", Enum: json.RawMessage(`[true]`)},
		{Key: "list", Type: "string_list"},
		{Key: "table", Type: "table"},
	}
	byKey := map[string]enginehost.PluginConfigField{}
	for _, f := range fields {
		byKey[f.Key] = f
	}
	if c, err := coercePluginField(byKey["voice"], "en-us"); err != nil || c.Raw != `"en-us"` {
		t.Errorf("pattern ok: %+v %v", c, err)
	}
	if _, err := coercePluginField(byKey["voice"], "EN"); err == nil {
		t.Error("pattern mismatch accepted")
	}
	if c, err := coercePluginField(byKey["rate"], "55"); err != nil || c.Go != int64(55) {
		t.Errorf("plugin int: %+v %v", c, err)
	}
	if _, err := coercePluginField(byKey["rate"], 101); err == nil {
		t.Error("plugin int max ignored")
	}
	if _, err := coercePluginField(byKey["mode"], "slow"); err == nil {
		t.Error("plugin enum ignored")
	}
	if _, err := coercePluginField(byKey["gain"], 3.5); err == nil {
		t.Error("plugin number max ignored")
	}
	if _, err := coercePluginField(byKey["flag"], false); err == nil {
		t.Error("plugin bool enum ignored")
	}
	if _, err := coercePluginField(byKey["list"], "a,b"); err != nil {
		t.Errorf("plugin list: %v", err)
	}
	if _, err := coercePluginField(byKey["table"], map[string]any{}); err == nil {
		t.Error("plugin table accepted by scalar coercion")
	}
	badEnum := enginehost.PluginConfigField{Key: "x", Type: "string", Enum: json.RawMessage(`[`)}
	if _, err := coercePluginField(badEnum, "a"); err == nil {
		t.Error("malformed enum metadata accepted")
	}
	badPattern := enginehost.PluginConfigField{Key: "x", Type: "string", Pattern: `(`}
	if _, err := coercePluginField(badPattern, "a"); err == nil {
		t.Error("malformed pattern accepted")
	}
}
