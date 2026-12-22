package config

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Overlay maps resolved absolute file paths to candidate file bytes (ADR-0017
// report §5.1). LoadWithOverlay consults it before reading any file from disk;
// an overlay hit is decoded from the candidate bytes, a path absent from the
// overlay falls back to reading disk. Paths are matched after normalization
// (absolute, cleaned, symlinks resolved for keying only — see
// normalizeOverlayPath).
type Overlay map[string][]byte

// overlayEntry is one normalized candidate file.
type overlayEntry struct {
	canonical string // normalized resolved path (map key)
	logical   string // caller-supplied overlay key, recorded as provenance
	data      []byte
}

// overlaySet is the normalized lookup form of an Overlay.
type overlaySet struct {
	byCanon map[string]overlayEntry
}

// newOverlaySet normalizes every key. Keys are processed in sorted lexical
// order so two keys that normalize to the same canonical path resolve
// deterministically (the lexically last key wins).
func newOverlaySet(ov Overlay) *overlaySet {
	if len(ov) == 0 {
		return nil
	}
	keys := make([]string, 0, len(ov))
	for k := range ov {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	set := &overlaySet{byCanon: make(map[string]overlayEntry, len(keys))}
	for _, k := range keys {
		canon := normalizeOverlayPath(k)
		if canon == "" {
			continue
		}
		set.byCanon[canon] = overlayEntry{canonical: canon, logical: k, data: ov[k]}
	}
	if len(set.byCanon) == 0 {
		return nil
	}
	return set
}

// lookup returns the candidate bytes for path, matching after path
// normalization. When path contains unexpanded environment variables the
// expanded form is tried as a fallback (callers usually pass already-expanded
// paths; the fallback mirrors lint's overlay lookup).
func (o *overlaySet) lookup(path string) (overlayEntry, bool) {
	if o == nil || path == "" {
		return overlayEntry{}, false
	}
	if e, ok := o.byCanon[normalizeOverlayPath(path)]; ok {
		return e, true
	}
	if expanded := os.ExpandEnv(path); expanded != path {
		if e, ok := o.byCanon[normalizeOverlayPath(expanded)]; ok {
			return e, true
		}
	}
	return overlayEntry{}, false
}

// lookupCanonical looks up an already-normalized path.
func (o *overlaySet) lookupCanonical(canon string) (overlayEntry, bool) {
	if o == nil || canon == "" {
		return overlayEntry{}, false
	}
	e, ok := o.byCanon[canon]
	return e, ok
}

// normalizeOverlayPath resolves path for overlay keying and digest identity:
// absolute, cleaned, and symlink-resolved when the target (or its parent
// directory) exists. A path whose parent also does not exist resolves to its
// cleaned absolute form.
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
	// Target may not exist yet (candidate engine config or a not-yet-created
	// drop-in); resolve parent symlinks so keys still match the path the loader
	// would open.
	dir := filepath.Dir(abs)
	if rdir, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Join(rdir, filepath.Base(abs))
	}
	return abs
}

// overlayReadResult is the outcome of one overlay-aware read.
type overlayReadResult struct {
	data        []byte
	resolved    string // normalized path (overlay key / digest identity)
	logical     string // logical path for provenance
	fromOverlay bool
}

// readFile reads path through the overlay when a candidate exists, otherwise
// from disk. The returned error is the raw os.ReadFile error on a disk miss so
// callers preserve their existing wrapping. diskPath lets callers keep the
// configured spelling in the error's *fs.PathError when that differs from the
// normalized lookup path.
func (o *overlaySet) readFile(path string) (overlayReadResult, error) {
	resolved := normalizeOverlayPath(path)
	if e, ok := o.lookup(path); ok {
		return overlayReadResult{
			data:        e.data,
			resolved:    e.canonical,
			logical:     path,
			fromOverlay: true,
		}, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return overlayReadResult{}, err
	}
	return overlayReadResult{
		data:     data,
		resolved: resolved,
		logical:  path,
	}, nil
}
