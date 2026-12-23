package enginehost

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// PluginManifestFilename is the fixed manifest filename at the root of an
// installed plugin bundle and inside core engine metadata directories
// (ADR-0017 §8.1, report §5.4).
const PluginManifestFilename = "plugin.json"

// PluginManifestSchemaVersionV1 is the legacy asset-less manifest schema.
// PluginManifestSchemaVersion is the current schema-2 manifest (runtime_config
// plus assets); host metadata consumes its runtime_config block.
const (
	PluginManifestSchemaVersionV1 = 1
	PluginManifestSchemaVersion   = 2
)

// maxPluginManifestBytes bounds a plugin.json read by the host metadata
// lookup. Real manifests are a few KiB; 1 MiB leaves room for large
// config_schema/voices tables while keeping the lookup cheap and bounded.
const maxPluginManifestBytes = 1 << 20

// ErrPluginManifestNotFound is returned (wrapped) when no valid plugin.json
// could be resolved for an engine. Callers fall back to generic checks and
// emit an informational "no schema metadata" diagnostic (report §5.4).
var ErrPluginManifestNotFound = errors.New("no valid plugin manifest found")

// ManifestSource identifies where a plugin manifest was found.
type ManifestSource string

const (
	// ManifestSourceLedger: active version named by the per-engine ledger
	// ($XDG_STATE_HOME/voicego/plugins/<engine>.json).
	ManifestSourceLedger ManifestSource = "ledger"
	// ManifestSourceBundle: active version derived from the activation symlink
	// ($XDG_DATA_HOME/voicego/plugins/voicego-engine-<engine>).
	ManifestSourceBundle ManifestSource = "bundle"
	// ManifestSourceCore: core release metadata directory
	// (<prefix>/share/voicego/engines/<engine>/plugin.json).
	ManifestSourceCore ManifestSource = "core"
)

// PluginManifest is the host-facing subset of a plugin.json schema 1 or 2
// manifest (report §5.4, §8.1). Unknown JSON fields are ignored (additive
// schema); full strict validation lives in pluginmgr.
type PluginManifest struct {
	SchemaVersion  int                     `json:"schema_version"`
	Engine         string                  `json:"engine"`
	PluginVersion  string                  `json:"plugin_version"`
	DisplayName    string                  `json:"display_name,omitempty"`
	Description    string                  `json:"description,omitempty"`
	EngineDefaults *ManifestEngineDefaults `json:"engine_defaults,omitempty"`
	ConfigSchema   *PluginConfigSchema     `json:"config_schema,omitempty"`
	RuntimeConfig  *PluginConfigSchema     `json:"runtime_config,omitempty"`
}

// ManifestEngineDefaults is the engine_defaults subset needed by metadata
// consumers: default load mode (eager|lazy) and plugin config template name.
type ManifestEngineDefaults struct {
	Load           string `json:"load,omitempty"`
	ConfigTemplate string `json:"config_template,omitempty"`
}

// PluginConfigSchema is manifest config_schema schema 1 (report §3.3).
// A schema whose Schema field is not 1 is kept as decoded so callers can emit
// the "unknown schema version, generic fallback" warning; ConfigSchemaV1
// returns nil in that case.
type PluginConfigSchema struct {
	Schema         int                 `json:"schema"`
	AdditionalKeys bool                `json:"additional_keys,omitempty"`
	Fields         []PluginConfigField `json:"fields,omitempty"`
}

// PluginConfigField describes one editable plugin config key. Attributes with
// value-dependent TOML/JSON types (default, enum, min, max) are kept as raw
// JSON so additive value forms survive; unknown attributes are ignored.
type PluginConfigField struct {
	Key         string          `json:"key"`
	Type        string          `json:"type"`
	Required    bool            `json:"required,omitempty"`
	Default     json.RawMessage `json:"default,omitempty"`
	Enum        json.RawMessage `json:"enum,omitempty"`
	EnumSource  string          `json:"enum_source,omitempty"`
	Min         json.RawMessage `json:"min,omitempty"`
	Max         json.RawMessage `json:"max,omitempty"`
	Pattern     string          `json:"pattern,omitempty"`
	Description string          `json:"description,omitempty"`
	Group       string          `json:"group,omitempty"`
}

// ConfigSchemaV1 returns the config schema only when it is schema version 1;
// nil means no usable schema (absent or unsupported version → generic
// fallback).
func (m *PluginManifest) ConfigSchemaV1() *PluginConfigSchema {
	if m == nil {
		return nil
	}
	cs := m.ConfigSchema
	if m.SchemaVersion == PluginManifestSchemaVersion {
		cs = m.RuntimeConfig
	}
	if cs == nil || cs.Schema != 1 {
		return nil
	}
	return cs
}

// ManifestLocation records provenance of a resolved manifest.
type ManifestLocation struct {
	// Path is the plugin.json path that was read.
	Path string
	// Source is ledger/bundle/core according to where the manifest was found.
	Source ManifestSource
	// Version is the active bundle version for ledger/bundle sources; empty
	// for core metadata.
	Version string
}

// PluginManifestResult is a validated manifest plus its provenance.
type PluginManifestResult struct {
	Manifest PluginManifest
	Location ManifestLocation
}

// ManifestLookupOptions overrides the environment-derived roots used by
// LookupPluginManifest. Empty string fields fall back to the XDG/executable
// defaults. Tests and the CLI/library callers use this to stay hermetic.
type ManifestLookupOptions struct {
	// StateHome is the XDG state root ($XDG_STATE_HOME); ledgers are read
	// from <StateHome>/voicego/plugins/<engine>.json.
	StateHome string
	// DataHome is the XDG data root ($XDG_DATA_HOME); bundles live under
	// <DataHome>/voicego/plugins.
	DataHome string
	// Prefix is the install prefix; executable-relative core metadata lives
	// at <Prefix>/share/voicego/engines/<engine>/plugin.json. Empty derives
	// the prefix from the running executable (report §5.4: ../share).
	Prefix string
	// CoreDirs, when non-nil, replaces the default list of core metadata
	// parent directories (<prefix>/share/voicego/engines,
	// /usr/local/share/voicego/engines, /usr/share/voicego/engines). Each
	// entry is searched as <dir>/<engine>/plugin.json. Pass an empty non-nil
	// slice to disable core lookup.
	CoreDirs []string
}

// DefaultManifestLookupOptions resolves the XDG roots and executable prefix
// from the current process environment/filesystem.
func DefaultManifestLookupOptions() ManifestLookupOptions {
	return ManifestLookupOptions{
		StateHome: xdgStateHome(),
		DataHome:  xdgDataHome(),
		Prefix:    executablePrefix(),
	}
}

// LookupPluginManifest resolves the first valid plugin.json for engine using
// DefaultManifestLookupOptions (report §5.4 order).
func LookupPluginManifest(engine string) (PluginManifestResult, error) {
	return DefaultManifestLookupOptions().Lookup(engine)
}

// Lookup resolves the first valid plugin manifest for engine in the order
// mandated by report §5.4:
//
//  1. ledger $XDG_STATE_HOME/voicego/plugins/<engine>.json → active version
//     manifest $XDG_DATA_HOME/voicego/plugins/<engine>/<active>/plugin.json;
//  2. the active bundle derived from the activation symlink
//     $XDG_DATA_HOME/voicego/plugins/voicego-engine-<engine> →
//     <engine>/<version>/voicego-engine-<engine>/plugin.json;
//  3. core metadata directories
//     $PREFIX/share/voicego/engines/<engine>/plugin.json,
//     /usr/local/share/voicego/engines/<engine>/plugin.json,
//     /usr/share/voicego/engines/<engine>/plugin.json.
//
// Missing files are normal and skipped silently; a present but invalid
// manifest (bad JSON, schema_version != 1, engine mismatch, malformed schema 1
// config_schema) is skipped and reported in the final error if no valid
// manifest is found. Flat binary installs without versioned bundles simply
// fall through to core metadata or ErrPluginManifestNotFound.
func (o ManifestLookupOptions) Lookup(engine string) (PluginManifestResult, error) {
	if !ValidEngineName(engine) {
		return PluginManifestResult{}, fmt.Errorf("invalid engine name %q", engine)
	}
	o = o.withDefaults()

	pluginsRoot := ""
	if o.DataHome != "" {
		pluginsRoot = filepath.Join(o.DataHome, "voicego", "plugins")
	}

	seenCandidates := make(map[string]struct{}, 4)
	var skipped []string
	try := func(path string, source ManifestSource, version string) (PluginManifestResult, bool) {
		path = filepath.Clean(path)
		if _, seen := seenCandidates[path]; seen {
			return PluginManifestResult{}, false
		}
		seenCandidates[path] = struct{}{}
		res, err := readManifestCandidate(path, engine, source, version)
		if err == nil {
			return res, true
		}
		if !errors.Is(err, fs.ErrNotExist) {
			skipped = append(skipped, err.Error())
		}
		return PluginManifestResult{}, false
	}

	// 1. Ledger active version → versioned bundle manifest.
	if o.StateHome != "" && pluginsRoot != "" {
		ledgerPath := filepath.Join(o.StateHome, "voicego", "plugins", engine+".json")
		active, err := readLedgerActive(ledgerPath, engine)
		switch {
		case err == nil:
			if !isSafePathComponent(active) {
				skipped = append(skipped, fmt.Sprintf("%s: ledger active version %q is not a safe path component", ledgerPath, active))
			} else if res, ok := try(filepath.Join(pluginsRoot, engine, active, PluginManifestFilename), ManifestSourceLedger, active); ok {
				return res, nil
			}
		case errors.Is(err, fs.ErrNotExist):
			// No ledger (legacy/flat install): try the activation symlink and core.
		default:
			skipped = append(skipped, err.Error())
		}
	}

	// 2. Activation symlink → active versioned bundle manifest.
	if pluginsRoot != "" {
		linkPath := filepath.Join(pluginsRoot, binaryPrefix+engine)
		if version, versionDir, ok := activeBundleFromSymlink(linkPath, pluginsRoot, engine); ok {
			if res, found := try(filepath.Join(versionDir, PluginManifestFilename), ManifestSourceBundle, version); found {
				return res, nil
			}
		}
	}

	// 3. Core metadata directories.
	for _, dir := range o.CoreDirs {
		path := filepath.Join(dir, engine, PluginManifestFilename)
		if res, ok := try(path, ManifestSourceCore, ""); ok {
			return res, nil
		}
	}

	if len(skipped) > 0 {
		return PluginManifestResult{}, fmt.Errorf("%w for engine %q: %s",
			ErrPluginManifestNotFound, engine, strings.Join(skipped, "; "))
	}
	return PluginManifestResult{}, fmt.Errorf("%w for engine %q", ErrPluginManifestNotFound, engine)
}

// withDefaults fills unset roots and expands CoreDirs. A zero-value options
// struct therefore resolves the same paths as LookupPluginManifest.
func (o ManifestLookupOptions) withDefaults() ManifestLookupOptions {
	if o.StateHome == "" {
		o.StateHome = xdgStateHome()
	}
	if o.DataHome == "" {
		o.DataHome = xdgDataHome()
	}
	if o.Prefix == "" {
		o.Prefix = executablePrefix()
	}
	var dirs []string
	if o.CoreDirs != nil {
		dirs = append(dirs, o.CoreDirs...)
	} else {
		if o.Prefix != "" {
			dirs = append(dirs, filepath.Join(o.Prefix, "share", "voicego", "engines"))
		}
		dirs = append(dirs, "/usr/local/share/voicego/engines", "/usr/share/voicego/engines")
	}
	seen := make(map[string]struct{}, len(dirs))
	o.CoreDirs = make([]string, 0, len(dirs))
	for _, d := range dirs {
		if d == "" {
			continue
		}
		d = filepath.Clean(d)
		if _, dup := seen[d]; dup {
			continue
		}
		seen[d] = struct{}{}
		o.CoreDirs = append(o.CoreDirs, d)
	}
	return o
}

// readLedgerActive reads the minimal ledger fields needed to locate the
// active bundle manifest. A ledger with an unexpected schema or engine name is
// invalid (callers skip its manifest candidate).
func readLedgerActive(path, engine string) (string, error) {
	data, err := readSmallRegularFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		return "", fmt.Errorf("%s: %w", path, err)
	}
	var ledger struct {
		SchemaVersion int    `json:"schema_version"`
		Engine        string `json:"engine"`
		Active        string `json:"active"`
	}
	if err := decodeSingleJSON(data, &ledger); err != nil {
		return "", fmt.Errorf("%s: invalid plugin ledger JSON: %w", path, err)
	}
	if ledger.SchemaVersion != 1 {
		return "", fmt.Errorf("%s: unsupported ledger schema_version %d (want 1)", path, ledger.SchemaVersion)
	}
	if ledger.Engine != engine {
		return "", fmt.Errorf("%s: ledger engine %q does not match requested engine %q", path, ledger.Engine, engine)
	}
	if ledger.Active == "" {
		return "", fmt.Errorf("%s: ledger active version is empty", path)
	}
	return ledger.Active, nil
}

// activeBundleFromSymlink checks the plugin activation symlink at linkPath and
// returns the version + version directory when it points to the bundle layout
// <pluginsRoot>/<engine>/<version>/voicego-engine-<engine>.
func activeBundleFromSymlink(linkPath, pluginsRoot, engine string) (version, versionDir string, ok bool) {
	li, err := os.Lstat(linkPath)
	if err != nil || li.Mode()&os.ModeSymlink == 0 {
		return "", "", false
	}
	target, err := os.Readlink(linkPath)
	if err != nil {
		return "", "", false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(linkPath), target)
	}
	target = filepath.Clean(target)

	// The activation link may use either the configured (possibly symlinked)
	// plugins root or its canonical path depending on which tool created it;
	// accept a target relative to either spelling.
	roots := []string{filepath.Clean(pluginsRoot)}
	if resolved, rerr := filepath.EvalSymlinks(pluginsRoot); rerr == nil && resolved != roots[0] {
		roots = append(roots, resolved)
	}
	for _, root := range roots {
		rel, rerr := filepath.Rel(root, target)
		if rerr != nil {
			continue
		}
		parts := strings.Split(rel, string(filepath.Separator))
		if len(parts) != 3 || parts[0] != engine || parts[2] != binaryPrefix+engine {
			continue
		}
		version = parts[1]
		if !isSafePathComponent(version) {
			return "", "", false
		}
		return version, filepath.Join(pluginsRoot, engine, version), true
	}
	return "", "", false
}

// readManifestCandidate reads and validates one plugin.json candidate.
func readManifestCandidate(path, engine string, source ManifestSource, version string) (PluginManifestResult, error) {
	data, err := readSmallRegularFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return PluginManifestResult{}, err
		}
		return PluginManifestResult{}, fmt.Errorf("%s: %w", path, err)
	}
	m, err := parseAndValidateManifest(data, engine)
	if err != nil {
		return PluginManifestResult{}, fmt.Errorf("%s: %w", path, err)
	}
	return PluginManifestResult{
		Manifest: m,
		Location: ManifestLocation{Path: path, Source: source, Version: version},
	}, nil
}

// parseAndValidateManifest decodes a manifest and enforces the schema-1
// identity/structural rules relevant to host metadata lookup. Full bundle
// verification (files, signatures, compatibility) belongs to the plugin
// manager.
func parseAndValidateManifest(data []byte, engine string) (PluginManifest, error) {
	var m PluginManifest
	if err := decodeSingleJSON(data, &m); err != nil {
		return PluginManifest{}, fmt.Errorf("invalid manifest JSON: %w", err)
	}
	if m.SchemaVersion != PluginManifestSchemaVersionV1 && m.SchemaVersion != PluginManifestSchemaVersion {
		return PluginManifest{}, fmt.Errorf("unsupported manifest schema_version %d (want %d or %d)",
			m.SchemaVersion, PluginManifestSchemaVersionV1, PluginManifestSchemaVersion)
	}
	if !ValidEngineName(m.Engine) {
		return PluginManifest{}, fmt.Errorf("manifest engine %q is not a valid engine id", m.Engine)
	}
	if m.Engine != engine {
		return PluginManifest{}, fmt.Errorf("manifest engine %q does not match requested engine %q", m.Engine, engine)
	}
	if m.EngineDefaults != nil {
		switch m.EngineDefaults.Load {
		case "", "eager", "lazy":
		default:
			return PluginManifest{}, fmt.Errorf("manifest engine_defaults.load %q must be eager or lazy",
				m.EngineDefaults.Load)
		}
	}
	cs := m.ConfigSchema
	if m.SchemaVersion == PluginManifestSchemaVersion {
		if m.ConfigSchema != nil {
			return PluginManifest{}, fmt.Errorf("manifest schema 2 must use runtime_config instead of config_schema")
		}
		if m.RuntimeConfig == nil {
			return PluginManifest{}, fmt.Errorf("manifest schema 2 requires runtime_config")
		}
		cs = m.RuntimeConfig
	}
	if cs != nil && cs.Schema == 1 {
		seen := make(map[string]struct{}, len(cs.Fields))
		for i, f := range cs.Fields {
			if f.Key == "" {
				return PluginManifest{}, fmt.Errorf("config_schema.fields[%d]: empty key", i)
			}
			if !validConfigFieldType(f.Type) {
				return PluginManifest{}, fmt.Errorf("config_schema field %q: unsupported type %q", f.Key, f.Type)
			}
			if _, dup := seen[f.Key]; dup {
				return PluginManifest{}, fmt.Errorf("config_schema field %q: duplicate key", f.Key)
			}
			switch f.EnumSource {
			case "", "voices", "languages":
			default:
				return PluginManifest{}, fmt.Errorf("config_schema field %q: unsupported enum_source %q",
					f.Key, f.EnumSource)
			}
			if f.Pattern != "" {
				if _, perr := regexp.Compile(f.Pattern); perr != nil {
					return PluginManifest{}, fmt.Errorf("config_schema field %q: invalid pattern: %w",
						f.Key, perr)
				}
			}
			seen[f.Key] = struct{}{}
		}
	}
	return m, nil
}

func validConfigFieldType(t string) bool {
	switch t {
	case "string", "integer", "number", "boolean", "path", "string_list", "table":
		return true
	}
	return false
}

// readSmallRegularFile reads a regular file up to maxPluginManifestBytes.
// Symlinks in path components are allowed; the final target must be a regular
// file and stay within the size bound.
func readSmallRegularFile(path string) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // metadata path built from validated engine id + fixed roots
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%q is not a regular file", path)
	}
	if fi.Size() > maxPluginManifestBytes {
		return nil, fmt.Errorf("%q is too large (%d bytes, max %d)", path, fi.Size(), maxPluginManifestBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxPluginManifestBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxPluginManifestBytes {
		return nil, fmt.Errorf("%q exceeds %d bytes", path, maxPluginManifestBytes)
	}
	return data, nil
}

// decodeSingleJSON decodes exactly one JSON value and rejects trailing
// non-whitespace data.
func decodeSingleJSON(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("trailing data after JSON value")
		}
		return err
	}
	return nil
}

func isSafePathComponent(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	if strings.ContainsAny(s, `/\`) || strings.ContainsRune(s, 0) {
		return false
	}
	return true
}

func xdgStateHome() string {
	if dir := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); dir != "" &&
		filepath.IsAbs(dir) && filepath.Clean(dir) != "/" {
		return filepath.Clean(dir)
	}
	home := strings.TrimSpace(os.Getenv("HOME"))
	if home == "" || home == "/" || !filepath.IsAbs(home) {
		return ""
	}
	return filepath.Join(home, ".local", "state")
}

func xdgDataHome() string {
	if dir := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); dir != "" &&
		filepath.IsAbs(dir) && filepath.Clean(dir) != "/" {
		return filepath.Clean(dir)
	}
	home := strings.TrimSpace(os.Getenv("HOME"))
	if home == "" || home == "/" || !filepath.IsAbs(home) {
		return ""
	}
	return filepath.Join(home, ".local", "share")
}

// executablePrefix derives $PREFIX from the running executable so core
// metadata is looked up at ../share relative to the bin directory (report
// §5.4: e.g. /usr/bin/voicegod → /usr/share/voicego/engines).
func executablePrefix() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if resolved, rerr := filepath.EvalSymlinks(exe); rerr == nil {
		exe = resolved
	}
	exe = filepath.Clean(exe)
	if !filepath.IsAbs(exe) {
		return ""
	}
	binDir := filepath.Dir(exe)
	prefix := filepath.Dir(binDir)
	if prefix == "" {
		return ""
	}
	return prefix
}
