package config

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

// maxDropInSize is the size ceiling for one engines.d/*.toml drop-in file.
const maxDropInSize = 64 * 1024

// ShadowedDropIn records a drop-in engine entry that lost to a higher-
// precedence entry during engines.d merging (ADR-0017 report §5.2). The loader
// never logs; daemon startup, lint and ctl turn these records into WARN
// diagnostics.
type ShadowedDropIn struct {
	// Name is the engine name shared by the shadowed and winning entries.
	Name string
	// ShadowedPath is the resolved path of the losing drop-in file.
	ShadowedPath string
	// WinnerPath is the resolved path of the winning file (root config or a
	// higher-precedence drop-in).
	WinnerPath string
	// WinnerSource is "root" or "dropin".
	WinnerSource string
}

// Winner source tokens recorded on ShadowedDropIn.WinnerSource.
const (
	ShadowSourceRoot   = "root"
	ShadowSourceDropIn = "dropin"
)

// String renders a human-readable one-line description suitable for WARN
// logs and diagnostics.
func (s ShadowedDropIn) String() string {
	return fmt.Sprintf("drop-in engine %q at %s shadowed by %s %s",
		s.Name, s.ShadowedPath, s.WinnerSource, s.WinnerPath)
}

type dropInDir struct {
	logical   string
	canonical string
}

type dropInDirSpec struct {
	dir  dropInDir
	rank int // 1 = system (root sibling), 2 = user; ascending = precedence low to high
}

// ResolveDropInDirs returns the engines.d candidate directories for rootPath
// in specification order: the user directory first, then the root-sibling
// system directory unless both resolve to the same directory. Absent
// directories are included so callers can watch them for first-install
// auto-reload. Paths are absolute and cleaned.
func ResolveDropInDirs(rootPath string) []string {
	var out []string
	userLogical, userCanon := userDropInDir()
	if userLogical != "" {
		out = append(out, userLogical)
	}
	rootLogical, rootCanon := rootSiblingDir(rootPath)
	if rootLogical != "" && (userLogical == "" || rootCanon != userCanon) {
		out = append(out, rootLogical)
	}
	return out
}

func userDropInDir() (string, string) {
	if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" && filepath.IsAbs(xdg) {
		clean := filepath.Clean(xdg)
		if clean != "/" {
			dir := filepath.Join(clean, "voicego", "engines.d")
			return dir, normalizeOverlayPath(dir)
		}
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" || !filepath.IsAbs(home) {
		return "", ""
	}
	cleanHome := filepath.Clean(home)
	if cleanHome == "/" {
		return "", ""
	}
	dir := filepath.Join(cleanHome, ".config", "voicego", "engines.d")
	return dir, normalizeOverlayPath(dir)
}

func rootSiblingDir(rootPath string) (string, string) {
	if strings.TrimSpace(rootPath) == "" {
		return "", ""
	}
	abs, err := filepath.Abs(rootPath)
	if err != nil {
		abs = filepath.Clean(rootPath)
	}
	dir := filepath.Join(filepath.Dir(abs), "engines.d")
	dir = filepath.Clean(dir)
	return dir, normalizeOverlayPath(dir)
}

// dropInDirSpecs returns candidate dirs in precedence low-to-high order:
// system (root sibling) first, then user. When both resolve to the same
// directory the system slot is skipped (spec §5.2).
func dropInDirSpecs(rootPath string) []dropInDirSpec {
	rootLogical, rootCanon := rootSiblingDir(rootPath)
	userLogical, userCanon := userDropInDir()
	var specs []dropInDirSpec
	if rootLogical != "" && (userLogical == "" || rootCanon != userCanon) {
		specs = append(specs, dropInDirSpec{
			dir:  dropInDir{logical: rootLogical, canonical: rootCanon},
			rank: 1,
		})
	}
	if userLogical != "" {
		specs = append(specs, dropInDirSpec{
			dir:  dropInDir{logical: userLogical, canonical: userCanon},
			rank: 2,
		})
	}
	return specs
}

// checkDropInDir validates an existing drop-in directory. It returns
// exists=false when the directory is absent (which is not an error: a host
// may legitimately have no engines.d directory). A symlinked directory is
// allowed; the resolved target's mode is checked.
func checkDropInDir(d dropInDir) (bool, error) {
	fi, err := os.Stat(d.logical)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if lfi, lerr := os.Lstat(d.logical); lerr == nil && lfi.Mode()&os.ModeSymlink != 0 {
				return false, fmt.Errorf("config: drop-in dir %s: dangling symlink", d.logical)
			}
			return false, nil
		}
		return false, fmt.Errorf("config: drop-in dir %s: %w", d.logical, err)
	}
	if !fi.IsDir() {
		return false, fmt.Errorf("config: drop-in dir %s: not a directory", d.logical)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return false, fmt.Errorf("config: drop-in dir %s: group/world writable (mode %04o)",
			d.logical, fi.Mode().Perm())
	}
	return true, nil
}

type parsedDropIn struct {
	spec     EngineV2Spec
	path     string // resolved canonical path
	filename string
}

// mergeDropIns merges engines.d/*.toml drop-ins into root.Engines.Engine.
// Root entries keep their existing order first and win over every drop-in;
// user drop-ins win over system drop-ins. All successful parses contribute
// digest inputs, including entries that are shadowed. Provenance is recorded
// on every merged entry.
func mergeDropIns(
	ctx context.Context,
	rootPath string,
	root *Root,
	ov *overlaySet,
	inputs *inputCollector,
) (dirs []string, shadowed []ShadowedDropIn, err error) {
	resolvedRoot := normalizeOverlayPath(rootPath)
	rootNames := make(map[string]struct{}, len(root.Engines.Engine))
	for i := range root.Engines.Engine {
		root.Engines.Engine[i].SourcePath = resolvedRoot
		root.Engines.Engine[i].DropIn = false
		root.Engines.Engine[i].DropInPath = ""
		if root.Engines.Engine[i].Name != "" {
			rootNames[root.Engines.Engine[i].Name] = struct{}{}
		}
	}

	dirs = ResolveDropInDirs(rootPath)
	specs := dropInDirSpecs(rootPath)

	type winner struct {
		spec     EngineV2Spec
		rank     int
		filename string
		path     string
	}
	winners := make(map[string]winner)

	for _, spec := range specs {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		exists, derr := checkDropInDir(spec.dir)
		if derr != nil {
			return nil, nil, derr
		}
		entries, rerr := readDropInDir(ctx, spec.dir, exists, ov, inputs)
		if rerr != nil {
			return nil, nil, rerr
		}
		seenInDir := make(map[string]string, len(entries))
		for _, p := range entries {
			if prevPath, dup := seenInDir[p.spec.Name]; dup {
				return nil, nil, &ConfigError{Fields: []FieldError{{
					Path: "engines.engine",
					Msg: fmt.Sprintf("duplicate drop-in engine %q: %s and %s",
						p.spec.Name, prevPath, p.path),
				}}}
			}
			seenInDir[p.spec.Name] = p.path
			if prev, exists := winners[p.spec.Name]; exists {
				shadowed = append(shadowed, ShadowedDropIn{
					Name:         p.spec.Name,
					ShadowedPath: prev.path,
					WinnerPath:   p.path,
					WinnerSource: ShadowSourceDropIn,
				})
			}
			winners[p.spec.Name] = winner{
				spec:     p.spec,
				rank:     spec.rank,
				filename: p.filename,
				path:     p.path,
			}
		}
	}

	for name, w := range winners {
		if _, ok := rootNames[name]; ok {
			shadowed = append(shadowed, ShadowedDropIn{
				Name:         name,
				ShadowedPath: w.path,
				WinnerPath:   resolvedRoot,
				WinnerSource: ShadowSourceRoot,
			})
			delete(winners, name)
		}
	}
	sort.Slice(shadowed, func(i, j int) bool {
		if shadowed[i].Name != shadowed[j].Name {
			return shadowed[i].Name < shadowed[j].Name
		}
		if shadowed[i].ShadowedPath != shadowed[j].ShadowedPath {
			return shadowed[i].ShadowedPath < shadowed[j].ShadowedPath
		}
		return shadowed[i].WinnerPath < shadowed[j].WinnerPath
	})

	ordered := make([]winner, 0, len(winners))
	for _, w := range winners {
		ordered = append(ordered, w)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].rank != ordered[j].rank {
			return ordered[i].rank < ordered[j].rank
		}
		return ordered[i].filename < ordered[j].filename
	})
	for i := range ordered {
		root.Engines.Engine = append(root.Engines.Engine, ordered[i].spec)
	}
	return dirs, shadowed, nil
}

// readDropInDir reads and parses every *.toml entry in d (disk plus
// overlay-only candidates), sorted by filename. Directory/file permissions
// and the size cap are enforced; symlinked files are rejected.
func readDropInDir(
	ctx context.Context,
	d dropInDir,
	exists bool,
	ov *overlaySet,
	inputs *inputCollector,
) ([]parsedDropIn, error) {
	diskNames := make(map[string]struct{})
	if exists {
		entries, err := os.ReadDir(d.logical)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("config: read drop-in dir %s: %w", d.logical, err)
			}
		} else {
			for _, de := range entries {
				name := de.Name()
				if !strings.HasSuffix(name, ".toml") {
					continue
				}
				diskNames[name] = struct{}{}
			}
		}
	}

	overlayNames := ov.dropInEntriesForDir(d.canonical)
	names := make([]string, 0, len(diskNames)+len(overlayNames))
	seen := make(map[string]struct{}, len(diskNames)+len(overlayNames))
	for name := range diskNames {
		seen[name] = struct{}{}
		names = append(names, name)
	}
	for name := range overlayNames {
		if _, ok := seen[name]; !ok {
			seen[name] = struct{}{}
			names = append(names, name)
		}
	}
	sort.Strings(names)

	var out []parsedDropIn
	for _, base := range names {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		logicalPath := filepath.Join(d.logical, base)
		canonPath := normalizeOverlayPath(logicalPath)

		var ovEntry overlayEntry
		haveOv := false
		if e, ok := ov.lookupCanonical(canonPath); ok {
			ovEntry, haveOv = e, true
		} else if e, ok := ov.lookup(logicalPath); ok {
			ovEntry, haveOv = e, true
		} else if e, ok := overlayNames[base]; ok {
			ovEntry, haveOv = e, true
		}
		if haveOv {
			canonPath = ovEntry.canonical
		}

		var diskExists bool
		lf, lerr := os.Lstat(logicalPath)
		if lerr != nil {
			if !errors.Is(lerr, os.ErrNotExist) {
				return nil, fmt.Errorf("config: stat drop-in %s: %w", logicalPath, lerr)
			}
		} else {
			diskExists = true
			if lf.Mode()&os.ModeSymlink != 0 {
				return nil, fmt.Errorf("config: drop-in %s: symlink not allowed (must be a regular file)", logicalPath)
			}
			if !lf.Mode().IsRegular() {
				return nil, fmt.Errorf("config: drop-in %s: not a regular file", logicalPath)
			}
			if lf.Mode().Perm()&0o022 != 0 {
				return nil, fmt.Errorf("config: drop-in %s: group/world writable (mode %04o)",
					logicalPath, lf.Mode().Perm())
			}
			if lf.Size() > maxDropInSize {
				return nil, fmt.Errorf("config: drop-in %s: exceeds %d-byte size limit",
					logicalPath, maxDropInSize)
			}
		}
		if !diskExists && !haveOv {
			if _, was := diskNames[base]; was {
				return nil, fmt.Errorf("config: read drop-in %s: %w", logicalPath, lerr)
			}
			continue
		}

		var data []byte
		resolvedPath := canonPath
		if haveOv {
			if len(ovEntry.data) > maxDropInSize {
				return nil, fmt.Errorf("config: drop-in %s: exceeds %d-byte size limit",
					logicalPath, maxDropInSize)
			}
			data = ovEntry.data
			resolvedPath = ovEntry.canonical
		} else {
			data, lerr = os.ReadFile(logicalPath)
			if lerr != nil {
				return nil, fmt.Errorf("config: read drop-in %s: %w", logicalPath, lerr)
			}
			if len(data) > maxDropInSize {
				return nil, fmt.Errorf("config: drop-in %s: exceeds %d-byte size limit",
					logicalPath, maxDropInSize)
			}
		}

		spec, perr := parseDropIn(data, base, logicalPath, resolvedPath)
		if perr != nil {
			return nil, perr
		}
		inputs.add(InputDropIn, logicalPath, resolvedPath, data, false)
		out = append(out, parsedDropIn{spec: spec, path: resolvedPath, filename: base})
	}
	return out, nil
}

func (o *overlaySet) dropInEntriesForDir(canonDir string) map[string]overlayEntry {
	out := make(map[string]overlayEntry)
	if o == nil || canonDir == "" {
		return out
	}
	for canon, e := range o.byCanon {
		if filepath.Dir(canon) != canonDir {
			continue
		}
		base := filepath.Base(canon)
		if !strings.HasSuffix(base, ".toml") {
			continue
		}
		out[base] = e
	}
	return out
}

// parseDropIn strictly decodes one drop-in file: only a single
// [[engines.engine]] stanza is allowed, unknown keys/tables are rejected, and
// the engine name must match the filename stem and the engine-name grammar.
func parseDropIn(data []byte, filename, logicalPath, resolvedPath string) (EngineV2Spec, error) {
	var wrapper struct {
		Engines struct {
			Engine []EngineV2Spec `toml:"engine"`
		} `toml:"engines"`
	}

	// The typed wrapper alone treats a non-engine table under [engines] as an
	// unknown key, but an explicit raw-map layout check keeps the "only
	// engines/engines.engine" rule unambiguous across decoder versions and
	// gives global [engines] keys and nested tables specific diagnostics even
	// when the typed decode would fail first with a type error.
	var raw map[string]any
	if _, err := toml.Decode(string(data), &raw); err != nil {
		return EngineV2Spec{}, fmt.Errorf("config: parse drop-in %s: %w", logicalPath, err)
	}
	for top, val := range raw {
		if top != "engines" {
			return EngineV2Spec{}, fmt.Errorf("config: drop-in %s: unexpected key %q (only [[engines.engine]] is allowed)",
				logicalPath, top)
		}
		rootMap, ok := val.(map[string]any)
		if !ok {
			return EngineV2Spec{}, fmt.Errorf("config: drop-in %s: unexpected type for [engines]", logicalPath)
		}
		for k, v := range rootMap {
			if k != "engine" {
				return EngineV2Spec{}, fmt.Errorf("config: drop-in %s: global [engines] key %q is root-only",
					logicalPath, k)
			}
			if err := checkRawEngineEntries(v, logicalPath); err != nil {
				return EngineV2Spec{}, err
			}
		}
	}

	md, err := toml.Decode(string(data), &wrapper)
	if err != nil {
		return EngineV2Spec{}, fmt.Errorf("config: parse drop-in %s: %w", logicalPath, err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, 0, len(undecoded))
		for _, k := range undecoded {
			keys = append(keys, k.String())
		}
		return EngineV2Spec{}, fmt.Errorf("config: parse drop-in %s: unknown key(s): %s",
			logicalPath, strings.Join(keys, ", "))
	}

	if len(wrapper.Engines.Engine) != 1 {
		return EngineV2Spec{}, fmt.Errorf("config: drop-in %s: expected exactly one [[engines.engine]] entry, got %d",
			logicalPath, len(wrapper.Engines.Engine))
	}
	e := wrapper.Engines.Engine[0]
	stem := strings.TrimSuffix(filename, ".toml")
	if e.Name == "" {
		return EngineV2Spec{}, fmt.Errorf("config: drop-in %s: engine name must be set", logicalPath)
	}
	if e.Name != stem {
		return EngineV2Spec{}, fmt.Errorf("config: drop-in %s: engine name %q must match filename stem %q",
			logicalPath, e.Name, stem)
	}
	if !engineNameRE.MatchString(e.Name) {
		return EngineV2Spec{}, fmt.Errorf("config: drop-in %s: invalid engine name %q: must match [A-Za-z0-9][A-Za-z0-9._-]*",
			logicalPath, e.Name)
	}
	if len(e.Name) > MaxEngineNameLen {
		return EngineV2Spec{}, fmt.Errorf("config: drop-in %s: invalid engine name %q: exceeds max length %d characters",
			logicalPath, e.Name, MaxEngineNameLen)
	}

	enabledSet := engineEnabledPresence(md, 1)
	e.EnabledSet = enabledSet[0]
	if !e.EnabledSet {
		e.Enabled = true
	}
	e.Config = os.ExpandEnv(e.Config)
	e.SourcePath = resolvedPath
	e.DropIn = true
	e.DropInPath = resolvedPath
	return e, nil
}

func checkRawEngineEntries(v any, logicalPath string) error {
	allowed := map[string]struct{}{
		"name": {}, "enabled": {}, "load": {}, "config": {}, "validate": {}, "output_module": {},
	}
	check := func(m map[string]any) error {
		for k, val := range m {
			if _, ok := allowed[k]; !ok {
				return fmt.Errorf("config: drop-in %s: unknown key %q in [[engines.engine]]",
					logicalPath, k)
			}
			switch val.(type) {
			case map[string]any, []map[string]any, []any:
				return fmt.Errorf("config: drop-in %s: nested table/array key %q is not allowed in [[engines.engine]]",
					logicalPath, k)
			}
		}
		return nil
	}
	switch entries := v.(type) {
	case []map[string]any:
		for _, m := range entries {
			if err := check(m); err != nil {
				return err
			}
		}
	case []any:
		for _, e := range entries {
			m, ok := e.(map[string]any)
			if !ok {
				return fmt.Errorf("config: drop-in %s: invalid [[engines.engine]] entry", logicalPath)
			}
			if err := check(m); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("config: drop-in %s: engines.engine must be an array of tables", logicalPath)
	}
	return nil
}
