package configedit

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	enginehost "voicego/internal/plugin"
)

func resolveEngineMetadata(name string, opts enginehost.ManifestLookupOptions) EngineMetadata {
	md := EngineMetadata{}
	res, err := opts.Lookup(name)
	if err != nil {
		if !errors.Is(err, enginehost.ErrPluginManifestNotFound) {
			md.LookupErr = err
		}
		return md
	}
	md.Found = true
	m := res.Manifest
	md.Manifest = &m
	md.Location = res.Location.Path
	cs := m.ConfigSchema
	if m.SchemaVersion == enginehost.PluginManifestSchemaVersion {
		cs = m.RuntimeConfig
	}
	if cs != nil {
		md.HasSchema = true
		md.SchemaVersion = cs.Schema
		md.Schema = m.ConfigSchemaV1()
		if md.Schema == nil {
			md.Warning = "unsupported config_schema version; using generic fallback"
		}
	}
	if m.EngineDefaults != nil && m.EngineDefaults.ConfigTemplate != "" {
		data, err := readTemplate(res.Location.Path, m.EngineDefaults.ConfigTemplate)
		if err != nil {
			md.TemplateErr = err
		} else {
			md.Template = data
			md.HasTemplate = true
		}
	}
	return md
}

// readTemplate reads config_template relative to the manifest directory,
// refusing absolute paths, traversal and symlinks escaping the plugin bundle.
func readTemplate(manifestPath, template string) ([]byte, error) {
	if manifestPath == "" {
		return nil, errors.New("manifest path unavailable")
	}
	if filepath.IsAbs(template) {
		return nil, errors.New("config_template must be a relative path")
	}
	clean := filepath.Clean(filepath.FromSlash(template))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return nil, errors.New("config_template escapes plugin directory")
	}
	base := filepath.Dir(manifestPath)
	baseResolved, err := filepath.EvalSymlinks(base)
	if err != nil {
		return nil, err
	}
	candidate := filepath.Join(base, clean)
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return nil, err
	}
	rel, err := filepath.Rel(baseResolved, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, errors.New("config_template resolves outside plugin directory")
	}
	fi, err := os.Stat(resolved)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, errors.New("config_template is not a regular file")
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return nil, errors.New("config_template has unsafe mode")
	}
	data, err := os.ReadFile(resolved)
	if err != nil {
		return nil, err
	}
	if len(data) > 1<<20 {
		return nil, errors.New("config_template is too large")
	}
	return data, nil
}

func (s *Service) engineMetadata(name string) EngineMetadata {
	if s != nil && s.IDs != nil {
		return s.IDs.ResolveEngineConfig(name)
	}
	p := s.paths()
	return resolveEngineMetadata(name, enginehost.ManifestLookupOptions{
		StateHome: p.StateHome,
		DataHome:  p.DataHome,
	})
}
