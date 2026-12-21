package lint

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"

	enginehost "voicego/internal/plugin"
)

// ValidateEngineConfig checks candidate engine config bytes against a manifest
// config_schema schema 1 (report §3.3, §5.4). A nil schema (or a schema whose
// version is not 1) performs generic checks only: TOML syntax plus the
// informational "no schema metadata" diagnostic. Sibling unknown field
// attributes are ignored (additive schema).
func ValidateEngineConfig(engineName string, data []byte, schema *enginehost.PluginConfigSchema) []Diagnostic {
	return ValidateEngineConfigWithEnums(engineName, data, schema, nil)
}

// ValidateEngineConfigWithEnums is ValidateEngineConfig with live catalogue
// values for enum_source completion. enumValues keys are "voices" and
// "languages"; a value outside the supplied list is reported as a warning,
// never a hard rejection (report §3.3). A nil map skips enum_source checks.
func ValidateEngineConfigWithEnums(
	engineName string,
	data []byte,
	schema *enginehost.PluginConfigSchema,
	enumValues map[string][]string,
) []Diagnostic {
	var diags []Diagnostic
	add := func(sev Severity, path, msg string) {
		diags = append(diags, Diagnostic{Severity: sev, Path: path, Message: msg})
	}

	var doc map[string]any
	if _, err := toml.Decode(string(data), &doc); err != nil {
		add(SeverityError, "", fmt.Sprintf("parse engine config: %v", err))
		return diags
	}
	if doc == nil {
		doc = make(map[string]any)
	}

	if schema == nil {
		add(SeverityInfo, "", fmt.Sprintf("no schema metadata for engine %s (generic checks only)", engineName))
		return diags
	}
	if schema.Schema != 1 {
		add(SeverityInfo, "",
			fmt.Sprintf("unsupported config_schema version %d for engine %s (generic checks only)", schema.Schema, engineName))
		return diags
	}

	root, schemaDiags := buildSchemaTree(engineName, schema)
	diags = append(diags, schemaDiags...)
	v := &schemaValidator{
		schema:     schema,
		enumValues: enumValues,
		add:        add,
		diags:      &diags,
	}
	v.validateMap(root, doc, "")
	return diags
}

// ValidateEngineConfigBytes validates candidate bytes using manifest metadata
// resolved for engineName via opts (nil selects DefaultManifestLookupOptions).
// Missing or invalid manifest metadata falls back to generic checks with the
// informational diagnostic, exactly like ValidateEngineConfigFile.
func ValidateEngineConfigBytes(engineName string, data []byte, opts *enginehost.ManifestLookupOptions) ([]Diagnostic, error) {
	schema := lookupSchema(engineName, opts)
	return ValidateEngineConfigWithEnums(engineName, data, schema, nil), nil
}

// ValidateEngineConfigFile reads path (read-only), resolves the engine's
// manifest metadata per report §5.4 lookup order, and validates the file
// against its config_schema schema 1. It never writes or modifies any config
// and never stages the operator's file: plugins/preflight callers that need a
// staged 0600 copy use StageEngineConfig separately.
func ValidateEngineConfigFile(engineName, path string, opts *enginehost.ManifestLookupOptions) ([]Diagnostic, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read engine config %s: %w", path, err)
	}
	return ValidateEngineConfigBytes(engineName, data, opts)
}

func lookupSchema(engineName string, opts *enginehost.ManifestLookupOptions) *enginehost.PluginConfigSchema {
	var res enginehost.PluginManifestResult
	var err error
	if opts == nil {
		res, err = enginehost.LookupPluginManifest(engineName)
	} else {
		res, err = opts.Lookup(engineName)
	}
	if err != nil {
		return nil
	}
	return res.Manifest.ConfigSchema
}

// schemaNode is one node in the dotted-key schema tree.
type schemaNode struct {
	field    *enginehost.PluginConfigField
	path     string
	children []*schemaNode
	byName   map[string]*schemaNode
}

func (n *schemaNode) child(name string) *schemaNode {
	if n == nil {
		return nil
	}
	return n.byName[name]
}

func buildSchemaTree(engineName string, schema *enginehost.PluginConfigSchema) (*schemaNode, []Diagnostic) {
	root := &schemaNode{byName: make(map[string]*schemaNode)}
	var diags []Diagnostic
	addErr := func(path, msg string) {
		diags = append(diags, Diagnostic{Severity: SeverityError, Path: path, Message: msg})
	}
	for i := range schema.Fields {
		f := schema.Fields[i]
		key := strings.TrimSpace(f.Key)
		if key == "" {
			addErr("", fmt.Sprintf("schema field[%d]: empty key", i))
			continue
		}
		parts := strings.Split(key, ".")
		bad := false
		for _, p := range parts {
			if p == "" {
				bad = true
				break
			}
		}
		if bad {
			addErr(key, fmt.Sprintf("schema field %q: invalid dotted key", key))
			continue
		}
		switch f.Type {
		case "string", "integer", "number", "boolean", "path", "string_list", "table":
		default:
			addErr(key, fmt.Sprintf("schema field %q: unsupported type %q", key, f.Type))
			continue
		}
		node := root
		prefix := ""
		for j, part := range parts {
			if prefix == "" {
				prefix = part
			} else {
				prefix += "." + part
			}
			child := node.byName[part]
			if child == nil {
				child = &schemaNode{path: prefix, byName: make(map[string]*schemaNode)}
				node.byName[part] = child
				node.children = append(node.children, child)
			}
			node = child
			if j == len(parts)-1 {
				if node.field != nil {
					addErr(key, fmt.Sprintf("schema field %q: duplicate key", key))
					break
				}
				node.field = &schema.Fields[i]
			}
		}
	}
	return root, diags
}

type schemaValidator struct {
	schema     *enginehost.PluginConfigSchema
	enumValues map[string][]string
	add        func(Severity, string, string)
	diags      *[]Diagnostic
}

func joinPath(prefix, name string) string {
	if prefix == "" {
		return name
	}
	return prefix + "." + name
}

func (v *schemaValidator) validateMap(node *schemaNode, doc map[string]any, prefix string) {
	if node == nil {
		return
	}
	// Unknown keys first in deterministic (sorted) order.
	if !v.schema.AdditionalKeys {
		keys := make([]string, 0, len(doc))
		for k := range doc {
			if node.child(k) == nil {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			path := joinPath(prefix, k)
			v.add(SeverityError, path, fmt.Sprintf("unknown key %q", path))
		}
	}
	for _, child := range node.children {
		name := child.path[strings.LastIndex(child.path, ".")+1:]
		val, present := doc[name]
		path := joinPath(prefix, name)
		if !present {
			v.validateAbsent(child, path)
			continue
		}
		v.validatePresent(child, val, path)
	}
}

func (v *schemaValidator) validateAbsent(node *schemaNode, path string) {
	if node.field != nil && node.field.Required && !hasSchemaDefault(node.field.Default) {
		v.add(SeverityError, path, fmt.Sprintf("missing required key %q", path))
	}
	// For dotted fields whose parent table is absent, still surface required
	// descendants. Optional table parents do not hide required child fields.
	for _, child := range node.children {
		childPath := path + "." + child.path[strings.LastIndex(child.path, ".")+1:]
		v.validateAbsent(child, childPath)
	}
}

func (v *schemaValidator) validatePresent(node *schemaNode, val any, path string) {
	f := node.field
	if f == nil {
		// Implicit parent of dotted keys: it must be a table/table-array entry.
		m, ok := asTable(val)
		if !ok {
			v.add(SeverityError, path, fmt.Sprintf("key %q: expected table, got %s", path, tomlTypeName(val)))
			return
		}
		v.validateMap(node, m, path)
		return
	}
	if f.Type == "table" {
		m, ok := asTable(val)
		if !ok {
			v.add(SeverityError, path, fmt.Sprintf("key %q: expected table, got %s", path, tomlTypeName(val)))
			return
		}
		if len(node.children) == 0 {
			// A table field without listed subfields accepts any table contents.
			return
		}
		v.validateMap(node, m, path)
		return
	}
	if f.Type == "string" || f.Type == "path" {
		s, ok := val.(string)
		if !ok {
			v.add(SeverityError, path, fmt.Sprintf("key %q: expected %s, got %s", path, f.Type, tomlTypeName(val)))
			return
		}
		v.checkStringConstraints(f, s, path)
		return
	}
	if f.Type == "boolean" {
		if _, ok := val.(bool); !ok {
			v.add(SeverityError, path, fmt.Sprintf("key %q: expected boolean, got %s", path, tomlTypeName(val)))
			return
		}
		v.checkEnum(f, val, path)
		return
	}
	if f.Type == "integer" || f.Type == "number" {
		num, ok := tomlNumber(val)
		if !ok {
			// integer rejects floats that are not integral; number accepts both.
			if f.Type == "number" && isTOMLFloat(val) {
				v.add(SeverityError, path, fmt.Sprintf("key %q: expected number, got %s", path, tomlTypeName(val)))
			} else {
				v.add(SeverityError, path, fmt.Sprintf("key %q: expected %s, got %s", path, f.Type, tomlTypeName(val)))
			}
			return
		}
		if f.Type == "integer" {
			if _, ok := tomlInteger(val); !ok {
				v.add(SeverityError, path, fmt.Sprintf("key %q: expected integer, got %s", path, tomlTypeName(val)))
				return
			}
		}
		v.checkNumericConstraints(f, num, path)
		v.checkEnum(f, val, path)
		return
	}
	if f.Type == "string_list" {
		items, ok := asStringList(val)
		if !ok {
			v.add(SeverityError, path, fmt.Sprintf("key %q: expected string_list, got %s", path, tomlTypeName(val)))
			return
		}
		v.checkEnum(f, items, path)
		return
	}
}

func (v *schemaValidator) checkStringConstraints(f *enginehost.PluginConfigField, val, path string) {
	if f.Pattern != "" {
		re, err := regexp.Compile("^(?:" + f.Pattern + ")$")
		if err != nil {
			v.add(SeverityError, path, fmt.Sprintf("schema field %q: invalid pattern %q: %v", path, f.Pattern, err))
		} else if !re.MatchString(val) {
			v.add(SeverityError, path, fmt.Sprintf("key %q: value %q does not match pattern %q", path, val, f.Pattern))
		}
	}
	if f.EnumSource != "" && v.enumValues != nil {
		if allowed, ok := v.enumValues[f.EnumSource]; ok && len(allowed) > 0 {
			if !containsString(allowed, val) {
				v.add(SeverityWarning, path,
					fmt.Sprintf("key %q: value %q is not in the current %s list", path, val, f.EnumSource))
			}
		}
	}
	v.checkEnum(f, val, path)
}

func containsString(list []string, val string) bool {
	for _, s := range list {
		if s == val {
			return true
		}
	}
	return false
}

func (v *schemaValidator) checkNumericConstraints(f *enginehost.PluginConfigField, val float64, path string) {
	if len(f.Min) > 0 && !isJSONNull(f.Min) {
		min, ok := parseJSONNumber(f.Min)
		if !ok {
			v.add(SeverityError, path, fmt.Sprintf("schema field %q: invalid min %s", path, strings.TrimSpace(string(f.Min))))
		} else if val < min {
			v.add(SeverityError, path, fmt.Sprintf("key %q: value %v is less than minimum %v", path, val, min))
		}
	}
	if len(f.Max) > 0 && !isJSONNull(f.Max) {
		max, ok := parseJSONNumber(f.Max)
		if !ok {
			v.add(SeverityError, path, fmt.Sprintf("schema field %q: invalid max %s", path, strings.TrimSpace(string(f.Max))))
		} else if val > max {
			v.add(SeverityError, path, fmt.Sprintf("key %q: value %v is greater than maximum %v", path, val, max))
		}
	}
}

func (v *schemaValidator) checkEnum(f *enginehost.PluginConfigField, val any, path string) {
	if len(f.Enum) == 0 || isJSONNull(f.Enum) {
		return
	}
	dec := json.NewDecoder(bytes.NewReader(f.Enum))
	dec.UseNumber()
	var allowed []any
	if err := dec.Decode(&allowed); err != nil {
		v.add(SeverityError, path, fmt.Sprintf("schema field %q: invalid enum: %v", path, err))
		return
	}
	for _, a := range allowed {
		if jsonMatchesTOML(a, val) {
			return
		}
	}
	v.add(SeverityError, path, fmt.Sprintf("key %q: value %v is not one of the allowed values", path, val))
}

func jsonMatchesTOML(j any, tomlVal any) bool {
	switch jv := j.(type) {
	case json.Number:
		want, err := jv.Float64()
		if err != nil {
			return false
		}
		got, ok := tomlNumber(tomlVal)
		return ok && got == want
	case string:
		got, ok := tomlVal.(string)
		return ok && got == jv
	case bool:
		got, ok := tomlVal.(bool)
		return ok && got == jv
	case []any:
		items, ok := asStringList(tomlVal)
		if !ok || len(items) != len(jv) {
			return false
		}
		for i, elem := range jv {
			es, ok := elem.(string)
			if !ok || items[i] != es {
				return false
			}
		}
		return true
	}
	return false
}

func hasSchemaDefault(raw json.RawMessage) bool {
	return len(raw) > 0 && !isJSONNull(raw)
}

func isJSONNull(raw json.RawMessage) bool {
	return strings.TrimSpace(string(raw)) == "null"
}

func parseJSONNumber(raw json.RawMessage) (float64, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var n json.Number
	if err := dec.Decode(&n); err != nil {
		// Maybe raw is a JSON number already; Decode into json.Number handles it.
		return 0, false
	}
	f, err := n.Float64()
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

func tomlInteger(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case int32:
		return int64(n), true
	}
	return 0, false
}

func isTOMLFloat(v any) bool {
	switch v.(type) {
	case float64, float32:
		return true
	}
	return false
}

func tomlNumber(v any) (float64, bool) {
	if i, ok := tomlInteger(v); ok {
		return float64(i), true
	}
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	}
	return 0, false
}

func asTable(v any) (map[string]any, bool) {
	m, ok := v.(map[string]any)
	return m, ok
}

func asStringList(v any) ([]string, bool) {
	if v == nil {
		return nil, false
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array {
		return nil, false
	}
	if rv.Kind() == reflect.Slice && rv.IsNil() {
		return []string{}, true
	}
	out := make([]string, 0, rv.Len())
	for i := 0; i < rv.Len(); i++ {
		e := rv.Index(i).Interface()
		s, ok := e.(string)
		if !ok {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

func tomlTypeName(v any) string {
	switch v.(type) {
	case string:
		return "string"
	case int64, int, int32:
		return "integer"
	case float64, float32:
		return "float"
	case bool:
		return "boolean"
	case map[string]any:
		return "table"
	}
	if v == nil {
		return "none"
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.Slice || rv.Kind() == reflect.Array {
		return "array"
	}
	return fmt.Sprintf("%T", v)
}
