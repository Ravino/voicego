package pluginmgr

import (
	"encoding/json"

	"voicego/internal/hostcompat"
)

const (
	AssetLedgerSchemaVersion = 1
	AssetMarkerName          = ".voicego-asset.json"
	AssetFormatTarGz         = "tar.gz"
	AssetFormatTarBz2        = "tar.bz2"

	MaxAssetFileSize      int64 = 512 << 20
	MaxAssetExtractedSize int64 = 2 << 30
	MaxAssetArchiveSize   int64 = 2 << 30
)

func validAssetFormat(format string) bool {
	switch format {
	case AssetFormatTarGz, AssetFormatTarBz2:
		return true
	default:
		return false
	}
}

// Asset state values reported by list/verify.
const (
	AssetStateAvailable  = "available"
	AssetStateCached     = "cached"
	AssetStateStaged     = "staged"
	AssetStateInstalled  = "installed"
	AssetStateModified   = "modified"
	AssetStateMissing    = "missing"
	AssetStateUnmanaged  = "unmanaged"
	AssetStateConflict   = "conflict"
	AssetStateRolledBack = "rolled_back"
)

// AssetLedger is the per-engine installed asset ledger stored under
// $XDG_STATE_HOME/voicego/assets/<engine>.json.
type AssetLedger struct {
	SchemaVersion int                          `json:"schema_version"`
	Engine        string                       `json:"engine"`
	Assets        map[string]*AssetLedgerEntry `json:"assets"`
}

// AssetLedgerEntry is one installed asset and its ownership proof.
type AssetLedgerEntry struct {
	ID             string              `json:"id"`
	Kind           string              `json:"kind"`
	AssetVersion   string              `json:"asset_version"`
	PluginVersion  string              `json:"plugin_version"`
	InstallOptions map[string]any      `json:"install_options,omitempty"`
	Artifact       AssetArtifactRecord `json:"artifact"`
	Binding        AssetBindingRecord  `json:"binding"`
	InstallPath    string              `json:"install_path"`
	Path           string              `json:"path"`
	Requires       []string            `json:"requires,omitempty"`
	License        string              `json:"license"`
	LicenseURL     string              `json:"license_url"`
	LicenseClass   string              `json:"license_class"`
	SourceURL      string              `json:"source_url"`
	SourceRevision string              `json:"source_revision"`
	BuildRecipe    string              `json:"build_recipe"`
	DisplayName    string              `json:"display_name,omitempty"`
	Language       string              `json:"language,omitempty"`
	Voice          string              `json:"voice,omitempty"`
	TreeDigest     string              `json:"tree_digest"`
	Files          int                 `json:"files"`
	Bytes          int64               `json:"bytes"`
	Seeded         []AssetSeedRecord   `json:"seeded,omitempty"`
	InstalledAt    string              `json:"installed_at"`
	RootSource     string              `json:"root_source,omitempty"`
}

type AssetArtifactRecord struct {
	Variant          string                      `json:"variant,omitempty"`
	OS               string                      `json:"os"`
	Arch             string                      `json:"arch"`
	URL              string                      `json:"url"`
	SHA256           string                      `json:"sha256"`
	Size             int64                       `json:"size"`
	Format           string                      `json:"format"`
	HostRequirements hostcompat.HostRequirements `json:"host_requirements"`
	// Layout records the normalized artifact layout pin resolved at install
	// or update time. Older ledger entries omit it and fall back to the
	// manifest layout baseline.
	Layout json.RawMessage `json:"layout,omitempty"`
}

type AssetBindingRecord struct {
	Root       string `json:"root"`
	RuntimeKey string `json:"runtime_key"`
	Path       string `json:"path"`
}

type AssetSeedRecord struct {
	RuntimeKey string `json:"runtime_key"`
	Value      any    `json:"value"`
}

// AssetMarker mirrors the ledger entry inside the installed tree.
type AssetMarker struct {
	SchemaVersion int              `json:"schema_version"`
	Engine        string           `json:"engine"`
	Entry         AssetLedgerEntry `json:"entry"`
}

// AssetLedgerPlan / Result JSON envelopes (schema_version 1 handled by CLI).
type AssetListResult struct {
	SchemaVersion int                    `json:"schema_version"`
	Engine        string                 `json:"engine,omitempty"`
	Host          hostcompat.HostProfile `json:"host"`
	Assets        []AssetView            `json:"assets"`
	Warnings      []string               `json:"warnings,omitempty"`
}

type AssetView struct {
	Engine           string                       `json:"engine,omitempty"`
	ID               string                       `json:"id"`
	Kind             string                       `json:"kind"`
	DisplayName      string                       `json:"display_name,omitempty"`
	AssetVersion     string                       `json:"asset_version,omitempty"`
	PluginVersion    string                       `json:"plugin_version,omitempty"`
	State            string                       `json:"state"`
	Installed        bool                         `json:"installed"`
	Recommended      bool                         `json:"recommended,omitempty"`
	Description      string                       `json:"description,omitempty"`
	Language         string                       `json:"language,omitempty"`
	Voice            string                       `json:"voice,omitempty"`
	Tags             []string                     `json:"tags,omitempty"`
	License          string                       `json:"license,omitempty"`
	LicenseURL       string                       `json:"license_url,omitempty"`
	LicenseClass     string                       `json:"license_class,omitempty"`
	SourceURL        string                       `json:"source_url,omitempty"`
	SourceRevision   string                       `json:"source_revision,omitempty"`
	BuildRecipe      string                       `json:"build_recipe,omitempty"`
	Requires         []string                     `json:"requires,omitempty"`
	Conflicts        []string                     `json:"conflicts,omitempty"`
	Replaces         []string                     `json:"replaces,omitempty"`
	InstallPath      string                       `json:"install_path,omitempty"`
	Destination      string                       `json:"destination,omitempty"`
	BindingRoot      string                       `json:"binding_root,omitempty"`
	RuntimeKey       string                       `json:"runtime_key,omitempty"`
	Path             string                       `json:"path,omitempty"`
	Size             int64                        `json:"size,omitempty"`
	Format           string                       `json:"format,omitempty"`
	Variant          string                       `json:"variant,omitempty"`
	HostRequirements *hostcompat.HostRequirements `json:"host_requirements,omitempty"`
	Compatible       bool                         `json:"compatible"`
	Unmet            []hostcompat.Rejection       `json:"unmet,omitempty"`
	Chosen           *AssetArtifactView           `json:"chosen,omitempty"`
	Rejected         []hostcompat.Rejection       `json:"rejected,omitempty"`
	CacheState       string                       `json:"cache_state,omitempty"`
	Cached           bool                         `json:"cached,omitempty"`
	InstallOptions   map[string]any               `json:"install_options,omitempty"`
	Seeds            []AssetSeedView              `json:"seeds,omitempty"`
	SeedsSkipped     []AssetSeedView              `json:"seeds_skipped,omitempty"`
	Message          string                       `json:"message,omitempty"`
	Warnings         []string                     `json:"warnings,omitempty"`
}

type AssetArtifactView struct {
	Variant          string                       `json:"variant,omitempty"`
	OS               string                       `json:"os"`
	Arch             string                       `json:"arch"`
	URL              string                       `json:"url,omitempty"`
	SHA256           string                       `json:"sha256,omitempty"`
	Size             int64                        `json:"size,omitempty"`
	Format           string                       `json:"format,omitempty"`
	HostRequirements *hostcompat.HostRequirements `json:"host_requirements,omitempty"`
}

type AssetSeedView struct {
	RuntimeKey string `json:"runtime_key"`
	Value      any    `json:"value,omitempty"`
	Applied    bool   `json:"applied,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

type AssetPlan struct {
	Engine       string                 `json:"engine"`
	Host         hostcompat.HostProfile `json:"host"`
	Actions      []AssetActionView      `json:"assets"`
	Seeds        []AssetSeedView        `json:"seeds,omitempty"`
	SeedsSkipped []AssetSeedView        `json:"seeds_skipped,omitempty"`
	Warnings     []string               `json:"warnings,omitempty"`
	RuntimeNote  string                 `json:"runtime_config,omitempty"`
}

type AssetActionView struct {
	AssetView
	Action string `json:"action"`
}

type AssetResult struct {
	SchemaVersion    int                        `json:"schema_version"`
	Engine           string                     `json:"engine"`
	Action           string                     `json:"action"`
	Changed          bool                       `json:"changed"`
	DryRun           bool                       `json:"dry_run,omitempty"`
	Host             hostcompat.HostProfile     `json:"host"`
	Assets           []AssetActionView          `json:"assets"`
	Seeds            []AssetSeedView            `json:"seeds,omitempty"`
	SeedsSkipped     []AssetSeedView            `json:"seeds_skipped,omitempty"`
	Warnings         []string                   `json:"warnings,omitempty"`
	Reload           *ReloadOutcome             `json:"reload,omitempty"`
	Message          string                     `json:"message,omitempty"`
	Requirements     *RequirementReport         `json:"requirements,omitempty"`
	CatalogProviders []PreflightCatalogProvider `json:"catalog_providers,omitempty"`
}
