package pluginmgr

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	enginehost "voicego/internal/plugin"
)

// Asset policy constants shared by manifest and catalog validation.
const (
	AssetClassData     = "data"
	AssetClassLibrary  = "library"
	AssetOptionObject  = "object"
	BindingRootReqs    = "requirement"
	BindingRootData    = "engine_data"
	PathPolicyComp     = "component"
	PathPolicyRelative = "relative"
)

var (
	assetKindRE       = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)
	assetComponentRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	optionNameRE      = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	validatorNameRE   = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	allowedValidators = map[string]bool{
		"generic_tree": true,
		"piper_vits":   true,
		"rhvoice_data": true,
		"espeak_data":  true,
	}
	allowedOptionTypes   = map[string]bool{"string": true, "bool": true, "int": true, "number": true}
	forbiddenOptionNames = map[string]bool{
		"secret": true, "password": true, "token": true, "command": true,
		"url": true, "path": true, "file": true, "runtime_key": true, "config_key": true,
	}
)

// ManifestAssets is the schema-2 assets section.
type ManifestAssets struct {
	ContractVersion int                          `json:"contract_version"`
	Kinds           map[string]ManifestAssetKind `json:"kinds"`
}

// ManifestAssetKind declares one plugin-defined asset kind.
type ManifestAssetKind struct {
	Class          string                  `json:"class"`
	Display        ManifestAssetDisplay    `json:"display"`
	Binding        ManifestAssetBinding    `json:"binding"`
	Layout         ManifestAssetLayout     `json:"layout"`
	InstallOptions *ManifestInstallOptions `json:"install_options,omitempty"`
	Seeds          []ManifestAssetSeed     `json:"seeds,omitempty"`
}

// ManifestAssetDisplay holds singular/plural display labels.
type ManifestAssetDisplay struct {
	Singular string `json:"singular"`
	Plural   string `json:"plural"`
}

// ManifestAssetBinding binds an asset kind to runtime paths.
type ManifestAssetBinding struct {
	Requirement string `json:"requirement"`
	RuntimeKey  string `json:"runtime_key"`
	Root        string `json:"root"`
	PathPolicy  string `json:"path_policy"`
}

// ManifestAssetLayout declares the allowlisted validator and glob rules.
type ManifestAssetLayout struct {
	Validator string   `json:"validator"`
	Required  []string `json:"required,omitempty"`
	Forbidden []string `json:"forbidden,omitempty"`
}

// ManifestInstallOptions is a bounded JSON-Schema subset for data-only options.
type ManifestInstallOptions struct {
	Type                 string                            `json:"type"`
	AdditionalProperties *bool                             `json:"additionalProperties,omitempty"`
	Description          string                            `json:"description,omitempty"`
	Properties           map[string]ManifestOptionProperty `json:"properties"`
	Required             []string                          `json:"required,omitempty"`
}

// ManifestOptionProperty declares one scalar install option.
type ManifestOptionProperty struct {
	Type        string          `json:"type"`
	Enum        json.RawMessage `json:"enum,omitempty"`
	EnumSource  string          `json:"enum_source,omitempty"`
	Pattern     string          `json:"pattern,omitempty"`
	Minimum     json.RawMessage `json:"minimum,omitempty"`
	Maximum     json.RawMessage `json:"maximum,omitempty"`
	MinLength   json.RawMessage `json:"minLength,omitempty"`
	MaxLength   json.RawMessage `json:"maxLength,omitempty"`
	Default     json.RawMessage `json:"default,omitempty"`
	Description string          `json:"description,omitempty"`
}

// ManifestAssetSeed declares a one-time runtime config seed rule.
type ManifestAssetSeed struct {
	RuntimeKey   string          `json:"runtime_key"`
	ValueFrom    string          `json:"value_from"`
	OnlyIfOption string          `json:"only_if_option,omitempty"`
	OnlyIfValue  json.RawMessage `json:"only_if_value,omitempty"`
}

func validateManifestConfigSchema(schema *enginehost.PluginConfigSchema, label string) error {
	if schema == nil {
		return fmt.Errorf("%s is nil", label)
	}
	if schema.Schema != 1 {
		return fmt.Errorf("%s.schema must be 1", label)
	}
	seen := map[string]bool{}
	for i, f := range schema.Fields {
		if strings.TrimSpace(f.Key) == "" {
			return fmt.Errorf("%s.fields[%d] has an empty key", label, i)
		}
		for _, part := range strings.Split(f.Key, ".") {
			if part == "" {
				return fmt.Errorf("%s field %q has an invalid dotted key", label, f.Key)
			}
		}
		if seen[f.Key] {
			return fmt.Errorf("%s duplicate key %q", label, f.Key)
		}
		seen[f.Key] = true
		switch f.Type {
		case "string", "integer", "number", "boolean", "path", "string_list", "table":
		default:
			return fmt.Errorf("%s field %q has unsupported type %q", label, f.Key, f.Type)
		}
		switch f.EnumSource {
		case "", "voices", "languages":
		default:
			return fmt.Errorf("%s field %q has unsupported enum_source %q", label, f.Key, f.EnumSource)
		}
		if f.Pattern != "" {
			if _, err := regexp.Compile(f.Pattern); err != nil {
				return fmt.Errorf("%s field %q has invalid pattern: %v", label, f.Key, err)
			}
		}
	}
	return nil
}

func runtimeKeys(schema *enginehost.PluginConfigSchema) map[string]bool {
	out := map[string]bool{}
	if schema == nil {
		return out
	}
	for _, f := range schema.Fields {
		out[f.Key] = true
	}
	return out
}

func validateManifestAssets(m *Manifest) error {
	if m.Assets == nil {
		return validationf("manifest schema 2 requires assets")
	}
	if m.Assets.ContractVersion != AssetContractVersion {
		return validationf("manifest assets.contract_version must be %d", AssetContractVersion)
	}
	if len(m.Assets.Kinds) == 0 {
		return validationf("manifest assets.kinds must be a non-empty object")
	}
	keys := runtimeKeys(m.RuntimeConfig)
	reqs := map[string]Requirement{}
	if m.Runtime != nil {
		for _, r := range m.Runtime.Requirements {
			reqs[r.ID] = r
		}
	}
	kinds := make([]string, 0, len(m.Assets.Kinds))
	for k := range m.Assets.Kinds {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	for _, kind := range kinds {
		spec := m.Assets.Kinds[kind]
		label := fmt.Sprintf("manifest asset kind %q", kind)
		if !assetKindRE.MatchString(kind) {
			return validationf("manifest has invalid asset kind %q", kind)
		}
		if spec.Class == AssetClassLibrary {
			return validationf("%s class library is reserved and rejected in catalog", label)
		}
		if spec.Class != AssetClassData {
			return validationf("%s class %q is invalid", label, spec.Class)
		}
		if strings.TrimSpace(spec.Display.Singular) == "" || strings.TrimSpace(spec.Display.Plural) == "" {
			return validationf("%s display must have non-empty singular and plural", label)
		}
		b := spec.Binding
		if strings.TrimSpace(b.Requirement) == "" {
			return validationf("%s binding.requirement must be a non-empty string", label)
		}
		if !keys[b.RuntimeKey] {
			return validationf("%s binding.runtime_key %q is not declared in runtime_config", label, b.RuntimeKey)
		}
		if b.Root != BindingRootReqs && b.Root != BindingRootData {
			return validationf("%s binding.root %q must be requirement or engine_data", label, b.Root)
		}
		if b.PathPolicy != PathPolicyComp && b.PathPolicy != PathPolicyRelative {
			return validationf("%s binding.path_policy %q must be component or relative", label, b.PathPolicy)
		}
		if b.Root == BindingRootReqs {
			req, ok := reqs[b.Requirement]
			if !ok {
				return validationf("%s binding.requirement %q is not declared in runtime.requirements", label, b.Requirement)
			}
			if req.ConfigKey != b.RuntimeKey {
				return validationf("%s binding.requirement %q config_key %q != runtime_key %q", label, b.Requirement, req.ConfigKey, b.RuntimeKey)
			}
		}
		if err := validateManifestLayout(spec.Layout, label); err != nil {
			return err
		}
		props := map[string]ManifestOptionProperty{}
		if spec.InstallOptions != nil {
			if err := validateManifestInstallOptions(spec.InstallOptions, label, keys); err != nil {
				return err
			}
			props = spec.InstallOptions.Properties
		}
		seenSeed := map[string]bool{}
		for i, seed := range spec.Seeds {
			if err := validateManifestSeed(seed, i, label, keys, props); err != nil {
				return err
			}
			if seenSeed[seed.RuntimeKey] {
				return validationf("%s has duplicate seed for runtime_key %q", label, seed.RuntimeKey)
			}
			seenSeed[seed.RuntimeKey] = true
		}
	}
	return nil
}

func validateManifestLayout(layout ManifestAssetLayout, label string) error {
	if !allowedValidators[layout.Validator] {
		return validationf("%s layout.validator %q is not allowlisted", label, layout.Validator)
	}
	if err := validatePatternList(layout.Required, label+" layout.required", false); err != nil {
		return err
	}
	if err := validatePatternList(layout.Forbidden, label+" layout.forbidden", false); err != nil {
		return err
	}
	if layout.Validator == "piper_vits" {
		have := map[string]bool{}
		for _, p := range layout.Required {
			have[p] = true
		}
		for _, need := range []string{"*.onnx", "tokens.txt", "espeak-ng-data/"} {
			if !have[need] {
				return validationf("%s piper_vits layout is missing required pattern %q", label, need)
			}
		}
	}
	return nil
}

func validatePatternList(patterns []string, label string, required bool) error {
	if required && len(patterns) == 0 {
		return validationf("%s must be non-empty", label)
	}
	re := regexp.MustCompile(`^[A-Za-z0-9._*?/-]+$`)
	seen := map[string]bool{}
	for i, p := range patterns {
		if p == "" || len(p) > 256 || strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\\\x00") || strings.Contains(p, "**") {
			return validationf("%s[%d] pattern %q is not allowed", label, i, p)
		}
		trimmed := strings.TrimSuffix(p, "/")
		for _, part := range strings.Split(trimmed, "/") {
			if part == "" || part == "." || part == ".." {
				return validationf("%s[%d] pattern %q is not canonical", label, i, p)
			}
		}
		if !re.MatchString(p) {
			return validationf("%s[%d] pattern %q uses unsupported glob syntax", label, i, p)
		}
		if seen[p] {
			return validationf("%s has duplicate pattern %q", label, p)
		}
		seen[p] = true
	}
	return nil
}

func validateManifestInstallOptions(opts *ManifestInstallOptions, label string, keys map[string]bool) error {
	if opts.Type != AssetOptionObject {
		return validationf("%s install_options.type must be object", label)
	}
	if opts.AdditionalProperties == nil || *opts.AdditionalProperties {
		return validationf("%s install_options.additionalProperties must be false", label)
	}
	if opts.Properties == nil {
		return validationf("%s install_options.properties must be an object", label)
	}
	for name, prop := range opts.Properties {
		if !optionNameRE.MatchString(name) {
			return validationf("%s install option name %q is invalid", label, name)
		}
		if forbiddenOptionNames[name] {
			return validationf("%s install option %q is forbidden (data-only options)", label, name)
		}
		if keys[name] {
			return validationf("%s install option %q must not shadow runtime_config key", label, name)
		}
		if err := validateOptionProperty(name, prop, label); err != nil {
			return err
		}
	}
	seen := map[string]bool{}
	for _, req := range opts.Required {
		if seen[req] {
			return validationf("%s install_options.required has duplicates", label)
		}
		seen[req] = true
		if _, ok := opts.Properties[req]; !ok {
			return validationf("%s install_options.required references unknown option %q", label, req)
		}
	}
	return nil
}

func validateOptionProperty(name string, p ManifestOptionProperty, label string) error {
	what := fmt.Sprintf("%s install option %q", label, name)
	if !allowedOptionTypes[p.Type] {
		return validationf("%s has unsupported type %q", what, p.Type)
	}
	if len(p.Enum) > 0 && p.EnumSource != "" {
		return validationf("%s cannot combine enum and enum_source", what)
	}
	if p.EnumSource != "" {
		if p.Type != "string" || p.EnumSource != "artifacts.variant" {
			return validationf("%s has unsupported enum_source %q", what, p.EnumSource)
		}
	}
	if len(p.Enum) > 0 {
		var vals []json.RawMessage
		if err := decodeRawStrict(p.Enum, &vals); err != nil || len(vals) == 0 {
			return validationf("%s enum must be a non-empty list", what)
		}
		seen := map[string]bool{}
		for _, raw := range vals {
			if err := validateOptionValueRaw(raw, p, what+" enum value"); err != nil {
				return err
			}
			k := canonicalRaw(raw)
			if seen[k] {
				return validationf("%s enum has duplicate values", what)
			}
			seen[k] = true
		}
	}
	if p.Pattern != "" {
		if p.Type != "string" {
			return validationf("%s pattern requires a string option", what)
		}
		if _, err := regexp.Compile(p.Pattern); err != nil {
			return validationf("%s has invalid pattern: %v", what, err)
		}
	}
	if err := validateNumericBound(p.Minimum, p.Type, what, "minimum"); err != nil {
		return err
	}
	if err := validateNumericBound(p.Maximum, p.Type, what, "maximum"); err != nil {
		return err
	}
	if len(p.Minimum) > 0 && len(p.Maximum) > 0 {
		min, _ := rawNumber(p.Minimum)
		max, _ := rawNumber(p.Maximum)
		if min > max {
			return validationf("%s minimum exceeds maximum", what)
		}
	}
	if err := validateLengthBound(p.MinLength, p.Type, what, "minLength"); err != nil {
		return err
	}
	if err := validateLengthBound(p.MaxLength, p.Type, what, "maxLength"); err != nil {
		return err
	}
	if len(p.MinLength) > 0 && len(p.MaxLength) > 0 {
		a, _ := rawInt(p.MinLength)
		b, _ := rawInt(p.MaxLength)
		if a > b {
			return validationf("%s minLength exceeds maxLength", what)
		}
	}
	if len(p.Default) > 0 {
		if err := validateOptionValueRaw(p.Default, p, what+" default"); err != nil {
			return err
		}
	}
	return nil
}

func validateNumericBound(raw json.RawMessage, typ, what, name string) error {
	if len(raw) == 0 {
		return nil
	}
	if typ != "int" && typ != "number" {
		return validationf("%s %s requires int or number", what, name)
	}
	v, ok := rawNumericValue(raw)
	if !ok {
		return validationf("%s %s must be numeric", what, name)
	}
	if typ == "int" {
		if _, ok := rawInt(raw); !ok {
			return validationf("%s %s must be an integer", what, name)
		}
	}
	_ = v
	return nil
}

func validateLengthBound(raw json.RawMessage, typ, what, name string) error {
	if len(raw) == 0 {
		return nil
	}
	if typ != "string" {
		return validationf("%s %s must be a non-negative integer for strings", what, name)
	}
	n, ok := rawInt(raw)
	if !ok || n < 0 {
		return validationf("%s %s must be a non-negative integer for strings", what, name)
	}
	return nil
}

func validateManifestSeed(rule ManifestAssetSeed, idx int, label string, keys map[string]bool, props map[string]ManifestOptionProperty) error {
	slabel := fmt.Sprintf("%s seeds[%d]", label, idx)
	if !keys[rule.RuntimeKey] {
		return validationf("%s runtime_key %q is not declared in runtime_config", slabel, rule.RuntimeKey)
	}
	vf := rule.ValueFrom
	switch {
	case strings.HasPrefix(vf, "asset."):
		field := strings.TrimPrefix(vf, "asset.")
		if !optionNameRE.MatchString(field) {
			return validationf("%s has invalid asset seed field %q", slabel, vf)
		}
	case strings.HasPrefix(vf, "install_option."):
		opt := strings.TrimPrefix(vf, "install_option.")
		if _, ok := props[opt]; !ok {
			return validationf("%s references unknown install option %q", slabel, opt)
		}
	case strings.HasPrefix(vf, "literal:") || strings.HasPrefix(vf, "literal."):
		val := vf
		if strings.HasPrefix(vf, "literal:") {
			val = strings.TrimPrefix(vf, "literal:")
		} else {
			val = strings.TrimPrefix(vf, "literal.")
		}
		if val == "" {
			return validationf("%s literal seed value is empty", slabel)
		}
	default:
		return validationf("%s value_from %q must be asset.<field>, install_option.<name> or literal:<value>", slabel, vf)
	}
	only := rule.OnlyIfOption
	if only != "" {
		if _, ok := props[only]; !ok {
			return validationf("%s only_if_option %q is not a declared install option", slabel, only)
		}
	}
	if len(rule.OnlyIfValue) > 0 {
		if only == "" {
			return validationf("%s only_if_value requires only_if_option", slabel)
		}
		if err := validateOptionValueRaw(rule.OnlyIfValue, props[only], slabel+" only_if_value"); err != nil {
			return err
		}
	}
	return nil
}

func decodeRawStrict(raw []byte, out any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return dec.Decode(out)
}

func canonicalRaw(raw json.RawMessage) string {
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return string(raw)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func rawNumericValue(raw json.RawMessage) (float64, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return 0, false
	}
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	f, err := strconv.ParseFloat(string(n), 64)
	if err != nil {
		return 0, false
	}
	return f, true
}

func rawNumber(raw json.RawMessage) (float64, bool) { return rawNumericValue(raw) }

func rawInt(raw json.RawMessage) (int, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return 0, false
	}
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	if strings.ContainsAny(string(n), ".eE") {
		return 0, false
	}
	i, err := strconv.Atoi(string(n))
	if err != nil {
		return 0, false
	}
	return i, true
}

func validateOptionValueRaw(raw json.RawMessage, p ManifestOptionProperty, label string) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return validationf("%s is invalid JSON", label)
	}
	if err := validateOptionValue(v, p, label); err != nil {
		return err
	}
	return nil
}

func validateOptionValue(v any, p ManifestOptionProperty, label string) error {
	var num json.Number
	switch p.Type {
	case "string":
		if _, ok := v.(string); !ok {
			return validationf("%s must be a string", label)
		}
	case "bool":
		if _, ok := v.(bool); !ok {
			return validationf("%s must be a boolean", label)
		}
	case "int":
		n, ok := v.(json.Number)
		if !ok || strings.ContainsAny(string(n), ".eE") {
			return validationf("%s must be an integer", label)
		}
		if _, err := strconv.ParseInt(string(n), 10, 64); err != nil {
			return validationf("%s must be an integer", label)
		}
		num = n
	case "number":
		n, ok := v.(json.Number)
		if !ok {
			return validationf("%s must be a number", label)
		}
		if _, err := strconv.ParseFloat(string(n), 64); err != nil {
			return validationf("%s must be a number", label)
		}
		num = n
	default:
		return validationf("%s has unsupported option type", label)
	}
	if len(p.Enum) > 0 {
		var enumVals []json.RawMessage
		if err := decodeRawStrict(p.Enum, &enumVals); err == nil {
			canon := canonicalRaw(mustMarshal(v))
			found := false
			for _, er := range enumVals {
				if canonicalRaw(er) == canon {
					found = true
					break
				}
			}
			if !found {
				return validationf("%s is not one of the allowed enum values", label)
			}
		}
	}
	if p.Pattern != "" {
		if s, ok := v.(string); ok {
			re, err := regexp.Compile(p.Pattern)
			if err != nil || !re.MatchString(s) {
				return validationf("%s does not match pattern", label)
			}
		}
	}
	if num != "" {
		f, _ := strconv.ParseFloat(string(num), 64)
		if len(p.Minimum) > 0 {
			if min, ok := rawNumericValue(p.Minimum); ok && f < min {
				return validationf("%s is below minimum", label)
			}
		}
		if len(p.Maximum) > 0 {
			if max, ok := rawNumericValue(p.Maximum); ok && f > max {
				return validationf("%s exceeds maximum", label)
			}
		}
	}
	if s, ok := v.(string); ok {
		if len(p.MinLength) > 0 {
			if n, ok := rawInt(p.MinLength); ok && len([]rune(s)) < n {
				return validationf("%s is shorter than minLength", label)
			}
		}
		if len(p.MaxLength) > 0 {
			if n, ok := rawInt(p.MaxLength); ok && len([]rune(s)) > n {
				return validationf("%s exceeds maxLength", label)
			}
		}
	}
	return nil
}

func mustMarshal(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}
