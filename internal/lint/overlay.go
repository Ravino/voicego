package lint

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"

	"voicego/internal/config"
)

// Options.Overlay is a transitional mirror of the overlay loader specified in
// report §5.1 (config.Overlay / config.LoadWithOverlay). Until internal/config
// exposes that API, lint materializes overlay candidates into its private
// staging directory, rewrites the root config's include/engine path references
// to those staged copies, and calls config.Load. The logical paths are
// restored on the Loaded result and in load/parse errors, and user files are
// never modified.

type overlayEntry struct {
	canonical string
	logical   string
	data      []byte
}

type overlayData struct {
	entries      map[string]overlayEntry
	canonicalDoc map[string]overlayEntry
}

func newOverlayData(raw map[string][]byte) *overlayData {
	o := &overlayData{
		entries:      make(map[string]overlayEntry, len(raw)),
		canonicalDoc: make(map[string]overlayEntry, len(raw)),
	}
	if len(raw) == 0 {
		return o
	}
	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		canon := normalizeOverlayPath(k)
		if canon == "" {
			continue
		}
		e := overlayEntry{canonical: canon, logical: k, data: raw[k]}
		o.canonicalDoc[canon] = e
		if _, dup := o.entries[k]; !dup {
			o.entries[k] = e
		}
	}
	return o
}

func (o *overlayData) len() int {
	if o == nil {
		return 0
	}
	return len(o.canonicalDoc)
}

func (o *overlayData) lookup(path string) (overlayEntry, bool) {
	if o == nil || len(o.canonicalDoc) == 0 || path == "" {
		return overlayEntry{}, false
	}
	canon := normalizeOverlayPath(path)
	if e, ok := o.canonicalDoc[canon]; ok {
		return e, true
	}
	// Try the unexpanded form too, in case the caller passed an env-valued path.
	expanded := os.ExpandEnv(path)
	if expanded != path {
		if e, ok := o.canonicalDoc[normalizeOverlayPath(expanded)]; ok {
			return e, true
		}
	}
	return overlayEntry{}, false
}

// normalizeOverlayPath resolves path for overlay keying: absolute, cleaned,
// and symlink-resolved when the target (or its parent directory) exists.
func normalizeOverlayPath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = filepath.Clean(path)
	}
	abs = filepath.Clean(abs)
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	// Target may not exist yet (candidate engine config); resolve the parent
	// symlinks so keys still match the path the loader would open.
	dir := filepath.Dir(abs)
	if rdir, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Join(rdir, filepath.Base(abs))
	}
	return abs
}

type pathReplacement struct {
	staged  string
	logical string
}

type preparedRoot struct {
	loadPath     string
	replacements []pathReplacement
	reverse      map[string]string
}

func (p *preparedRoot) remapError(err error) error {
	if err == nil || p == nil || len(p.replacements) == 0 {
		return err
	}
	msg := err.Error()
	newMsg := msg
	repls := append([]pathReplacement(nil), p.replacements...)
	sort.Slice(repls, func(i, j int) bool {
		if len(repls[i].staged) != len(repls[j].staged) {
			return len(repls[i].staged) > len(repls[j].staged)
		}
		return repls[i].staged < repls[j].staged
	})
	for _, r := range repls {
		if r.staged == "" || r.staged == r.logical {
			continue
		}
		newMsg = strings.ReplaceAll(newMsg, r.staged, r.logical)
	}
	if newMsg == msg {
		return err
	}
	return &remappedError{msg: newMsg, err: err}
}

func (p *preparedRoot) restoreLoaded(loaded *config.Loaded) {
	if p == nil || loaded == nil || len(p.reverse) == 0 {
		return
	}
	restore := func(path string) string {
		if logical, ok := p.reverse[path]; ok {
			return logical
		}
		return path
	}
	for i := range loaded.Root.Include.Speech {
		loaded.Root.Include.Speech[i].Path = restore(loaded.Root.Include.Speech[i].Path)
	}
	for i := range loaded.Root.Include.Output {
		loaded.Root.Include.Output[i].Path = restore(loaded.Root.Include.Output[i].Path)
	}
	for i := range loaded.Root.Engines.Engine {
		loaded.Root.Engines.Engine[i].Config = restore(loaded.Root.Engines.Engine[i].Config)
	}
}

type remappedError struct {
	msg string
	err error
}

func (e *remappedError) Error() string { return e.msg }
func (e *remappedError) Unwrap() error { return e.err }

// prepareOverlayRoot writes the overlay candidate files and a rewritten root
// config into staging and returns the path to load. The operator's files are
// only read, never written.
func prepareOverlayRoot(staging *ConfigStaging, rootPath string, ov *overlayData) (*preparedRoot, error) {
	if staging == nil {
		return nil, fmt.Errorf("lint overlay: staging is not initialized")
	}
	if ov == nil || ov.len() == 0 {
		return &preparedRoot{loadPath: rootPath}, nil
	}
	prepared := &preparedRoot{reverse: make(map[string]string)}
	addReplacement := func(staged, logical string) {
		if staged == "" {
			return
		}
		prepared.replacements = append(prepared.replacements, pathReplacement{staged: staged, logical: logical})
		prepared.reverse[staged] = logical
	}

	rootCanon := normalizeOverlayPath(rootPath)
	stagedOverlay := make(map[string]string, len(ov.canonicalDoc))
	canonKeys := make([]string, 0, len(ov.canonicalDoc))
	for canon := range ov.canonicalDoc {
		if canon == rootCanon {
			continue
		}
		canonKeys = append(canonKeys, canon)
	}
	sort.Strings(canonKeys)
	for i, canon := range canonKeys {
		e := ov.canonicalDoc[canon]
		staged, err := staging.StageFile(fmt.Sprintf("overlay-%d", i), ".toml", e.data)
		if err != nil {
			return nil, fmt.Errorf("stage overlay file %s: %w", e.logical, err)
		}
		stagedOverlay[canon] = staged
		prepared.reverse[staged] = e.logical
	}

	var rootBytes []byte
	if e, ok := ov.canonicalDoc[rootCanon]; ok {
		rootBytes = e.data
	} else {
		data, err := os.ReadFile(rootPath)
		if err != nil {
			return nil, fmt.Errorf("config: read root %s: %w", rootPath, err)
		}
		rootBytes = data
	}

	var doc map[string]any
	if _, err := toml.Decode(string(rootBytes), &doc); err != nil {
		// Let config.Load produce its exact parse error via a staged raw copy;
		// remapError translates the staged path back to rootPath.
		staged, serr := staging.StageFile("voicegod", ".toml", rootBytes)
		if serr != nil {
			return nil, fmt.Errorf("stage root config: %w", serr)
		}
		addReplacement(staged, rootPath)
		prepared.loadPath = staged
		return prepared, nil
	}
	if doc == nil {
		doc = make(map[string]any)
	}

	rewriteRootPaths(doc, rootPath, ov, stagedOverlay, func(staged, logical string) {
		addReplacement(staged, logical)
	})

	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(doc); err != nil {
		return nil, fmt.Errorf("encode staged root config: %w", err)
	}
	stagedRoot, err := staging.StageFile("voicegod", ".toml", buf.Bytes())
	if err != nil {
		return nil, fmt.Errorf("stage root config: %w", err)
	}
	addReplacement(stagedRoot, rootPath)
	prepared.loadPath = stagedRoot
	return prepared, nil
}

func rewriteRootPaths(
	doc map[string]any,
	rootPath string,
	ov *overlayData,
	stagedOverlay map[string]string,
	addReplacement func(staged, logical string),
) {
	rootDir := filepath.Dir(rootPath)
	resolveRef := func(raw string) (staged, logical string, ok bool) {
		expanded := os.ExpandEnv(raw)
		if expanded == "" {
			return "", "", false
		}
		candidates := []string{expanded}
		if !filepath.IsAbs(expanded) {
			candidates = append(candidates, filepath.Join(rootDir, expanded))
		}
		for _, cand := range candidates {
			canon := normalizeOverlayPath(cand)
			if staged, exists := stagedOverlay[canon]; exists {
				return staged, expanded, true
			}
		}
		_ = ov
		return "", "", false
	}
	rewriteEntries := func(entries any, field string) {
		forEachTableEntry(entries, func(m map[string]any) {
			raw, ok := m[field].(string)
			if !ok || raw == "" {
				return
			}
			if staged, logical, ok := resolveRef(raw); ok {
				m[field] = staged
				addReplacement(staged, logical)
			}
		})
	}
	if inc, ok := doc["include"].(map[string]any); ok {
		rewriteEntries(inc["speech"], "path")
		rewriteEntries(inc["output"], "path")
	}
	if eng, ok := doc["engines"].(map[string]any); ok {
		rewriteEntries(eng["engine"], "config")
	}
}

func forEachTableEntry(v any, fn func(map[string]any)) {
	switch entries := v.(type) {
	case []map[string]any:
		for _, m := range entries {
			fn(m)
		}
	case []any:
		for _, e := range entries {
			if m, ok := e.(map[string]any); ok {
				fn(m)
			}
		}
	}
}
