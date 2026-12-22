package configedit

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"voicego/internal/config/schema"
	enginehost "voicego/internal/plugin"
	"voicego/internal/tomlspan"
)

type coercedValue struct {
	Raw     string // TOML raw value text
	Go      any    // value passed to FormatValue
	Decoded any    // value as BurntSushi DecodeMap into map[string]any represents it
}

func decodedForm(v any) any {
	switch x := v.(type) {
	case []string:
		out := make([]any, len(x))
		for i, s := range x {
			out[i] = s
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = decodedForm(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = decodedForm(e)
		}
		return out
	case map[string]string:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = e
		}
		return out
	default:
		return v
	}
}

func coerceForKind(raw any, kind schema.Kind, enum []string, min, max *int64) (coercedValue, error) {
	if raw == nil {
		return coercedValue{}, fmt.Errorf("value is required")
	}
	var goVal any
	var dec any
	var envNum *float64
	switch kind {
	case schema.KindString, schema.KindPath, schema.KindBytes:
		s, ok := raw.(string)
		if !ok {
			return coercedValue{}, fmt.Errorf("expected string, got %T", raw)
		}
		goVal, dec = s, s
	case schema.KindEnum:
		s, ok := raw.(string)
		if !ok {
			return coercedValue{}, fmt.Errorf("expected string enum value, got %T", raw)
		}
		matched := false
		for _, e := range enum {
			if e == s {
				matched = true
				break
			}
		}
		if !matched {
			return coercedValue{}, fmt.Errorf("value %q not in enum [%s]", s, strings.Join(enum, ", "))
		}
		goVal, dec = s, s
	case schema.KindInteger:
		n, err := parseInteger(raw)
		if err != nil {
			return coercedValue{}, err
		}
		if min != nil && n < *min {
			return coercedValue{}, fmt.Errorf("value %d is below minimum %d", n, *min)
		}
		if max != nil && n > *max {
			return coercedValue{}, fmt.Errorf("value %d is above maximum %d", n, *max)
		}
		goVal, dec = n, n
	case schema.KindNumber:
		f, err := parseFloat(raw)
		if err != nil {
			return coercedValue{}, err
		}
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return coercedValue{}, fmt.Errorf("value must be finite")
		}
		if min != nil && f < float64(*min) {
			return coercedValue{}, fmt.Errorf("value %v is below minimum %d", f, *min)
		}
		if max != nil && f > float64(*max) {
			return coercedValue{}, fmt.Errorf("value %v is above maximum %d", f, *max)
		}
		goVal, dec = f, f
		envNum = &f
	case schema.KindBoolean:
		b, err := parseBool(raw)
		if err != nil {
			return coercedValue{}, err
		}
		goVal, dec = b, b
	case schema.KindStringList:
		list, err := parseStringList(raw)
		if err != nil {
			return coercedValue{}, err
		}
		goVal, dec = list, decodedForm(list)
	case schema.KindDuration:
		var s string
		switch v := raw.(type) {
		case string:
			s = strings.TrimSpace(v)
		case time.Duration:
			s = v.String()
		default:
			return coercedValue{}, fmt.Errorf("expected duration string, got %T", raw)
		}
		d, err := time.ParseDuration(s)
		if err != nil {
			return coercedValue{}, fmt.Errorf("invalid duration %q: %w", s, err)
		}
		if min != nil && int64(d) < *min {
			return coercedValue{}, fmt.Errorf("duration %s is below minimum %s", d, time.Duration(*min))
		}
		if max != nil && int64(d) > *max {
			return coercedValue{}, fmt.Errorf("duration %s is above maximum %s", d, time.Duration(*max))
		}
		goVal, dec = s, s
	case schema.KindTable:
		return coercedValue{}, fmt.Errorf("table values are edited as a whole with voicego ctl edit")
	default:
		return coercedValue{}, fmt.Errorf("unsupported schema kind %q", kind)
	}
	_ = envNum
	rawText, err := tomlspan.FormatValue(goVal)
	if err != nil {
		return coercedValue{}, err
	}
	return coercedValue{Raw: rawText, Go: goVal, Decoded: dec}, nil
}

func parseInteger(raw any) (int64, error) {
	switch v := raw.(type) {
	case int:
		return int64(v), nil
	case int8:
		return int64(v), nil
	case int16:
		return int64(v), nil
	case int32:
		return int64(v), nil
	case int64:
		return v, nil
	case uint:
		return int64(v), nil
	case uint8:
		return int64(v), nil
	case uint16:
		return int64(v), nil
	case uint32:
		return int64(v), nil
	case uint64:
		if v > math.MaxInt64 {
			return 0, fmt.Errorf("integer overflow")
		}
		return int64(v), nil
	case float64:
		if math.Trunc(v) != v {
			return 0, fmt.Errorf("expected integer, got %v", v)
		}
		return int64(v), nil
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0, fmt.Errorf("invalid integer %q", v.String())
		}
		return n, nil
	case string:
		s := strings.TrimSpace(v)
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid integer %q", v)
		}
		return n, nil
	default:
		return 0, fmt.Errorf("expected integer, got %T", raw)
	}
}

func parseFloat(raw any) (float64, error) {
	switch v := raw.(type) {
	case int:
		return float64(v), nil
	case int8:
		return float64(v), nil
	case int16:
		return float64(v), nil
	case int32:
		return float64(v), nil
	case int64:
		return float64(v), nil
	case uint:
		return float64(v), nil
	case uint8:
		return float64(v), nil
	case uint16:
		return float64(v), nil
	case uint32:
		return float64(v), nil
	case uint64:
		return float64(v), nil
	case float32:
		return float64(v), nil
	case float64:
		return v, nil
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			return 0, fmt.Errorf("invalid number %q", v.String())
		}
		return f, nil
	case string:
		s := strings.TrimSpace(v)
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid number %q", v)
		}
		return f, nil
	default:
		return 0, fmt.Errorf("expected number, got %T", raw)
	}
}

func parseBool(raw any) (bool, error) {
	switch v := raw.(type) {
	case bool:
		return v, nil
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "true":
			return true, nil
		case "false":
			return false, nil
		}
		return false, fmt.Errorf("invalid boolean %q (want true or false)", v)
	default:
		return false, fmt.Errorf("expected boolean, got %T", raw)
	}
}

func parseStringList(raw any) ([]string, error) {
	switch v := raw.(type) {
	case []string:
		out := make([]string, len(v))
		copy(out, v)
		return out, nil
	case []any:
		out := make([]string, len(v))
		for i, e := range v {
			s, ok := e.(string)
			if !ok {
				return nil, fmt.Errorf("string list element %d is %T, want string", i, e)
			}
			out[i] = s
		}
		return out, nil
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return []string{}, nil
		}
		if strings.HasPrefix(s, "[") {
			m, err := tomlspan.DecodeMap([]byte("v = " + s + "\n"))
			if err != nil {
				return nil, fmt.Errorf("invalid string list %q: %w", v, err)
			}
			decoded, err := parseStringList(m["v"])
			if err != nil {
				return nil, err
			}
			return decoded, nil
		}
		parts := strings.Split(s, ",")
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			p = strings.TrimSpace(p)
			if p != "" {
				out = append(out, p)
			}
		}
		return out, nil
	default:
		return nil, fmt.Errorf("expected string list, got %T", raw)
	}
}

// coerceGeneric infers the type from an existing decoded value, or from raw
// itself when the key is new.
func coerceGeneric(raw any, old any, haveOld bool) (coercedValue, error) {
	if raw == nil {
		return coercedValue{}, fmt.Errorf("value is required")
	}
	if !haveOld {
		return inferNewValue(raw)
	}
	switch oldV := old.(type) {
	case string:
		v, ok := raw.(string)
		if !ok {
			return coercedValue{}, fmt.Errorf("existing value is a string, got %T", raw)
		}
		return coerceForKind(v, schema.KindString, nil, nil, nil)
	case int64:
		return coerceForKind(raw, schema.KindInteger, nil, nil, nil)
	case float64:
		return coerceForKind(raw, schema.KindNumber, nil, nil, nil)
	case bool:
		return coerceForKind(raw, schema.KindBoolean, nil, nil, nil)
	case []any:
		allStrings := true
		for _, e := range oldV {
			if _, ok := e.(string); !ok {
				allStrings = false
				break
			}
		}
		if allStrings {
			c, err := coerceForKind(raw, schema.KindStringList, nil, nil, nil)
			if err != nil {
				return coercedValue{}, err
			}
			return c, nil
		}
		return coerceExistingArray(raw, oldV)
	case map[string]any:
		if c, err := coerceInlineTable(raw); err == nil {
			return c, nil
		}
	}
	return coercedValue{}, fmt.Errorf("unsupported existing value type %T", old)
}

func coerceExistingArray(raw any, old []any) (coercedValue, error) {
	var in []any
	switch v := raw.(type) {
	case []any:
		in = v
	case []string:
		in = make([]any, len(v))
		for i, s := range v {
			in[i] = s
		}
	default:
		return coercedValue{}, fmt.Errorf("existing value is an array; pass a list")
	}
	out := make([]any, len(in))
	for i, e := range in {
		if i >= len(old) {
			out[i] = e
			continue
		}
		switch old[i].(type) {
		case int64:
			n, err := parseInteger(e)
			if err != nil {
				return coercedValue{}, err
			}
			out[i] = n
		case float64:
			f, err := parseFloat(e)
			if err != nil {
				return coercedValue{}, err
			}
			out[i] = f
		case bool:
			b, err := parseBool(e)
			if err != nil {
				return coercedValue{}, err
			}
			out[i] = b
		default:
			out[i] = e
		}
	}
	text, err := tomlspan.FormatValue(out)
	if err != nil {
		return coercedValue{}, err
	}
	return coercedValue{Raw: text, Go: out, Decoded: decodedForm(out)}, nil
}

func coerceInlineTable(raw any) (coercedValue, error) {
	var m map[string]any
	switch v := raw.(type) {
	case map[string]any:
		m = v
	case map[string]string:
		m = make(map[string]any, len(v))
		for k, e := range v {
			m[k] = e
		}
	default:
		return coercedValue{}, fmt.Errorf("expected table, got %T", raw)
	}
	text, err := tomlspan.FormatValue(m)
	if err != nil {
		return coercedValue{}, err
	}
	return coercedValue{Raw: text, Go: m, Decoded: decodedForm(m)}, nil
}

func inferNewValue(raw any) (coercedValue, error) {
	switch v := raw.(type) {
	case string:
		return coerceForKind(v, schema.KindString, nil, nil, nil)
	case int:
		return coerceForKind(int64(v), schema.KindInteger, nil, nil, nil)
	case int64:
		return coerceForKind(v, schema.KindInteger, nil, nil, nil)
	case float64:
		return coerceForKind(v, schema.KindNumber, nil, nil, nil)
	case bool:
		return coerceForKind(v, schema.KindBoolean, nil, nil, nil)
	case []string:
		return coerceForKind(v, schema.KindStringList, nil, nil, nil)
	case []any:
		return coerceForKind(v, schema.KindStringList, nil, nil, nil)
	case map[string]any:
		return coerceInlineTable(v)
	case map[string]string:
		return coerceInlineTable(v)
	case time.Duration:
		return coerceForKind(v.String(), schema.KindString, nil, nil, nil)
	default:
		return coercedValue{}, fmt.Errorf("unsupported value type %T", raw)
	}
}

const (
	pluginTypeString     = "string"
	pluginTypeInteger    = "integer"
	pluginTypeNumber     = "number"
	pluginTypeBoolean    = "boolean"
	pluginTypePath       = "path"
	pluginTypeStringList = "string_list"
	pluginTypeTable      = "table"
)

func pluginFieldKind(t string) (schema.Kind, bool) {
	switch t {
	case pluginTypeString:
		return schema.KindString, true
	case pluginTypeInteger:
		return schema.KindInteger, true
	case pluginTypeNumber:
		return schema.KindNumber, true
	case pluginTypeBoolean:
		return schema.KindBoolean, true
	case pluginTypePath:
		return schema.KindPath, true
	case pluginTypeStringList:
		return schema.KindStringList, true
	}
	return "", false
}

// coercePluginField coerces raw according to a config_schema field and applies
// enum/min/max/pattern checks.
func coercePluginField(f enginehost.PluginConfigField, raw any) (coercedValue, error) {
	if f.Type == pluginTypeTable {
		return coercedValue{}, fmt.Errorf("field %q is a table; edit it with voicego ctl edit", f.Key)
	}
	kind, ok := pluginFieldKind(f.Type)
	if !ok {
		return coercedValue{}, fmt.Errorf("field %q has unsupported type %q", f.Key, f.Type)
	}
	// Coerce without schema bounds first, then apply plugin field bounds with
	// the exact JSON numeric type.
	c, err := coerceForKind(raw, kind, nil, nil, nil)
	if err != nil {
		return coercedValue{}, fmt.Errorf("field %q: %w", f.Key, err)
	}
	if err := checkPluginBounds(f, kind, c.Go); err != nil {
		return coercedValue{}, fmt.Errorf("field %q: %w", f.Key, err)
	}
	if len(f.Enum) > 0 && string(f.Enum) != "null" {
		var vals []any
		dec := json.NewDecoder(strings.NewReader(string(f.Enum)))
		dec.UseNumber()
		if err := dec.Decode(&vals); err != nil {
			return coercedValue{}, fmt.Errorf("field %q has invalid enum metadata: %v", f.Key, err)
		}
		if len(vals) > 0 {
			matched := false
			for _, want := range vals {
				ok, err := enumEqual(c.Go, want, kind)
				if err != nil {
					return coercedValue{}, fmt.Errorf("field %q has invalid enum metadata: %v", f.Key, err)
				}
				if ok {
					matched = true
					break
				}
			}
			if !matched {
				return coercedValue{}, fmt.Errorf("field %q: value %v is not one of the allowed enum values", f.Key, c.Go)
			}
		}
	}
	if f.Pattern != "" {
		if kind != schema.KindString && kind != schema.KindPath {
			return coercedValue{}, fmt.Errorf("field %q: pattern applies only to string fields", f.Key)
		}
		re, err := regexp.Compile("^(?:" + f.Pattern + ")$")
		if err != nil {
			return coercedValue{}, fmt.Errorf("field %q has invalid pattern: %v", f.Key, err)
		}
		if !re.MatchString(c.Go.(string)) {
			return coercedValue{}, fmt.Errorf("field %q: value %q does not match pattern %q", f.Key, c.Go, f.Pattern)
		}
	}
	return c, nil
}

func enumEqual(got any, want any, kind schema.Kind) (bool, error) {
	switch kind {
	case schema.KindInteger:
		n, err := parseJSONInt(want)
		if err != nil {
			return false, err
		}
		return got.(int64) == n, nil
	case schema.KindNumber:
		f, err := parseJSONFloat(want)
		if err != nil {
			return false, err
		}
		return got.(float64) == f, nil
	case schema.KindBoolean:
		b, ok := want.(bool)
		if !ok {
			return false, fmt.Errorf("boolean enum value is %T", want)
		}
		return got.(bool) == b, nil
	default:
		s, ok := want.(string)
		if !ok {
			return false, fmt.Errorf("string enum value is %T", want)
		}
		return got.(string) == s, nil
	}
}

func parseJSONInt(v any) (int64, error) {
	switch x := v.(type) {
	case json.Number:
		return x.Int64()
	case float64:
		if math.Trunc(x) != x {
			return 0, fmt.Errorf("non-integer enum value %v", x)
		}
		return int64(x), nil
	case int64:
		return x, nil
	case int:
		return int64(x), nil
	default:
		return 0, fmt.Errorf("enum value is %T, want integer", v)
	}
}

func parseJSONFloat(v any) (float64, error) {
	switch x := v.(type) {
	case json.Number:
		return x.Float64()
	case float64:
		return x, nil
	case int:
		return float64(x), nil
	case int64:
		return float64(x), nil
	default:
		return 0, fmt.Errorf("enum value is %T, want number", v)
	}
}

func checkPluginBounds(f enginehost.PluginConfigField, kind schema.Kind, got any) error {
	decode := func(raw json.RawMessage) (any, error) {
		s := strings.TrimSpace(string(raw))
		if s == "" || s == "null" {
			return nil, nil
		}
		dec := json.NewDecoder(strings.NewReader(s))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		return v, nil
	}
	check := func(raw json.RawMessage, isMin bool) error {
		v, err := decode(raw)
		if err != nil || v == nil {
			return err
		}
		switch kind {
		case schema.KindInteger:
			b, err := parseJSONInt(v)
			if err != nil {
				return err
			}
			n := got.(int64)
			if isMin && n < b {
				return fmt.Errorf("value %d is below minimum %d", n, b)
			}
			if !isMin && n > b {
				return fmt.Errorf("value %d is above maximum %d", n, b)
			}
		case schema.KindNumber:
			b, err := parseJSONFloat(v)
			if err != nil {
				return err
			}
			n := got.(float64)
			if isMin && n < b {
				return fmt.Errorf("value %v is below minimum %v", n, b)
			}
			if !isMin && n > b {
				return fmt.Errorf("value %v is above maximum %v", n, b)
			}
		}
		return nil
	}
	if err := check(f.Min, true); err != nil {
		return err
	}
	return check(f.Max, false)
}

// fieldValueEqual is used in tests and generic validation.
func fieldValueEqual(a, b any) bool { return reflect.DeepEqual(a, b) }
