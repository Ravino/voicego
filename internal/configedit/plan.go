package configedit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"

	"voicego/internal/config"
	"voicego/internal/config/schema"
	enginehost "voicego/internal/plugin"
	"voicego/internal/tomlspan"
)

// fileState is the in-memory state of one target file during Plan.
type fileState struct {
	logical  string
	resolved string
	existed  bool
	mode     os.FileMode
	origData []byte
	data     []byte
	deleted  bool
	touched  bool
}

type planner struct {
	s            *Service
	ctx          context.Context
	baseOverlay  map[string][]byte
	files        map[string]*fileState // keyed by resolved path
	byLogical    map[string]*fileState // keyed by cleaned absolute logical path
	summaries    []string
	warnings     []string
	restart      bool
	seedOutcomes []SeedOutcome
}

// Plan computes a pure in-memory ChangeSet for edits (report §4.1). It never
// writes to disk.
func (s *Service) Plan(ctx context.Context, edits []Edit) (*ChangeSet, error) {
	return s.plan(ctx, edits, PlanOptions{})
}

// PlanWithOptions is Plan with optional planning controls.
func (s *Service) PlanWithOptions(ctx context.Context, edits []Edit, opts PlanOptions) (*ChangeSet, error) {
	return s.plan(ctx, edits, opts)
}

func (s *Service) plan(ctx context.Context, edits []Edit, opts PlanOptions) (*ChangeSet, error) {
	if s == nil {
		return nil, errf(ExitOperational, "plan", "nil service")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, wrapErr(ExitOperational, "plan", err, "context")
	}
	if len(edits) == 0 {
		return nil, errf(ExitUsage, "plan", "no edits requested")
	}
	p := &planner{
		s:           s,
		ctx:         ctx,
		baseOverlay: make(map[string][]byte),
		files:       make(map[string]*fileState),
		byLogical:   make(map[string]*fileState),
	}
	for k, v := range opts.BaseOverlay {
		if k == "" {
			continue
		}
		abs, err := filepath.Abs(k)
		if err != nil {
			abs = filepath.Clean(k)
		}
		abs = filepath.Clean(abs)
		p.baseOverlay[abs] = append([]byte(nil), v...)
		if r, err := filepath.EvalSymlinks(abs); err == nil {
			p.baseOverlay[filepath.Clean(r)] = append([]byte(nil), v...)
		}
	}
	for i := range edits {
		if err := ctx.Err(); err != nil {
			return nil, wrapErr(ExitOperational, "plan", err, "context")
		}
		if err := p.applyEdit(edits[i]); err != nil {
			return nil, err
		}
	}
	return p.finalize(opts)
}

func cloneBytes(b []byte) []byte {
	if b == nil {
		return nil
	}
	return append([]byte(nil), b...)
}

func (p *planner) lookupBaseOverlay(abs, resolved string) ([]byte, bool) {
	if v, ok := p.baseOverlay[abs]; ok {
		return v, true
	}
	if resolved != "" {
		if v, ok := p.baseOverlay[filepath.Clean(resolved)]; ok {
			return v, true
		}
	}
	return nil, false
}

func (p *planner) loadState(logical string, allowMissing bool) (*fileState, error) {
	if strings.TrimSpace(logical) == "" {
		return nil, errf(ExitUsage, "plan", "empty target path")
	}
	abs, err := filepath.Abs(logical)
	if err != nil {
		return nil, wrapErr(ExitOperational, "plan", err, "resolve path %s", logical)
	}
	abs = filepath.Clean(abs)
	if st, ok := p.byLogical[abs]; ok {
		return st, nil
	}
	t, err := tomlspan.InspectTarget(abs)
	if err != nil {
		if errors.Is(err, tomlspan.ErrUnsafeTarget) {
			return nil, errf(ExitConflict, "plan", "unsafe config target %s: %v", abs, err)
		}
		return nil, wrapErr(ExitOperational, "plan", err, "inspect config target %s", abs)
	}
	ov, hasOV := p.lookupBaseOverlay(abs, t.Resolved)
	if !t.Exists && !allowMissing && !hasOV {
		return nil, errf(ExitValidation, "plan", "config file %s does not exist", abs)
	}
	if st, ok := p.files[t.Resolved]; ok {
		p.byLogical[abs] = st
		return st, nil
	}
	fs := &fileState{
		logical:  abs,
		resolved: t.Resolved,
		existed:  t.Exists,
		mode:     t.Mode,
		origData: cloneBytes(t.Data),
		data:     cloneBytes(t.Data),
	}
	if !t.Exists {
		fs.mode = 0o600
	}
	if hasOV {
		fs.data = cloneBytes(ov)
		fs.touched = true
	}
	p.files[t.Resolved] = fs
	p.byLogical[abs] = fs
	return fs, nil
}

func (p *planner) rootState() (*fileState, error) {
	return p.loadState(p.s.RootPath, false)
}

func decodeTarget(st *fileState) (*tomlspan.Document, map[string]any, error) {
	if st == nil {
		return nil, nil, errf(ExitOperational, "plan", "nil file state")
	}
	doc, err := tomlspan.Parse(st.data)
	if err != nil {
		return nil, nil, errf(ExitValidation, "plan", "parse %s: %v", st.logical, err)
	}
	m, err := tomlspan.DecodeMap(st.data)
	if err != nil {
		return nil, nil, errf(ExitValidation, "plan", "parse %s: %v", st.logical, err)
	}
	return doc, m, nil
}

func cloneAny(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = cloneAny(e)
		}
		return out
	case []map[string]any:
		out := make([]map[string]any, len(x))
		for i, e := range x {
			c, _ := cloneAny(e).(map[string]any)
			out[i] = c
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = cloneAny(e)
		}
		return out
	case []string:
		out := make([]string, len(x))
		copy(out, x)
		return out
	default:
		return v
	}
}

func cloneMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return cloneAny(m).(map[string]any)
}

func mapGetPath(m map[string]any, path []string) (any, bool) {
	if len(path) == 0 {
		return m, true
	}
	var cur any = m
	for _, seg := range path {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		v, ok := mm[seg]
		if !ok {
			return nil, false
		}
		cur = v
	}
	return cur, true
}

func mapSetPath(m map[string]any, path []string, value any) error {
	if len(path) == 0 {
		return errors.New("empty path")
	}
	cur := m
	for _, seg := range path[:len(path)-1] {
		next, ok := cur[seg]
		if !ok {
			nm := map[string]any{}
			cur[seg] = nm
			cur = nm
			continue
		}
		nm, ok := next.(map[string]any)
		if !ok {
			return fmt.Errorf("parent %q is not a table", seg)
		}
		cur = nm
	}
	cur[path[len(path)-1]] = cloneAny(value)
	return nil
}

// mapDeletePath removes path and prunes now-empty ancestor maps unless keepEmpty
// reports that an explicit TOML table block keeps the ancestor present.
func mapDeletePath(m map[string]any, path []string, keepEmpty func([]string) bool) bool {
	if len(path) == 0 {
		return false
	}
	parents := make([]map[string]any, len(path))
	cur := m
	ok := true
	for i, seg := range path[:len(path)-1] {
		parents[i] = cur
		next, exists := cur[seg]
		if !exists {
			ok = false
			break
		}
		nm, isMap := next.(map[string]any)
		if !isMap {
			ok = false
			break
		}
		cur = nm
	}
	if !ok {
		return false
	}
	last := path[len(path)-1]
	if _, exists := cur[last]; !exists {
		return false
	}
	delete(cur, last)
	for i := len(path) - 2; i >= 0; i-- {
		ancestor := path[:i+1]
		node := parents[i+1]
		if len(node) != 0 {
			break
		}
		if keepEmpty != nil && keepEmpty(ancestor) {
			break
		}
		delete(parents[i], path[i])
	}
	return true
}

func docHasExplicitTable(doc *tomlspan.Document, path []string) bool {
	if doc == nil {
		return false
	}
	for _, blk := range doc.Blocks {
		if blk.Kind == tomlspan.BlockTable && pathEqual(blk.Path, path) {
			return true
		}
	}
	return false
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

func describeDiff(cs []tomlspan.SemanticChange) string {
	if len(cs) == 0 {
		return "(none)"
	}
	limit := len(cs)
	if limit > 3 {
		limit = 3
	}
	parts := make([]string, 0, limit)
	for _, c := range cs[:limit] {
		parts = append(parts, string(c.Kind)+" "+c.Path)
	}
	s := strings.Join(parts, ", ")
	if len(cs) > limit {
		s += fmt.Sprintf(" (+%d more)", len(cs)-limit)
	}
	return s
}

// commitDoc validates the mandatory round-trip proof (decoded candidate equals
// expected) and installs the candidate bytes into st.
func (p *planner) commitDoc(st *fileState, doc *tomlspan.Document, expected map[string]any, op, selector string) error {
	candidate := doc.Bytes()
	after, err := tomlspan.DecodeMap(candidate)
	if err != nil {
		return errf(ExitValidation, op, "round-trip proof: candidate does not parse: %v", err)
	}
	if !tomlspan.EqualMaps(after, expected) {
		diff := tomlspan.DiffMaps(after, expected)
		return errf(ExitValidation, op, "round-trip proof failed for %s: %s", selector, describeDiff(diff))
	}
	st.data = cloneBytes(candidate)
	st.touched = true
	return nil
}

func tomlspanError(op, selector string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, tomlspan.ErrUnsupportedLayout) {
		return errf(ExitValidation, op, "%s: %v; use interactive edit for this layout", selector, err)
	}
	if errors.Is(err, tomlspan.ErrKeyNotFound) {
		return errf(ExitValidation, op, "%s: key not found", selector)
	}
	if errors.Is(err, tomlspan.ErrKeyExists) {
		return errf(ExitValidation, op, "%s: key already exists", selector)
	}
	return wrapErr(ExitOperational, op, err, "%s", selector)
}

func (p *planner) addSummary(format string, args ...any) {
	p.summaries = append(p.summaries, fmt.Sprintf(format, args...))
}

func (p *planner) addWarning(format string, args ...any) {
	w := fmt.Sprintf(format, args...)
	for _, existing := range p.warnings {
		if existing == w {
			return
		}
	}
	p.warnings = append(p.warnings, w)
}

func (p *planner) applyEdit(e Edit) error {
	op := e.Op
	if op == "" && e.Selector != "" {
		op = OpSet
		e.Op = op
	}
	switch op {
	case OpSet, OpUnset, OpSeedKey:
		if strings.TrimSpace(e.Selector) == "" {
			return errf(ExitUsage, "plan", "%s requires a selector", op)
		}
		sel, err := ParseSelector(e.Selector)
		if err != nil {
			return err
		}
		return p.applySelector(sel, e)
	case OpAddEngine:
		return p.addEngine(e)
	case OpRemoveEngine:
		return p.removeEngine(e)
	case OpEnableEngine:
		return p.setEngineEnabled(e, true)
	case OpDisableEngine:
		return p.setEngineEnabled(e, false)
	case OpAddEndpoint:
		return p.addEndpoint(e)
	case OpRemoveEndpoint:
		return p.removeEndpoint(e)
	case OpSeedFile:
		return p.seedFile(e)
	case OpReplaceFile:
		return p.replaceFile(e)
	case OpDeleteFile:
		return p.deleteFile(e)
	default:
		return errf(ExitUsage, "plan", "unknown edit op %q", e.Op)
	}
}

func (p *planner) applySelector(sel Selector, e Edit) error {
	segs := sel.Segments
	if len(segs) == 0 {
		return errf(ExitValidation, "plan", "empty selector")
	}
	switch segs[0] {
	case "live", "voices", "status":
		return errf(ExitValidation, "plan", "selector %s is read-only live data", sel.Raw)
	case "engines":
		if len(segs) >= 2 && segs[1] == "engine" {
			return p.applyRootEngineSelector(sel, e)
		}
	case "include":
		if len(segs) >= 2 && segs[1] == "output" {
			return errf(ExitValidation, "plan", "include.output is managed by endpoint verbs, not raw %s", e.Op)
		}
	case "engine":
		return p.applyEngineConfigSelector(sel, e)
	case "endpoint":
		return p.applyEndpointSelector(sel, e)
	}
	return p.applyRootSelector(sel, e)
}

func schemaKeyForSegments(tbl schema.Table, segs []string) (schema.Key, bool) {
	for _, k := range tbl {
		parts := strings.Split(k.Path, ".")
		if pathEqual(parts, segs) {
			return k, true
		}
	}
	return schema.Key{}, false
}

func (p *planner) applyRootSelector(sel Selector, e Edit) error {
	segs := sel.Segments
	if len(segs) >= 2 && segs[0] == "engines" && segs[1] == "engine" {
		return errf(ExitValidation, "plan", "engines.engine must address an entry field: engines.engine.<name>.<field>")
	}
	k, ok := schemaKeyForSegments(p.s.schemaTable(), segs)
	if !ok {
		return errf(ExitValidation, "plan", "unknown or unsupported selector %s", sel.Raw)
	}
	if k.Path == "include.output.path" || strings.HasPrefix(k.Path, "include.") {
		return errf(ExitValidation, "plan", "selector %s is managed by include/endpoint operations, not raw %s", sel.Raw, e.Op)
	}
	if k.Kind == schema.KindTable {
		return errf(ExitValidation, "plan", "selector %s is a table; edit it with the interactive editor", sel.Raw)
	}
	st, err := p.rootState()
	if err != nil {
		return err
	}
	doc, orig, err := decodeTarget(st)
	if err != nil {
		return err
	}
	expected := cloneMap(orig)
	switch e.Op {
	case OpSet:
		c, err := coerceForKind(e.Value, k.Kind, k.Enum, k.Min, k.Max)
		if err != nil {
			return errf(ExitValidation, "set", "%s: %v", sel.Raw, err)
		}
		if err := doc.Set(segs, c.Raw); err != nil {
			return tomlspanError("set", sel.Raw, err)
		}
		if err := mapSetPath(expected, segs, c.Decoded); err != nil {
			return errf(ExitValidation, "set", "%s: %v", sel.Raw, err)
		}
		if err := p.commitDoc(st, doc, expected, "set", sel.Raw); err != nil {
			return err
		}
		p.addSummary("set %s = %s", sel.Raw, c.Raw)
	case OpUnset:
		if _, exists := mapGetPath(orig, segs); !exists {
			return errf(ExitValidation, "unset", "%s: key is not set", sel.Raw)
		}
		if err := doc.Unset(segs); err != nil {
			return tomlspanError("unset", sel.Raw, err)
		}
		keep := func(path []string) bool { return docHasExplicitTable(doc, path) }
		mapDeletePath(expected, segs, keep)
		if err := p.commitDoc(st, doc, expected, "unset", sel.Raw); err != nil {
			return err
		}
		p.addSummary("unset %s", sel.Raw)
	default:
		return errf(ExitUsage, "plan", "unsupported op %s for selector %s", e.Op, sel.Raw)
	}
	if k.Reload == schema.ReloadRestart {
		p.restart = true
	}
	return nil
}

// engineRecord is one effective engine entry used for selector resolution.
type engineRecord struct {
	Name   string
	Config string
	Root   bool
}

func (p *planner) applyRootEngineSelector(sel Selector, e Edit) error {
	segs := sel.Segments
	st, err := p.rootState()
	if err != nil {
		return err
	}
	doc, orig, err := decodeTarget(st)
	if err != nil {
		return err
	}
	entered, err := engineEntriesFromMap(orig)
	if err != nil {
		return errf(ExitValidation, "plan", "root engines: %v", err)
	}
	var names []string
	for _, ent := range entered {
		if n, ok := ent["name"].(string); ok && n != "" {
			names = append(names, n)
		}
	}
	name, consumed, ok := matchNamePrefix(segs[2:], names)
	if !ok || len(segs) < 2+consumed+1 {
		return errf(ExitValidation, "plan", "selector %s does not name a configured root [[engines.engine]] entry", sel.Raw)
	}
	fieldSegs := segs[2+consumed:]
	field := ""
	if len(fieldSegs) == 1 {
		field = fieldSegs[0]
	}
	if len(fieldSegs) != 1 {
		return errf(ExitValidation, "plan", "%s: engine stanza fields are not nested", sel.Raw)
	}
	if field == "name" {
		return errf(ExitValidation, "plan", "%s: the engine name is read-only; use engine add/remove", sel.Raw)
	}
	if field != "enabled" && field != "load" && field != "config" && field != "validate" && field != "output_module" {
		return errf(ExitValidation, "plan", "%s: unknown engine stanza field %q", sel.Raw, field)
	}
	idx := -1
	for i, ent := range entered {
		if n, _ := ent["name"].(string); n == name {
			idx = i
			break
		}
	}
	if idx < 0 {
		return errf(ExitValidation, "plan", "engine %q is not a root [[engines.engine]] entry", name)
	}
	k, _ := schemaKeyForSegments(p.s.schemaTable(), []string{"engines", "engine", field})
	expected := cloneMap(orig)
	expEngines := expected["engines"].(map[string]any)
	expList := expEngines["engine"].([]map[string]any)
	if idx >= len(expList) {
		return errf(ExitOperational, "plan", "internal: engine index mismatch")
	}
	switch e.Op {
	case OpSet:
		c, err := coerceForKind(e.Value, k.Kind, k.Enum, k.Min, k.Max)
		if err != nil {
			return errf(ExitValidation, "set", "%s: %v", sel.Raw, err)
		}
		if err := doc.SetArrayTableKey([]string{"engines", "engine"}, name, []string{field}, c.Raw); err != nil {
			return tomlspanError("set", sel.Raw, err)
		}
		expList[idx][field] = c.Decoded
		if err := p.commitDoc(st, doc, expected, "set", sel.Raw); err != nil {
			return err
		}
		p.addSummary("set %s = %s", sel.Raw, c.Raw)
	case OpUnset:
		if _, has := entered[idx][field]; !has {
			return errf(ExitValidation, "unset", "%s: field is not set on engine %q", sel.Raw, name)
		}
		if err := doc.UnsetArrayTableKey([]string{"engines", "engine"}, name, []string{field}); err != nil {
			return tomlspanError("unset", sel.Raw, err)
		}
		delete(expList[idx], field)
		if err := p.commitDoc(st, doc, expected, "unset", sel.Raw); err != nil {
			return err
		}
		p.addSummary("unset %s", sel.Raw)
	default:
		return errf(ExitUsage, "plan", "unsupported op %s for selector %s", e.Op, sel.Raw)
	}
	return nil
}

func engineEntriesFromMap(m map[string]any) ([]map[string]any, error) {
	v, ok := m["engines"]
	if !ok {
		return nil, nil
	}
	em, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("engines is not a table")
	}
	ev, ok := em["engine"]
	if !ok {
		return nil, nil
	}
	switch x := ev.(type) {
	case []map[string]any:
		return x, nil
	case []any:
		out := make([]map[string]any, 0, len(x))
		for i, item := range x {
			im, ok := item.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("engines.engine[%d] is not a table", i)
			}
			out = append(out, im)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("engines.engine is not an array of tables")
	}
}

func includePathsFromMap(m map[string]any) ([]map[string]any, []string, error) {
	v, ok := m["include"]
	if !ok {
		return nil, nil, nil
	}
	im, ok := v.(map[string]any)
	if !ok {
		return nil, nil, fmt.Errorf("include is not a table")
	}
	ov, ok := im["output"]
	if !ok {
		return nil, nil, nil
	}
	var entries []map[string]any
	switch x := ov.(type) {
	case []map[string]any:
		entries = x
	case []any:
		for i, item := range x {
			em, ok := item.(map[string]any)
			if !ok {
				return nil, nil, fmt.Errorf("include.output[%d] is not a table", i)
			}
			entries = append(entries, em)
		}
	default:
		return nil, nil, fmt.Errorf("include.output is not an array of tables")
	}
	paths := make([]string, 0, len(entries))
	for _, ent := range entries {
		pth, _ := ent["path"].(string)
		paths = append(paths, pth)
	}
	return entries, paths, nil
}

// matchNamePrefix matches the longest known name (which may contain dots)
// against segments and returns its consumed segment count.
func matchNamePrefix(segments []string, names []string) (string, int, bool) {
	bestName := ""
	bestConsumed := 0
	for _, name := range names {
		if name == "" {
			continue
		}
		// Whole name as a single segment (quoted selector segment).
		if len(segments) >= 1 && segments[0] == name && 1 > bestConsumed {
			bestName, bestConsumed = name, 1
		}
		parts := strings.Split(name, ".")
		if len(parts) == 0 || len(parts) > len(segments) {
			continue
		}
		matched := true
		for i, part := range parts {
			if segments[i] != part {
				matched = false
				break
			}
		}
		if matched && (len(parts) > bestConsumed || (len(parts) == bestConsumed && name > bestName)) {
			bestName, bestConsumed = name, len(parts)
		}
	}
	return bestName, bestConsumed, bestConsumed > 0
}

// candidateOverlay builds the loader overlay for files touched by the
// current plan (and any draft base overlay) so planning observes the same
// effective configuration the loader will use after apply.
func (p *planner) candidateOverlay() map[string][]byte {
	ov := make(map[string][]byte, len(p.baseOverlay)+len(p.files))
	for k, v := range p.baseOverlay {
		ov[k] = cloneBytes(v)
	}
	for res, st := range p.files {
		if st.deleted {
			delete(ov, res)
			delete(ov, st.logical)
			continue
		}
		if !st.touched && bytes.Equal(st.data, st.origData) {
			continue
		}
		ov[st.logical] = cloneBytes(st.data)
		if res != "" {
			ov[res] = cloneBytes(st.data)
		}
	}
	return ov
}

// effectiveEngines returns the effective engine set (root plus engines.d
// drop-ins) from the same loader the daemon uses, including planner edits and
// drop-in validation. Malformed, unsafe (symlink/non-regular/world-writable or
// oversized) drop-ins fail here with ExitValidation instead of being silently
// skipped and diverging from what apply/load will see.
func (p *planner) effectiveEngines() ([]engineRecord, error) {
	loaded, err := config.LoadWithOverlay(p.ctx, p.s.RootPath, config.Overlay(p.candidateOverlay()))
	if err != nil {
		return nil, &Error{Code: ExitValidation, Op: "plan", Msg: err.Error(), Err: err, Paths: []string{p.s.RootPath}}
	}
	seen := make(map[string]bool)
	var out []engineRecord
	for _, ent := range loaded.Root.Engines.Engine {
		if ent.Name == "" || seen[ent.Name] {
			continue
		}
		seen[ent.Name] = true
		out = append(out, engineRecord{Name: ent.Name, Config: os.ExpandEnv(ent.Config), Root: !ent.DropIn})
	}
	return out, nil
}

func findPluginField(sc *enginehost.PluginConfigSchema, segs []string) (*enginehost.PluginConfigField, bool) {
	if sc == nil {
		return nil, false
	}
	for i := range sc.Fields {
		f := &sc.Fields[i]
		parts := strings.Split(strings.TrimSpace(f.Key), ".")
		if pathEqual(parts, segs) {
			return f, true
		}
	}
	return nil, false
}

func (p *planner) applyEngineConfigSelector(sel Selector, e Edit) error {
	segs := sel.Segments
	if len(segs) < 3 {
		return errf(ExitValidation, "plan", "selector %s must be engine.<name>.<key-path>", sel.Raw)
	}
	engines, err := p.effectiveEngines()
	if err != nil {
		return err
	}
	var names []string
	for _, en := range engines {
		if en.Name != "" {
			names = append(names, en.Name)
		}
	}
	name, consumed, ok := matchNamePrefix(segs[1:], names)
	if !ok {
		return errf(ExitValidation, "plan", "selector %s: unknown configured engine", sel.Raw)
	}
	keySegs := segs[1+consumed:]
	if len(keySegs) == 0 {
		return errf(ExitValidation, "plan", "selector %s: missing engine config key", sel.Raw)
	}
	var rec *engineRecord
	for i := range engines {
		if engines[i].Name == name {
			rec = &engines[i]
			break
		}
	}
	if rec == nil || rec.Config == "" {
		return errf(ExitValidation, "plan", "engine %q has no config file configured", name)
	}
	st, err := p.loadState(rec.Config, true)
	if err != nil {
		return err
	}
	md := p.s.engineMetadata(name)
	if md.Warning != "" {
		p.addWarning("engine %s: %s", name, md.Warning)
	}
	if e.Op == OpSeedKey {
		return p.applySeedKey(name, sel, keySegs, st, md, e)
	}
	if !st.existed && !st.touched {
		if !e.Create && e.Op == OpSet {
			return errf(ExitValidation, "set", "engine config %s does not exist; pass --create to seed it from the manifest template", st.logical)
		}
		if e.Op == OpSet {
			if md.TemplateErr != nil {
				return errf(ExitValidation, "set", "engine %s: config template: %v", name, md.TemplateErr)
			}
			if !md.HasTemplate {
				return errf(ExitValidation, "set", "engine %s has no config_template; cannot create %s", name, st.logical)
			}
			if diags := lintEngineConfig(p.s, name, md, md.Template); hasErrorDiag(diags) {
				return &Error{Code: ExitValidation, Op: "set", Msg: fmt.Sprintf("engine %s config template does not validate", name), Diagnostics: diags}
			}
			st.data = cloneBytes(md.Template)
			st.touched = true
		} else {
			return errf(ExitValidation, "unset", "engine config %s does not exist", st.logical)
		}
	}
	doc, orig, err := decodeTarget(st)
	if err != nil {
		return err
	}
	expected := cloneMap(orig)
	var schemaV1 *enginehost.PluginConfigSchema
	if md.HasSchema {
		schemaV1 = md.Schema
	}
	field, hasField := findPluginField(schemaV1, keySegs)
	switch e.Op {
	case OpSet:
		var c coercedValue
		if hasField {
			if field.Type == pluginTypeTable {
				mm, ok := asStringMap(e.Value)
				if !ok {
					return errf(ExitValidation, "set", "%s: field %q is a table; edit it with the interactive editor", sel.Raw, field.Key)
				}
				var cerr error
				c, cerr = coerceInlineTable(mm)
				if cerr != nil {
					return errf(ExitValidation, "set", "%s: %v", sel.Raw, cerr)
				}
			} else {
				var cerr error
				c, cerr = coercePluginField(*field, e.Value)
				if cerr != nil {
					return errf(ExitValidation, "set", "%s: %v", sel.Raw, cerr)
				}
			}
		} else {
			if schemaV1 != nil && !schemaV1.AdditionalKeys {
				return errf(ExitValidation, "set", "%s: key is not declared in engine %s config_schema (additional_keys=false)", sel.Raw, name)
			}
			old, haveOld := lookupKeySegs(orig, keySegs)
			if !haveOld {
				allowNew := schemaV1 != nil && schemaV1.AdditionalKeys
				if schemaV1 == nil && e.AllowNewKey {
					allowNew = true
				}
				if !allowNew {
					return errf(ExitValidation, "set", "%s: new key requires --allow-new-key (engine %s has no schema entry)", sel.Raw, name)
				}
			}
			var cerr error
			c, cerr = coerceGeneric(e.Value, old, haveOld)
			if cerr != nil {
				return errf(ExitValidation, "set", "%s: %v", sel.Raw, cerr)
			}
		}
		if err := doc.Set(keySegs, c.Raw); err != nil {
			return tomlspanError("set", sel.Raw, err)
		}
		if err := mapSetPath(expected, keySegs, c.Decoded); err != nil {
			return errf(ExitValidation, "set", "%s: %v", sel.Raw, err)
		}
		if err := p.commitDoc(st, doc, expected, "set", sel.Raw); err != nil {
			return err
		}
		p.addSummary("set %s = %s", sel.Raw, c.Raw)
	case OpUnset:
		if _, exists := mapGetPath(orig, keySegs); !exists {
			return errf(ExitValidation, "unset", "%s: key is not set", sel.Raw)
		}
		if err := doc.Unset(keySegs); err != nil {
			return tomlspanError("unset", sel.Raw, err)
		}
		keep := func(path []string) bool { return docHasExplicitTable(doc, path) }
		mapDeletePath(expected, keySegs, keep)
		if err := p.commitDoc(st, doc, expected, "unset", sel.Raw); err != nil {
			return err
		}
		p.addSummary("unset %s", sel.Raw)
	default:
		return errf(ExitUsage, "plan", "unsupported op %s for selector %s", e.Op, sel.Raw)
	}
	return nil
}

func (p *planner) addSeedOutcome(o SeedOutcome) {
	p.seedOutcomes = append(p.seedOutcomes, o)
}

// SeedValueReplaceable reports whether an existing runtime config value is
// effectively unset: a blank string or a documented placeholder path. A
// one-time seed may replace such a value; any other existing value is kept.
func SeedValueReplaceable(v any) bool {
	s, ok := v.(string)
	if !ok {
		return false
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return true
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "/path/to/") || strings.HasPrefix(lower, "path/to/") {
		return true
	}
	return strings.HasPrefix(s, "<") && strings.HasSuffix(s, ">")
}

// applySeedKey creates the engine config from its template when absent and
// inserts a runtime key when the file is newly created, the key is absent, or
// the existing value is blank/placeholder. Genuine existing user values are
// never overwritten.
func (p *planner) applySeedKey(name string, sel Selector, keySegs []string, st *fileState, md EngineMetadata, e Edit) error {
	if !st.existed && !st.touched {
		if md.TemplateErr != nil {
			return errf(ExitValidation, "seed-key", "engine %s: config template: %v", name, md.TemplateErr)
		}
		if !md.HasTemplate {
			return errf(ExitValidation, "seed-key", "engine %s has no config_template; cannot create %s", name, st.logical)
		}
		if diags := lintEngineConfig(p.s, name, md, md.Template); hasErrorDiag(diags) {
			return &Error{Code: ExitValidation, Op: "seed-key", Msg: fmt.Sprintf("engine %s config template does not validate", name), Diagnostics: diags}
		}
		st.data = cloneBytes(md.Template)
		st.touched = true
	}
	doc, orig, err := decodeTarget(st)
	if err != nil {
		return err
	}
	if existing, exists := mapGetPath(orig, keySegs); exists && st.existed && !SeedValueReplaceable(existing) {
		p.addSeedOutcome(SeedOutcome{Tag: e.SeedTag, Selector: sel.Raw, Value: e.Value, Skipped: true, Reason: "key_present"})
		p.addSummary("keep existing %s", sel.Raw)
		return nil
	}
	var schemaV1 *enginehost.PluginConfigSchema
	if md.HasSchema {
		schemaV1 = md.Schema
	}
	field, hasField := findPluginField(schemaV1, keySegs)
	if !hasField {
		return errf(ExitValidation, "seed-key", "%s: key is not declared in engine %s runtime config", sel.Raw, name)
	}
	if field.Type == pluginTypeTable {
		return errf(ExitValidation, "seed-key", "%s: field %q is a table and cannot be seeded", sel.Raw, field.Key)
	}
	c, cerr := coercePluginField(*field, e.Value)
	if cerr != nil {
		return errf(ExitValidation, "seed-key", "%s: %v", sel.Raw, cerr)
	}
	expected := cloneMap(orig)
	if err := doc.Set(keySegs, c.Raw); err != nil {
		return tomlspanError("seed-key", sel.Raw, err)
	}
	if err := mapSetPath(expected, keySegs, c.Decoded); err != nil {
		return errf(ExitValidation, "seed-key", "%s: %v", sel.Raw, err)
	}
	if err := p.commitDoc(st, doc, expected, "seed-key", sel.Raw); err != nil {
		return err
	}
	p.addSeedOutcome(SeedOutcome{Tag: e.SeedTag, Selector: sel.Raw, Value: c.Decoded, Applied: true})
	p.addSummary("seed %s = %s", sel.Raw, c.Raw)
	return nil
}

func asStringMap(v any) (map[string]any, bool) {
	switch x := v.(type) {
	case map[string]any:
		return x, true
	case map[string]string:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = e
		}
		return out, true
	default:
		return nil, false
	}
}

func lookupKeySegs(m map[string]any, segs []string) (any, bool) {
	return mapGetPath(m, segs)
}

func hasErrorDiag(diags []Diagnostic) bool {
	for _, d := range diags {
		if d.Severity == SeverityError {
			return true
		}
	}
	return false
}

// endpointRecord describes one included output endpoint.
type endpointRecord struct {
	ID             string
	Kind           string
	LogicalPath    string // expanded absolute file path
	RawIncludePath string // path as stored in [[include.output]]
	IncludeIndex   int
}

func (p *planner) scanEndpoints() ([]endpointRecord, map[string]any, error) {
	rootSt, err := p.rootState()
	if err != nil {
		return nil, nil, err
	}
	_, rootMap, err := decodeTarget(rootSt)
	if err != nil {
		return nil, nil, err
	}
	entries, paths, err := includePathsFromMap(rootMap)
	if err != nil {
		return nil, nil, errf(ExitValidation, "plan", "root include.output: %v", err)
	}
	var out []endpointRecord
	for i, raw := range paths {
		expanded := os.ExpandEnv(raw)
		abs := expanded
		if !filepath.IsAbs(abs) {
			if a, aerr := filepath.Abs(abs); aerr == nil {
				abs = a
			}
		}
		abs = filepath.Clean(abs)
		st, serr := p.loadState(abs, true)
		if serr != nil {
			return nil, nil, serr
		}
		if !st.existed && len(st.data) == 0 {
			return nil, nil, errf(ExitValidation, "plan", "included output config %s (%s) is missing", raw, abs)
		}
		m, derr := tomlspan.DecodeMap(st.data)
		if derr != nil {
			return nil, nil, errf(ExitValidation, "plan", "parse output config %s: %v", st.logical, derr)
		}
		id := ""
		if s, ok := m["endpoint"].(string); ok && s != "" {
			id = s
		} else if s, ok := m["name"].(string); ok {
			id = s
		}
		kind, _ := m["name"].(string)
		rec := endpointRecord{
			ID:             id,
			Kind:           kind,
			LogicalPath:    abs,
			RawIncludePath: raw,
			IncludeIndex:   i,
		}
		_ = entries
		out = append(out, rec)
	}
	return out, rootMap, nil
}

func (p *planner) applyEndpointSelector(sel Selector, e Edit) error {
	segs := sel.Segments
	if len(segs) < 3 {
		return errf(ExitValidation, "plan", "selector %s must be endpoint.<id>.<key-path>", sel.Raw)
	}
	recs, _, err := p.scanEndpoints()
	if err != nil {
		return err
	}
	var ids []string
	for _, r := range recs {
		if r.ID != "" {
			ids = append(ids, r.ID)
		}
	}
	id, consumed, ok := matchNamePrefix(segs[1:], ids)
	if !ok {
		return errf(ExitValidation, "plan", "selector %s: unknown endpoint id", sel.Raw)
	}
	keySegs := segs[1+consumed:]
	if len(keySegs) == 0 {
		return errf(ExitValidation, "plan", "selector %s: missing endpoint key", sel.Raw)
	}
	var rec *endpointRecord
	for i := range recs {
		if recs[i].ID == id {
			rec = &recs[i]
			break
		}
	}
	if rec == nil {
		return errf(ExitValidation, "plan", "unknown endpoint id %q", id)
	}
	st, err := p.loadState(rec.LogicalPath, false)
	if err != nil {
		return err
	}
	doc, orig, err := decodeTarget(st)
	if err != nil {
		return err
	}
	expected := cloneMap(orig)
	hints := schema.OutputTable(rec.Kind)
	hintKey, hasHint := schemaKeyForSegments(hints, keySegs)
	switch e.Op {
	case OpSet:
		var c coercedValue
		if hasHint {
			if hintKey.Kind == schema.KindTable {
				return errf(ExitValidation, "set", "%s: table key; edit it with the interactive editor", sel.Raw)
			}
			var cerr error
			c, cerr = coerceForKind(e.Value, hintKey.Kind, hintKey.Enum, hintKey.Min, hintKey.Max)
			if cerr != nil {
				return errf(ExitValidation, "set", "%s: %v", sel.Raw, cerr)
			}
		} else {
			old, haveOld := mapGetPath(orig, keySegs)
			var cerr error
			c, cerr = coerceGeneric(e.Value, old, haveOld)
			if cerr != nil {
				return errf(ExitValidation, "set", "%s: %v", sel.Raw, cerr)
			}
		}
		if err := doc.Set(keySegs, c.Raw); err != nil {
			return tomlspanError("set", sel.Raw, err)
		}
		if err := mapSetPath(expected, keySegs, c.Decoded); err != nil {
			return errf(ExitValidation, "set", "%s: %v", sel.Raw, err)
		}
		if err := p.commitDoc(st, doc, expected, "set", sel.Raw); err != nil {
			return err
		}
		p.addSummary("set %s = %s", sel.Raw, c.Raw)
	case OpUnset:
		if _, exists := mapGetPath(orig, keySegs); !exists {
			return errf(ExitValidation, "unset", "%s: key is not set", sel.Raw)
		}
		if err := doc.Unset(keySegs); err != nil {
			return tomlspanError("unset", sel.Raw, err)
		}
		keep := func(path []string) bool { return docHasExplicitTable(doc, path) }
		mapDeletePath(expected, keySegs, keep)
		if err := p.commitDoc(st, doc, expected, "unset", sel.Raw); err != nil {
			return err
		}
		p.addSummary("unset %s", sel.Raw)
	default:
		return errf(ExitUsage, "plan", "unsupported op %s for selector %s", e.Op, sel.Raw)
	}
	p.restart = true
	return nil
}

func engineSpecFromEdit(e Edit) (*EngineSpec, error) {
	spec := e.Engine
	if spec == nil {
		if e.Name == "" {
			return nil, errf(ExitUsage, "plan", "engine operation requires an engine name")
		}
		spec = &EngineSpec{Name: e.Name}
	}
	if strings.TrimSpace(spec.Name) == "" {
		return nil, errf(ExitUsage, "plan", "engine name is required")
	}
	if !enginehost.ValidEngineName(spec.Name) {
		return nil, errf(ExitValidation, "plan", "invalid engine name %q", spec.Name)
	}
	return spec, nil
}

func renderEngineStanza(spec *EngineSpec) (string, map[string]any, error) {
	m := map[string]any{"name": spec.Name}
	var b strings.Builder
	b.WriteString("[[engines.engine]]\n")
	b.WriteString("name = " + tomlspan.FormatString(spec.Name) + "\n")
	if spec.Enabled != nil {
		raw, err := tomlspan.FormatValue(*spec.Enabled)
		if err != nil {
			return "", nil, err
		}
		b.WriteString("enabled = " + raw + "\n")
		m["enabled"] = *spec.Enabled
	}
	fields := []struct {
		name string
		val  string
		kind schema.Kind
	}{
		{"load", spec.Load, schema.KindEnum},
		{"config", spec.Config, schema.KindPath},
		{"validate", spec.Validate, schema.KindEnum},
		{"output_module", spec.OutputModule, schema.KindString},
	}
	for _, f := range fields {
		if f.val == "" {
			continue
		}
		raw, err := tomlspan.FormatValue(f.val)
		if err != nil {
			return "", nil, err
		}
		b.WriteString(f.name + " = " + raw + "\n")
		m[f.name] = f.val
	}
	if spec.Load != "" && spec.Load != "eager" && spec.Load != "lazy" {
		return "", nil, errf(ExitValidation, "engine", "invalid load %q (want eager or lazy)", spec.Load)
	}
	if spec.Validate != "" && spec.Validate != "warn" && spec.Validate != "strict" {
		return "", nil, errf(ExitValidation, "engine", "invalid validate %q (want warn or strict)", spec.Validate)
	}
	return b.String(), m, nil
}

func (p *planner) addEngine(e Edit) error {
	spec, err := engineSpecFromEdit(e)
	if err != nil {
		return err
	}
	st, err := p.rootState()
	if err != nil {
		return err
	}
	doc, orig, err := decodeTarget(st)
	if err != nil {
		return err
	}
	entries, err := engineEntriesFromMap(orig)
	if err != nil {
		return errf(ExitValidation, "add-engine", "%v", err)
	}
	for _, ent := range entries {
		if n, _ := ent["name"].(string); n == spec.Name {
			return errf(ExitValidation, "add-engine", "engine %q already exists in the root config", spec.Name)
		}
	}
	stanza, entry, err := renderEngineStanza(spec)
	if err != nil {
		return err
	}
	if err := doc.AppendArrayTableBlock([]string{"engines", "engine"}, stanza); err != nil {
		return tomlspanError("add-engine", spec.Name, err)
	}
	expected := cloneMap(orig)
	engMap, ok := expected["engines"].(map[string]any)
	if !ok {
		engMap = map[string]any{}
		expected["engines"] = engMap
	}
	list, _ := engMap["engine"].([]map[string]any)
	engMap["engine"] = append(list, entry)
	if err := p.commitDoc(st, doc, expected, "add-engine", spec.Name); err != nil {
		return err
	}
	p.addSummary("add engine %s", spec.Name)
	return nil
}

func (p *planner) removeEngine(e Edit) error {
	spec, err := engineSpecFromEdit(e)
	if err != nil {
		return err
	}
	st, err := p.rootState()
	if err != nil {
		return err
	}
	doc, orig, err := decodeTarget(st)
	if err != nil {
		return err
	}
	entries, err := engineEntriesFromMap(orig)
	if err != nil {
		return errf(ExitValidation, "remove-engine", "%v", err)
	}
	idx := -1
	for i, ent := range entries {
		if n, _ := ent["name"].(string); n == spec.Name {
			idx = i
			break
		}
	}
	if idx < 0 {
		return errf(ExitValidation, "remove-engine", "engine %q is not a root [[engines.engine]] entry", spec.Name)
	}
	if err := doc.RemoveArrayTableBlock([]string{"engines", "engine"}, spec.Name); err != nil {
		return tomlspanError("remove-engine", spec.Name, err)
	}
	expected := cloneMap(orig)
	engMap := expected["engines"].(map[string]any)
	list := engMap["engine"].([]map[string]any)
	list = append(list[:idx], list[idx+1:]...)
	if len(list) == 0 {
		delete(engMap, "engine")
		if len(engMap) == 0 && !docHasExplicitTable(doc, []string{"engines"}) {
			delete(expected, "engines")
		}
	} else {
		engMap["engine"] = list
	}
	if err := p.commitDoc(st, doc, expected, "remove-engine", spec.Name); err != nil {
		return err
	}
	p.addSummary("remove engine %s", spec.Name)
	return nil
}

func (p *planner) setEngineEnabled(e Edit, enabled bool) error {
	spec, err := engineSpecFromEdit(e)
	if err != nil {
		return err
	}
	st, err := p.rootState()
	if err != nil {
		return err
	}
	doc, orig, err := decodeTarget(st)
	if err != nil {
		return err
	}
	entries, err := engineEntriesFromMap(orig)
	if err != nil {
		return errf(ExitValidation, "enable-engine", "%v", err)
	}
	idx := -1
	for i, ent := range entries {
		if n, _ := ent["name"].(string); n == spec.Name {
			idx = i
			break
		}
	}
	if idx < 0 {
		return errf(ExitValidation, "enable-engine", "engine %q is not a root [[engines.engine]] entry", spec.Name)
	}
	raw, err := tomlspan.FormatValue(enabled)
	if err != nil {
		return err
	}
	if err := doc.SetArrayTableKey([]string{"engines", "engine"}, spec.Name, []string{"enabled"}, raw); err != nil {
		return tomlspanError("set", "engines.engine."+spec.Name+".enabled", err)
	}
	expected := cloneMap(orig)
	expList := expected["engines"].(map[string]any)["engine"].([]map[string]any)
	expList[idx]["enabled"] = enabled
	if err := p.commitDoc(st, doc, expected, "enable-engine", spec.Name); err != nil {
		return err
	}
	state := "disable"
	if enabled {
		state = "enable"
	}
	p.addSummary("%s engine %s", state, spec.Name)
	return nil
}

func endpointSpecFromEdit(e Edit) (string, *EndpointSpec, error) {
	if e.Endpoint == nil {
		if e.Name == "" {
			return "", nil, errf(ExitUsage, "plan", "endpoint operation requires an endpoint id")
		}
		return e.Name, &EndpointSpec{ID: e.Name}, nil
	}
	id := e.Endpoint.ID
	if id == "" {
		id = e.Name
	}
	return id, e.Endpoint, nil
}

func validEndpointID(id string) bool {
	if id == "" || id == "auto" {
		return false
	}
	for i, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case (r == '.' || r == '_' || r == '-') && i > 0:
		default:
			return false
		}
	}
	return true
}

func renderEndpointFile(spec *EndpointSpec) ([]byte, map[string]any, error) {
	if spec.Kind == "" {
		return nil, nil, errf(ExitUsage, "endpoint", "endpoint kind is required")
	}
	if spec.Template != "" {
		data := []byte(spec.Template)
		m, err := tomlspan.DecodeMap(data)
		if err != nil {
			return nil, nil, errf(ExitValidation, "endpoint", "template is not valid TOML: %v", err)
		}
		id := ""
		if s, ok := m["endpoint"].(string); ok && s != "" {
			id = s
		} else if s, ok := m["name"].(string); ok {
			id = s
		}
		if id != spec.ID {
			return nil, nil, errf(ExitValidation, "endpoint", "template endpoint id %q does not match %q", id, spec.ID)
		}
		if k, _ := m["name"].(string); k != spec.Kind {
			return nil, nil, errf(ExitValidation, "endpoint", "template backend kind %q does not match %q", k, spec.Kind)
		}
		return data, m, nil
	}
	m := map[string]any{"endpoint": spec.ID, "name": spec.Kind}
	var b strings.Builder
	b.WriteString("# created by `voicego ctl endpoint add " + spec.ID + " --kind " + spec.Kind + "`\n")
	b.WriteString("endpoint = " + tomlspan.FormatString(spec.ID) + "\n")
	b.WriteString("name = " + tomlspan.FormatString(spec.Kind) + "\n")
	keys := make([]string, 0, len(spec.Extra))
	for k := range spec.Extra {
		if k == "endpoint" || k == "name" {
			return nil, nil, errf(ExitValidation, "endpoint", "extra key %q conflicts with the endpoint envelope", k)
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		raw, err := tomlspan.FormatValue(spec.Extra[k])
		if err != nil {
			return nil, nil, errf(ExitValidation, "endpoint", "key %q: %v", k, err)
		}
		b.WriteString(tomlspan.FormatKey(k) + " = " + raw + "\n")
		m[k] = decodedForm(spec.Extra[k])
	}
	return []byte(b.String()), m, nil
}

func (p *planner) addEndpoint(e Edit) error {
	id, spec, err := endpointSpecFromEdit(e)
	if err != nil {
		return err
	}
	spec.ID = id
	if !validEndpointID(id) {
		return errf(ExitValidation, "add-endpoint", "invalid endpoint id %q (must match [A-Za-z0-9][A-Za-z0-9._-]* and not be \"auto\")", id)
	}
	if strings.TrimSpace(e.Path) == "" {
		return errf(ExitUsage, "add-endpoint", "endpoint path is required")
	}
	recs, rootMap, err := p.scanEndpoints()
	if err != nil {
		return err
	}
	for _, r := range recs {
		if r.ID == id {
			return errf(ExitValidation, "add-endpoint", "endpoint id %q already exists", id)
		}
	}
	absPath, err := filepath.Abs(e.Path)
	if err != nil {
		return wrapErr(ExitOperational, "add-endpoint", err, "resolve path %s", e.Path)
	}
	absPath = filepath.Clean(absPath)
	for _, r := range recs {
		if filepath.Clean(r.LogicalPath) == absPath {
			return errf(ExitValidation, "add-endpoint", "output file %s is already included", absPath)
		}
	}
	// If target file exists, it must not be included (checked above) and --force
	// is required to replace it.
	st, err := p.loadState(absPath, true)
	if err != nil {
		return err
	}
	if st.existed && !e.Force {
		return errf(ExitValidation, "add-endpoint", "endpoint file %s already exists; pass --force to replace it", absPath)
	}
	data, sem, err := renderEndpointFile(spec)
	if err != nil {
		return err
	}
	if len(spec.Extra) > 0 || spec.Template == "" {
		after, derr := tomlspan.DecodeMap(data)
		if derr != nil {
			return errf(ExitValidation, "add-endpoint", "rendered endpoint does not parse: %v", derr)
		}
		if !tomlspan.EqualMaps(after, sem) {
			return errf(ExitValidation, "add-endpoint", "round-trip proof failed for endpoint file %s: %s", absPath, describeDiff(tomlspan.DiffMaps(after, sem)))
		}
	}
	st.data = cloneBytes(data)
	st.touched = true
	rootSt, err := p.rootState()
	if err != nil {
		return err
	}
	doc, orig, err := decodeTarget(rootSt)
	if err != nil {
		return err
	}
	if err := doc.InsertIncludeOutput(absPath); err != nil {
		return tomlspanError("add-endpoint", absPath, err)
	}
	expected := cloneMap(orig)
	if err := addIncludePathExpected(expected, absPath); err != nil {
		return errf(ExitValidation, "add-endpoint", "%v", err)
	}
	if err := p.commitDoc(rootSt, doc, expected, "add-endpoint", absPath); err != nil {
		return err
	}
	// scanEndpoints above loaded rootMap; ensure id absent already checked.
	_ = rootMap
	p.addSummary("add endpoint %s (%s) at %s", id, spec.Kind, absPath)
	p.restart = true
	return nil
}

func addIncludePathExpected(m map[string]any, path string) error {
	incVal, ok := m["include"]
	var inc map[string]any
	if !ok {
		inc = map[string]any{}
		m["include"] = inc
	} else {
		inc, ok = incVal.(map[string]any)
		if !ok {
			return fmt.Errorf("root include is not a table")
		}
	}
	outVal, ok := inc["output"]
	var list []map[string]any
	if !ok {
		list = nil
	} else {
		list, ok = outVal.([]map[string]any)
		if !ok {
			return fmt.Errorf("root include.output is not an array of tables")
		}
	}
	list = append(list, map[string]any{"path": path})
	inc["output"] = list
	return nil
}

func (p *planner) removeEndpoint(e Edit) error {
	id, spec, err := endpointSpecFromEdit(e)
	if err != nil {
		return err
	}
	_ = spec
	recs, rootMap, err := p.scanEndpoints()
	if err != nil {
		return err
	}
	var rec *endpointRecord
	for i := range recs {
		if recs[i].ID == id {
			rec = &recs[i]
			break
		}
	}
	if rec == nil {
		return errf(ExitValidation, "remove-endpoint", "unknown endpoint id %q", id)
	}
	// Determine remaining includes after removing this endpoint.
	entries, paths, err := includePathsFromMap(rootMap)
	if err != nil {
		return errf(ExitValidation, "remove-endpoint", "%v", err)
	}
	var removeIndices []int
	var remainingPaths []string
	for i, raw := range paths {
		expanded := os.ExpandEnv(raw)
		if !filepath.IsAbs(expanded) {
			if a, aerr := filepath.Abs(expanded); aerr == nil {
				expanded = a
			}
		}
		expanded = filepath.Clean(expanded)
		if i == rec.IncludeIndex || (expanded == rec.LogicalPath && raw == rec.RawIncludePath) {
			removeIndices = append(removeIndices, i)
		} else {
			remainingPaths = append(remainingPaths, expanded)
		}
	}
	if len(removeIndices) == 0 {
		return errf(ExitOperational, "remove-endpoint", "internal: include entry not found")
	}
	if len(remainingPaths) == 0 {
		return errf(ExitValidation, "remove-endpoint", "cannot remove the last output include (configuration requires a usable output)")
	}
	defaultID := rootDefaultOutputModule(rootMap)
	forceDefault := strings.TrimSpace(e.ForceDefault)
	if defaultID == id {
		if forceDefault == "" {
			return errf(ExitValidation, "remove-endpoint", "endpoint %q is the default output_module; pass --force-default <new> in the same change", id)
		}
		if forceDefault == id {
			return errf(ExitValidation, "remove-endpoint", "force-default %q must differ from the removed endpoint", forceDefault)
		}
	}
	rootSt, err := p.rootState()
	if err != nil {
		return err
	}
	doc, orig, err := decodeTarget(rootSt)
	if err != nil {
		return err
	}
	if err := doc.RemoveIncludeOutput(rec.RawIncludePath); err != nil {
		return tomlspanError("remove-endpoint", rec.RawIncludePath, err)
	}
	expected := cloneMap(orig)
	expEntries, expPaths, err := includePathsFromMap(expected)
	if err != nil {
		return errf(ExitValidation, "remove-endpoint", "%v", err)
	}
	_ = expEntries
	// Remove all includes whose path matches the removed endpoint path.
	var newEntries []map[string]any
	for i, raw := range expPaths {
		expanded := os.ExpandEnv(raw)
		if !filepath.IsAbs(expanded) {
			if a, aerr := filepath.Abs(expanded); aerr == nil {
				expanded = a
			}
		}
		expanded = filepath.Clean(expanded)
		if i == rec.IncludeIndex || (expanded == rec.LogicalPath && raw == rec.RawIncludePath) {
			continue
		}
		newEntries = append(newEntries, entries[i])
	}
	incMap := expected["include"].(map[string]any)
	if len(newEntries) == 0 {
		delete(incMap, "output")
		if len(incMap) == 0 && !docHasExplicitTable(doc, []string{"include"}) {
			delete(expected, "include")
		}
	} else {
		incMap["output"] = newEntries
	}
	if defaultID == id && forceDefault != "" {
		raw, ferr := tomlspan.FormatValue(forceDefault)
		if ferr != nil {
			return ferr
		}
		if err := doc.Set([]string{"defaults", "output_module"}, raw); err != nil {
			return tomlspanError("remove-endpoint", "defaults.output_module", err)
		}
		if err := mapSetPath(expected, []string{"defaults", "output_module"}, forceDefault); err != nil {
			return errf(ExitValidation, "remove-endpoint", "%v", err)
		}
		p.addSummary("set defaults.output_module = %s", raw)
	}
	if err := p.commitDoc(rootSt, doc, expected, "remove-endpoint", rec.RawIncludePath); err != nil {
		return err
	}
	if e.DeleteFile {
		for _, rp := range remainingPaths {
			if filepath.Clean(rp) == filepath.Clean(rec.LogicalPath) {
				return errf(ExitValidation, "remove-endpoint", "endpoint file %s is referenced by another include", rec.LogicalPath)
			}
		}
		st, serr := p.loadState(rec.LogicalPath, false)
		if serr != nil {
			return serr
		}
		st.deleted = true
		st.touched = true
		p.addSummary("delete endpoint file %s", rec.LogicalPath)
	}
	p.addSummary("remove endpoint %s", id)
	p.restart = true
	return nil
}

func rootDefaultOutputModule(m map[string]any) string {
	v, ok := m["defaults"]
	if !ok {
		return ""
	}
	dm, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	s, _ := dm["output_module"].(string)
	return s
}

func (p *planner) seedFile(e Edit) error {
	if strings.TrimSpace(e.Path) == "" {
		return errf(ExitUsage, "seed-file", "path is required")
	}
	st, err := p.loadState(e.Path, true)
	if err != nil {
		return err
	}
	if st.existed && !e.Force {
		return errf(ExitConflict, "seed-file", "file %s already exists", st.logical)
	}
	data := e.Content
	if len(data) == 0 && e.Selector != "" {
		sel, perr := ParseSelector(e.Selector)
		if perr != nil {
			return perr
		}
		if len(sel.Segments) != 2 || sel.Segments[0] != "engine" {
			return errf(ExitValidation, "seed-file", "selector %q must be engine.<name>", e.Selector)
		}
		md := p.s.engineMetadata(sel.Segments[1])
		if md.TemplateErr != nil {
			return errf(ExitValidation, "seed-file", "engine %s config template: %v", sel.Segments[1], md.TemplateErr)
		}
		if !md.HasTemplate {
			return errf(ExitValidation, "seed-file", "engine %s has no config_template", sel.Segments[1])
		}
		data = md.Template
	}
	if _, err := tomlspan.DecodeMap(data); err != nil {
		return errf(ExitValidation, "seed-file", "%s: invalid TOML: %v", st.logical, err)
	}
	st.data = cloneBytes(data)
	st.touched = true
	p.addSummary("seed file %s", st.logical)
	return nil
}

func (p *planner) replaceFile(e Edit) error {
	path := e.Path
	if path == "" {
		return errf(ExitUsage, "replace-file", "path is required")
	}
	st, err := p.loadState(path, true)
	if err != nil {
		return err
	}
	data := e.Content
	if _, err := tomlspan.DecodeMap(data); err != nil {
		return errf(ExitValidation, "replace-file", "%s: invalid TOML: %v", st.logical, err)
	}
	st.data = cloneBytes(data)
	st.touched = true
	// Root config replacement changes restart-relevant keys conservatively.
	if filepath.Clean(st.logical) == filepath.Clean(p.s.RootPath) {
		p.restart = true
	}
	p.addSummary("replace file %s", st.logical)
	return nil
}

func (p *planner) deleteFile(e Edit) error {
	if strings.TrimSpace(e.Path) == "" {
		return errf(ExitUsage, "delete-file", "path is required")
	}
	st, err := p.loadState(e.Path, true)
	if err != nil {
		return err
	}
	if filepath.Clean(st.logical) == filepath.Clean(p.s.RootPath) {
		return errf(ExitValidation, "delete-file", "refusing to delete the root config %s", st.logical)
	}
	if !st.existed {
		return errf(ExitConflict, "delete-file", "file %s does not exist", st.logical)
	}
	st.deleted = true
	st.touched = true
	p.addSummary("delete file %s", st.logical)
	return nil
}

func (p *planner) finalize(opts PlanOptions) (*ChangeSet, error) {
	now := p.s.now().UTC()
	id := opts.ID
	if id == "" {
		var err error
		id, err = newTransactionID(now)
		if err != nil {
			return nil, wrapErr(ExitOperational, "plan", err, "transaction id")
		}
	}
	cs := &ChangeSet{
		ID:              id,
		CreatedAt:       now,
		Summary:         append([]string(nil), p.summaries...),
		Warnings:        append([]string(nil), p.warnings...),
		RestartRequired: p.restart,
		Overlay:         make(map[string][]byte),
		SeedOutcomes:    append([]SeedOutcome(nil), p.seedOutcomes...),
	}
	rootClean := filepath.Clean(p.s.RootPath)
	for _, st := range p.files {
		changed := false
		if st.deleted {
			changed = st.existed
		} else if !st.existed {
			changed = st.touched || len(st.data) > 0
		} else {
			changed = !bytes.Equal(st.data, st.origData)
		}
		if !changed {
			continue
		}
		fc := FileChange{
			LogicalPath:  st.logical,
			ResolvedPath: st.resolved,
			Existed:      st.existed,
			Mode:         st.mode,
			ModeString:   tomlspan.ModeString(st.mode),
			Before:       cloneBytes(st.origData),
			Delete:       st.deleted,
		}
		if !st.deleted {
			fc.After = cloneBytes(st.data)
			fc.AfterExists = true
			if st.existed {
				fc.WriteMode = st.mode
			} else {
				fc.WriteMode = 0o600
			}
			cs.Overlay[st.resolved] = cloneBytes(st.data)
		}
		cs.Files = append(cs.Files, fc)
	}
	sort.Slice(cs.Files, func(i, j int) bool {
		ri := filepath.Clean(cs.Files[i].LogicalPath) == rootClean
		rj := filepath.Clean(cs.Files[j].LogicalPath) == rootClean
		if ri != rj {
			return !ri // root last
		}
		if cs.Files[i].ResolvedPath != cs.Files[j].ResolvedPath {
			return cs.Files[i].ResolvedPath < cs.Files[j].ResolvedPath
		}
		return cs.Files[i].LogicalPath < cs.Files[j].LogicalPath
	})
	normalizeChangeSet(cs)
	return cs, nil
}

// Ensure unused imports remain referenced on platforms/build tags.
var _ = toml.Decode
