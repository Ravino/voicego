package ctl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"voicego/internal/config"
	"voicego/internal/config/schema"
	"voicego/internal/configedit"
	"voicego/internal/ctlrt"
	"voicego/internal/ssipclient"
	"voicego/internal/tomlspan"
)

// FieldValue is the stable show/get JSON record (report §8.3).
type FieldValue struct {
	Selector    string `json:"selector,omitempty"`
	Value       any    `json:"value"`
	Source      string `json:"source"`
	ReloadClass string `json:"reload_class,omitempty"`
	Description string `json:"description,omitempty"`
	Modified    bool   `json:"modified"`
	Path        string `json:"path,omitempty"`
}

// valueEnv caches decoded files for one read operation over a view.
type valueEnv struct {
	v                *view
	loaded           *config.Loaded
	state            ctlrt.State
	live             *ssipclient.Snapshot
	liveReasonString string

	files map[string]*cachedFile
}

type cachedFile struct {
	m         map[string]any
	fromDraft bool
	exists    bool
	err       error
}

func newValueEnv(v *view, loaded *config.Loaded, state ctlrt.State) *valueEnv {
	return &valueEnv{v: v, loaded: loaded, state: state, files: map[string]*cachedFile{}}
}

func (e *valueEnv) mapFor(path string) (map[string]any, bool, bool, error) {
	if path == "" {
		return map[string]any{}, false, false, nil
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, false, false, err
	}
	key := filepath.Clean(abs)
	if cf, ok := e.files[key]; ok {
		return cf.m, cf.fromDraft, cf.exists, cf.err
	}
	cf := &cachedFile{}
	data, fromDraft, exists, err := e.v.readFile(key)
	if err != nil {
		cf.err = err
	} else if exists {
		cf.fromDraft = fromDraft
		cf.exists = true
		if len(bytes.TrimSpace(data)) == 0 {
			cf.m = map[string]any{}
		} else if m, derr := tomlspan.DecodeMap(data); derr != nil {
			cf.err = derr
		} else {
			cf.m = m
		}
	}
	if cf.m == nil && cf.err == nil {
		cf.m = map[string]any{}
	}
	e.files[key] = cf
	return cf.m, cf.fromDraft, cf.exists, cf.err
}

func pathEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// schemaKeyForSegments matches segments against a schema key path split on
// dots (mirrors configedit's planner semantics).
func schemaKeyForSegments(tbl schema.Table, segs []string) (schema.Key, bool) {
	for _, k := range tbl {
		if pathEqual(strings.Split(k.Path, "."), segs) {
			return k, true
		}
	}
	return schema.Key{}, false
}

// matchNamePrefix mirrors the configedit planner longest-known-name rule.
func matchNamePrefix(nameSegs, names []string) (string, int, bool) {
	bestName := ""
	bestCount := 0
	for _, n := range names {
		parts := strings.Split(n, ".")
		if len(parts) == 0 || len(parts) > len(nameSegs) {
			continue
		}
		if pathEqual(nameSegs[:len(parts)], parts) {
			if len(parts) > bestCount || (len(parts) == bestCount && n > bestName) {
				bestName = n
				bestCount = len(parts)
			}
		}
	}
	if bestCount == 0 {
		return "", 0, false
	}
	return bestName, bestCount, true
}

func isBareSegment(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}

func joinSelector(segs []string) string {
	parts := make([]string, len(segs))
	for i, s := range segs {
		if isBareSegment(s) {
			parts[i] = s
		} else {
			parts[i] = strconv.Quote(s)
		}
	}
	return strings.Join(parts, ".")
}

func mapLookup(m map[string]any, segs []string) (any, bool) {
	var cur any = m
	for _, s := range segs {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		v, ok := mm[s]
		if !ok {
			return nil, false
		}
		cur = v
	}
	return cur, true
}

func schemaDefault(k schema.Key) any {
	switch k.Kind {
	case schema.KindInteger:
		if k.Default == "" {
			return nil
		}
		if n, err := strconv.ParseInt(k.Default, 10, 64); err == nil {
			return n
		}
		return k.Default
	case schema.KindNumber:
		if k.Default == "" {
			return nil
		}
		if f, err := strconv.ParseFloat(k.Default, 64); err == nil {
			return f
		}
		return k.Default
	case schema.KindBoolean:
		if k.Default == "" {
			return nil
		}
		if b, err := strconv.ParseBool(k.Default); err == nil {
			return b
		}
		return k.Default
	case schema.KindStringList:
		if k.Default == "" {
			return []string{}
		}
		parts := strings.Split(k.Default, ",")
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			out = append(out, strings.TrimSpace(p))
		}
		return out
	default:
		return k.Default
	}
}

func sourceFor(fromDraft, exists bool) string {
	if !exists {
		return "default"
	}
	if fromDraft {
		return "draft"
	}
	return "file"
}

// fieldValue resolves one selector against the merged view.
func (e *valueEnv) fieldValue(ctx context.Context, raw string) (FieldValue, error) {
	sel, err := configedit.ParseSelector(raw)
	if err != nil {
		return FieldValue{}, err
	}
	segs := sel.Segments
	if len(segs) == 0 {
		return FieldValue{}, validationf("empty selector")
	}
	switch segs[0] {
	case "live", "voices":
		return e.liveValue(raw, segs)
	case "status":
		return e.statusValue(ctx, raw, segs)
	case "engines":
		if len(segs) >= 2 && segs[1] == "engine" {
			return e.engineStanzaValue(raw, segs)
		}
		return e.rootValue(raw, segs)
	case "engine":
		return e.engineConfigValue(raw, segs)
	case "endpoint":
		return e.endpointValue(raw, segs)
	}
	return e.rootValue(raw, segs)
}

func (e *valueEnv) rootValue(raw string, segs []string) (FieldValue, error) {
	k, ok := schemaKeyForSegments(schema.Root, segs)
	if !ok {
		return FieldValue{}, validationf("unknown selector %q", raw)
	}
	if k.Kind == schema.KindTable {
		return FieldValue{}, validationf("selector %q is a table, not a value", raw)
	}
	fv := FieldValue{
		Selector:    joinSelector(segs),
		ReloadClass: string(k.Reload),
		Description: k.Description,
		Path:        e.v.t.Path,
	}
	// Include lists are best shown from the effective loaded config.
	if k.Path == "include.output.path" || k.Path == "include.speech.path" {
		var paths []string
		if k.Path == "include.output.path" {
			for _, ent := range e.loaded.Root.Include.Output {
				paths = append(paths, ent.Path)
			}
		} else {
			for _, ent := range e.loaded.Root.Include.Speech {
				paths = append(paths, ent.Path)
			}
		}
		if paths == nil {
			paths = []string{}
		}
		m, fromDraft, exists, err := e.mapFor(e.v.t.Path)
		if err != nil {
			return FieldValue{}, validationf("decode %s: %v", e.v.t.Path, err)
		}
		if _, present := mapLookup(m, segs); present && exists {
			fv.Value = paths
			fv.Source = sourceFor(fromDraft, true)
			fv.Modified = true
			return fv, nil
		}
		fv.Value = paths
		fv.Source = "default"
		return fv, nil
	}
	m, fromDraft, exists, err := e.mapFor(e.v.t.Path)
	if err != nil {
		return FieldValue{}, validationf("decode %s: %v", e.v.t.Path, err)
	}
	if val, present := mapLookup(m, segs); present && exists {
		fv.Value = val
		fv.Source = sourceFor(fromDraft, true)
		fv.Modified = true
		return fv, nil
	}
	fv.Value = schemaDefault(k)
	fv.Source = "default"
	return fv, nil
}

func findEngineSpec(loaded *config.Loaded, name string) (config.EngineV2Spec, bool) {
	for _, en := range loaded.Root.Engines.Engine {
		if en.Name == name {
			return en, true
		}
	}
	return config.EngineV2Spec{}, false
}

func engineEntryPath(v *view, en config.EngineV2Spec) string {
	if en.DropIn {
		if en.DropInPath != "" {
			return en.DropInPath
		}
		return en.SourcePath
	}
	if v != nil && v.t.Path != "" {
		return v.t.Path
	}
	return en.SourcePath
}

func engineEntriesFromMap(m map[string]any) []map[string]any {
	eng, ok := m["engines"].(map[string]any)
	if !ok {
		return nil
	}
	raw, ok := eng["engine"]
	if !ok {
		return nil
	}
	items, ok := raw.([]any)
	if !ok {
		if ms, ok2 := raw.([]map[string]any); ok2 {
			return ms
		}
		return nil
	}
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		if mm, ok := it.(map[string]any); ok {
			out = append(out, mm)
		}
	}
	return out
}

func engineStanzaFieldOK(field string) bool {
	switch field {
	case "name", "enabled", "load", "config", "validate", "output_module":
		return true
	}
	return false
}

func (e *valueEnv) engineStanzaValue(raw string, segs []string) (FieldValue, error) {
	// engines.engine.<name>.<field>
	if len(segs) < 4 {
		return FieldValue{}, validationf("selector %q must be engines.engine.<name>.<field>", raw)
	}
	names := make([]string, 0, len(e.loaded.Root.Engines.Engine))
	for _, en := range e.loaded.Root.Engines.Engine {
		names = append(names, en.Name)
	}
	name, consumed, ok := matchNamePrefix(segs[2:], names)
	if !ok {
		return FieldValue{}, validationf("unknown engine %q in selector %q", strings.Join(segs[2:], "."), raw)
	}
	rest := segs[2+consumed:]
	if len(rest) != 1 {
		return FieldValue{}, validationf("selector %q must be engines.engine.<name>.<field>", raw)
	}
	field := rest[0]
	if !engineStanzaFieldOK(field) {
		return FieldValue{}, validationf("unknown engine field %q in selector %q", field, raw)
	}
	sk, ok := schema.Root.Lookup("engines.engine." + field)
	if !ok {
		return FieldValue{}, validationf("unknown engine field %q", field)
	}
	en, _ := findEngineSpec(e.loaded, name)
	path := engineEntryPath(e.v, en)
	canonSegs := []string{"engines", "engine", name, field}
	fv := FieldValue{
		Selector:    joinSelector(canonSegs),
		ReloadClass: string(sk.Reload),
		Description: sk.Description,
		Path:        path,
	}
	m, fromDraft, exists, err := e.mapFor(path)
	if err != nil {
		return FieldValue{}, validationf("decode %s: %v", path, err)
	}
	if exists {
		for _, ent := range engineEntriesFromMap(m) {
			n, _ := ent["name"].(string)
			if n != name {
				continue
			}
			if val, present := ent[field]; present {
				fv.Value = val
				fv.Source = sourceFor(fromDraft, true)
				fv.Modified = true
				return fv, nil
			}
			break
		}
	}
	fv.Value = schemaDefault(sk)
	if field == "name" {
		fv.Value = name
	}
	fv.Source = "default"
	return fv, nil
}

func (e *valueEnv) engineMetadata(name string) configedit.EngineMetadata {
	return e.v.engineMetadata(name)
}

func findPluginField(md configedit.EngineMetadata, segs []string) (key string, def any, hasDefault bool, desc string, found bool) {
	if md.Schema == nil {
		return "", nil, false, "", false
	}
	for i := range md.Schema.Fields {
		f := md.Schema.Fields[i]
		parts := strings.Split(strings.TrimSpace(f.Key), ".")
		if !pathEqual(parts, segs) {
			continue
		}
		if len(f.Default) > 0 && string(f.Default) != "null" {
			var v any
			if err := json.Unmarshal(f.Default, &v); err == nil {
				def = v
				hasDefault = true
			}
		}
		return f.Key, def, hasDefault, f.Description, true
	}
	return "", nil, false, "", false
}

func (e *valueEnv) engineConfigValue(raw string, segs []string) (FieldValue, error) {
	if len(segs) < 3 {
		return FieldValue{}, validationf("selector %q must be engine.<name>.<key>", raw)
	}
	names := make([]string, 0, len(e.loaded.Root.Engines.Engine))
	for _, en := range e.loaded.Root.Engines.Engine {
		names = append(names, en.Name)
	}
	name, consumed, ok := matchNamePrefix(segs[1:], names)
	if !ok {
		return FieldValue{}, validationf("unknown engine %q in selector %q", segs[1], raw)
	}
	keySegs := segs[1+consumed:]
	if len(keySegs) == 0 {
		return FieldValue{}, validationf("selector %q must be engine.<name>.<key>", raw)
	}
	en, _ := findEngineSpec(e.loaded, name)
	cfgPath := strings.TrimSpace(en.Config)
	if cfgPath == "" {
		// engine.<name>.<key> requires a configured engine config file.
		// Fall back to the plugin's default config path only if the file exists.
		return FieldValue{}, validationf("engine %q has no config file configured", name)
	}
	md := e.engineMetadata(name)
	canon := append([]string{"engine", name}, keySegs...)
	fv := FieldValue{
		Selector:    joinSelector(canon),
		ReloadClass: string(schema.ReloadLive),
		Path:        cfgPath,
	}
	key, def, hasDef, desc, found := findPluginField(md, keySegs)
	fv.Description = desc
	if md.Schema != nil && !found && !md.Schema.AdditionalKeys {
		return FieldValue{}, validationf("engine %q config schema has no key %q", name, key)
	}
	if found {
		fv.Description = desc
		_ = key
	}
	m, fromDraft, exists, err := e.mapFor(cfgPath)
	if err != nil {
		return FieldValue{}, validationf("decode %s: %v", cfgPath, err)
	}
	if val, present := mapLookup(m, keySegs); present && exists {
		fv.Value = val
		fv.Source = sourceFor(fromDraft, true)
		fv.Modified = true
		return fv, nil
	}
	if hasDef {
		fv.Value = def
		fv.Source = "default"
		return fv, nil
	}
	if md.Schema != nil && found {
		fv.Value = nil
		fv.Source = "default"
		return fv, nil
	}
	// Additional/unknown key with no schema default is unset.
	fv.Value = nil
	fv.Source = "default"
	return fv, nil
}

func (e *valueEnv) endpointValue(raw string, segs []string) (FieldValue, error) {
	if len(segs) < 3 {
		return FieldValue{}, validationf("selector %q must be endpoint.<id>.<key>", raw)
	}
	ids := make([]string, 0, len(e.loaded.Outputs))
	for _, o := range e.loaded.Outputs {
		ids = append(ids, o.EndpointID())
	}
	id, consumed, ok := matchNamePrefix(segs[1:], ids)
	if !ok {
		return FieldValue{}, validationf("unknown endpoint %q in selector %q", segs[1], raw)
	}
	keySegs := segs[1+consumed:]
	if len(keySegs) == 0 {
		return FieldValue{}, validationf("selector %q must be endpoint.<id>.<key>", raw)
	}
	idx := -1
	kind := ""
	for i, o := range e.loaded.Outputs {
		if o.EndpointID() == id {
			idx = i
			kind = o.Name
			break
		}
	}
	path := ""
	if idx >= 0 && idx < len(e.loaded.Root.Include.Output) {
		path = e.loaded.Root.Include.Output[idx].Path
	}
	tbl := schema.OutputTable(kind)
	hint, found := schemaKeyForSegments(tbl, keySegs)
	canon := append([]string{"endpoint", id}, keySegs...)
	fv := FieldValue{
		Selector:    joinSelector(canon),
		ReloadClass: string(schema.ReloadRestart),
		Path:        path,
	}
	m, fromDraft, exists, err := e.mapFor(path)
	if err != nil {
		return FieldValue{}, validationf("decode %s: %v", path, err)
	}
	if val, present := mapLookup(m, keySegs); present && exists {
		fv.Value = val
		fv.Source = sourceFor(fromDraft, true)
		fv.Modified = true
		if found {
			fv.Description = hint.Description
			fv.ReloadClass = string(hint.Reload)
		}
		return fv, nil
	}
	if !found {
		return FieldValue{}, validationf("unknown key %q for endpoint %q (%s)", strings.Join(keySegs, "."), id, kind)
	}
	fv.Value = schemaDefault(hint)
	fv.Description = hint.Description
	fv.ReloadClass = string(hint.Reload)
	fv.Source = "default"
	return fv, nil
}

func (e *valueEnv) liveValue(raw string, segs []string) (FieldValue, error) {
	if e.live == nil {
		reason := e.liveReason()
		return FieldValue{}, runtimef("%s", reason)
	}
	m := snapshotMap(e.live)
	var val any
	var ok bool
	if len(segs) == 1 {
		val = m
		ok = true
	} else {
		val, ok = mapLookup(m, segs[1:])
	}
	if !ok {
		return FieldValue{}, validationf("unknown live selector %q", raw)
	}
	return FieldValue{
		Selector: joinSelector(segs),
		Value:    val,
		Source:   "live",
		Path:     e.live.SocketPath,
	}, nil
}

func (e *valueEnv) liveReason() string {
	if e.liveReasonString != "" {
		return e.liveReasonString
	}
	if e.v == nil || e.loaded == nil {
		return "live SSIP unavailable"
	}
	_, reason := e.v.liveSocket(e.loaded, e.state)
	if reason == "" {
		reason = "live SSIP unavailable"
	}
	return reason
}

func snapshotMap(s *ssipclient.Snapshot) map[string]any {
	if s == nil {
		return map[string]any{}
	}
	data, err := json.Marshal(s)
	if err != nil {
		return map[string]any{}
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		return map[string]any{}
	}
	return m
}

func (e *valueEnv) statusValue(ctx context.Context, raw string, segs []string) (FieldValue, error) {
	rep, err := e.v.buildStatusReport(ctx, e.loaded, e.state, e.live, e.liveReason())
	if err != nil {
		return FieldValue{}, err
	}
	data, err := json.Marshal(rep)
	if err != nil {
		return FieldValue{}, validationf("encode status: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		return FieldValue{}, validationf("encode status: %v", err)
	}
	var val any
	var ok bool
	if len(segs) == 1 {
		val = m
		ok = true
	} else {
		val, ok = mapLookup(m, segs[1:])
	}
	if !ok {
		return FieldValue{}, validationf("unknown status selector %q", raw)
	}
	return FieldValue{
		Selector: joinSelector(segs),
		Value:    val,
		Source:   "merged",
		Path:     e.v.t.Path,
	}, nil
}

// formatValue renders a value for plain output. Strings are quoted when
// quoteStrings is true (show), and printed raw for get.
func formatValue(v any, quoteStrings bool) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		if quoteStrings {
			return strconv.Quote(x)
		}
		return x
	case bool:
		return strconv.FormatBool(x)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case uint64:
		return strconv.FormatUint(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case json.Number:
		return x.String()
	default:
		data, err := json.Marshal(x)
		if err != nil {
			return fmt.Sprint(x)
		}
		return string(data)
	}
}

func (e *valueEnv) rootKeysForSection(section string) []schema.Key {
	prefix := section + "."
	var out []schema.Key
	for _, k := range schema.Root {
		if !strings.HasPrefix(k.Path, prefix) {
			continue
		}
		if section == "engines" && strings.HasPrefix(k.Path, "engines.engine.") {
			continue
		}
		out = append(out, k)
	}
	return out
}

func (e *valueEnv) showSection(ctx context.Context, section string) ([]FieldValue, error) {
	switch section {
	case "runtime":
		return e.runtimeValues(), nil
	case "live":
		if e.live == nil {
			return nil, runtimef("%s", e.liveReason())
		}
		return e.liveValues(), nil
	case "voices":
		if e.live == nil {
			return nil, runtimef("%s", e.liveReason())
		}
		return e.liveValues(), nil
	case "status":
		fv, err := e.statusValue(ctx, "status", []string{"status"})
		if err != nil {
			return nil, err
		}
		return []FieldValue{fv}, nil
	}

	var out []FieldValue
	switch section {
	case "server", "ssip", "mtls", "transports", "defaults":
		for _, k := range e.rootKeysForSection(section) {
			segs := strings.Split(k.Path, ".")
			fv, err := e.rootValue(k.Path, segs)
			if err != nil {
				return nil, err
			}
			out = append(out, fv)
		}
	case "engines":
		for _, k := range e.rootKeysForSection("engines") {
			segs := strings.Split(k.Path, ".")
			fv, err := e.rootValue(k.Path, segs)
			if err != nil {
				return nil, err
			}
			out = append(out, fv)
		}
		for _, en := range e.loaded.Root.Engines.Engine {
			for _, field := range []string{"name", "enabled", "load", "config", "validate", "output_module"} {
				fv, err := e.engineStanzaValue("", []string{"engines", "engine", en.Name, field})
				if err != nil {
					return nil, err
				}
				out = append(out, fv)
			}
		}
	case "endpoints":
		vals, err := e.endpointValues()
		if err != nil {
			return nil, err
		}
		out = append(out, vals...)
	case "include":
		for _, k := range e.rootKeysForSection("include") {
			segs := strings.Split(k.Path, ".")
			fv, err := e.rootValue(k.Path, segs)
			if err != nil {
				return nil, err
			}
			// Multiple include entries are summarised by their effective
			// list; engine and endpoint views carry per-entry detail.
			out = append(out, fv)
			_ = k
		}
		// include.output.path returns the list already; no second value.
	case "all", "":
		for _, sec := range []string{"server", "ssip", "mtls", "transports", "defaults", "engines", "endpoints", "include"} {
			vals, err := e.showSection(ctx, sec)
			if err != nil {
				return nil, err
			}
			out = append(out, vals...)
		}
		out = append(out, e.runtimeValues()...)
		if e.live != nil {
			out = append(out, e.liveValues()...)
		}
	default:
		return nil, usagef("unknown show section %q (valid: all, server, ssip, mtls, transports, defaults, engines, endpoints, include, runtime, live, voices, status)", section)
	}
	return out, nil
}

func (e *valueEnv) endpointValues() ([]FieldValue, error) {
	var out []FieldValue
	seen := map[string]bool{}
	for _, o := range e.loaded.Outputs {
		id := o.EndpointID()
		kind := o.Name
		tbl := schema.OutputTable(kind)
		idx := -1
		for i, oo := range e.loaded.Outputs {
			if oo.EndpointID() == id && oo.Name == kind {
				idx = i
				break
			}
		}
		path := ""
		if idx >= 0 && idx < len(e.loaded.Root.Include.Output) {
			path = e.loaded.Root.Include.Output[idx].Path
		}
		rawKeys := []string{}
		m, fromDraft, exists, err := e.mapFor(path)
		if err == nil && exists {
			rawKeys = sortedKeys(m)
		}
		for _, k := range tbl {
			segs := append([]string{"endpoint", id}, strings.Split(k.Path, ".")...)
			fv, ferr := e.endpointValue("", segs)
			if ferr != nil {
				continue
			}
			key := fv.Selector
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, fv)
		}
		// Include extra top-level keys present in the endpoint file that are
		// not part of the schema hints.
		for _, rk := range rawKeys {
			if _, known := schemaKeyForSegments(tbl, strings.Split(rk, ".")); known {
				continue
			}
			segs := []string{"endpoint", id, rk}
			sel := joinSelector(segs)
			if seen[sel] {
				continue
			}
			val, _ := mapLookup(m, []string{rk})
			seen[sel] = true
			out = append(out, FieldValue{
				Selector:    sel,
				Value:       val,
				Source:      sourceFor(fromDraft, exists),
				ReloadClass: string(schema.ReloadRestart),
				Modified:    true,
				Path:        path,
			})
		}
	}
	return out, nil
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func runtimeSourceValue(selector string, value any) FieldValue {
	return FieldValue{
		Selector: selector,
		Value:    value,
		Source:   "runtime",
	}
}

func (e *valueEnv) runtimeValues() []FieldValue {
	st := e.state
	if !st.Present || st.Runtime == nil {
		marker := "absent"
		if st.ReadErr != nil && !errors.Is(st.ReadErr, fs.ErrNotExist) {
			marker = "runtime state unavailable: " + st.ReadErr.Error()
		}
		return []FieldValue{runtimeSourceValue("runtime.identity", marker)}
	}
	rt := st.Runtime
	if !st.Verified {
		msg := fmt.Sprintf("stale runtime.json (pid %d), daemon not verified: %s", rt.PID, st.Reason())
		return []FieldValue{
			runtimeSourceValue("runtime.identity", msg),
			runtimeSourceValue("runtime.pid", rt.PID),
			runtimeSourceValue("runtime.config_path", rt.ConfigPath),
		}
	}
	vals := []FieldValue{
		runtimeSourceValue("runtime.identity", "verified"),
		runtimeSourceValue("runtime.pid", rt.PID),
		runtimeSourceValue("runtime.exe", rt.Exe),
		runtimeSourceValue("runtime.started_at", rt.StartedAt),
		runtimeSourceValue("runtime.updated_at", rt.UpdatedAt),
		runtimeSourceValue("runtime.generation", rt.Generation),
		runtimeSourceValue("runtime.config_path", rt.ConfigPath),
		runtimeSourceValue("runtime.config_digest", rt.ConfigDigest),
		runtimeSourceValue("runtime.unix_socket", rt.Transport.UnixSocket),
		runtimeSourceValue("runtime.engines", rt.Engines),
	}
	if rt.LastReload != nil {
		vals = append(vals, runtimeSourceValue("runtime.last_reload", rt.LastReload))
	}
	return vals
}

func (e *valueEnv) liveValues() []FieldValue {
	m := snapshotMap(e.live)
	keys := []string{
		"socket_path", "queried_at", "requested_engine", "capabilities", "engines",
		"output_modules", "languages", "voices", "synthesis_voices", "defaults", "errors",
	}
	var out []FieldValue
	for _, k := range keys {
		v, ok := m[k]
		if !ok {
			continue
		}
		out = append(out, FieldValue{
			Selector: "live." + k,
			Value:    v,
			Source:   "live",
			Path:     e.live.SocketPath,
		})
	}
	return out
}
