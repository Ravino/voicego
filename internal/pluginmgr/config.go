package pluginmgr

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"voicego/internal/config"
	"voicego/internal/configedit"
	enginehost "voicego/internal/plugin"
)

// DropInHeader marks a plugin-managed engines.d file.
const DropInHeader = "# Managed by voicego plugin install %s. Removal: voicego plugin remove %s."

// DropInContent renders the canonical plugin-managed drop-in file.
func DropInContent(engine, load, configPath string) []byte {
	if load != "lazy" {
		load = "eager"
	}
	var b strings.Builder
	fmt.Fprintf(&b, DropInHeader+"\n", engine, engine)
	b.WriteString("# Root-config entries for the same name override this file.\n")
	b.WriteString("[[engines.engine]]\n")
	fmt.Fprintf(&b, "name = %s\n", tomlString(engine))
	b.WriteString("enabled = true\n")
	fmt.Fprintf(&b, "load = %s\n", tomlString(load))
	b.WriteString("validate = \"warn\"\n")
	if configPath != "" {
		fmt.Fprintf(&b, "config = %s\n", tomlString(configPath))
	}
	return []byte(b.String())
}

func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\b':
			b.WriteString(`\b`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\f':
			b.WriteString(`\f`)
		case '\r':
			b.WriteString(`\r`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u%04x`, r)
			} else if r == utf8.RuneError {
				b.WriteString("�")
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// RootConfigState describes the target root config and its engine entries.
type RootConfigState struct {
	Path        string
	Loaded      *config.Loaded
	RootEntries map[string]config.EngineV2Spec
	Effective   map[string]config.EngineV2Spec
}

// LoadRootState loads rootPath with config.LoadWithOverlay.
func LoadRootState(ctx context.Context, rootPath string) (*RootConfigState, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	loaded, err := config.LoadWithOverlay(ctx, rootPath, nil)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, usagef("config file %s does not exist", rootPath)
		}
		return nil, validationf("load config %s: %v", rootPath, err)
	}
	st := &RootConfigState{
		Path:        rootPath,
		Loaded:      loaded,
		RootEntries: map[string]config.EngineV2Spec{},
		Effective:   map[string]config.EngineV2Spec{},
	}
	for _, e := range loaded.Root.Engines.Engine {
		st.Effective[e.Name] = e
		if !e.DropIn {
			st.RootEntries[e.Name] = e
		}
	}
	return st, nil
}

// PluginDropInPath returns the user engines.d drop-in path for an engine.
func PluginDropInPath(paths configedit.Paths, engine string) string {
	dir := paths.EngineDirs()[0]
	return filepath.Join(dir, engine+".toml")
}

// ManagedDropInHeader reports whether data carries the managed header for engine.
func ManagedDropInHeader(data []byte, engine string) bool {
	first := ""
	if i := bytes.IndexByte(data, '\n'); i >= 0 {
		first = string(data[:i])
	} else {
		first = string(data)
	}
	return first == fmt.Sprintf(DropInHeader, engine, engine)
}

// StagedMetadata builds configedit metadata for a staged/active bundle with
// template bytes.
func StagedMetadata(m *Manifest, template []byte) configedit.EngineMetadata {
	md := configedit.EngineMetadata{Found: true}
	pm := m.HostPluginManifest()
	md.Manifest = pm
	md.Location = "staged"
	cs := m.ConfigSchema
	if m.SchemaVersion == ManifestSchemaVersion {
		cs = m.RuntimeConfig
	}
	if cs != nil {
		md.HasSchema = true
		md.SchemaVersion = cs.Schema
		md.Schema = pm.ConfigSchemaV1()
		if md.Schema == nil {
			md.Warning = "unsupported config_schema version; using generic fallback"
		}
	}
	if template != nil {
		md.Template = template
		md.HasTemplate = true
	}
	return md
}

// stagedResolver overlays metadata for one staged engine over an underlying
// resolver (normally configedit.DefaultResolver).
type stagedResolver struct {
	base   configedit.IDResolver
	engine string
	md     configedit.EngineMetadata
}

func (r stagedResolver) ResolveEngineConfig(name string) configedit.EngineMetadata {
	if name == r.engine {
		return r.md
	}
	if r.base != nil {
		return r.base.ResolveEngineConfig(name)
	}
	return configedit.EngineMetadata{}
}

// newDefaultResolver builds the default resolver for paths.
func newDefaultResolver(paths configedit.Paths) configedit.IDResolver {
	return configedit.DefaultResolver{Options: enginehost.ManifestLookupOptions{
		StateHome: paths.StateHome,
		DataHome:  paths.DataHome,
	}}
}

// EditSeedFile creates a seed-file edit for an engine config.
func EditSeedFile(path string, content []byte) configedit.Edit {
	return configedit.Edit{Op: configedit.OpSeedFile, Path: path, Content: content}
}

// EditSeedKey creates a one-time seed edit for an engine runtime config key.
// The configedit seed transaction creates the config from the manifest
// template when the file does not exist and replaces only absent, blank, or
// placeholder values; genuine existing values are kept.
func EditSeedKey(engine, key string, value any, tag string) configedit.Edit {
	return configedit.Edit{
		Op:       configedit.OpSeedKey,
		Selector: "engine." + engine + "." + key,
		Value:    value,
		SeedTag:  tag,
	}
}

// EditReplaceFile creates a replace-file edit.
func EditReplaceFile(path string, content []byte) configedit.Edit {
	return configedit.Edit{Op: configedit.OpReplaceFile, Path: path, Content: content}
}

// EditDeleteFile creates a delete-file edit.
func EditDeleteFile(path string) configedit.Edit {
	return configedit.Edit{Op: configedit.OpDeleteFile, Path: path}
}

// dropInOwnershipMatches checks whether an existing drop-in is managed by the
// ledger (or, for a fresh install, does not exist).
func dropInOwnershipMatches(path string, ledger *Ledger) (exists bool, data []byte, owned bool, err error) {
	fi, lerr := os.Lstat(path)
	if lerr != nil {
		if errors.Is(lerr, os.ErrNotExist) {
			return false, nil, true, nil
		}
		return false, nil, false, wrapErr(configedit.ExitOperational, "dropin", lerr, "stat drop-in %s", path)
	}
	if !fi.Mode().IsRegular() {
		return true, nil, false, conflictf("drop-in path %s exists and is not a regular file", path)
	}
	data, rerr := os.ReadFile(path)
	if rerr != nil {
		return true, nil, false, wrapErr(configedit.ExitOperational, "dropin", rerr, "read drop-in %s", path)
	}
	if ledger == nil || ledger.DropInPath == "" {
		return true, data, false, nil
	}
	if filepath.Clean(ledger.DropInPath) != filepath.Clean(path) {
		return true, data, false, nil
	}
	if ledger.DropInSHA256 == "" {
		return true, data, false, nil
	}
	sum, _, herr := sha256Data(data)
	if herr != nil {
		return true, data, false, wrapErr(configedit.ExitOperational, "dropin", herr, "hash drop-in %s", path)
	}
	if sum != ledger.DropInSHA256 {
		return true, data, false, nil
	}
	return true, data, true, nil
}

func sha256Data(data []byte) (string, int64, error) {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), int64(len(data)), nil
}
