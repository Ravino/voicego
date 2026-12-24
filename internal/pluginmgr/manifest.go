package pluginmgr

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	enginehost "voicego/internal/plugin"
	"voicego/internal/pluginmgr/archive"
	enginev1 "voicego/pkg/api/engine/v1"
)

// ManifestSchemaVersion is the current plugin manifest schema version.
// Schema 1 remains valid only for asset-less bundles.
const (
	ManifestSchemaVersion   = 2
	ManifestSchemaVersionV1 = 1
	AssetContractVersion    = 1
)

// ManifestHostMajor / ManifestHostMinor are the engine protocol capabilities
// offered by this voicego build.
const (
	ManifestHostMajor = 1
	ManifestHostMinor = uint32(enginev1.ProtocolMinor)
)

var engineNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// ManifestSource is bundle provenance recorded in plugin.json.
type ManifestSource struct {
	URL      string `json:"url"`
	Revision string `json:"revision,omitempty"`
}

// ManifestEngineDefaults mirrors engine_defaults in plugin.json.
type ManifestEngineDefaults struct {
	Load           string `json:"load,omitempty"`
	ConfigTemplate string `json:"config_template,omitempty"`
}

// EngineProtocolRange is compatibility.engine_protocol.
type EngineProtocolRange struct {
	Major    int    `json:"major"`
	MinMinor uint32 `json:"min_minor"`
}

// ManifestCompatibility is compatibility in plugin.json.
type ManifestCompatibility struct {
	EngineProtocol *EngineProtocolRange `json:"engine_protocol,omitempty"`
	MinVoicego     string               `json:"min_voicego,omitempty"`
}

// ManifestRuntime holds runtime requirements (model requirements are preserved
// raw for preflight; catalog model assets are installed separately).
type ManifestRuntime struct {
	Requirements []Requirement `json:"requirements,omitempty"`
	// ModelRequirements describes model needs for preflight; catalog model_assets
	// are auto-downloadable with signed-catalog trust and user consent.
	ModelRequirements json.RawMessage `json:"model_requirements,omitempty"`
}

// Requirement is one runtime requirement entry.
type Requirement struct {
	ID             string            `json:"id"`
	Kind           string            `json:"kind"` // library | data_dir | model_dir | voice_data | data
	Soname         string            `json:"soname,omitempty"`
	ProvidedBy     []string          `json:"provided_by,omitempty"` // system | bundled | user
	BundledPath    string            `json:"bundled_path,omitempty"`
	SystemPackages map[string]string `json:"system_packages,omitempty"`
	Optional       bool              `json:"optional,omitempty"`
	Default        string            `json:"default,omitempty"`
	ConfigKey      string            `json:"config_key,omitempty"`
	Format         string            `json:"format,omitempty"`
	SizeHint       string            `json:"size_hint,omitempty"`
	LicenseURL     string            `json:"license_url,omitempty"`
	HintURL        string            `json:"hint_url,omitempty"`
}

// ManifestFile is one entry of files in plugin.json.
type ManifestFile struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	Mode   string `json:"mode"`
}

// ManifestVoice is one declared voice.
type ManifestVoice struct {
	Name     string   `json:"name"`
	Language string   `json:"language,omitempty"`
	Variant  string   `json:"variant,omitempty"`
	Gender   string   `json:"gender,omitempty"`
	Requires []string `json:"requires,omitempty"`
}

// ManifestVoices is the voices section.
type ManifestVoices struct {
	Mode  string          `json:"mode"` // dynamic | enumerated
	Items []ManifestVoice `json:"items,omitempty"`
}

// Manifest is plugin.json schema 1 or 2. Schema 2 is decoded strictly; schema
// 1 remains lenient for additive compatibility and is valid only for
// asset-less bundles.
type Manifest struct {
	SchemaVersion  int                            `json:"schema_version"`
	Engine         string                         `json:"engine"`
	PluginVersion  string                         `json:"plugin_version"`
	DisplayName    string                         `json:"display_name"`
	Description    string                         `json:"description"`
	Publisher      string                         `json:"publisher,omitempty"`
	Source         *ManifestSource                `json:"source,omitempty"`
	Tags           []string                       `json:"tags,omitempty"`
	EngineDefaults *ManifestEngineDefaults        `json:"engine_defaults,omitempty"`
	Compatibility  *ManifestCompatibility         `json:"compatibility,omitempty"`
	Runtime        *ManifestRuntime               `json:"runtime,omitempty"`
	Files          map[string]ManifestFile        `json:"files"`
	Voices         *ManifestVoices                `json:"voices,omitempty"`
	ConfigSchema   *enginehost.PluginConfigSchema `json:"config_schema,omitempty"`
	RuntimeConfig  *enginehost.PluginConfigSchema `json:"runtime_config,omitempty"`
	Assets         *ManifestAssets                `json:"assets,omitempty"`
}

// ParseManifest decodes manifest bytes. It rejects malformed JSON, trailing
// data and schema versions other than 1. Structural rules are checked by
// ValidateManifest.
func ParseManifest(data []byte) (*Manifest, error) {
	if len(data) == 0 {
		return nil, validationf("plugin.json is empty")
	}
	if len(data) > 1<<20 {
		return nil, validationf("plugin.json is too large")
	}
	var head struct {
		SchemaVersion int `json:"schema_version"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return nil, validationf("plugin.json: invalid JSON: %v", err)
	}
	if head.SchemaVersion != ManifestSchemaVersionV1 && head.SchemaVersion != ManifestSchemaVersion {
		return nil, validationf("plugin.json: unsupported schema_version %d (want %d or %d)", head.SchemaVersion, ManifestSchemaVersionV1, ManifestSchemaVersion)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if head.SchemaVersion == ManifestSchemaVersion {
		dec.DisallowUnknownFields()
	}
	var m Manifest
	if err := dec.Decode(&m); err != nil {
		return nil, validationf("plugin.json: invalid JSON: %v", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, validationf("plugin.json: trailing data after JSON document")
	}
	return &m, nil
}

// ValidateFileMode parses a manifest mode string ("0644" or "0755").
func parseManifestMode(s string) (int, error) {
	switch s {
	case "0644":
		return 0o644, nil
	case "0755":
		return 0o755, nil
	default:
		return 0, fmt.Errorf("unsupported mode %q (only \"0644\" and \"0755\" are allowed)", s)
	}
}

// ValidateManifest checks manifest schema 1 structural rules, file table,
// license and binary requirements, and compatibility with hostVersion.
func ValidateManifest(m *Manifest, hostVersion string) error {
	if m == nil {
		return validationf("manifest is nil")
	}
	if !validEngineName(m.Engine) {
		return validationf("manifest engine %q is invalid (must match [A-Za-z0-9][A-Za-z0-9._-]*, at most 64 bytes)", m.Engine)
	}
	if _, err := ParseSemVer(m.PluginVersion); err != nil {
		return validationf("manifest plugin_version %q: %v", m.PluginVersion, err)
	}
	if m.Source == nil || strings.TrimSpace(m.Source.URL) == "" {
		return validationf("manifest source.url is required")
	}
	if m.Compatibility == nil || m.Compatibility.EngineProtocol == nil {
		return validationf("manifest compatibility.engine_protocol is required")
	}
	if m.Compatibility.EngineProtocol.Major != ManifestHostMajor {
		return validationf("manifest requires engine protocol major %d; this voicego supports major %d",
			m.Compatibility.EngineProtocol.Major, ManifestHostMajor)
	}
	if m.Compatibility.EngineProtocol.MinMinor > ManifestHostMinor {
		return validationf("manifest requires engine protocol minor >= %d; this voicego supports up to %d",
			m.Compatibility.EngineProtocol.MinMinor, ManifestHostMinor)
	}
	if _, err := ParseSemVer(m.Compatibility.MinVoicego); err != nil {
		return validationf("manifest compatibility.min_voicego %q: %v", m.Compatibility.MinVoicego, err)
	}
	host, err := ParseSemVer(hostVersion)
	if err != nil {
		host, _ = ParseSemVer("2.7.0")
	}
	need, _ := ParseSemVer(m.Compatibility.MinVoicego)
	if CompareSemVer(host, need) < 0 {
		return validationf("manifest requires voicego >= %s (running %s)", m.Compatibility.MinVoicego, hostVersion)
	}
	if m.EngineDefaults != nil {
		switch m.EngineDefaults.Load {
		case "", "eager", "lazy":
		default:
			return validationf("manifest engine_defaults.load %q must be \"eager\" or \"lazy\"", m.EngineDefaults.Load)
		}
	}
	if len(m.Files) == 0 {
		return validationf("manifest files table is empty")
	}
	binaryName := "voicego-engine-" + m.Engine
	binaryFound := false
	licenseFound := false
	var total int64
	for rel, fe := range m.Files {
		if _, err := archive.ValidatePath(rel, false); err != nil {
			return validationf("manifest file %q is not a canonical relative path", rel)
		}
		if rel == archive.ManifestName || rel == archive.SignatureName {
			return validationf("manifest files must not list %s", rel)
		}
		raw, err := hex.DecodeString(fe.SHA256)
		if err != nil || len(raw) != 32 {
			return validationf("manifest file %q has an invalid sha256", rel)
		}
		if fe.Size < 0 || fe.Size > archive.MaxSingleFileSize {
			return validationf("manifest file %q has invalid size %d", rel, fe.Size)
		}
		total += fe.Size
		if total > archive.MaxExtractedSize {
			return validationf("manifest file sizes exceed the extracted size limit")
		}
		if _, err := parseManifestMode(fe.Mode); err != nil {
			return validationf("manifest file %q: %v", rel, err)
		}
		if rel == binaryName {
			if fe.Mode != "0755" {
				return validationf("manifest engine binary %q must have mode 0755", rel)
			}
			binaryFound = true
		}
		base := path.Base(rel)
		if strings.HasSuffix(base, "-LICENSE.txt") || base == "LICENSE.txt" {
			if fe.Size > 0 {
				licenseFound = true
			}
		}
	}
	if !binaryFound {
		return validationf("manifest files must include the engine binary %q", binaryName)
	}
	if !licenseFound {
		return validationf("manifest must include at least one non-empty *-LICENSE.txt file")
	}
	if m.EngineDefaults != nil && m.EngineDefaults.ConfigTemplate != "" {
		tpl := filepath.ToSlash(filepath.Clean(m.EngineDefaults.ConfigTemplate))
		if filepath.IsAbs(m.EngineDefaults.ConfigTemplate) || tpl == "." || tpl == ".." || strings.HasPrefix(tpl, "../") {
			return validationf("manifest engine_defaults.config_template %q must be a relative path inside the bundle", m.EngineDefaults.ConfigTemplate)
		}
		fe, ok := m.Files[tpl]
		if !ok {
			return validationf("manifest config_template %q is not listed in files", tpl)
		}
		if fe.Mode != "0644" {
			return validationf("manifest config_template %q must have mode 0644", tpl)
		}
	}
	if m.Runtime != nil {
		ids := map[string]bool{}
		for _, req := range m.Runtime.Requirements {
			if req.ID == "" {
				return validationf("runtime requirement id is required")
			}
			if ids[req.ID] {
				return validationf("duplicate runtime requirement id %q", req.ID)
			}
			ids[req.ID] = true
			switch req.Kind {
			case "library", "data_dir", "model_dir":
			case "voice_data", "data":
				if m.SchemaVersion != ManifestSchemaVersion {
					return validationf("runtime requirement %q kind %s requires schema_version 2", req.ID, req.Kind)
				}
			default:
				return validationf("runtime requirement %q has invalid kind %q", req.ID, req.Kind)
			}
			if len(req.ProvidedBy) == 0 {
				return validationf("runtime requirement %q must declare provided_by", req.ID)
			}
			if req.ConfigKey != "" && strings.TrimSpace(req.ConfigKey) == "" {
				return validationf("runtime requirement %q config_key must be non-empty", req.ID)
			}
			bundled := false
			for _, p := range req.ProvidedBy {
				switch p {
				case "system":
				case "bundled":
					bundled = true
				case "user":
				case "catalog":
					if m.SchemaVersion != ManifestSchemaVersion {
						return validationf("runtime requirement %q provided_by catalog requires schema_version 2", req.ID)
					}
				default:
					return validationf("runtime requirement %q has invalid provided_by %q", req.ID, p)
				}
			}
			if req.BundledPath != "" && !bundled {
				bp := filepath.ToSlash(filepath.Clean(req.BundledPath))
				if _, ok := m.Files[bp]; !ok {
					return validationf("runtime requirement %q bundled_path %q is not listed in files", req.ID, bp)
				}
			}
			if bundled {
				bp := filepath.ToSlash(filepath.Clean(req.BundledPath))
				if req.BundledPath == "" || filepath.IsAbs(req.BundledPath) || bp == "." || bp == ".." || strings.HasPrefix(bp, "../") {
					return validationf("runtime requirement %q provided_by bundled requires a relative bundled_path", req.ID)
				}
				if _, ok := m.Files[bp]; !ok {
					return validationf("runtime requirement %q bundled_path %q is not listed in files", req.ID, bp)
				}
			}
		}
	}
	if m.Voices != nil {
		switch m.Voices.Mode {
		case "dynamic", "enumerated":
		default:
			return validationf("manifest voices.mode %q must be \"dynamic\" or \"enumerated\"", m.Voices.Mode)
		}
	}
	switch m.SchemaVersion {
	case ManifestSchemaVersionV1:
		if m.RuntimeConfig != nil || m.Assets != nil {
			return validationf("manifest schema 1 cannot declare runtime_config or assets; use schema_version 2")
		}
		if m.ConfigSchema != nil && m.ConfigSchema.Schema == 1 {
			if err := validateManifestConfigSchema(m.ConfigSchema, "config_schema"); err != nil {
				return validationf("%v", err)
			}
		}
	case ManifestSchemaVersion:
		if m.ConfigSchema != nil {
			return validationf("manifest schema 2 must use runtime_config instead of config_schema")
		}
		if m.RuntimeConfig == nil {
			return validationf("manifest schema 2 requires runtime_config")
		}
		if err := validateManifestConfigSchema(m.RuntimeConfig, "runtime_config"); err != nil {
			return validationf("%v", err)
		}
		if err := validateManifestAssets(m); err != nil {
			return err
		}
	default:
		return validationf("manifest unsupported schema_version %d", m.SchemaVersion)
	}
	return nil
}

// ManifestWarnings returns non-fatal notes (for example unsupported
// config_schema versions falling back to generic editing).
func ManifestWarnings(m *Manifest) []string {
	var out []string
	if m != nil && m.ConfigSchema != nil && m.ConfigSchema.Schema != 1 {
		out = append(out, fmt.Sprintf("config_schema version %d is not supported; using generic editing fallback", m.ConfigSchema.Schema))
	}
	return out
}

// ExpectedFiles converts the manifest file map into extractor expectations.
func (m *Manifest) ExpectedFiles() (map[string]archive.ExpectedFile, error) {
	out := make(map[string]archive.ExpectedFile, len(m.Files))
	for rel, fe := range m.Files {
		mode, err := parseManifestMode(fe.Mode)
		if err != nil {
			return nil, validationf("manifest file %q: %v", rel, err)
		}
		out[rel] = archive.ExpectedFile{SHA256: strings.ToLower(fe.SHA256), Size: fe.Size, Mode: os.FileMode(mode)}
	}
	return out, nil
}

// ConfigSchemaForHost converts the manifest config_schema for lint/configedit.
func (m *Manifest) ConfigSchemaForHost() *enginehost.PluginConfigSchema {
	if m == nil {
		return nil
	}
	schema := m.ConfigSchema
	if m.SchemaVersion == ManifestSchemaVersion {
		schema = m.RuntimeConfig
	}
	if schema == nil {
		return nil
	}
	cp := *schema
	return &cp
}

// HostPluginManifest builds the enginehost metadata view used by configedit's
// IDResolver for a not-yet-installed staged plugin.
func (m *Manifest) HostPluginManifest() *enginehost.PluginManifest {
	if m == nil {
		return nil
	}
	pm := &enginehost.PluginManifest{
		SchemaVersion: m.SchemaVersion,
		Engine:        m.Engine,
		PluginVersion: m.PluginVersion,
		DisplayName:   m.DisplayName,
		Description:   m.Description,
		ConfigSchema:  m.ConfigSchemaForHost(),
		RuntimeConfig: m.RuntimeConfig,
	}
	if m.EngineDefaults != nil {
		pm.EngineDefaults = &enginehost.ManifestEngineDefaults{
			Load:           m.EngineDefaults.Load,
			ConfigTemplate: m.EngineDefaults.ConfigTemplate,
		}
	}
	return pm
}

func validEngineName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	if strings.Contains(name, "..") {
		return false
	}
	return engineNameRE.MatchString(name) && enginehost.ValidEngineName(name)
}

// SemVer is a parsed semantic version.
type SemVer struct {
	Major, Minor, Patch int
	Pre                 string
	Raw                 string
}

var semverRE = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-([0-9A-Za-z.-]+))?(?:\+[0-9A-Za-z.-]+)?$`)

// ParseSemVer parses a strict SemVer 2.0.0 string.
func ParseSemVer(s string) (SemVer, error) {
	m := semverRE.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return SemVer{}, fmt.Errorf("invalid semantic version %q", s)
	}
	maj, err := strconv.Atoi(m[1])
	if err != nil {
		return SemVer{}, err
	}
	min, err := strconv.Atoi(m[2])
	if err != nil {
		return SemVer{}, err
	}
	pat, err := strconv.Atoi(m[3])
	if err != nil {
		return SemVer{}, err
	}
	return SemVer{Major: maj, Minor: min, Patch: pat, Pre: m[4], Raw: strings.TrimSpace(s)}, nil
}

// CompareSemVer compares a and b (build metadata ignored; prerelease lower).
func CompareSemVer(a, b SemVer) int {
	if a.Major != b.Major {
		return cmpInt(a.Major, b.Major)
	}
	if a.Minor != b.Minor {
		return cmpInt(a.Minor, b.Minor)
	}
	if a.Patch != b.Patch {
		return cmpInt(a.Patch, b.Patch)
	}
	if a.Pre == b.Pre {
		return 0
	}
	if a.Pre == "" {
		return 1
	}
	if b.Pre == "" {
		return -1
	}
	ap := strings.Split(a.Pre, ".")
	bp := strings.Split(b.Pre, ".")
	for i := 0; i < len(ap) && i < len(bp); i++ {
		if ap[i] == bp[i] {
			continue
		}
		an, aerr := strconv.Atoi(ap[i])
		bn, berr := strconv.Atoi(bp[i])
		switch {
		case aerr == nil && berr == nil:
			return cmpInt(an, bn)
		case aerr == nil:
			return -1
		case berr == nil:
			return 1
		default:
			if ap[i] < bp[i] {
				return -1
			}
			return 1
		}
	}
	return cmpInt(len(ap), len(bp))
}

func cmpInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

// SameSemVer reports whether two valid versions compare equal.
func SameSemVer(a, b string) bool {
	av, aerr := ParseSemVer(a)
	bv, berr := ParseSemVer(b)
	if aerr != nil || berr != nil {
		return a == b
	}
	return CompareSemVer(av, bv) == 0
}

// IsErrInvalid reports whether err is an archive structural error.
func IsErrInvalid(err error) bool {
	return errors.Is(err, archive.ErrInvalid)
}
