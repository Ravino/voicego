package pluginmgr

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"voicego/internal/hostcompat"
	enginehost "voicego/internal/plugin"
)

// Catalog v2 constants.
const (
	CatalogAssetContractVersion = 1
	CatalogRequiresManifest     = 2
	MaxCatalogAssetSize         = 256 << 20
	MaxCatalogArtifactSize      = 2 << 30
	MaxAssetInstallPathBytes    = 1024
)

var (
	semverRangeTokenRE = regexp.MustCompile(`^(>=|<=|>|<|=|\^|~)?(.+)$`)
	assetRefRE         = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*(?:@[^\s]+)?$`)
	licenseClasses     = map[string]bool{"free": true, "nonfree": true, "unknown": true}
	catalogFormats     = map[string]bool{"tar.gz": true, "tar.bz2": true}
	forbiddenDescKeys  = map[string]bool{
		"runtime_config": true, "config_schema": true, "install_options": true,
		"seeds": true, "options": true, "runtime_key": true, "runtime_keys": true,
		"secret": true, "secrets": true, "command": true, "commands": true,
		"hook": true, "hooks": true, "script": true, "scripts": true,
		"env": true, "environment": true,
	}
)

// Catalog is the signed plugin-index-v2.json schema 2.
type Catalog struct {
	SchemaVersion          int                      `json:"schema_version"`
	AssetContractVersion   int                      `json:"asset_contract_version"`
	RequiresManifestSchema int                      `json:"requires_manifest_schema"`
	GeneratedAt            string                   `json:"generated_at,omitempty"`
	Plugins                map[string]CatalogPlugin `json:"plugins"`
}

// CatalogPlugin is one plugin entry keyed by engine name.
type CatalogPlugin struct {
	Engine       string                    `json:"engine,omitempty"`
	DisplayName  string                    `json:"display_name,omitempty"`
	Description  string                    `json:"description,omitempty"`
	SourceRepo   string                    `json:"source_repo,omitempty"`
	PublisherKey string                    `json:"publisher_key,omitempty"`
	Tags         []string                  `json:"tags,omitempty"`
	Versions     map[string]CatalogVersion `json:"versions"`
	Assets       []CatalogAssetDescriptor  `json:"assets"`
}

// CatalogVersion is one published plugin release (engine bundle metadata).
type CatalogVersion struct {
	PluginVersion  string               `json:"plugin_version"`
	EngineProtocol *EngineProtocolRange `json:"engine_protocol,omitempty"`
	MinVoicego     string               `json:"min_voicego,omitempty"`
	Voices         json.RawMessage      `json:"voices,omitempty"`
	ConfigSchema   json.RawMessage      `json:"config_schema,omitempty"`
	License        string               `json:"license,omitempty"`
	LicenseURL     string               `json:"license_url,omitempty"`
	LicenseClass   string               `json:"license_class,omitempty"`
	SourceURL      string               `json:"source_url,omitempty"`
	SourceRevision string               `json:"source_revision,omitempty"`
	BuildRecipe    string               `json:"build_recipe,omitempty"`
	Assets         []CatalogAsset       `json:"assets"`
}

// CatalogAsset is one platform plugin-release artifact.
type CatalogAsset struct {
	Variant          string                       `json:"variant"`
	OS               string                       `json:"os"`
	Arch             string                       `json:"arch"`
	URL              string                       `json:"url"`
	SHA256           string                       `json:"sha256"`
	Size             int64                        `json:"size"`
	Format           string                       `json:"format"`
	HostRequirements *hostcompat.HostRequirements `json:"host_requirements,omitempty"`
}

// CatalogAssetDescriptor is a plugin-level install-time asset descriptor.
// License and provenance fields are mandatory display metadata; there is no
// blocking license-class gate.
type CatalogAssetDescriptor struct {
	ID             string            `json:"id"`
	Kind           string            `json:"kind"`
	AssetVersion   string            `json:"asset_version"`
	RequiresPlugin string            `json:"requires_plugin"`
	MinVoicego     string            `json:"min_voicego"`
	DisplayName    string            `json:"display_name"`
	Description    string            `json:"description,omitempty"`
	Language       string            `json:"language,omitempty"`
	Voice          string            `json:"voice,omitempty"`
	Recommended    bool              `json:"recommended,omitempty"`
	Tags           []string          `json:"tags,omitempty"`
	License        string            `json:"license"`
	LicenseURL     string            `json:"license_url"`
	LicenseClass   string            `json:"license_class"`
	SourceURL      string            `json:"source_url"`
	SourceRevision string            `json:"source_revision"`
	BuildRecipe    string            `json:"build_recipe"`
	Requires       []string          `json:"requires,omitempty"`
	Conflicts      []string          `json:"conflicts,omitempty"`
	Replaces       []string          `json:"replaces,omitempty"`
	InstallPath    string            `json:"install_path"`
	Artifacts      []CatalogArtifact `json:"artifacts"`
}

// CatalogArtifact is one variant of a descriptor artifact.
type CatalogArtifact struct {
	Variant          string                      `json:"variant"`
	OS               string                      `json:"os"`
	Arch             string                      `json:"arch"`
	URL              string                      `json:"url"`
	SHA256           string                      `json:"sha256"`
	Size             int64                       `json:"size"`
	Format           string                      `json:"format"`
	HostRequirements hostcompat.HostRequirements `json:"host_requirements"`
	Layout           json.RawMessage             `json:"layout,omitempty"`
}

// ValidateSemVerRange validates the comparator-based range syntax accepted by
// catalog requires_plugin fields.
func ValidateSemVerRange(value string) error {
	if value == "" || strings.TrimSpace(value) != value {
		return fmt.Errorf("semver range must be non-empty without surrounding whitespace")
	}
	for _, tok := range strings.Fields(value) {
		m := semverRangeTokenRE.FindStringSubmatch(tok)
		if m == nil {
			return fmt.Errorf("invalid comparator %q", tok)
		}
		if _, err := ParseSemVer(m[2]); err != nil {
			return fmt.Errorf("invalid comparator version %q: %v", m[2], err)
		}
	}
	return nil
}

// SemVerSatisfies reports whether version satisfies the validated comparator
// range expression.
func SemVerSatisfies(version, expr string) bool {
	v, err := ParseSemVer(version)
	if err != nil {
		return false
	}
	if err := ValidateSemVerRange(expr); err != nil {
		return false
	}
	for _, tok := range strings.Fields(expr) {
		m := semverRangeTokenRE.FindStringSubmatch(tok)
		op := m[1]
		if op == "" {
			op = "="
		}
		b, err := ParseSemVer(m[2])
		if err != nil {
			return false
		}
		cmp := CompareSemVer(v, b)
		var ok bool
		switch op {
		case "=":
			ok = cmp == 0
		case ">=":
			ok = cmp >= 0
		case "<=":
			ok = cmp <= 0
		case ">":
			ok = cmp > 0
		case "<":
			ok = cmp < 0
		case "^", "~":
			upper := compatUpper(b, op)
			ok = cmp >= 0 && CompareSemVer(v, upper) < 0
		}
		if !ok {
			return false
		}
	}
	return true
}

func compatUpper(v SemVer, op string) SemVer {
	if op == "^" {
		if v.Major > 0 {
			return SemVer{Major: v.Major + 1}
		}
		if v.Minor > 0 {
			return SemVer{Minor: v.Minor + 1}
		}
		return SemVer{Patch: v.Patch + 1}
	}
	return SemVer{Major: v.Major, Minor: v.Minor + 1}
}

func validAssetComponent(s string) bool {
	return s != "" && len(s) <= 128 && !strings.Contains(s, "..") && assetComponentRE.MatchString(s)
}

func validAssetKind(kind string) bool { return assetKindRE.MatchString(kind) }

func validateSafeInstallPath(value string) error {
	if value == "" || len(value) > MaxAssetInstallPathBytes || strings.HasPrefix(value, "/") || strings.ContainsAny(value, "\\\x00") {
		return fmt.Errorf("not a canonical relative POSIX path")
	}
	for _, part := range strings.Split(value, "/") {
		if part == "" || part == "." || part == ".." || len(part) > 255 || !assetComponentRE.MatchString(part) {
			return fmt.Errorf("invalid path component %q", part)
		}
	}
	return nil
}

func validateStringList(vals []string, what string, required bool) error {
	if required && len(vals) == 0 {
		return fmt.Errorf("%s must be non-empty", what)
	}
	seen := map[string]bool{}
	for i, s := range vals {
		if s == "" || len(s) > 128 || !utf8.ValidString(s) {
			return fmt.Errorf("%s[%d] must be a non-empty string", what, i)
		}
		if seen[s] {
			return fmt.Errorf("%s has duplicate value %q", what, s)
		}
		seen[s] = true
	}
	return nil
}

func validateAssetRefList(refs []string, what string) error {
	seen := map[string]bool{}
	for i, r := range refs {
		if r == "" || len(r) > 256 || !assetRefRE.MatchString(r) {
			return fmt.Errorf("%s[%d] has invalid asset reference %q", what, i, r)
		}
		if seen[r] {
			return fmt.Errorf("%s has duplicate reference %q", what, r)
		}
		seen[r] = true
	}
	return nil
}

func validateCatalogArtifactURL(raw string, allowLocal bool) error {
	if allowLocal && strings.HasPrefix(strings.ToLower(raw), "file:") {
		return validateLocalFileURL(raw)
	}
	return validateFetchURL(raw, true)
}

func decodeSingleStrict(data []byte, out any) error {
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err == nil {
		return fmt.Errorf("trailing data after JSON document")
	} else if !errors.Is(err, io.EOF) {
		return fmt.Errorf("invalid trailing data after JSON document: %w", err)
	}
	return nil
}

func validateCatalogV2(cat *Catalog, allowLocalAssets bool) error {
	if cat.SchemaVersion != CatalogSchemaVersion {
		return fmt.Errorf("catalog schema_version must be %d", CatalogSchemaVersion)
	}
	if cat.AssetContractVersion != CatalogAssetContractVersion {
		return fmt.Errorf("catalog asset_contract_version must be %d", CatalogAssetContractVersion)
	}
	if cat.RequiresManifestSchema != CatalogRequiresManifest {
		return fmt.Errorf("catalog requires_manifest_schema must be %d", CatalogRequiresManifest)
	}
	if len(cat.Plugins) == 0 {
		return fmt.Errorf("catalog plugins must be a non-empty object")
	}
	engines := make([]string, 0, len(cat.Plugins))
	for e := range cat.Plugins {
		engines = append(engines, e)
	}
	sort.Strings(engines)
	for _, key := range engines {
		p := cat.Plugins[key]
		if !validEngineName(key) {
			return fmt.Errorf("catalog plugin key %q is not a valid engine name", key)
		}
		if p.Engine != "" && p.Engine != key {
			return fmt.Errorf("catalog plugin %q engine field %q does not match its key", key, p.Engine)
		}
		if strings.TrimSpace(p.PublisherKey) != "" {
			if _, err := parsePublicKeyString(p.PublisherKey); err != nil {
				return fmt.Errorf("catalog plugin %q publisher_key: %v", key, err)
			}
		}
		if err := validateStringList(p.Tags, fmt.Sprintf("catalog plugin %q tags", key), false); err != nil {
			return err
		}
		seenDesc := map[string]bool{}
		for i, d := range p.Assets {
			label := fmt.Sprintf("catalog plugin %q assets[%d]", key, i)
			if err := validateCatalogDescriptor(d, label, allowLocalAssets); err != nil {
				return err
			}
			dk := d.ID + "@" + d.AssetVersion
			if seenDesc[dk] {
				return fmt.Errorf("catalog plugin %q has duplicate asset %s", key, dk)
			}
			seenDesc[dk] = true
		}
		if err := validateDescriptorRequiresCycles(p.Assets, fmt.Sprintf("catalog plugin %q", key)); err != nil {
			return err
		}
		if len(p.Versions) == 0 {
			return fmt.Errorf("catalog plugin %q versions must be non-empty", key)
		}
		vkeys := make([]string, 0, len(p.Versions))
		for v := range p.Versions {
			vkeys = append(vkeys, v)
		}
		sort.Strings(vkeys)
		for _, vstr := range vkeys {
			v := p.Versions[vstr]
			label := fmt.Sprintf("catalog %s@%s", key, vstr)
			if _, err := ParseSemVer(vstr); err != nil {
				return fmt.Errorf("%s version key: %v", label, err)
			}
			pv := strings.TrimSpace(v.PluginVersion)
			if _, err := ParseSemVer(pv); err != nil {
				return fmt.Errorf("%s plugin_version %q: %v", label, pv, err)
			}
			if !SameSemVer(vstr, pv) {
				return fmt.Errorf("%s plugin_version is not semver-equivalent to version key", label)
			}
			if v.EngineProtocol != nil {
				if v.EngineProtocol.Major != ManifestHostMajor {
					return fmt.Errorf("%s engine_protocol.major must be %d", label, ManifestHostMajor)
				}
				if v.EngineProtocol.MinMinor > 64 {
					return fmt.Errorf("%s engine_protocol.min_minor is invalid", label)
				}
			}
			if v.MinVoicego != "" {
				if _, err := ParseSemVer(v.MinVoicego); err != nil {
					return fmt.Errorf("%s min_voicego: %v", label, err)
				}
			}
			if err := validateCatalogVersionMetadata(v, label); err != nil {
				return err
			}
			if len(v.ConfigSchema) > 0 && string(v.ConfigSchema) != "null" {
				var cs enginehost.PluginConfigSchema
				if err := json.Unmarshal(v.ConfigSchema, &cs); err != nil {
					return fmt.Errorf("%s config_schema: %v", label, err)
				}
				if err := validateManifestConfigSchema(&cs, label+" config_schema"); err != nil {
					return err
				}
			}
			if len(v.Assets) == 0 {
				return fmt.Errorf("%s assets must be non-empty", label)
			}
			seenRel := map[string]bool{}
			for i, a := range v.Assets {
				al := fmt.Sprintf("%s asset[%d]", label, i)
				if strings.TrimSpace(a.Variant) == "" || strings.TrimSpace(a.OS) == "" || strings.TrimSpace(a.Arch) == "" {
					return fmt.Errorf("%s variant/os/arch are required", al)
				}
				ak := a.Variant + "/" + a.OS + "/" + a.Arch
				if seenRel[ak] {
					return fmt.Errorf("%s duplicate asset %s", label, ak)
				}
				seenRel[ak] = true
				if a.Format != "tar.gz" {
					return fmt.Errorf("%s format %q must be tar.gz", al, a.Format)
				}
				if err := validateCatalogArtifactURL(a.URL, allowLocalAssets); err != nil {
					return fmt.Errorf("%s url: %v", al, err)
				}
				if !strings.HasSuffix(assetURLPath(a.URL), ".tar.gz") {
					return fmt.Errorf("%s url must end in .tar.gz", al)
				}
				raw, err := hex.DecodeString(a.SHA256)
				if err != nil || len(raw) != 32 {
					return fmt.Errorf("%s has invalid sha256", al)
				}
				if a.Size <= 0 || a.Size > MaxCatalogAssetSize {
					return fmt.Errorf("%s has invalid size %d", al, a.Size)
				}
				if a.OS != "linux" {
					return fmt.Errorf("%s os %q is unsupported (want linux)", al, a.OS)
				}
				if a.Arch != "amd64" && a.Arch != "arm64" {
					return fmt.Errorf("%s arch %q is unsupported (want amd64 or arm64)", al, a.Arch)
				}
				if a.HostRequirements != nil {
					hr := *a.HostRequirements
					if err := hostcompat.ValidateHostRequirements(hr); err != nil {
						return fmt.Errorf("%s host_requirements: %v", al, err)
					}
					if hr.OS == "any" || hr.Arch == "any" || hr.OS != a.OS || hr.Arch != a.Arch {
						return fmt.Errorf("%s host_requirements os/arch %s/%s does not match asset %s/%s", al, hr.OS, hr.Arch, a.OS, a.Arch)
					}
				}
			}
		}
		for _, d := range p.Assets {
			ok := false
			for vstr := range p.Versions {
				if SemVerSatisfies(vstr, d.RequiresPlugin) {
					ok = true
					break
				}
			}
			if !ok {
				return fmt.Errorf("catalog plugin %q asset %q requires_plugin %q matches no released plugin version", key, d.ID, d.RequiresPlugin)
			}
		}
	}
	return nil
}

// validateCatalogVersionMetadata validates optional display-only license and
// provenance metadata on a catalog version. Missing fields stay accepted for
// additive schema-2 compatibility.
func validateCatalogVersionMetadata(v CatalogVersion, label string) error {
	for field, val := range map[string]string{
		"license":         v.License,
		"license_url":     v.LicenseURL,
		"license_class":   v.LicenseClass,
		"source_url":      v.SourceURL,
		"source_revision": v.SourceRevision,
		"build_recipe":    v.BuildRecipe,
	} {
		if val == "" {
			continue
		}
		if strings.TrimSpace(val) != val || !utf8.ValidString(val) {
			return fmt.Errorf("%s %s must be a trimmed UTF-8 string", label, field)
		}
		if strings.ContainsAny(val, "\x00\r\n\t") || len(val) > 1024 {
			return fmt.Errorf("%s %s is invalid", label, field)
		}
	}
	if v.LicenseClass != "" && !licenseClasses[v.LicenseClass] {
		return fmt.Errorf("%s license_class %q must be free, nonfree or unknown", label, v.LicenseClass)
	}
	if v.LicenseURL != "" {
		if err := validateCatalogArtifactURL(v.LicenseURL, false); err != nil {
			return fmt.Errorf("%s license_url: %v", label, err)
		}
	}
	if v.SourceURL != "" {
		if err := validateCatalogArtifactURL(v.SourceURL, false); err != nil {
			return fmt.Errorf("%s source_url: %v", label, err)
		}
	}
	return nil
}

func validateCatalogDescriptor(d CatalogAssetDescriptor, label string, allowLocal bool) error {
	if !validAssetComponent(d.ID) {
		return fmt.Errorf("%s id %q is invalid", label, d.ID)
	}
	if !validAssetKind(d.Kind) {
		return fmt.Errorf("%s has invalid kind %q", label, d.Kind)
	}
	if _, err := ParseSemVer(d.AssetVersion); err != nil {
		return fmt.Errorf("%s asset_version: %v", label, err)
	}
	if err := ValidateSemVerRange(d.RequiresPlugin); err != nil {
		return fmt.Errorf("%s requires_plugin: %v", label, err)
	}
	if _, err := ParseSemVer(d.MinVoicego); err != nil {
		return fmt.Errorf("%s min_voicego: %v", label, err)
	}
	for field, val := range map[string]string{
		"display_name": d.DisplayName, "license": d.License,
		"source_url": d.SourceURL, "source_revision": d.SourceRevision, "build_recipe": d.BuildRecipe,
	} {
		if strings.TrimSpace(val) == "" {
			return fmt.Errorf("%s %s must be a non-empty string", label, field)
		}
	}
	if !licenseClasses[d.LicenseClass] {
		return fmt.Errorf("%s license_class %q must be free, nonfree or unknown", label, d.LicenseClass)
	}
	if err := validateCatalogArtifactURL(d.LicenseURL, false); err != nil {
		return fmt.Errorf("%s license_url: %v", label, err)
	}
	if err := validateCatalogArtifactURL(d.SourceURL, false); err != nil {
		return fmt.Errorf("%s source_url: %v", label, err)
	}
	if err := validateStringList(d.Tags, label+" tags", false); err != nil {
		return err
	}
	if err := validateAssetRefList(d.Requires, label+" requires"); err != nil {
		return err
	}
	if err := validateAssetRefList(d.Conflicts, label+" conflicts"); err != nil {
		return err
	}
	if err := validateAssetRefList(d.Replaces, label+" replaces"); err != nil {
		return err
	}
	if err := validateDescriptorGraphEdges(d, label); err != nil {
		return err
	}
	if err := validateSafeInstallPath(d.InstallPath); err != nil {
		return fmt.Errorf("%s install_path: %v", label, err)
	}
	if len(d.Artifacts) == 0 {
		return fmt.Errorf("%s artifacts must be non-empty", label)
	}
	seen := map[string]bool{}
	for i, a := range d.Artifacts {
		al := fmt.Sprintf("%s artifacts[%d]", label, i)
		if strings.TrimSpace(a.Variant) == "" || strings.TrimSpace(a.OS) == "" || strings.TrimSpace(a.Arch) == "" {
			return fmt.Errorf("%s variant/os/arch are required", al)
		}
		if !catalogFormats[a.Format] {
			return fmt.Errorf("%s format %q must be tar.gz or tar.bz2", al, a.Format)
		}
		if err := validateCatalogArtifactURL(a.URL, allowLocal); err != nil {
			return fmt.Errorf("%s url: %v", al, err)
		}
		if !strings.HasSuffix(assetURLPath(a.URL), "."+a.Format) {
			return fmt.Errorf("%s url does not match format %q", al, a.Format)
		}
		raw, err := hex.DecodeString(a.SHA256)
		if err != nil || len(raw) != 32 {
			return fmt.Errorf("%s has invalid sha256", al)
		}
		if a.Size <= 0 || a.Size > MaxCatalogArtifactSize {
			return fmt.Errorf("%s has invalid size %d", al, a.Size)
		}
		if a.HostRequirements.OS == "" || a.HostRequirements.Arch == "" {
			return fmt.Errorf("%s host_requirements is required", al)
		}
		if err := hostcompat.ValidateHostRequirements(a.HostRequirements); err != nil {
			return fmt.Errorf("%s host_requirements: %v", al, err)
		}
		ak := a.Variant + "/" + a.OS + "/" + a.Arch
		if seen[ak] {
			return fmt.Errorf("%s duplicate artifact %s", label, ak)
		}
		seen[ak] = true
		if len(a.Layout) > 0 && string(a.Layout) != "null" {
			if _, err := parseCatalogLayoutPin(a.Layout); err != nil {
				return fmt.Errorf("%s layout: %v", al, err)
			}
		}
	}
	return nil
}

// parseCatalogLayoutPin validates an artifact layout pin: either a validator
// name or a full layout object compatible with manifest layout.
func validateDescriptorGraphEdges(d CatalogAssetDescriptor, label string) error {
	req := map[string]bool{}
	for _, r := range d.Requires {
		if r == d.ID {
			return fmt.Errorf("%s requires itself", label)
		}
		req[r] = true
	}
	conf := map[string]bool{}
	for _, r := range d.Conflicts {
		if r == d.ID {
			return fmt.Errorf("%s conflicts with itself", label)
		}
		if req[r] {
			return fmt.Errorf("%s both requires and conflicts with %q", label, r)
		}
		conf[r] = true
	}
	for _, r := range d.Replaces {
		if r == d.ID {
			return fmt.Errorf("%s replaces itself", label)
		}
		if conf[r] {
			return fmt.Errorf("%s both conflicts with and replaces %q", label, r)
		}
	}
	return nil
}

func validateDescriptorRequiresCycles(descriptors []CatalogAssetDescriptor, label string) error {
	byID := make(map[string]CatalogAssetDescriptor, len(descriptors))
	for _, d := range descriptors {
		byID[d.ID] = d
	}
	state := make(map[string]uint8, len(descriptors))
	var visit func(string) bool
	visit = func(id string) bool {
		switch state[id] {
		case 1:
			return true
		case 2:
			return false
		}
		state[id] = 1
		for _, dep := range byID[id].Requires {
			if _, ok := byID[dep]; ok && visit(dep) {
				return true
			}
		}
		state[id] = 2
		return false
	}
	for _, d := range descriptors {
		if visit(d.ID) {
			return fmt.Errorf("%s has a requires cycle involving asset %q", label, d.ID)
		}
	}
	return nil
}

func parseCatalogLayoutPin(raw json.RawMessage) (*ManifestAssetLayout, error) {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if !allowedValidators[s] {
			return nil, fmt.Errorf("layout pin %q is not allowlisted", s)
		}
		return &ManifestAssetLayout{Validator: s}, nil
	}
	var layout ManifestAssetLayout
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&layout); err != nil {
		return nil, fmt.Errorf("layout pin must be a validator name or layout object: %v", err)
	}
	var extra any
	if err := dec.Decode(&extra); err == nil {
		return nil, fmt.Errorf("layout pin has trailing data")
	} else if !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("layout pin has invalid trailing data: %v", err)
	}
	if err := validateManifestLayout(layout, "catalog artifact"); err != nil {
		return nil, err
	}
	return &layout, nil
}

// applicableAssetDescriptors selects catalog asset descriptors that apply to
// the installed manifest: schema-1 manifests are asset-less (empty set), and
// schema-2 descriptors must match the manifest plugin_version and, when known,
// the host voicego version. Catalog descriptors for other plugin versions are
// ignored rather than rejected.
func applicableAssetDescriptors(descriptors []CatalogAssetDescriptor, manifest *Manifest, hostVersion string) []CatalogAssetDescriptor {
	if manifest == nil || manifest.SchemaVersion == ManifestSchemaVersionV1 {
		return nil
	}
	var hv SemVer
	hvOK := false
	if strings.TrimSpace(hostVersion) != "" {
		if parsed, err := ParseSemVer(hostVersion); err == nil {
			hv, hvOK = parsed, true
		}
	}
	out := make([]CatalogAssetDescriptor, 0, len(descriptors))
	for _, d := range descriptors {
		if !SemVerSatisfies(manifest.PluginVersion, d.RequiresPlugin) {
			continue
		}
		if strings.TrimSpace(hostVersion) != "" {
			if !hvOK {
				continue
			}
			nv, err := ParseSemVer(d.MinVoicego)
			if err != nil || CompareSemVer(hv, nv) < 0 {
				continue
			}
		}
		out = append(out, d)
	}
	return out
}

// ValidatePluginAssetsAgainstManifest cross-checks catalog plugin-level asset
// descriptors against a bundle manifest before staging/commit.
func ValidatePluginAssetsAgainstManifest(descriptors []CatalogAssetDescriptor, manifest *Manifest, label string, hostVersion string) error {
	if manifest == nil {
		return validationf("%s: manifest is nil", label)
	}
	if manifest.SchemaVersion == ManifestSchemaVersionV1 {
		return nil
	}
	if manifest.Assets == nil {
		return validationf("%s manifest has no assets section", label)
	}
	if len(descriptors) == 0 {
		return validationf("%s schema-2 manifest requires at least one catalog asset descriptor", label)
	}
	applicable := applicableAssetDescriptors(descriptors, manifest, hostVersion)
	if len(applicable) == 0 {
		return validationf("%s schema-2 manifest has no catalog asset descriptor applicable to plugin_version %q", label, manifest.PluginVersion)
	}
	for i, d := range applicable {
		dl := fmt.Sprintf("%s assets[%d]", label, i)
		if err := validateCatalogDescriptor(d, dl, false); err != nil {
			return validationf("%v", err)
		}
		spec, ok := manifest.Assets.Kinds[d.Kind]
		if !ok {
			return validationf("%s kind %q is not declared in manifest assets.kinds", dl, d.Kind)
		}
		if spec.Binding.PathPolicy == PathPolicyComp && !validAssetComponent(d.InstallPath) {
			return validationf("%s install_path %q must be a single component", dl, d.InstallPath)
		}
		if err := validateSafeInstallPath(d.InstallPath); err != nil {
			return validationf("%s install_path %q: %v", dl, d.InstallPath, err)
		}
		for j, a := range d.Artifacts {
			if len(a.Layout) > 0 && string(a.Layout) != "null" {
				pin, err := parseCatalogLayoutPin(a.Layout)
				if err != nil {
					return validationf("%s artifacts[%d] layout: %v", dl, j, err)
				}
				if err := validateLayoutPinRefinement(*pin, spec.Layout, dl, j); err != nil {
					return validationf("%v", err)
				}
			}
		}
	}
	return nil
}

// validateLayoutPinRefinement requires a catalog artifact layout pin to be a
// refinement of the manifest-signed layout: same validator, every manifest
// required pattern retained (extra required patterns are allowed), and any
// explicitly supplied forbidden list unchanged.
func validateLayoutPinRefinement(pin, manifest ManifestAssetLayout, dl string, artifactIdx int) error {
	if pin.Validator != manifest.Validator {
		return fmt.Errorf("%s artifacts[%d] layout pin %q does not match manifest validator %q", dl, artifactIdx, pin.Validator, manifest.Validator)
	}
	if pin.Required != nil {
		have := make(map[string]bool, len(pin.Required))
		for _, p := range pin.Required {
			have[p] = true
		}
		for _, p := range manifest.Required {
			if !have[p] {
				return fmt.Errorf("%s artifacts[%d] layout pin drops manifest required pattern %q", dl, artifactIdx, p)
			}
		}
	}
	if pin.Forbidden != nil {
		manifestForbidden := append([]string(nil), manifest.Forbidden...)
		pinForbidden := append([]string(nil), pin.Forbidden...)
		sort.Strings(manifestForbidden)
		sort.Strings(pinForbidden)
		if len(manifestForbidden) != len(pinForbidden) {
			return fmt.Errorf("%s artifacts[%d] layout pin changes manifest forbidden patterns", dl, artifactIdx)
		}
		for i := range manifestForbidden {
			if manifestForbidden[i] != pinForbidden[i] {
				return fmt.Errorf("%s artifacts[%d] layout pin changes manifest forbidden patterns", dl, artifactIdx)
			}
		}
	}
	return nil
}

// parseAndValidateCatalog strictly parses schema-2 catalog bytes.
func parseCatalogV2(data []byte, allowLocalAssets bool) (*Catalog, error) {
	if len(data) == 0 {
		return nil, validationf("catalog is empty")
	}
	if len(data) > MaxCatalogBytes {
		return nil, validationf("catalog exceeds size limit")
	}
	var head struct {
		SchemaVersion int `json:"schema_version"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return nil, validationf("catalog: invalid JSON: %v", err)
	}
	if head.SchemaVersion != CatalogSchemaVersion {
		return nil, validationf("catalog: unsupported schema_version %d (want %d)", head.SchemaVersion, CatalogSchemaVersion)
	}
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	var cat Catalog
	if err := dec.Decode(&cat); err != nil {
		return nil, validationf("catalog: invalid JSON: %v", err)
	}
	var extra any
	if err := dec.Decode(&extra); err == nil {
		return nil, validationf("catalog: trailing data after JSON document")
	} else if !errors.Is(err, io.EOF) {
		return nil, validationf("catalog: invalid trailing data after JSON document: %v", err)
	}
	if err := validateCatalogV2(&cat, allowLocalAssets); err != nil {
		return nil, validationf("catalog: %v", err)
	}
	return &cat, nil
}

// validateURLLike checks remote URL policy (https or loopback http).
func validateURLLike(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if u.User != nil || u.Host == "" {
		return false
	}
	return strings.EqualFold(u.Scheme, "https") || strings.EqualFold(u.Scheme, "http")
}

var _ = path.Clean
