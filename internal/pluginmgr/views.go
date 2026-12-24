package pluginmgr

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"voicego/internal/ctlrt"
	"voicego/internal/hostcompat"
	enginehost "voicego/internal/plugin"
)

// CatalogStatus summarizes catalog trust/provenance in view results.
type CatalogStatus struct {
	Source      string   `json:"source,omitempty"`
	FromCache   bool     `json:"from_cache,omitempty"`
	SignedKeyID string   `json:"key_id,omitempty"`
	Unsigned    bool     `json:"unsigned,omitempty"`
	Warnings    []string `json:"warnings,omitempty"`
}

// RuntimeInfo summarizes the verified runtime.json state and config digest.
type RuntimeInfo struct {
	Present        bool   `json:"present"`
	Verified       bool   `json:"verified"`
	Stale          bool   `json:"stale,omitempty"`
	PID            int    `json:"pid,omitempty"`
	ConfigPath     string `json:"config_path,omitempty"`
	ConfigDigest   string `json:"config_digest,omitempty"`
	CurrentDigest  string `json:"current_digest,omitempty"`
	ConfigMatches  bool   `json:"config_matches,omitempty"`
	RestartPending bool   `json:"restart_pending,omitempty"`
	Reason         string `json:"reason,omitempty"`
}

// InfoConfig describes root/drop-in/config state for one engine.
type InfoConfig struct {
	Governing           string `json:"governing"` // root | dropin | none
	RootEntry           bool   `json:"root_entry"`
	RootPath            string `json:"root_path,omitempty"`
	Enabled             bool   `json:"enabled"`
	EnabledSet          bool   `json:"enabled_set,omitempty"`
	Load                string `json:"load,omitempty"`
	Validate            string `json:"validate,omitempty"`
	OutputModule        string `json:"output_module,omitempty"`
	ConfigRef           string `json:"config_ref,omitempty"`
	SourcePath          string `json:"source_path,omitempty"`
	DropInPath          string `json:"dropin_path,omitempty"`
	DropInExists        bool   `json:"dropin_exists"`
	DropInManaged       bool   `json:"dropin_managed"`
	DropInMatchesLedger bool   `json:"dropin_matches_ledger,omitempty"`
	DropInModified      bool   `json:"dropin_modified,omitempty"`
	ConfigPath          string `json:"config_path,omitempty"`
	ConfigExists        bool   `json:"config_exists"`
	ConfigSeeded        bool   `json:"config_seeded,omitempty"`
	ConfigModified      bool   `json:"config_modified,omitempty"`
	ConfigSHA256        string `json:"config_sha256,omitempty"`
}

// InfoPaths lists relevant plugin paths.
type InfoPaths struct {
	PluginsRoot string `json:"plugins_root,omitempty"`
	VersionDir  string `json:"version_dir,omitempty"`
	Binary      string `json:"binary,omitempty"`
	Symlink     string `json:"symlink,omitempty"`
	Ledger      string `json:"ledger,omitempty"`
	DropIn      string `json:"dropin,omitempty"`
	Config      string `json:"config,omitempty"`
	CatalogDir  string `json:"catalog_dir,omitempty"`
}

// SchemaFieldSummary is one config schema field summary.
type SchemaFieldSummary struct {
	Key         string `json:"key"`
	Type        string `json:"type"`
	Required    bool   `json:"required,omitempty"`
	Description string `json:"description,omitempty"`
	Group       string `json:"group,omitempty"`
}

// SchemaSummary summarizes a plugin config schema.
type SchemaSummary struct {
	SchemaVersion  int                  `json:"schema_version,omitempty"`
	Supported      bool                 `json:"supported"`
	AdditionalKeys bool                 `json:"additional_keys,omitempty"`
	FieldCount     int                  `json:"field_count"`
	Fields         []SchemaFieldSummary `json:"fields,omitempty"`
}

// LicenseInfo describes a bundled license file.
type LicenseInfo struct {
	Path         string `json:"path"`
	RelativePath string `json:"relative_path"`
	Size         int64  `json:"size,omitempty"`
	Present      bool   `json:"present"`
}

// InfoManifest is the manifest metadata shown by plugin info.
type InfoManifest struct {
	Path           string                  `json:"path,omitempty"`
	SchemaVersion  int                     `json:"schema_version,omitempty"`
	Engine         string                  `json:"engine,omitempty"`
	PluginVersion  string                  `json:"plugin_version,omitempty"`
	DisplayName    string                  `json:"display_name,omitempty"`
	Description    string                  `json:"description,omitempty"`
	Publisher      string                  `json:"publisher,omitempty"`
	Source         *ManifestSource         `json:"source,omitempty"`
	Tags           []string                `json:"tags,omitempty"`
	EngineDefaults *ManifestEngineDefaults `json:"engine_defaults,omitempty"`
	Compatibility  *ManifestCompatibility  `json:"compatibility,omitempty"`
	Runtime        *ManifestRuntime        `json:"runtime,omitempty"`
	Signed         bool                    `json:"signed"`
	KeyID          string                  `json:"key_id,omitempty"`
	ManifestSHA256 string                  `json:"manifest_sha256,omitempty"`
	Verified       bool                    `json:"verified"`
	FileCount      int                     `json:"file_count"`
	ConfigTemplate string                  `json:"config_template,omitempty"`
	Error          string                  `json:"error,omitempty"`
}

// InfoCatalogVersion is one catalog version rendered for info.
type InfoCatalogVersion struct {
	Version          string                       `json:"version"`
	Compatible       bool                         `json:"compatible"`
	MinVoicego       string                       `json:"min_voicego,omitempty"`
	EngineProtocol   *EngineProtocolRange         `json:"engine_protocol,omitempty"`
	Voices           json.RawMessage              `json:"voices,omitempty"`
	ConfigSchema     json.RawMessage              `json:"config_schema,omitempty"`
	Assets           []CatalogAsset               `json:"assets,omitempty"`
	License          string                       `json:"license,omitempty"`
	LicenseURL       string                       `json:"license_url,omitempty"`
	LicenseClass     string                       `json:"license_class,omitempty"`
	SourceURL        string                       `json:"source_url,omitempty"`
	SourceRevision   string                       `json:"source_revision,omitempty"`
	BuildRecipe      string                       `json:"build_recipe,omitempty"`
	Size             int64                        `json:"size,omitempty"`
	HostRequirements *hostcompat.HostRequirements `json:"host_requirements,omitempty"`
	Unmet            []hostcompat.Rejection       `json:"unmet,omitempty"`
	Rejected         []hostcompat.Rejection       `json:"rejected,omitempty"`
}

// InfoCatalog is catalog metadata for one plugin.
type InfoCatalog struct {
	Key              string               `json:"key,omitempty"`
	Source           string               `json:"source,omitempty"`
	FromCache        bool                 `json:"from_cache,omitempty"`
	SignedKeyID      string               `json:"key_id,omitempty"`
	Unsigned         bool                 `json:"unsigned,omitempty"`
	PublisherKey     string               `json:"publisher_key,omitempty"`
	SourceRepo       string               `json:"source_repo,omitempty"`
	LatestCompatible string               `json:"latest_compatible,omitempty"`
	Selected         *CatalogVersion      `json:"selected,omitempty"`
	Versions         []InfoCatalogVersion `json:"versions,omitempty"`
}

// PluginSummary is one plugin list entry.
type PluginSummary struct {
	Engine             string                       `json:"engine"`
	DisplayName        string                       `json:"display_name,omitempty"`
	Description        string                       `json:"description,omitempty"`
	Tags               []string                     `json:"tags,omitempty"`
	Installed          bool                         `json:"installed"`
	Managed            bool                         `json:"managed"`
	Configured         bool                         `json:"configured"`
	Status             string                       `json:"status,omitempty"`
	Broken             bool                         `json:"broken,omitempty"`
	BrokenReasons      []string                     `json:"broken_reasons,omitempty"`
	Pending            bool                         `json:"pending,omitempty"`
	Version            string                       `json:"version,omitempty"`
	ActiveVersion      string                       `json:"active_version,omitempty"`
	PreviousVersion    string                       `json:"previous_version,omitempty"`
	AvailableVersion   string                       `json:"available_version,omitempty"`
	UpgradeAvailable   bool                         `json:"upgrade_available,omitempty"`
	VersionDir         string                       `json:"version_dir,omitempty"`
	BinaryPath         string                       `json:"binary_path,omitempty"`
	SymlinkPath        string                       `json:"symlink_path,omitempty"`
	SymlinkTarget      string                       `json:"symlink_target,omitempty"`
	Signed             bool                         `json:"signed,omitempty"`
	KeyID              string                       `json:"key_id,omitempty"`
	Source             *LedgerSource                `json:"source,omitempty"`
	Config             *InfoConfig                  `json:"config,omitempty"`
	Warnings           []string                     `json:"warnings,omitempty"`
	RestartPending     bool                         `json:"restart_pending,omitempty"`
	License            string                       `json:"license,omitempty"`
	LicenseURL         string                       `json:"license_url,omitempty"`
	LicenseClass       string                       `json:"license_class,omitempty"`
	SourceURL          string                       `json:"source_url,omitempty"`
	SourceRevision     string                       `json:"source_revision,omitempty"`
	BuildRecipe        string                       `json:"build_recipe,omitempty"`
	Size               int64                        `json:"size,omitempty"`
	HostRequirements   *hostcompat.HostRequirements `json:"host_requirements,omitempty"`
	Compatible         bool                         `json:"compatible"`
	CompatibilityKnown bool                         `json:"compatibility_known"`
	Unmet              []hostcompat.Rejection       `json:"unmet,omitempty"`
	Rejected           []hostcompat.Rejection       `json:"rejected,omitempty"`
	Voices             *ManifestVoices              `json:"voices,omitempty"`
	Assets             []AssetView                  `json:"assets,omitempty"`
	AssetCount         int                          `json:"asset_count"`
}

// ListResult is the result of `voicego plugin list`.
type ListResult struct {
	Plugins  []PluginSummary `json:"plugins"`
	Warnings []string        `json:"warnings,omitempty"`
	Catalog  *CatalogStatus  `json:"catalog,omitempty"`
	Runtime  *RuntimeInfo    `json:"runtime,omitempty"`
}

// ListOptions configures plugin list filtering.
type ListOptions struct {
	Installed  bool   `json:"installed,omitempty"`
	Available  bool   `json:"available,omitempty"`
	Offline    bool   `json:"offline,omitempty"`
	Query      string `json:"query,omitempty"`
	Kind       string `json:"kind,omitempty"`
	Language   string `json:"language,omitempty"`
	Voice      string `json:"voice,omitempty"`
	Compatible bool   `json:"compatible,omitempty"`
	Assets     bool   `json:"assets,omitempty"`
}

// SearchEntry is one search result.
type SearchEntry struct {
	Engine             string                       `json:"engine"`
	DisplayName        string                       `json:"display_name,omitempty"`
	Description        string                       `json:"description,omitempty"`
	Tags               []string                     `json:"tags,omitempty"`
	LatestVersion      string                       `json:"latest_version,omitempty"`
	Installed          bool                         `json:"installed"`
	Managed            bool                         `json:"managed"`
	Status             string                       `json:"status,omitempty"`
	InstalledVersion   string                       `json:"installed_version,omitempty"`
	UpgradeAvailable   bool                         `json:"upgrade_available,omitempty"`
	SourceRepo         string                       `json:"source_repo,omitempty"`
	PublisherKey       string                       `json:"publisher_key,omitempty"`
	License            string                       `json:"license,omitempty"`
	LicenseURL         string                       `json:"license_url,omitempty"`
	LicenseClass       string                       `json:"license_class,omitempty"`
	SourceURL          string                       `json:"source_url,omitempty"`
	SourceRevision     string                       `json:"source_revision,omitempty"`
	BuildRecipe        string                       `json:"build_recipe,omitempty"`
	Size               int64                        `json:"size,omitempty"`
	HostRequirements   *hostcompat.HostRequirements `json:"host_requirements,omitempty"`
	Compatible         bool                         `json:"compatible"`
	CompatibilityKnown bool                         `json:"compatibility_known"`
	Unmet              []hostcompat.Rejection       `json:"unmet,omitempty"`
	Rejected           []hostcompat.Rejection       `json:"rejected,omitempty"`
	Voices             *ManifestVoices              `json:"voices,omitempty"`
	Assets             []AssetView                  `json:"assets,omitempty"`
	AssetCount         int                          `json:"asset_count"`
}

// SearchResult is the result of `voicego plugin search`.
type SearchResult struct {
	Query    string         `json:"query,omitempty"`
	Catalog  *CatalogStatus `json:"catalog,omitempty"`
	Plugins  []SearchEntry  `json:"plugins"`
	Warnings []string       `json:"warnings,omitempty"`
}

// SearchOptions configures search.
type SearchOptions struct {
	Query      string `json:"query,omitempty"`
	Offline    bool   `json:"offline,omitempty"`
	Kind       string `json:"kind,omitempty"`
	Language   string `json:"language,omitempty"`
	Voice      string `json:"voice,omitempty"`
	Compatible bool   `json:"compatible,omitempty"`
	Assets     bool   `json:"assets,omitempty"`
}

// InfoResult is the result of `voicego plugin info`.
type InfoResult struct {
	Query              string                         `json:"query,omitempty"`
	Engine             string                         `json:"engine"`
	DisplayName        string                         `json:"display_name,omitempty"`
	Description        string                         `json:"description,omitempty"`
	Publisher          string                         `json:"publisher,omitempty"`
	Tags               []string                       `json:"tags,omitempty"`
	Installed          bool                           `json:"installed"`
	Managed            bool                           `json:"managed"`
	Configured         bool                           `json:"configured"`
	Status             string                         `json:"status,omitempty"`
	Version            string                         `json:"version,omitempty"`
	ActiveVersion      string                         `json:"active_version,omitempty"`
	PreviousVersion    string                         `json:"previous_version,omitempty"`
	VersionDir         string                         `json:"version_dir,omitempty"`
	BinaryPath         string                         `json:"binary_path,omitempty"`
	SymlinkPath        string                         `json:"symlink_path,omitempty"`
	SymlinkTarget      string                         `json:"symlink_target,omitempty"`
	Signed             bool                           `json:"signed,omitempty"`
	KeyID              string                         `json:"key_id,omitempty"`
	Source             *LedgerSource                  `json:"source,omitempty"`
	Manifest           *InfoManifest                  `json:"manifest,omitempty"`
	Catalog            *InfoCatalog                   `json:"catalog,omitempty"`
	Config             *InfoConfig                    `json:"config,omitempty"`
	Voices             *ManifestVoices                `json:"voices,omitempty"`
	ConfigSchema       *enginehost.PluginConfigSchema `json:"config_schema,omitempty"`
	SchemaSummary      *SchemaSummary                 `json:"schema_summary,omitempty"`
	Requirements       *RequirementReport             `json:"requirements,omitempty"`
	Host               *hostcompat.HostProfile        `json:"host,omitempty"`
	Assets             []AssetView                    `json:"assets,omitempty"`
	Licenses           []LicenseInfo                  `json:"licenses,omitempty"`
	Paths              *InfoPaths                     `json:"paths,omitempty"`
	Ledger             *Ledger                        `json:"ledger,omitempty"`
	Pending            bool                           `json:"pending,omitempty"`
	Broken             bool                           `json:"broken,omitempty"`
	BrokenReasons      []string                       `json:"broken_reasons,omitempty"`
	Warnings           []string                       `json:"warnings,omitempty"`
	Runtime            *RuntimeInfo                   `json:"runtime,omitempty"`
	RestartPending     bool                           `json:"restart_pending,omitempty"`
	License            string                         `json:"license,omitempty"`
	LicenseURL         string                         `json:"license_url,omitempty"`
	LicenseClass       string                         `json:"license_class,omitempty"`
	SourceURL          string                         `json:"source_url,omitempty"`
	SourceRevision     string                         `json:"source_revision,omitempty"`
	BuildRecipe        string                         `json:"build_recipe,omitempty"`
	Size               int64                          `json:"size,omitempty"`
	HostRequirements   *hostcompat.HostRequirements   `json:"host_requirements,omitempty"`
	Compatible         bool                           `json:"compatible"`
	CompatibilityKnown bool                           `json:"compatibility_known"`
	Unmet              []hostcompat.Rejection         `json:"unmet,omitempty"`
	Rejected           []hostcompat.Rejection         `json:"rejected,omitempty"`
	AssetCount         int                            `json:"asset_count"`
}

// InfoOptions configures info.
type InfoOptions struct {
	Offline bool `json:"offline,omitempty"`
}

func (m *Manager) loadCatalogWithOffline(ctx context.Context, offline bool) (*IndexResult, error) {
	return m.loadCatalogWithOfflineAllow(ctx, offline, m.AllowUnsigned)
}

func (m *Manager) loadCatalogWithOfflineAllow(ctx context.Context, offline, allowUnsigned bool) (*IndexResult, error) {
	opts := m.IndexOptions("", allowUnsigned)
	if offline {
		opts.Offline = true
	}
	return LoadIndex(ctx, opts)
}

func catalogStatus(idx *IndexResult) *CatalogStatus {
	if idx == nil {
		return nil
	}
	return &CatalogStatus{
		Source: idx.Source, FromCache: idx.FromCache, SignedKeyID: idx.SignedKeyID,
		Unsigned: idx.Unsigned, Warnings: append([]string(nil), idx.Warnings...),
	}
}

func (m *Manager) runtimeInfoLocked(rootState *RootConfigState) *RuntimeInfo {
	procRoot := m.ProcRoot
	if procRoot == "" {
		procRoot = "/proc"
	}
	st := ctlrt.ReadState(m.RuntimePath, m.EUID, procRoot)
	ri := &RuntimeInfo{
		Present: st.Present, Verified: st.Verified, Stale: st.Stale,
		Reason: st.Reason(),
	}
	if st.Runtime != nil {
		ri.PID = st.Runtime.PID
		ri.ConfigPath = st.Runtime.ConfigPath
		ri.ConfigDigest = st.Runtime.ConfigDigest
		ri.ConfigMatches = ctlrt.SameConfigPath(m.Root, st.Runtime.ConfigPath)
	}
	if rootState != nil && rootState.Loaded != nil {
		ri.CurrentDigest = rootState.Loaded.Digest()
		if st.Runtime != nil && ri.ConfigDigest != "" && ri.CurrentDigest != "" && ri.ConfigDigest != ri.CurrentDigest {
			ri.RestartPending = true
		}
	}
	return ri
}

func (m *Manager) loadRootForView(ctx context.Context) (*RootConfigState, []string) {
	st, err := LoadRootState(ctx, m.Root)
	if err != nil {
		return nil, []string{"root config: " + err.Error()}
	}
	return st, nil
}

func (m *Manager) discoverForView() (enginehost.Discovery, []string, error) {
	disc, err := enginehost.DiscoverWithReport(m.pluginsRoot(), slog.New(slog.DiscardHandler))
	var warnings []string
	for _, pe := range disc.PermissionErrors {
		warnings = append(warnings, "ignored engine binary "+pe.Path+": "+pe.Detail)
	}
	for name, paths := range disc.Shadowed {
		if len(paths) > 0 {
			warnings = append(warnings, "engine "+name+" is shadowed by "+strings.Join(paths, ", "))
		}
	}
	sort.Strings(warnings)
	if err != nil {
		return disc, warnings, err
	}
	return disc, warnings, nil
}

func readDropInState(m *Manager, engine string, l *Ledger, rootState *RootConfigState) *InfoConfig {
	ci := &InfoConfig{RootPath: m.Root}
	if rootState != nil {
		if e, ok := rootState.RootEntries[engine]; ok {
			ci.RootEntry = true
			ci.Governing = "root"
			ci.Enabled, ci.EnabledSet = e.Enabled, e.EnabledSet
			ci.Load, ci.Validate, ci.OutputModule, ci.ConfigRef = e.Load, e.Validate, e.OutputModule, e.Config
			ci.SourcePath = rootState.Path
		} else if e, ok := rootState.Effective[engine]; ok {
			ci.Governing = "dropin"
			ci.Enabled, ci.EnabledSet = e.Enabled, e.EnabledSet
			ci.Load, ci.Validate, ci.OutputModule, ci.ConfigRef = e.Load, e.Validate, e.OutputModule, e.Config
			ci.SourcePath = e.SourcePath
			if e.DropInPath != "" {
				ci.DropInPath = e.DropInPath
			}
		}
	}
	// Drop-in path.
	if ci.DropInPath == "" {
		if l != nil && l.DropInPath != "" {
			ci.DropInPath = l.DropInPath
		} else {
			ci.DropInPath = PluginDropInPath(m.Paths, engine)
		}
	}
	if data, exists, err := readRegularFile(ci.DropInPath); err == nil {
		ci.DropInExists = exists
		if exists {
			if l != nil && l.DropInPath != "" && filepath.Clean(l.DropInPath) == filepath.Clean(ci.DropInPath) && l.DropInSHA256 != "" {
				ci.DropInMatchesLedger = hashBytes(data) == l.DropInSHA256
				ci.DropInManaged = ci.DropInMatchesLedger
				ci.DropInModified = !ci.DropInMatchesLedger
			} else if l == nil {
				ci.DropInManaged = ManagedDropInHeader(data, engine)
			}
		}
	}
	// Config path.
	cfgPath := ""
	if l != nil && l.ConfigPath != "" {
		cfgPath = l.ConfigPath
	} else if ci.ConfigRef != "" {
		cfgPath = ci.ConfigRef
	} else {
		cfgPath = m.Paths.EngineConfigPath(engine)
	}
	ci.ConfigPath = cfgPath
	if data, exists, err := readRegularFile(cfgPath); err == nil {
		ci.ConfigExists = exists
		if exists {
			ci.ConfigSHA256 = hashBytes(data)
			if l != nil {
				ci.ConfigSeeded = l.ConfigSeeded
				if l.ConfigSHA256AtInstall != "" && l.ConfigSHA256AtInstall != ci.ConfigSHA256 {
					ci.ConfigModified = true
				}
			}
		}
	} else if l != nil {
		ci.ConfigSeeded = l.ConfigSeeded
	}
	if ci.Governing == "" {
		if ci.RootEntry {
			ci.Governing = "root"
		} else if ci.DropInExists {
			ci.Governing = "dropin"
		} else {
			ci.Governing = "none"
		}
	}
	return ci
}

// maxViewsReadSize bounds drop-in/config/manifest reads in views.
const maxViewsReadSize = 1 << 20

func readRegularFile(path string) ([]byte, bool, error) {
	if path == "" {
		return nil, false, nil
	}
	// Open once with O_NOFOLLOW and validate/read via the same descriptor to
	// avoid a Lstat->ReadFile TOCTOU window.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		if errors.Is(err, syscall.ELOOP) {
			return nil, false, conflictf("%s is not a regular file", path)
		}
		return nil, false, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	if !fi.Mode().IsRegular() {
		return nil, false, conflictf("%s is not a regular file", path)
	}
	if fi.Size() > maxViewsReadSize {
		return nil, false, conflictf("%s exceeds size limit %d", path, maxViewsReadSize)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxViewsReadSize+1))
	if err != nil {
		return nil, false, err
	}
	if len(data) > maxViewsReadSize {
		return nil, false, conflictf("%s exceeds size limit %d", path, maxViewsReadSize)
	}
	return data, true, nil
}

type manifestInspection struct {
	Manifest       *Manifest
	Raw            []byte
	Info           *InfoManifest
	Verified       bool
	BrokenReasons  []string
	Warnings       []string
	ManifestSHA256 string
}

func (m *Manager) inspectInstalledManifest(engine string, l *Ledger, dir, version string, detailed bool) *manifestInspection {
	ins := &manifestInspection{}
	if dir == "" {
		return ins
	}
	mpath := filepath.Join(dir, archiveManifestName)
	fi, err := os.Lstat(mpath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			ins.BrokenReasons = append(ins.BrokenReasons, "missing plugin.json")
		} else {
			ins.BrokenReasons = append(ins.BrokenReasons, "stat plugin.json: "+err.Error())
		}
		return ins
	}
	if !fi.Mode().IsRegular() {
		ins.BrokenReasons = append(ins.BrokenReasons, "plugin.json is not a regular file")
		return ins
	}
	data, err := os.ReadFile(mpath)
	if err != nil {
		ins.BrokenReasons = append(ins.BrokenReasons, "read plugin.json: "+err.Error())
		return ins
	}
	ins.Raw = data
	sum := sha256.Sum256(data)
	ins.ManifestSHA256 = hex.EncodeToString(sum[:])
	mf, perr := ParseManifest(data)
	if perr != nil {
		ins.BrokenReasons = append(ins.BrokenReasons, perr.Error())
		return ins
	}
	ins.Manifest = mf
	mi := &InfoManifest{
		Path: mpath, SchemaVersion: mf.SchemaVersion, Engine: mf.Engine,
		PluginVersion: mf.PluginVersion, DisplayName: mf.DisplayName, Description: mf.Description,
		Publisher: mf.Publisher, Source: mf.Source, Tags: append([]string(nil), mf.Tags...),
		EngineDefaults: mf.EngineDefaults, Compatibility: mf.Compatibility, Runtime: mf.Runtime,
		ManifestSHA256: ins.ManifestSHA256, FileCount: len(mf.Files),
	}
	if mf.EngineDefaults != nil {
		mi.ConfigTemplate = mf.EngineDefaults.ConfigTemplate
	}
	if l != nil {
		if rec, ok := l.Versions[version]; ok && rec != nil {
			mi.Signed, mi.KeyID = rec.Signed, rec.KeyID
		}
	}
	if sigData, ok, serr := readRegularFileInDir(dir, archiveSignatureName); serr != nil {
		ins.Warnings = append(ins.Warnings, "plugin.json.sig: "+serr.Error())
	} else if ok {
		if keyID, _, serr := ParseSignature(sigData); serr == nil {
			if mi.KeyID == "" {
				mi.KeyID = keyID
			}
			mi.Signed = true
		} else {
			ins.Warnings = append(ins.Warnings, "plugin.json.sig: "+serr.Error())
		}
	}
	if verr := ValidateManifest(mf, m.Version); verr != nil {
		ins.BrokenReasons = append(ins.BrokenReasons, verr.Error())
	}
	ins.Info = mi
	wantHash := ""
	if l != nil {
		if rec, ok := l.Versions[version]; ok && rec != nil {
			wantHash = rec.ManifestSHA256
		}
	}
	if detailed {
		_, mhash, _, verr := verifyVersionDir(dir, engine, version, wantHash, m.Version)
		if verr != nil {
			ins.BrokenReasons = append(ins.BrokenReasons, "bundle verification: "+verr.Error())
			mi.Error = verr.Error()
		} else {
			ins.Verified = true
			mi.Verified = true
			if mhash != "" {
				mi.ManifestSHA256 = mhash
			}
		}
	} else if wantHash != "" && !strings.EqualFold(wantHash, ins.ManifestSHA256) {
		ins.BrokenReasons = append(ins.BrokenReasons, "plugin.json hash does not match ledger")
	}
	if !detailed {
		// Lightweight checks: required files exist with expected mode/size and
		// the engine binary is executable; no hashing of bulk files.
		for rel, fe := range mf.Files {
			_, pfi, lerr := lstatContainedRegular(dir, rel)
			if lerr != nil {
				if errors.Is(lerr, os.ErrNotExist) {
					ins.BrokenReasons = append(ins.BrokenReasons, "missing file "+rel)
				} else {
					ins.BrokenReasons = append(ins.BrokenReasons, "file "+rel+": "+lerr.Error())
				}
				continue
			}
			if !pfi.Mode().IsRegular() || pfi.Mode()&os.ModeSymlink != 0 {
				ins.BrokenReasons = append(ins.BrokenReasons, "file "+rel+" is not a regular file")
				continue
			}
			wantMode, _ := parseManifestMode(fe.Mode)
			if pfi.Mode().Perm() != os.FileMode(wantMode) {
				ins.BrokenReasons = append(ins.BrokenReasons, "file "+rel+" has unexpected mode")
			}
			if pfi.Size() != fe.Size {
				ins.BrokenReasons = append(ins.BrokenReasons, "file "+rel+" has unexpected size")
			}
		}
	}
	return ins
}

func schemaSummary(s *enginehost.PluginConfigSchema) *SchemaSummary {
	if s == nil {
		return nil
	}
	out := &SchemaSummary{
		SchemaVersion: s.Schema, Supported: s.Schema == 1,
		AdditionalKeys: s.AdditionalKeys, FieldCount: len(s.Fields),
	}
	for _, f := range s.Fields {
		out.Fields = append(out.Fields, SchemaFieldSummary{
			Key: f.Key, Type: f.Type, Required: f.Required,
			Description: f.Description, Group: f.Group,
		})
	}
	return out
}

func licensePaths(mf *Manifest) []string {
	if mf == nil {
		return nil
	}
	var out []string
	for rel, fe := range mf.Files {
		base := path.Base(rel)
		if fe.Size > 0 && (strings.HasSuffix(base, "-LICENSE.txt") || base == "LICENSE.txt") {
			out = append(out, rel)
		}
	}
	sort.Strings(out)
	return out
}

func (m *Manager) licensesFor(mf *Manifest, dir string) ([]LicenseInfo, []string) {
	rels := licensePaths(mf)
	var out []LicenseInfo
	var issues []string
	for _, rel := range rels {
		li := LicenseInfo{RelativePath: rel}
		full, jerr := resolveContainedPath(dir, rel)
		if jerr != nil {
			issues = append(issues, "license file "+rel+": "+jerr.Error())
			out = append(out, li)
			continue
		}
		li.Path = full
		_, fi, lerr := lstatContainedRegular(dir, rel)
		if lerr != nil {
			if !errors.Is(lerr, os.ErrNotExist) {
				issues = append(issues, "license file "+rel+": "+lerr.Error())
			}
			out = append(out, li)
			continue
		}
		li.Present = true
		li.Size = fi.Size()
		out = append(out, li)
	}
	return out, issues
}

func (m *Manager) requirementsFor(mf *Manifest, dir string, ci *InfoConfig) (*RequirementReport, []string, error) {
	if mf == nil || dir == "" {
		return nil, nil, nil
	}
	var cfgData []byte
	if ci != nil && ci.ConfigExists {
		if b, ok, err := readRegularFile(ci.ConfigPath); err == nil && ok {
			cfgData = b
		}
	}
	if cfgData == nil && mf.EngineDefaults != nil && mf.EngineDefaults.ConfigTemplate != "" {
		rel := mf.EngineDefaults.ConfigTemplate
		b, ok, rerr := readRegularFileInDir(dir, rel)
		if rerr != nil {
			return nil, nil, rerr
		}
		if ok {
			cfgData = b
		}
	}
	rep, err := PreflightRequirements(mf, dir, cfgData, m.Getenv)
	if rep == nil || (len(rep.Requirements) == 0 && len(rep.Missing) == 0) {
		return nil, nil, nil
	}
	var warnings []string
	for _, miss := range rep.Missing {
		hint := ""
		if len(miss.Hints) > 0 {
			hint = ": " + strings.Join(miss.Hints, "; ")
		}
		warnings = append(warnings, "runtime requirement "+miss.ID+" is not satisfied"+hint)
	}
	if err != nil {
		return rep, warnings, err
	}
	return rep, warnings, nil
}

func activeVersionOf(l *Ledger) *VersionRecord {
	if l == nil || l.Active == "" {
		return nil
	}
	return l.Versions[l.Active]
}

func latestCatalogVersion(p *CatalogPlugin, host string) string {
	if p == nil {
		return ""
	}
	vs := p.CompatibleVersions(host)
	if len(vs) == 0 {
		return ""
	}
	return vs[0]
}

func upgradeAvailable(installed, latest string) bool {
	if installed == "" || latest == "" {
		return false
	}
	cmp, err := compareVersions(installed, latest)
	if err != nil {
		return false
	}
	return cmp < 0
}

func catalogStatusWithWarnings(idx *IndexResult) *CatalogStatus {
	cs := catalogStatus(idx)
	if cs != nil && len(idx.Warnings) > 0 {
		cs.Warnings = append([]string(nil), idx.Warnings...)
	}
	return cs
}

// installClassInput carries execution-free state used to classify one engine.
type installClassInput struct {
	Engine            string
	Ledger            *Ledger
	LedgerPresent     bool
	LedgerErr         error
	Discovered        enginehost.Discovered
	DiscoveredPresent bool
	RootConfigured    bool
	Pending           bool
}

// installClass is the shared installed-state classification for Search, List
// and Info. It never executes an engine binary.
type installClass struct {
	Installed bool
	Managed   bool
	Status    string
	Version   string
}

// classifyInstalled derives installed/managed/status/version for one engine.
// Ledger-managed plugins win over discovered binaries; discovered binaries are
// installed but unmanaged; root-config-only engines are not installed.
func (m *Manager) classifyInstalled(in installClassInput) installClass {
	if in.LedgerPresent {
		st := installClass{Installed: true, Managed: true, Status: LedgerStatusActive}
		if in.Ledger != nil {
			st.Version = in.Ledger.Active
			if in.Ledger.Status != "" {
				st.Status = in.Ledger.Status
			}
			if in.Ledger.Status == LedgerStatusBroken || in.LedgerErr != nil {
				st.Status = LedgerStatusBroken
			}
		} else if in.LedgerErr != nil {
			st.Status = LedgerStatusBroken
		}
		if in.Pending && st.Status == LedgerStatusActive {
			st.Status = LedgerStatusPending
		}
		return st
	}
	if in.DiscoveredPresent {
		st := installClass{Installed: true, Managed: false, Status: "unmanaged"}
		if _, ver := m.inferVersionDir(in.Discovered.ExecPath(), in.Engine); ver != "" {
			st.Version = ver
		}
		if st.Version == "" {
			if ins := m.inspectUnmanagedManifest(in.Engine, in.Discovered, false); ins != nil && ins.Manifest != nil {
				st.Version = ins.Manifest.PluginVersion
			}
		}
		return st
	}
	if in.RootConfigured {
		return installClass{Status: "root-config"}
	}
	return installClass{Status: "available"}
}

// loadLedgerForView loads a ledger for read-only views. present is true when a
// ledger file exists even if it is unreadable or corrupt (err then explains).
func (m *Manager) loadLedgerForView(name string) (*Ledger, bool, error) {
	if !validEngineName(name) {
		return nil, false, nil
	}
	l, ok, err := LoadLedger(m.Paths, name)
	if ok {
		return l, true, nil
	}
	if err != nil && LedgerExists(m.Paths, name) {
		return nil, true, err
	}
	return nil, false, err
}

// Search searches the verified catalog and annotates installed state.
func (m *Manager) Search(ctx context.Context, opts SearchOptions) (*SearchResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	idx, err := m.loadCatalogWithOffline(ctx, opts.Offline)
	if err != nil {
		return nil, err
	}
	res := &SearchResult{Query: strings.TrimSpace(opts.Query), Catalog: catalogStatusWithWarnings(idx)}
	if res.Catalog != nil {
		res.Warnings = append(res.Warnings, idx.Warnings...)
	}
	rootState, rootWarnings := m.loadRootForView(ctx)
	res.Warnings = append(res.Warnings, rootWarnings...)
	disc, discWarnings, discErr := m.discoverForView()
	res.Warnings = append(res.Warnings, discWarnings...)
	if discErr != nil {
		res.Warnings = append(res.Warnings, "engine discovery: "+discErr.Error())
	}
	journalEngine := ""
	if j, ok, jerr := loadPluginJournal(m.Paths); jerr != nil {
		res.Warnings = append(res.Warnings, "plugin journal: "+jerr.Error())
	} else if ok {
		journalEngine = j.Engine
	}
	type ledgerView struct {
		l   *Ledger
		err error
	}
	ledgers := map[string]ledgerView{}
	names, lerr := ListLedgerNames(m.Paths)
	if lerr != nil {
		res.Warnings = append(res.Warnings, "ledger: "+lerr.Error())
	}
	for _, name := range names {
		l, present, err := m.loadLedgerForView(name)
		if present {
			ledgers[name] = ledgerView{l: l, err: err}
		}
	}
	res.Plugins = []SearchEntry{}
	host, hostErr := m.hostProfile()
	if hostErr != nil {
		return nil, hostErr
	}
	keys := make([]string, 0, len(idx.Catalog.Plugins))
	for k := range idx.Catalog.Plugins {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		p := idx.Catalog.Plugins[key]
		engine := p.Engine
		if engine == "" {
			engine = key
		}
		lv, ledgerPresent := ledgers[engine]
		if !ledgerPresent && key != engine {
			// Also match ledger by catalog key if engine differs.
			if fallback, ok := ledgers[key]; ok {
				engine = key
				lv, ledgerPresent = fallback, true
			}
		}
		d, discovered := disc.Engines[engine]
		rootConfigured := false
		if rootState != nil {
			if _, ok := rootState.RootEntries[engine]; ok {
				rootConfigured = true
			}
		}
		cls := m.classifyInstalled(installClassInput{
			Engine: engine, Ledger: lv.l, LedgerPresent: ledgerPresent, LedgerErr: lv.err,
			Discovered: d, DiscoveredPresent: discovered, RootConfigured: rootConfigured,
			Pending: journalEngine == engine,
		})
		var mf *Manifest
		versionDir := ""
		if cls.Installed {
			mf, versionDir = m.viewManifest(engine, lv.l, d, discovered)
		}
		manifestVersion := ""
		if mf != nil {
			manifestVersion = mf.PluginVersion
		}
		// Include actual source/repo fallback for matching, then catalog fields.
		meta := buildPluginViewMeta(m, host, idx, rootState, engine, key, &p, mf, manifestVersion, cls.Version, versionDir, cls.Installed)
		sourceRepo := p.SourceRepo
		if sourceRepo == "" && mf != nil && mf.Source != nil {
			sourceRepo = mf.Source.URL
		}
		assets, ok := matchPluginMeta(opts, engine, p.DisplayName, p.Description, p.Tags, sourceRepo, p.PublisherKey, &meta)
		if !ok {
			continue
		}
		latest := meta.Version
		if latest == "" {
			latest = latestCatalogVersion(&p, m.Version)
		}
		entry := SearchEntry{
			Engine: engine, DisplayName: p.DisplayName, Description: p.Description,
			Tags: append([]string(nil), p.Tags...), LatestVersion: latest,
			Installed: cls.Installed, Managed: cls.Managed, Status: cls.Status,
			InstalledVersion: cls.Version,
			UpgradeAvailable: upgradeAvailable(cls.Version, latest),
			SourceRepo:       p.SourceRepo, PublisherKey: p.PublisherKey,
			License: meta.License, LicenseURL: meta.LicenseURL, LicenseClass: meta.LicenseClass,
			SourceURL: meta.SourceURL, SourceRevision: meta.SourceRevision, BuildRecipe: meta.BuildRecipe,
			Size: meta.Size, HostRequirements: cloneHostRequirements(meta.HostRequirements),
			Compatible: meta.Compatible, CompatibilityKnown: meta.CompatibilityKnown,
			Unmet: meta.Unmet, Rejected: meta.Rejected,
			Voices: meta.Voices, Assets: assets, AssetCount: len(assets),
		}
		res.Plugins = append(res.Plugins, entry)
	}
	sort.Slice(res.Plugins, func(i, j int) bool { return res.Plugins[i].Engine < res.Plugins[j].Engine })
	return res, nil
}

// List lists installed, unmanaged, root-configured and optionally catalog
// plugins without executing any engine binary.
func (m *Manager) List(ctx context.Context, opts ListOptions) (*ListResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	res := &ListResult{}
	rootState, rootWarnings := m.loadRootForView(ctx)
	res.Warnings = append(res.Warnings, rootWarnings...)
	disc, discWarnings, discErr := m.discoverForView()
	res.Warnings = append(res.Warnings, discWarnings...)
	if discErr != nil {
		res.Warnings = append(res.Warnings, "engine discovery: "+discErr.Error())
	}
	rt := m.runtimeInfoLocked(rootState)
	res.Runtime = rt
	journalEngine := ""
	if j, ok, jerr := loadPluginJournal(m.Paths); jerr != nil {
		res.Warnings = append(res.Warnings, "plugin journal: "+jerr.Error())
	} else if ok {
		journalEngine = j.Engine
	}

	host, hostErr := m.hostProfile()
	if hostErr != nil {
		return nil, hostErr
	}
	var idx *IndexResult
	var catErr error
	if opts.Available {
		idx, catErr = m.loadCatalogWithOffline(ctx, opts.Offline)
		if catErr != nil {
			if opts.Installed {
				res.Warnings = append(res.Warnings, "catalog unavailable: "+catErr.Error())
				idx = nil
			} else {
				return nil, catErr
			}
		} else {
			res.Catalog = catalogStatusWithWarnings(idx)
			res.Warnings = append(res.Warnings, idx.Warnings...)
		}
	} else {
		// Best-effort silent enrichment for installed entries.
		idx, _ = m.loadCatalogWithOffline(ctx, opts.Offline)
	}
	metas := map[string]pluginViewMeta{}
	metaFor := func(engine, key string, p *CatalogPlugin, mf *Manifest, manifestVersion, installedVersion, versionDir string, installed bool) pluginViewMeta {
		if p == nil && idx != nil && idx.Catalog != nil {
			if k, cp, ok := findCatalogPluginLoose(idx.Catalog, engine, key); ok {
				if key == "" {
					key = k
				}
				p = cp
			}
		}
		if key == "" {
			key = engine
		}
		meta := buildPluginViewMeta(m, host, idx, rootState, engine, key, p, mf, manifestVersion, installedVersion, versionDir, installed)
		metas[engine] = meta
		return meta
	}
	byEngine := map[string]*PluginSummary{}
	order := []string{}
	add := func(s *PluginSummary) *PluginSummary {
		if s == nil || s.Engine == "" {
			return nil
		}
		if existing, ok := byEngine[s.Engine]; ok {
			return existing
		}
		byEngine[s.Engine] = s
		order = append(order, s.Engine)
		return s
	}

	// Ledger-managed plugins.
	names, lerr := ListLedgerNames(m.Paths)
	if lerr != nil {
		res.Warnings = append(res.Warnings, "ledger: "+lerr.Error())
	}
	for _, name := range names {
		l, ok, err := LoadLedger(m.Paths, name)
		if err == nil && !ok {
			continue
		}
		pending := journalEngine == name
		cls := m.classifyInstalled(installClassInput{
			Engine: name, Ledger: l, LedgerPresent: true, LedgerErr: err, Pending: pending,
		})
		summary := &PluginSummary{
			Engine: name, Installed: cls.Installed, Managed: cls.Managed,
			Status: cls.Status, Version: cls.Version,
		}
		if err != nil {
			summary.Broken = true
			summary.BrokenReasons = append(summary.BrokenReasons, err.Error())
			add(summary)
			continue
		}
		summary.ActiveVersion = l.Active
		summary.PreviousVersion = l.Previous
		summary.Version = l.Active
		summary.Status = cls.Status
		if pending {
			summary.Pending = true
			if summary.Status == LedgerStatusActive {
				summary.Status = LedgerStatusPending
			}
		}
		if rec := activeVersionOf(l); rec != nil {
			summary.Signed, summary.KeyID = rec.Signed, rec.KeyID
			src := rec.Source
			summary.Source = &src
		}
		summary.VersionDir = versionDir(m, name, l.Active)
		summary.BinaryPath = filepath.Join(summary.VersionDir, EngineBinaryName(name))
		summary.SymlinkPath = symlinkPath(m, name)
		target, exists, _ := readSymlink(summary.SymlinkPath)
		summary.SymlinkTarget = target
		summary.Config = readDropInState(m, name, l, rootState)
		summary.Configured = summary.Config.RootEntry || summary.Config.DropInExists
		if l.Active == "" {
			summary.BrokenReasons = append(summary.BrokenReasons, "ledger has no active version")
		} else if !exists {
			summary.BrokenReasons = append(summary.BrokenReasons, "activation symlink is missing")
		} else if target != relSymlinkTarget(name, l.Active) {
			summary.BrokenReasons = append(summary.BrokenReasons, "activation symlink points to unexpected target")
		}
		ins := m.inspectInstalledManifest(name, l, summary.VersionDir, l.Active, false)
		if ins.Manifest != nil {
			summary.DisplayName = ins.Manifest.DisplayName
			summary.Description = ins.Manifest.Description
			summary.Tags = append([]string(nil), ins.Manifest.Tags...)
			if summary.Version == "" {
				summary.Version = ins.Manifest.PluginVersion
			}
		}
		summary.Warnings = append(summary.Warnings, ins.Warnings...)
		summary.BrokenReasons = append(summary.BrokenReasons, ins.BrokenReasons...)
		if l.Status == LedgerStatusBroken {
			summary.BrokenReasons = append(summary.BrokenReasons, "ledger status is broken")
		}
		if len(summary.BrokenReasons) > 0 {
			summary.Broken = true
			if summary.Status != LedgerStatusPending {
				summary.Status = LedgerStatusBroken
			}
		}
		summary.RestartPending = rt != nil && rt.RestartPending
		mf := ins.Manifest
		if mf == nil && summary.VersionDir != "" {
			mf, _ = m.viewManifest(name, l, enginehost.Discovered{}, false)
		}
		manifestVersion := l.Active
		if mf != nil && mf.PluginVersion != "" {
			manifestVersion = mf.PluginVersion
		}
		meta := metaFor(name, "", nil, mf, manifestVersion, summary.Version, summary.VersionDir, summary.Installed)
		applySummaryMeta(summary, meta, meta.Assets)
		add(summary)
	}

	// Unmanaged discovered binaries.
	var discNames []string
	for name := range disc.Engines {
		discNames = append(discNames, name)
	}
	sort.Strings(discNames)
	for _, name := range discNames {
		d := disc.Engines[name]
		if _, exists := byEngine[name]; exists {
			continue
		}
		if LedgerExists(m.Paths, name) {
			continue // corrupt/unreadable ledger already represented
		}
		cls := m.classifyInstalled(installClassInput{
			Engine: name, Discovered: d, DiscoveredPresent: true,
		})
		summary := &PluginSummary{
			Engine: name, Installed: cls.Installed, Managed: cls.Managed,
			Status: cls.Status, Version: cls.Version,
			BinaryPath: d.ExecPath(), SymlinkPath: d.Path,
		}
		if vd, ver := m.inferVersionDir(d.ExecPath(), name); vd != "" {
			summary.VersionDir = vd
			if ver != "" {
				summary.Version = ver
				summary.ActiveVersion = ver
			}
		}
		summary.Config = readDropInState(m, name, nil, rootState)
		summary.Configured = summary.Config.RootEntry || summary.Config.DropInExists
		var mf *Manifest
		if ins := m.inspectUnmanagedManifest(name, d, false); ins != nil && ins.Manifest != nil {
			mf = ins.Manifest
			summary.DisplayName = ins.Manifest.DisplayName
			summary.Description = ins.Manifest.Description
			summary.Tags = append([]string(nil), ins.Manifest.Tags...)
			if ins.Manifest.PluginVersion != "" && summary.Version == "" {
				summary.Version = ins.Manifest.PluginVersion
			}
		}
		manifestVersion := ""
		if mf != nil {
			manifestVersion = mf.PluginVersion
		}
		meta := metaFor(name, "", nil, mf, manifestVersion, summary.Version, summary.VersionDir, summary.Installed)
		applySummaryMeta(summary, meta, meta.Assets)
		summary.RestartPending = rt != nil && rt.RestartPending
		add(summary)
	}

	// Root-config engines not backed by a plugin.
	var rootNames []string
	if rootState != nil {
		for name := range rootState.RootEntries {
			rootNames = append(rootNames, name)
		}
	}
	sort.Strings(rootNames)
	for _, name := range rootNames {
		if _, exists := byEngine[name]; exists {
			continue
		}
		cls := m.classifyInstalled(installClassInput{Engine: name, RootConfigured: true})
		summary := &PluginSummary{
			Engine: name, Installed: cls.Installed, Managed: cls.Managed,
			Status: cls.Status, Version: cls.Version, Configured: true,
			VersionDir: "", BinaryPath: "", SymlinkPath: symlinkPath(m, name),
		}
		summary.Config = readDropInState(m, name, nil, rootState)
		summary.Configured = true
		meta := metaFor(name, "", nil, nil, "", summary.Version, "", false)
		applySummaryMeta(summary, meta, meta.Assets)
		summary.RestartPending = rt != nil && rt.RestartPending
		add(summary)
	}

	// Catalog entries when --available is requested, plus catalog metadata
	// enrichment for existing entries.
	if idx != nil && idx.Catalog != nil {
		keys := make([]string, 0, len(idx.Catalog.Plugins))
		for k := range idx.Catalog.Plugins {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, key := range keys {
			p := idx.Catalog.Plugins[key]
			engine := p.Engine
			if engine == "" {
				engine = key
			}
			summary, exists := byEngine[engine]
			if !exists {
				if !opts.Available {
					continue
				}
				cls := m.classifyInstalled(installClassInput{Engine: engine})
				summary = &PluginSummary{
					Engine: engine, Installed: cls.Installed,
					Managed: cls.Managed, Status: cls.Status,
				}
				add(summary)
			}
			if summary.DisplayName == "" {
				summary.DisplayName = p.DisplayName
			}
			if summary.Description == "" {
				summary.Description = p.Description
			}
			if len(summary.Tags) == 0 {
				summary.Tags = append([]string(nil), p.Tags...)
			}
			meta, haveMeta := metas[engine]
			if !haveMeta {
				var mf *Manifest
				manifestVersion := ""
				versionDir := summary.VersionDir
				if summary.Installed {
					if l, ok, lerr := LoadLedger(m.Paths, engine); lerr == nil && ok {
						mf, versionDir = m.viewManifest(engine, l, enginehost.Discovered{}, false)
						manifestVersion = l.Active
					}
				}
				meta = metaFor(engine, key, &p, mf, manifestVersion, summary.Version, versionDir, summary.Installed)
			}
			if opts.Available && meta.Version != "" {
				summary.AvailableVersion = meta.Version
				summary.UpgradeAvailable = upgradeAvailable(summary.ActiveVersion, summary.AvailableVersion)
			}
			summary.RestartPending = rt != nil && rt.RestartPending
		}
	}

	sort.Strings(order)
	seen := map[string]bool{}
	filterOpts := listOptionsAsSearch(opts)
	res.Plugins = []PluginSummary{}
	for _, engine := range order {
		if seen[engine] {
			continue
		}
		seen[engine] = true
		summary := *byEngine[engine]
		meta, ok := metas[engine]
		if !ok {
			meta = metaFor(summary.Engine, "", nil, nil, "", summary.Version, summary.VersionDir, summary.Installed)
		}
		sourceRepo := ""
		publisher := summary.KeyID
		if summary.Source != nil {
			sourceRepo = summary.Source.Repo
		}
		if idx != nil && idx.Catalog != nil {
			if _, p, found := findCatalogPluginLoose(idx.Catalog, summary.Engine); found && p != nil {
				if p.SourceRepo != "" {
					sourceRepo = p.SourceRepo
				}
				if p.PublisherKey != "" {
					publisher = p.PublisherKey
				}
			}
		}
		assets, matched := matchPluginMeta(filterOpts, summary.Engine, summary.DisplayName, summary.Description, summary.Tags, sourceRepo, publisher, &meta)
		if !matched {
			continue
		}
		applySummaryMeta(&summary, meta, assets)
		res.Plugins = append(res.Plugins, summary)
	}
	return res, nil
}

func (m *Manager) inferVersionDir(execPath, engine string) (dir, version string) {
	root := filepath.Clean(m.pluginsRoot())
	p := filepath.Clean(execPath)
	rel, err := filepath.Rel(root, p)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", ""
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) == 3 && parts[0] == engine && parts[2] == EngineBinaryName(engine) {
		return filepath.Join(root, engine, parts[1]), parts[1]
	}
	return "", ""
}

func (m *Manager) inspectUnmanagedManifest(engine string, d enginehost.Discovered, detailed bool) *manifestInspection {
	if d.ExecPath() == "" {
		return &manifestInspection{}
	}
	dir := filepath.Dir(d.ExecPath())
	// Only read plugin.json adjacent to the binary when it is a regular file;
	// never guess outside the discovered binary's directory.
	ins := m.inspectInstalledManifest(engine, nil, dir, "", detailed)
	// Try ledger/bundle/core metadata lookup for flat installs.
	if ins.Manifest == nil && !detailed {
		opts := enginehost.ManifestLookupOptions{StateHome: m.Paths.StateHome, DataHome: m.Paths.DataHome}
		if res, err := opts.Lookup(engine); err == nil {
			data, ok, rerr := readRegularFile(res.Location.Path)
			if rerr == nil && ok {
				if mf, perr := ParseManifest(data); perr == nil {
					ins.Manifest = mf
				}
			}
		}
	}
	return ins
}

func findCatalogPluginLoose(c *Catalog, names ...string) (string, *CatalogPlugin, bool) {
	if c == nil {
		return "", nil, false
	}
	for _, q := range names {
		q = strings.TrimSpace(q)
		if q == "" {
			continue
		}
		if k, p, ok := c.LookupPlugin(q); ok {
			return k, p, true
		}
		keys := make([]string, 0, len(c.Plugins))
		for k := range c.Plugins {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			p := c.Plugins[k]
			if strings.EqualFold(k, q) || strings.EqualFold(p.Engine, q) || strings.EqualFold(p.DisplayName, q) {
				cp := p
				return k, &cp, true
			}
		}
	}
	return "", nil, false
}

func buildInfoCatalog(m *Manager, idx *IndexResult, key string, p *CatalogPlugin, host hostcompat.HostProfile) *InfoCatalog {
	if idx == nil || p == nil {
		return nil
	}
	ic := &InfoCatalog{
		Key: key, Source: idx.Source, FromCache: idx.FromCache,
		SignedKeyID: idx.SignedKeyID, Unsigned: idx.Unsigned,
		PublisherKey: p.PublisherKey, SourceRepo: p.SourceRepo,
	}
	vers := sortedCatalogVersions(p)
	hostVersion := ""
	if m != nil {
		hostVersion = m.Version
	}
	for _, vstr := range vers {
		cv := p.Versions[vstr]
		va := versionAssetView(host, key, vstr, &cv, p.DisplayName, p.Description)
		policyUnmet := versionPolicyUnmet(&cv, hostVersion)
		compat := VersionCompatible(&cv, hostVersion) && va.Compatible
		unmet := append([]hostcompat.Rejection(nil), va.Unmet...)
		rejected := append([]hostcompat.Rejection(nil), va.Rejected...)
		if len(policyUnmet) > 0 {
			pr := hostcompat.Rejection{Variant: "policy", Order: len(cv.Assets) + 1, Unmet: policyUnmet}
			unmet = append(unmet, pr)
			rejected = append(rejected, pr)
		}
		ic.Versions = append(ic.Versions, InfoCatalogVersion{
			Version: vstr, Compatible: compat,
			MinVoicego: cv.MinVoicego, EngineProtocol: cv.EngineProtocol,
			Voices: cv.Voices, ConfigSchema: cv.ConfigSchema,
			Assets:  append([]CatalogAsset(nil), cv.Assets...),
			License: cv.License, LicenseURL: cv.LicenseURL, LicenseClass: cv.LicenseClass,
			SourceURL: cv.SourceURL, SourceRevision: cv.SourceRevision, BuildRecipe: cv.BuildRecipe,
			Size: va.Size, HostRequirements: cloneHostRequirements(va.HostRequirements),
			Unmet: unmet, Rejected: rejected,
		})
	}
	vstr, cv, va := selectPluginVersionForView(m, host, key, p)
	if cv != nil && va.Compatible && VersionCompatible(cv, hostVersion) {
		ic.LatestCompatible = vstr
		cp := *cv
		ic.Selected = &cp
	}
	return ic
}

// Info returns detailed metadata for one installed, configured or catalog
// plugin without executing it.
func (m *Manager) Info(ctx context.Context, name string, opts InfoOptions) (*InfoResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	query := strings.TrimSpace(name)
	if query == "" {
		return nil, usagef("info requires a plugin name")
	}
	rootState, rootWarnings := m.loadRootForView(ctx)
	disc, discWarnings, discErr := m.discoverForView()
	res := &InfoResult{Query: query}
	res.Warnings = append(res.Warnings, rootWarnings...)
	res.Warnings = append(res.Warnings, discWarnings...)
	if discErr != nil {
		res.Warnings = append(res.Warnings, "engine discovery: "+discErr.Error())
	}
	rt := m.runtimeInfoLocked(rootState)
	res.Runtime = rt
	res.RestartPending = rt != nil && rt.RestartPending

	// Resolve locally first so an installed plugin remains inspectable when
	// the catalog is offline or unavailable.
	engine := ""
	var l *Ledger
	ledgerPresent := false
	var ledgerErr error
	considerLedger := func(name string) {
		if !validEngineName(name) {
			return
		}
		ll, present, err := m.loadLedgerForView(name)
		if !present {
			return
		}
		engine, l, ledgerPresent, ledgerErr = name, ll, true, err
	}
	considerLedger(query)
	if engine == "" {
		names, _ := ListLedgerNames(m.Paths)
		for _, n := range names {
			if strings.EqualFold(n, query) {
				considerLedger(n)
				break
			}
		}
	}
	if engine == "" {
		for n := range disc.Engines {
			if strings.EqualFold(n, query) {
				engine = n
				break
			}
		}
	}
	if engine == "" && rootState != nil {
		for n := range rootState.Effective {
			if strings.EqualFold(n, query) {
				engine = n
				break
			}
		}
	}

	idx, catErr := m.loadCatalogWithOffline(ctx, opts.Offline)
	if catErr != nil {
		res.Warnings = append(res.Warnings, "catalog unavailable: "+catErr.Error())
	} else if idx != nil {
		res.Warnings = append(res.Warnings, idx.Warnings...)
	}

	var key string
	var cp *CatalogPlugin
	if idx != nil && idx.Catalog != nil {
		key, cp, _ = findCatalogPluginLoose(idx.Catalog, query, engine)
	}
	if engine == "" && cp != nil {
		if cp.Engine != "" {
			engine = cp.Engine
		} else {
			engine = key
		}
	}
	if engine == "" {
		if catErr != nil {
			return nil, catErr
		}
		return nil, validationf("plugin %q not found", query)
	}
	if !validEngineName(engine) {
		return nil, validationf("plugin %q resolved to invalid engine name %q", query, engine)
	}
	// If we resolved the engine through catalog/discovery but not yet loaded
	// its ledger, check for one now (including a broken ledger).
	if !ledgerPresent {
		if ll, present, err := m.loadLedgerForView(engine); present {
			l, ledgerPresent, ledgerErr = ll, true, err
		}
	}

	res.Engine = engine
	host, hostErr := m.hostProfile()
	if hostErr != nil {
		res.Warnings = append(res.Warnings, "host profile: "+hostErr.Error())
	}
	res.Host = &host
	if cp != nil && idx != nil {
		res.Catalog = buildInfoCatalog(m, idx, key, cp, host)
	}
	if cp != nil {
		res.DisplayName, res.Description = cp.DisplayName, cp.Description
		res.Tags = append([]string(nil), cp.Tags...)
	}
	// Discovered binary.
	var d enginehost.Discovered
	discovered := false
	if dd, ok := disc.Engines[engine]; ok {
		d, discovered = dd, true
	}
	rootEntry := false
	if rootState != nil {
		_, rootEntry = rootState.RootEntries[engine]
	}
	journalPending := false
	if j, ok, _ := loadPluginJournal(m.Paths); ok && j.Engine == engine {
		journalPending = true
	}
	cls := m.classifyInstalled(installClassInput{
		Engine: engine, Ledger: l, LedgerPresent: ledgerPresent, LedgerErr: ledgerErr,
		Discovered: d, DiscoveredPresent: discovered, RootConfigured: rootEntry,
		Pending: journalPending,
	})
	res.Managed = cls.Managed
	res.Installed = cls.Installed
	res.Status = cls.Status
	res.Version = cls.Version
	manifestDir := ""
	if ledgerPresent {
		if ledgerErr != nil {
			res.BrokenReasons = append(res.BrokenReasons, ledgerErr.Error())
		}
		if l != nil {
			res.ActiveVersion = l.Active
			res.PreviousVersion = l.Previous
			res.Version = l.Active
			res.Status = cls.Status
			if rec := activeVersionOf(l); rec != nil {
				res.Signed, res.KeyID = rec.Signed, rec.KeyID
				src := rec.Source
				res.Source = &src
			}
			res.VersionDir = versionDir(m, engine, l.Active)
			res.BinaryPath = filepath.Join(res.VersionDir, EngineBinaryName(engine))
			res.SymlinkPath = symlinkPath(m, engine)
			manifestDir = res.VersionDir
			if journalPending {
				res.Pending = true
				if res.Status == LedgerStatusActive {
					res.Status = LedgerStatusPending
				}
			}
		}
	} else if discovered {
		res.BinaryPath = d.ExecPath()
		res.SymlinkPath = d.Path
		if vd, ver := m.inferVersionDir(d.ExecPath(), engine); vd != "" {
			res.VersionDir, res.Version, res.ActiveVersion = vd, ver, ver
			manifestDir = vd
		} else {
			// Adjacent plugin.json for flat installs, otherwise lookup below.
			ad := filepath.Dir(d.ExecPath())
			if fi, err := os.Lstat(filepath.Join(ad, archiveManifestName)); err == nil && fi.Mode().IsRegular() {
				manifestDir = ad
			}
		}
	} else if rootEntry {
		res.SymlinkPath = symlinkPath(m, engine)
	}
	if res.Status == "" {
		res.Status = "available"
	}
	// Symlink state.
	if res.SymlinkPath != "" && res.SymlinkTarget == "" {
		if t, ok, _ := readSymlink(res.SymlinkPath); ok {
			res.SymlinkTarget = t
		}
	}
	res.Config = readDropInState(m, engine, l, rootState)
	res.Configured = res.Config.RootEntry || res.Config.DropInExists

	// Installed manifest + verification.
	var ins *manifestInspection
	if res.Managed {
		if l != nil {
			ins = m.inspectInstalledManifest(engine, l, manifestDir, l.Active, true)
		}
	} else if manifestDir != "" {
		ins = m.inspectUnmanagedManifest(engine, d, true)
	}
	if ins != nil {
		res.Manifest = ins.Info
		if ins.Manifest != nil {
			mf := ins.Manifest
			if mf.DisplayName != "" {
				res.DisplayName = mf.DisplayName
			}
			if mf.Description != "" {
				res.Description = mf.Description
			}
			res.Publisher = mf.Publisher
			if len(mf.Tags) > 0 {
				res.Tags = append([]string(nil), mf.Tags...)
			}
			if res.Version == "" {
				res.Version = mf.PluginVersion
			}
			res.Voices = mf.Voices
			res.ConfigSchema = mf.ConfigSchemaForHost()
			if res.ConfigSchema != nil {
				res.SchemaSummary = schemaSummary(res.ConfigSchema)
			}
			if res.Manifest != nil && res.Manifest.KeyID != "" {
				res.KeyID = res.Manifest.KeyID
				res.Signed = res.Manifest.Signed
			}
			if manifestDir != "" {
				var licenseIssues []string
				res.Licenses, licenseIssues = m.licensesFor(mf, manifestDir)
				res.BrokenReasons = append(res.BrokenReasons, licenseIssues...)
			}
			rep, rwarns, rerr := m.requirementsFor(mf, manifestDir, res.Config)
			res.Requirements = rep
			res.Warnings = append(res.Warnings, rwarns...)
			if rerr != nil {
				res.Warnings = append(res.Warnings, "requirements: "+rerr.Error())
			}
		}
		res.Warnings = append(res.Warnings, ins.Warnings...)
		res.BrokenReasons = append(res.BrokenReasons, ins.BrokenReasons...)
	}
	var assetMF *Manifest
	if ins != nil {
		assetMF = ins.Manifest
	}
	pluginVer := res.Version
	if res.Manifest != nil && res.Manifest.PluginVersion != "" {
		pluginVer = res.Manifest.PluginVersion
	}
	metaKey := key
	if metaKey == "" {
		metaKey = engine
	}
	meta := buildPluginViewMeta(m, host, idx, rootState, engine, metaKey, cp, assetMF, pluginVer, res.Version, manifestDir, res.Installed)
	if res.Voices == nil {
		res.Voices = meta.Voices
	}
	if res.Voices == nil && res.Catalog != nil && res.Catalog.Selected != nil && len(res.Catalog.Selected.Voices) > 0 {
		var v ManifestVoices
		if json.Unmarshal(res.Catalog.Selected.Voices, &v) == nil {
			res.Voices = &v
		}
	}
	if res.Managed && l != nil {
		if l.Active == "" {
			res.BrokenReasons = append(res.BrokenReasons, "ledger has no active version")
		} else {
			if res.SymlinkTarget == "" {
				res.BrokenReasons = append(res.BrokenReasons, "activation symlink is missing")
			} else if res.SymlinkTarget != relSymlinkTarget(engine, l.Active) {
				res.BrokenReasons = append(res.BrokenReasons, "activation symlink points to unexpected target")
			}
		}
		if l.Status == LedgerStatusBroken {
			res.BrokenReasons = append(res.BrokenReasons, "ledger status is broken")
		}
	}
	if len(res.BrokenReasons) > 0 {
		res.Broken = true
		if res.Status != LedgerStatusPending {
			res.Status = LedgerStatusBroken
		}
	}
	res.License, res.LicenseURL, res.LicenseClass = meta.License, meta.LicenseURL, meta.LicenseClass
	res.SourceURL, res.SourceRevision, res.BuildRecipe = meta.SourceURL, meta.SourceRevision, meta.BuildRecipe
	res.Size = meta.Size
	res.HostRequirements = cloneHostRequirements(meta.HostRequirements)
	res.Compatible = meta.Compatible
	res.CompatibilityKnown = meta.CompatibilityKnown
	res.Unmet = meta.Unmet
	res.Rejected = meta.Rejected
	res.Assets = meta.Assets
	res.AssetCount = len(meta.Assets)
	res.Ledger = l
	res.Paths = &InfoPaths{
		PluginsRoot: m.pluginsRoot(), VersionDir: res.VersionDir, Binary: res.BinaryPath,
		Symlink: res.SymlinkPath, Ledger: ledgerPath(m.Paths, engine),
		DropIn: res.Config.DropInPath, Config: res.Config.ConfigPath,
		CatalogDir: m.Paths.CatalogDir(),
	}
	return res, nil
}
