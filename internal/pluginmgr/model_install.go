package pluginmgr

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"github.com/BurntSushi/toml"

	"voicego/internal/configedit"
	apitypes "voicego/pkg/api/types"
)

const (
	ModelLedgerSchemaVersion = 1
	modelMarkerName          = ".voicego-model.json"
)

// ModelLedgerEntry records one installed model directory managed by voicego.
type ModelLedgerEntry struct {
	CatalogKeyID  string `json:"catalog_key_id"`
	ModelID       string `json:"model_id"`
	SHA256        string `json:"sha256"`
	Size          int64  `json:"size"`
	Format        string `json:"format,omitempty"`
	Variant       string `json:"variant,omitempty"`
	InstallPath   string `json:"install_path"`
	Path          string `json:"path"`
	Plugin        string `json:"plugin"`
	PluginVersion string `json:"plugin_version"`
	InstalledAt   string `json:"installed_at"`
	TreeSHA256    string `json:"tree_sha256"`
	Files         int    `json:"files"`
	Bytes         int64  `json:"bytes"`
}

// ModelLedger is the per-engine model ledger stored under
// $XDG_STATE_HOME/voicego/models/<engine>.json.
type ModelLedger struct {
	SchemaVersion int                `json:"schema_version"`
	Engine        string             `json:"engine"`
	Models        []ModelLedgerEntry `json:"models"`
}

// ModelMarker is written into each managed model directory. It mirrors the
// ledger entry so user modifications can be detected on later operations.
type ModelMarker struct {
	SchemaVersion int    `json:"schema_version"`
	CatalogKeyID  string `json:"catalog_key_id"`
	ModelID       string `json:"model_id"`
	SHA256        string `json:"sha256"`
	Size          int64  `json:"size"`
	Format        string `json:"format,omitempty"`
	Variant       string `json:"variant,omitempty"`
	InstallPath   string `json:"install_path"`
	Plugin        string `json:"plugin"`
	PluginVersion string `json:"plugin_version"`
	InstalledAt   string `json:"installed_at"`
	TreeSHA256    string `json:"tree_sha256"`
	Files         int    `json:"files"`
	Bytes         int64  `json:"bytes"`
}

// ModelPlanEntry describes one catalog model in a dry-run or confirmation plan.
type ModelPlanEntry struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name,omitempty"`
	Language    string `json:"language,omitempty"`
	Voice       string `json:"voice,omitempty"`
	License     string `json:"license,omitempty"`
	LicenseURL  string `json:"license_url,omitempty"`
	Recommended bool   `json:"recommended,omitempty"`
	Size        int64  `json:"size,omitempty"`
	SHA256      string `json:"sha256,omitempty"`
	Format      string `json:"format,omitempty"`
	Variant     string `json:"variant,omitempty"`
	InstallPath string `json:"install_path"`
	Destination string `json:"destination,omitempty"`
	Selected    bool   `json:"selected"`
	Installed   bool   `json:"installed"`
	Managed     bool   `json:"managed"`
	Status      string `json:"status,omitempty"`
}

// InstallModelPlan is the model part of an install dry-run.
type InstallModelPlan struct {
	CatalogKeyID   string           `json:"catalog_key_id,omitempty"`
	CatalogVersion string           `json:"catalog_version,omitempty"`
	ModelsPath     string           `json:"models_path,omitempty"`
	Models         []ModelPlanEntry `json:"models"`
	SelectedIDs    []string         `json:"selected_ids,omitempty"`
	TotalBytes     int64            `json:"total_bytes,omitempty"`
	NoModels       bool             `json:"no_models,omitempty"`
}

// InstalledModel reports the model outcome of an install operation.
type InstalledModel struct {
	ID               string `json:"id"`
	DisplayName      string `json:"display_name,omitempty"`
	Language         string `json:"language,omitempty"`
	Voice            string `json:"voice,omitempty"`
	Size             int64  `json:"size,omitempty"`
	SHA256           string `json:"sha256,omitempty"`
	Format           string `json:"format,omitempty"`
	Variant          string `json:"variant,omitempty"`
	License          string `json:"license,omitempty"`
	LicenseURL       string `json:"license_url,omitempty"`
	Recommended      bool   `json:"recommended,omitempty"`
	InstallPath      string `json:"install_path"`
	Path             string `json:"path,omitempty"`
	Changed          bool   `json:"changed"`
	AlreadyInstalled bool   `json:"already_installed,omitempty"`
	Managed          bool   `json:"managed,omitempty"`
	CatalogKeyID     string `json:"catalog_key_id,omitempty"`
	PluginVersion    string `json:"plugin_version,omitempty"`
}

// InfoModel describes one model in `plugin info`, combining catalog and
// installed state.
type InfoModel struct {
	ID               string `json:"id"`
	DisplayName      string `json:"display_name,omitempty"`
	Language         string `json:"language,omitempty"`
	Voice            string `json:"voice,omitempty"`
	Size             int64  `json:"size,omitempty"`
	SHA256           string `json:"sha256,omitempty"`
	Format           string `json:"format,omitempty"`
	Variant          string `json:"variant,omitempty"`
	License          string `json:"license,omitempty"`
	LicenseURL       string `json:"license_url,omitempty"`
	Recommended      bool   `json:"recommended,omitempty"`
	InstallPath      string `json:"install_path,omitempty"`
	Destination      string `json:"destination,omitempty"`
	Path             string `json:"path,omitempty"`
	Installed        bool   `json:"installed"`
	Managed          bool   `json:"managed"`
	Available        bool   `json:"available"`
	Modified         bool   `json:"modified,omitempty"`
	Status           string `json:"status,omitempty"`
	CatalogKeyID     string `json:"catalog_key_id,omitempty"`
	PluginVersion    string `json:"plugin_version,omitempty"`
	InstalledBy      string `json:"installed_by,omitempty"`
	InstalledVersion string `json:"installed_version,omitempty"`
}

// ModelLedgerPath returns the per-engine model ledger path.
func ModelLedgerPath(paths configedit.Paths, engine string) string {
	return filepath.Join(paths.StateDir(), "models", engine+".json")
}

// LoadModelLedger loads the per-engine model ledger. A missing ledger returns
// (nil, nil). Corrupt or unsafe ledgers are validation errors.
func LoadModelLedger(paths configedit.Paths, engine string) (*ModelLedger, error) {
	if engine == "" || strings.ContainsAny(engine, `/\`) || engine == "." || engine == ".." {
		return nil, validationf("invalid engine name for model ledger: %q", engine)
	}
	p := ModelLedgerPath(paths, engine)
	fi, err := os.Lstat(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, wrapErr(configedit.ExitOperational, "read", err, "stat model ledger %s", p)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return nil, validationf("model ledger %s is not a regular file", p)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, validationf("model ledger %s has unsafe permissions %04o", p, fi.Mode().Perm())
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, wrapErr(configedit.ExitOperational, "read", err, "read model ledger %s", p)
	}
	var l ModelLedger
	if err := json.Unmarshal(data, &l); err != nil {
		return nil, validationf("model ledger %s is not valid JSON: %v", p, err)
	}
	if l.SchemaVersion != ModelLedgerSchemaVersion {
		return nil, validationf("model ledger %s has unsupported schema_version %d", p, l.SchemaVersion)
	}
	if l.Engine != engine {
		return nil, validationf("model ledger %s belongs to engine %q, not %q", p, l.Engine, engine)
	}
	if l.Models == nil {
		l.Models = []ModelLedgerEntry{}
	}
	return &l, nil
}

// SaveModelLedger writes the model ledger atomically with 0600 permissions.
func SaveModelLedger(paths configedit.Paths, l *ModelLedger) error {
	if l == nil || l.Engine == "" {
		return validationf("cannot save empty model ledger")
	}
	if l.SchemaVersion == 0 {
		l.SchemaVersion = ModelLedgerSchemaVersion
	}
	p := ModelLedgerPath(paths, l.Engine)
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return wrapErr(configedit.ExitOperational, "write", err, "create model ledger directory %s", dir)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return wrapErr(configedit.ExitOperational, "write", err, "set model ledger directory permissions %s", dir)
	}
	data, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return wrapErr(configedit.ExitOperational, "write", err, "encode model ledger")
	}
	data = append(data, '\n')
	if err := atomicWriteFile(p, data, 0o600); err != nil {
		return wrapErr(configedit.ExitOperational, "write", err, "write model ledger %s", p)
	}
	return nil
}

// DeleteModelLedger removes the per-engine model ledger if present.
func DeleteModelLedger(paths configedit.Paths, engine string) error {
	if engine == "" || strings.ContainsAny(engine, `/\`) || engine == "." || engine == ".." {
		return validationf("invalid engine name for model ledger: %q", engine)
	}
	p := ModelLedgerPath(paths, engine)
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return wrapErr(configedit.ExitOperational, "delete", err, "delete model ledger %s", p)
	}
	return nil
}

func cloneModelLedger(l *ModelLedger, engine string) *ModelLedger {
	out := &ModelLedger{SchemaVersion: ModelLedgerSchemaVersion, Engine: engine, Models: []ModelLedgerEntry{}}
	if l != nil {
		out.SchemaVersion = l.SchemaVersion
		out.Engine = l.Engine
		out.Models = append(out.Models, l.Models...)
	}
	return out
}

func modelLedgerEqual(a, b *ModelLedger) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if a.SchemaVersion != b.SchemaVersion || a.Engine != b.Engine || len(a.Models) != len(b.Models) {
		return false
	}
	for i := range a.Models {
		if a.Models[i] != b.Models[i] {
			return false
		}
	}
	return true
}

func upsertModelLedgerEntry(l *ModelLedger, entry ModelLedgerEntry) {
	for i := range l.Models {
		if l.Models[i].Path == entry.Path || (l.Models[i].Path == "" && l.Models[i].InstallPath == entry.InstallPath) {
			l.Models[i] = entry
			return
		}
	}
	l.Models = append(l.Models, entry)
}

func modelLedgerEntryForPath(l *ModelLedger, path string) *ModelLedgerEntry {
	if l == nil {
		return nil
	}
	clean := filepath.Clean(path)
	for i := range l.Models {
		if l.Models[i].Path != "" && filepath.Clean(l.Models[i].Path) == clean {
			return &l.Models[i]
		}
	}
	return nil
}

func modelLedgerEntryForInstall(l *ModelLedger, path, installPath string) *ModelLedgerEntry {
	if l == nil {
		return nil
	}
	clean := filepath.Clean(path)
	for i := range l.Models {
		if l.Models[i].Path != "" && filepath.Clean(l.Models[i].Path) == clean {
			return &l.Models[i]
		}
	}
	for i := range l.Models {
		if l.Models[i].Path == "" && l.Models[i].InstallPath == installPath {
			return &l.Models[i]
		}
	}
	return nil
}

func markerFromEntry(e ModelLedgerEntry) ModelMarker {
	return ModelMarker{
		SchemaVersion: ModelLedgerSchemaVersion,
		CatalogKeyID:  e.CatalogKeyID,
		ModelID:       e.ModelID,
		SHA256:        e.SHA256,
		Size:          e.Size,
		Format:        e.Format,
		Variant:       e.Variant,
		InstallPath:   e.InstallPath,
		Plugin:        e.Plugin,
		PluginVersion: e.PluginVersion,
		InstalledAt:   e.InstalledAt,
		TreeSHA256:    e.TreeSHA256,
		Files:         e.Files,
		Bytes:         e.Bytes,
	}
}

func writeModelMarker(dir string, m ModelMarker) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return wrapErr(configedit.ExitOperational, "write", err, "encode model marker")
	}
	data = append(data, '\n')
	p := filepath.Join(dir, modelMarkerName)
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o644)
	if err != nil {
		return wrapErr(configedit.ExitOperational, "write", err, "create model marker %s", p)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return wrapErr(configedit.ExitOperational, "write", err, "write model marker %s", p)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return wrapErr(configedit.ExitOperational, "write", err, "sync model marker %s", p)
	}
	if err := f.Close(); err != nil {
		return wrapErr(configedit.ExitOperational, "write", err, "close model marker %s", p)
	}
	if err := os.Chmod(p, 0o644); err != nil {
		return wrapErr(configedit.ExitOperational, "write", err, "chmod model marker %s", p)
	}
	return nil
}

func readModelMarker(dir string) (ModelMarker, error) {
	p := filepath.Join(dir, modelMarkerName)
	fi, err := os.Lstat(p)
	if err != nil {
		return ModelMarker{}, err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return ModelMarker{}, validationf("model marker %s is not a regular file", p)
	}
	if fi.Size() > 1<<20 {
		return ModelMarker{}, validationf("model marker %s is too large", p)
	}
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return ModelMarker{}, err
	}
	data, rerr := io.ReadAll(io.LimitReader(f, 1<<20+1))
	cerr := f.Close()
	if rerr != nil {
		return ModelMarker{}, rerr
	}
	if cerr != nil {
		return ModelMarker{}, cerr
	}
	if len(data) > 1<<20 {
		return ModelMarker{}, validationf("model marker %s is too large", p)
	}
	var m ModelMarker
	if err := json.Unmarshal(data, &m); err != nil {
		return ModelMarker{}, validationf("model marker %s is invalid: %v", p, err)
	}
	if m.SchemaVersion != ModelLedgerSchemaVersion {
		return ModelMarker{}, validationf("model marker %s has unsupported schema_version %d", p, m.SchemaVersion)
	}
	return m, nil
}

// computeModelTreeDigest hashes the model directory contents and permissions
// while excluding the root marker file. It refuses symlinks and non-regular
// files so user-substituted content is always detected.
func computeModelTreeDigest(root string) (string, int, int64, error) {
	h := sha256.New()
	files := 0
	var total int64
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("unexpected symlink: %s", rel)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if rel == modelMarkerName {
			if d.IsDir() || !info.Mode().IsRegular() {
				return fmt.Errorf("model marker is not a regular file")
			}
			return nil
		}
		if d.IsDir() {
			fmt.Fprintf(h, "D %s %04o\n", rel, info.Mode().Perm())
			return nil
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("unexpected non-regular file: %s", rel)
		}
		f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		if err != nil {
			return err
		}
		fi, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return err
		}
		if !fi.Mode().IsRegular() {
			_ = f.Close()
			return fmt.Errorf("unexpected non-regular file: %s", rel)
		}
		fmt.Fprintf(h, "F %s %04o %d\n", rel, fi.Mode().Perm(), fi.Size())
		n, cerr := io.Copy(h, f)
		closeErr := f.Close()
		if cerr != nil {
			return cerr
		}
		if closeErr != nil {
			return closeErr
		}
		if n != fi.Size() {
			return fmt.Errorf("short read for %s", rel)
		}
		files++
		total += n
		return nil
	})
	if err != nil {
		return "", 0, 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), files, total, nil
}

type modelDirState struct {
	Exists     bool
	Managed    bool
	Valid      bool
	Modified   bool
	Reason     string
	Entry      *ModelLedgerEntry
	TreeSHA256 string
	Files      int
	Bytes      int64
}

func inspectModelDirState(target string, ledger *ModelLedger, installPath string) (modelDirState, error) {
	fi, err := os.Lstat(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// A ledger entry can outlive its directory (manual deletion, moved
			// models root). Report it as a missing managed model instead of
			// pretending the destination was never installed.
			entry := modelLedgerEntryForInstall(ledger, target, installPath)
			if entry == nil {
				entry = modelLedgerEntryForPath(ledger, target)
			}
			if entry != nil {
				return modelDirState{Managed: true, Reason: "model directory is missing", Entry: entry}, nil
			}
			return modelDirState{}, nil
		}
		return modelDirState{}, wrapErr(configedit.ExitOperational, "read", err, "stat model directory %s", target)
	}
	st := modelDirState{Exists: true}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		st.Reason = "path is not a real directory"
		return st, nil
	}
	entry := modelLedgerEntryForInstall(ledger, target, installPath)
	if entry == nil {
		entry = modelLedgerEntryForPath(ledger, target)
	}
	if entry == nil {
		st.Reason = "no model ledger entry"
		return st, nil
	}
	st.Managed = true
	st.Entry = entry
	marker, merr := readModelMarker(target)
	if merr != nil {
		st.Modified = true
		if errors.Is(merr, os.ErrNotExist) {
			st.Reason = "model marker is missing"
		} else if errors.Is(merr, os.ErrPermission) {
			return modelDirState{}, wrapErr(configedit.ExitOperational, "read", merr, "read model marker in %s", target)
		} else {
			st.Reason = "model marker is invalid: " + merr.Error()
		}
		return st, nil
	}
	if marker != markerFromEntry(*entry) {
		st.Modified = true
		st.Reason = "model marker does not match the model ledger"
		return st, nil
	}
	digest, files, size, derr := computeModelTreeDigest(target)
	if derr != nil {
		var ce *configedit.Error
		if errors.As(derr, &ce) && ce.Code == configedit.ExitOperational {
			return modelDirState{}, derr
		}
		st.Modified = true
		st.Reason = "model files were modified: " + derr.Error()
		return st, nil
	}
	st.TreeSHA256, st.Files, st.Bytes = digest, files, size
	if digest != entry.TreeSHA256 || files != entry.Files || size != entry.Bytes {
		st.Modified = true
		st.Reason = "model files were modified"
		return st, nil
	}
	st.Valid = true
	return st, nil
}

func modelDirStateStatus(st modelDirState) string {
	if !st.Exists {
		if st.Managed {
			return "missing"
		}
		return "available"
	}
	if !st.Managed {
		return "unmanaged"
	}
	if st.Modified || !st.Valid {
		return "modified"
	}
	return "installed"
}

type modelSelection struct {
	model       CatalogModelAsset
	artifact    CatalogAsset
	installPath string
	target      string
	state       modelDirState
	already     bool
	needs       bool
}

// modelSelectionsNeedDownload reports whether any selected model would
// actually be downloaded. Trust and consent gates apply only to that subset:
// already-installed no-op selections must work offline and without prompting.
func modelSelectionsNeedDownload(selections []modelSelection) bool {
	for _, sel := range selections {
		if sel.needs {
			return true
		}
	}
	return false
}

func selectCatalogModels(cv *CatalogVersion, req InstallRequest) ([]CatalogModelAsset, error) {
	if req.NoModels && (req.AllModels || len(req.Models) > 0) {
		return nil, usagef("--no-models cannot be combined with --model or --all-models")
	}
	if req.AllModels && len(req.Models) > 0 {
		return nil, usagef("--all-models cannot be combined with --model")
	}
	var requested []string
	for _, id := range req.Models {
		id = strings.TrimSpace(id)
		if id == "" {
			return nil, usagef("--model requires a non-empty model id")
		}
		requested = append(requested, id)
	}
	if req.NoModels {
		return nil, nil
	}
	if cv == nil || len(cv.ModelAssets) == 0 {
		if req.AllModels || len(requested) > 0 {
			return nil, usagef("this plugin version has no downloadable models")
		}
		return nil, nil
	}
	byID := make(map[string]CatalogModelAsset, len(cv.ModelAssets))
	for _, m := range cv.ModelAssets {
		byID[m.ID] = m
	}
	if len(requested) > 0 {
		seen := map[string]bool{}
		var out []CatalogModelAsset
		for _, id := range requested {
			m, ok := byID[id]
			if !ok {
				return nil, usagef("unknown model %q for this plugin version", id)
			}
			if seen[id] {
				continue
			}
			seen[id] = true
			out = append(out, m)
		}
		return out, nil
	}
	if req.AllModels {
		out := make([]CatalogModelAsset, 0, len(cv.ModelAssets))
		out = append(out, cv.ModelAssets...)
		return out, nil
	}
	var recommended []CatalogModelAsset
	for _, m := range cv.ModelAssets {
		if m.Recommended {
			recommended = append(recommended, m)
		}
	}
	return recommended, nil
}

func buildModelPlan(cv *CatalogVersion, catalogKeyID, catalogVersion string, modelsPath string, ledger *ModelLedger, req InstallRequest, engine, pluginVersion, variantOverride string) (*InstallModelPlan, []modelSelection, error) {
	selected, err := selectCatalogModels(cv, req)
	if err != nil {
		return nil, nil, err
	}
	if cv == nil || len(cv.ModelAssets) == 0 {
		return nil, nil, nil
	}
	selectedByID := make(map[string]CatalogModelAsset, len(selected))
	for _, m := range selected {
		selectedByID[m.ID] = m
	}
	plan := &InstallModelPlan{
		CatalogKeyID:   catalogKeyID,
		CatalogVersion: catalogVersion,
		ModelsPath:     modelsPath,
		NoModels:       req.NoModels,
	}
	var selections []modelSelection
	for _, m := range cv.ModelAssets {
		entry := ModelPlanEntry{
			ID:          m.ID,
			DisplayName: m.DisplayName,
			Language:    m.Language,
			Voice:       m.Voice,
			License:     m.License,
			LicenseURL:  m.LicenseURL,
			Recommended: m.Recommended,
			InstallPath: m.EffectiveInstallPath(),
		}
		artifact, warnings, aerr := SelectModelAsset(&m, runtime.GOOS, runtime.GOARCH, variantOverride)
		_ = warnings
		if aerr == nil && artifact != nil {
			entry.Size = artifact.Size
			entry.SHA256 = artifact.SHA256
			entry.Format = artifact.Format
			entry.Variant = artifact.Variant
		}
		var target string
		if modelsPath != "" {
			t, terr := ModelInstallTarget(modelsPath, &m)
			if terr != nil {
				if _, isSel := selectedByID[m.ID]; isSel {
					return nil, nil, terr
				}
			} else {
				target = t
				entry.Destination = t
			}
		}
		var st modelDirState
		if target != "" {
			var ierr error
			st, ierr = inspectModelDirState(target, ledger, m.EffectiveInstallPath())
			if ierr != nil {
				return nil, nil, ierr
			}
		}
		entry.Installed = st.Exists
		entry.Managed = st.Managed
		entry.Status = modelDirStateStatus(st)
		if _, isSel := selectedByID[m.ID]; isSel {
			entry.Selected = true
			if aerr != nil || artifact == nil {
				return nil, nil, aerr
			}
			if target == "" {
				return nil, nil, validationf("cannot determine destination for model %s", m.ID)
			}
			sel := modelSelection{model: m, artifact: *artifact, installPath: m.EffectiveInstallPath(), target: target, state: st}
			if st.Exists {
				if !st.Managed {
					return nil, nil, conflictf("unmanaged model directory %s already exists; refusing to overwrite", target)
				}
				if !st.Valid || st.Modified {
					reason := st.Reason
					if reason == "" {
						reason = "model files were modified"
					}
					return nil, nil, conflictf("managed model directory %s was modified outside voicego (%s); refusing to overwrite", target, reason)
				}
				e := st.Entry
				if e == nil || e.ModelID != m.ID || e.SHA256 != artifact.SHA256 || e.InstallPath != sel.installPath ||
					(e.Plugin != "" && e.Plugin != engine) ||
					(e.Path != "" && filepath.Clean(e.Path) != filepath.Clean(target)) {
					return nil, nil, conflictf("model directory %s is managed with different model metadata; refusing to overwrite", target)
				}
				sel.already = true
				sel.needs = false
				entry.Status = "installed"
			} else {
				sel.needs = true
				entry.Installed = false
				entry.Managed = false
				entry.Status = "available"
			}
			plan.SelectedIDs = append(plan.SelectedIDs, m.ID)
			plan.TotalBytes += artifact.Size
			selections = append(selections, sel)
		}
		plan.Models = append(plan.Models, entry)
	}
	return plan, selections, nil
}

func modelDirRequirement(manifest *Manifest, cv *CatalogVersion) *Requirement {
	if manifest != nil && manifest.Runtime != nil {
		for _, req := range manifest.Runtime.Requirements {
			if req.Kind == "model_dir" {
				r := req
				return &r
			}
		}
	}
	if cv != nil && len(cv.ModelRequirements) > 0 {
		var req Requirement
		if err := json.Unmarshal(cv.ModelRequirements, &req); err == nil && (req.Kind == "model_dir" || req.ConfigKey != "" || req.Default != "") {
			if req.Kind == "" {
				req.Kind = "model_dir"
			}
			return &req
		}
		var list []Requirement
		if err := json.Unmarshal(cv.ModelRequirements, &list); err == nil {
			for _, item := range list {
				if item.Kind == "model_dir" {
					r := item
					return &r
				}
			}
		}
	}
	return nil
}

func shouldInjectModelsPath(manifest *Manifest, cv *CatalogVersion, template []byte) bool {
	if cv != nil && len(cv.ModelAssets) > 0 {
		return true
	}
	if req := modelDirRequirement(manifest, cv); req != nil && req.ConfigKey == "models_path" {
		return true
	}
	return configHasActiveModelsPath(template)
}

func configHasActiveModelsPath(data []byte) bool {
	for _, line := range strings.Split(string(data), "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "#") || !strings.HasPrefix(trim, "models_path") {
			continue
		}
		rest := strings.TrimLeft(trim[len("models_path"):], " \t")
		if strings.HasPrefix(rest, "=") {
			return true
		}
	}
	return false
}

// resolveEffectiveModelsPath determines the models directory from existing
// config first, then the model_dir requirement default (manifest or catalog).
func resolveEffectiveModelsPath(existingData []byte, cfgExists bool, manifest *Manifest, cv *CatalogVersion, getenv func(string) string) (string, string, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	raw := ""
	configKey := "models_path"
	req := modelDirRequirement(manifest, cv)
	if req != nil && req.ConfigKey != "" {
		configKey = req.ConfigKey
	}
	if req != nil && req.Default != "" {
		raw = req.Default
	}
	if cfgExists && len(existingData) > 0 {
		cfg := map[string]any{}
		if _, err := toml.Decode(string(existingData), &cfg); err != nil {
			return "", "", validationf("parse engine config for %s: %v", configKey, err)
		}
		if v, ok := lookupConfigValue(cfg, configKey); ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				raw = s
			}
		}
	}
	if strings.TrimSpace(raw) == "" {
		raw = "~/.local/share/voicego/models"
	}
	expanded := expandUserPath(raw, getenv)
	if expanded == "" {
		return "", "", validationf("models_path is empty")
	}
	if strings.ContainsRune(expanded, '\x00') {
		return "", "", validationf("models_path contains a NUL byte")
	}
	if strings.HasPrefix(expanded, "~/") || expanded == "~" {
		return "", "", validationf("cannot resolve models_path %q: HOME is not set", raw)
	}
	if !filepath.IsAbs(expanded) {
		abs, err := filepath.Abs(expanded)
		if err != nil {
			return "", "", wrapErr(configedit.ExitOperational, "resolve", err, "resolve models_path %q", raw)
		}
		expanded = abs
	}
	return filepath.Clean(expanded), configKey, nil
}

// rewriteActiveTOMLString rewrites the active top-level string assignment for
// key in a config template, preserving spacing, inline comments and newline,
// or appends one when allowAppend is set.
func rewriteActiveTOMLString(data []byte, key, value string, allowAppend bool) ([]byte, bool, error) {
	if strings.TrimSpace(value) == "" && allowAppend {
		return data, false, nil
	}
	if strings.ContainsRune(value, '\x00') {
		return nil, false, validationf("%s contains a NUL byte", key)
	}
	if key == "" || strings.ContainsAny(key, " \t\r\n=") {
		return nil, false, validationf("invalid config key %q", key)
	}
	lines := strings.SplitAfter(string(data), "\n")
	changed := false
	for i, line := range lines {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "#") || !strings.HasPrefix(trim, key) {
			continue
		}
		rest := strings.TrimLeft(trim[len(key):], " \t")
		if rest != "" && rest[0] != '=' && rest[0] != ' ' && rest[0] != '\t' {
			continue
		}
		if !strings.HasPrefix(rest, "=") {
			continue
		}
		nl := ""
		body := line
		if strings.HasSuffix(body, "\n") {
			nl = "\n"
			body = strings.TrimSuffix(body, "\n")
		}
		eq := strings.Index(body, "=")
		if eq < 0 {
			continue
		}
		after := body[eq+1:]
		vstart := 0
		for vstart < len(after) && (after[vstart] == ' ' || after[vstart] == '\t') {
			vstart++
		}
		spaces := after[:vstart]
		valPart := after[vstart:]
		commentIdx := -1
		inQuote := false
		escaped := false
		for j := 0; j < len(valPart); j++ {
			c := valPart[j]
			if inQuote {
				if escaped {
					escaped = false
					continue
				}
				if c == '\\' {
					escaped = true
					continue
				}
				if c == '"' {
					inQuote = false
				}
				continue
			}
			if c == '"' {
				inQuote = true
				continue
			}
			if c == '#' {
				commentIdx = j
				break
			}
		}
		comment := ""
		if commentIdx >= 0 {
			comment = valPart[commentIdx:]
		}
		lines[i] = body[:eq+1] + spaces + strconv.Quote(value) + comment + nl
		changed = true
	}
	out := strings.Join(lines, "")
	if !changed {
		if !allowAppend {
			return data, false, nil
		}
		if len(out) > 0 && !strings.HasSuffix(out, "\n") {
			out += "\n"
		}
		out += key + " = " + strconv.Quote(value) + "\n"
		changed = true
	}
	return []byte(out), changed, nil
}

// injectModelsPathConfig rewrites the active models_path assignment in a
// piper-style config template, or appends one when allowAppend is set.
func injectModelsPathConfig(data []byte, modelsPath string, allowAppend bool) ([]byte, bool, error) {
	if strings.TrimSpace(modelsPath) == "" {
		return data, false, nil
	}
	return rewriteActiveTOMLString(data, "models_path", modelsPath, allowAppend)
}

// reconcileSeededModelDefaults keeps a fresh seeded config valid for the
// model plan: when the template carries a non-empty default_voice or
// default_language that is neither installed nor selected, rewrite it to a
// selected/installed catalogue value (or empty, which lets engines pick their
// first catalogue entry). Existing operator configs are never passed through
// this path.
func reconcileSeededModelDefaults(seedData []byte, plan *InstallModelPlan) ([]byte, error) {
	if plan == nil || len(seedData) == 0 {
		return seedData, nil
	}
	cfg := map[string]any{}
	if _, err := toml.Decode(string(seedData), &cfg); err != nil {
		return nil, validationf("parse seeded engine config: %v", err)
	}
	out := seedData
	if v, ok := lookupConfigValue(cfg, "default_voice"); ok {
		current, _ := v.(string)
		if strings.TrimSpace(current) != "" {
			available := map[string]bool{}
			chosen := ""
			fallback := ""
			for _, entry := range plan.Models {
				voice := strings.TrimSpace(entry.Voice)
				if voice == "" {
					continue
				}
				if entry.Selected || (entry.Installed && entry.Managed) {
					available[voice] = true
					if fallback == "" {
						fallback = voice
					}
				}
				if chosen == "" && entry.Selected {
					chosen = voice
				}
			}
			if !available[strings.TrimSpace(current)] {
				if chosen == "" {
					chosen = fallback
				}
				var err error
				out, _, err = rewriteActiveTOMLString(out, "default_voice", chosen, false)
				if err != nil {
					return nil, err
				}
			}
		}
	}
	if v, ok := lookupConfigValue(cfg, "default_language"); ok {
		current, _ := v.(string)
		if strings.TrimSpace(current) != "" {
			chosen := ""
			available := false
			for _, entry := range plan.Models {
				lang := strings.TrimSpace(entry.Language)
				if lang == "" || !(entry.Selected || (entry.Installed && entry.Managed)) {
					continue
				}
				if apitypes.MatchLanguage(lang, current) {
					available = true
					break
				}
				if chosen == "" && entry.Selected {
					chosen = lang
				}
			}
			if !available {
				if chosen == "" {
					for _, entry := range plan.Models {
						if entry.Installed && entry.Managed && strings.TrimSpace(entry.Language) != "" {
							chosen = strings.TrimSpace(entry.Language)
							break
						}
					}
				}
				var err error
				out, _, err = rewriteActiveTOMLString(out, "default_language", chosen, false)
				if err != nil {
					return nil, err
				}
			}
		}
	}
	return out, nil
}

// seedModelsPathConfig injects the effective models path into a fresh config
// template for plugins that describe a model provisioning context.
func seedModelsPathConfig(template []byte, manifest *Manifest, cv *CatalogVersion, modelsPath string) ([]byte, bool, error) {
	if !shouldInjectModelsPath(manifest, cv, template) || strings.TrimSpace(modelsPath) == "" {
		return template, false, nil
	}
	return injectModelsPathConfig(template, modelsPath, true)
}

// ensureModelsRoot creates the models directory and returns the directories it
// created (top-down) so a failed transaction can remove them when empty.
func ensureModelsRoot(path string) ([]string, error) {
	clean := filepath.Clean(path)
	if !filepath.IsAbs(clean) {
		return nil, validationf("models_path %q is not absolute", path)
	}
	var missing []string
	cur := clean
	for {
		fi, err := os.Lstat(cur)
		if err == nil {
			if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
				return nil, conflictf("models_path %s is not a real directory", clean)
			}
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, wrapErr(configedit.ExitOperational, "write", err, "stat models_path %s", cur)
		}
		missing = append(missing, cur)
		parent := filepath.Dir(cur)
		if parent == cur {
			return nil, validationf("cannot resolve models_path %s", clean)
		}
		cur = parent
	}
	var created []string
	for i := len(missing) - 1; i >= 0; i-- {
		dir := missing[i]
		if err := os.Mkdir(dir, 0o755); err != nil {
			cleanupEmptyDirsReverse(created)
			return nil, wrapErr(configedit.ExitOperational, "write", err, "create models directory %s", dir)
		}
		if err := os.Chmod(dir, 0o755); err != nil {
			cleanupEmptyDirsReverse(append(created, dir))
			return nil, wrapErr(configedit.ExitOperational, "write", err, "chmod models directory %s", dir)
		}
		created = append(created, dir)
	}
	return created, nil
}

func cleanupEmptyDirsReverse(dirs []string) {
	for i := len(dirs) - 1; i >= 0; i-- {
		if dirs[i] != "" {
			_ = os.Remove(dirs[i])
		}
	}
}

func cleanupModelStaging(dirs []string) {
	for _, d := range dirs {
		if d == "" {
			continue
		}
		if err := removeTreeSafely(d); err != nil {
			// best effort cleanup
			continue
		}
	}
}

type preparedModel struct {
	selection  modelSelection
	entry      ModelLedgerEntry
	stagingDir string
	targetDir  string
}

// stagePreparedModels downloads, verifies and extracts selected models. On
// error all staging directories and newly created models root directories are
// cleaned up; downloaded cache archives may remain.
func (m *Manager) stagePreparedModels(ctx context.Context, selections []modelSelection, trust ModelTrust, modelsPath, engine, catalogKeyID, pluginVersion, nowStamp string) ([]preparedModel, []string, []string, error) {
	var needed []modelSelection
	for _, s := range selections {
		if s.needs {
			needed = append(needed, s)
		}
	}
	if len(needed) == 0 {
		return nil, nil, nil, nil
	}
	type downloaded struct {
		selection modelSelection
		cache     *ModelArtifactCache
	}
	caches := make([]downloaded, 0, len(needed))
	opts := ModelDownloadOptions{
		HTTPClient: m.HTTPClient,
		Dir:        m.Paths.DownloadsDir(),
		Offline:    m.Offline,
		Getenv:     m.Getenv,
	}
	for _, s := range needed {
		cache, err := DownloadModelAsset(ctx, s.model, s.artifact, trust, opts)
		if err != nil {
			return nil, nil, nil, err
		}
		caches = append(caches, downloaded{selection: s, cache: cache})
	}
	createdRoots, err := ensureModelsRoot(modelsPath)
	if err != nil {
		return nil, nil, nil, err
	}
	var staged []string
	var prepared []preparedModel
	fail := func(err error) ([]preparedModel, []string, []string, error) {
		cleanupModelStaging(staged)
		cleanupEmptyDirsReverse(createdRoots)
		return nil, nil, nil, err
	}
	for _, c := range caches {
		ext, err := ExtractModelArchive(c.cache.Path, c.selection.artifact.Format, modelsPath)
		if err != nil {
			return fail(err)
		}
		staged = append(staged, ext.Dir)
		if err := ValidateModelBundleLayout(ext.Dir); err != nil {
			return fail(err)
		}
		treeSHA, files, bytesTotal, err := computeModelTreeDigest(ext.Dir)
		if err != nil {
			return fail(wrapErr(configedit.ExitOperational, "verify", err, "hash staged model %s", c.selection.model.ID))
		}
		entry := ModelLedgerEntry{
			CatalogKeyID:  catalogKeyID,
			ModelID:       c.selection.model.ID,
			SHA256:        c.selection.artifact.SHA256,
			Size:          c.selection.artifact.Size,
			Format:        c.selection.artifact.Format,
			Variant:       c.selection.artifact.Variant,
			InstallPath:   c.selection.installPath,
			Path:          c.selection.target,
			Plugin:        engine,
			PluginVersion: pluginVersion,
			InstalledAt:   nowStamp,
			TreeSHA256:    treeSHA,
			Files:         files,
			Bytes:         bytesTotal,
		}
		if err := writeModelMarker(ext.Dir, markerFromEntry(entry)); err != nil {
			return fail(err)
		}
		if err := syncDir(ext.Dir); err != nil {
			return fail(wrapErr(configedit.ExitOperational, "write", err, "sync staged model %s", c.selection.model.ID))
		}
		prepared = append(prepared, preparedModel{
			selection:  c.selection,
			entry:      entry,
			stagingDir: ext.Dir,
			targetDir:  c.selection.target,
		})
	}
	if err := syncDir(modelsPath); err != nil {
		return fail(wrapErr(configedit.ExitOperational, "write", err, "sync models directory %s", modelsPath))
	}
	return prepared, staged, createdRoots, nil
}

func modelResultFromSelection(sel modelSelection) InstalledModel {
	return InstalledModel{
		ID:               sel.model.ID,
		DisplayName:      sel.model.DisplayName,
		Language:         sel.model.Language,
		Voice:            sel.model.Voice,
		Size:             sel.artifact.Size,
		SHA256:           sel.artifact.SHA256,
		Format:           sel.artifact.Format,
		Variant:          sel.artifact.Variant,
		License:          sel.model.License,
		LicenseURL:       sel.model.LicenseURL,
		Recommended:      sel.model.Recommended,
		InstallPath:      sel.installPath,
		Path:             sel.target,
		Changed:          sel.needs,
		AlreadyInstalled: sel.already,
		Managed:          true,
	}
}

func formatBytesHuman(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	const unit = 1024
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// infoModels builds the catalog + ledger model view for `plugin info`. It is
// read-only and tolerates a missing or broken ledger/config by reporting
// warnings instead of failing.
func (m *Manager) infoModels(engine, cfgPath string, cv *CatalogVersion, manifest *Manifest, pluginVersion string) ([]InfoModel, string, []string) {
	var warnings []string
	var cfgData []byte
	cfgExists := false
	if cfgPath != "" {
		if b, ok, err := readFileIfExists(cfgPath); err != nil {
			warnings = append(warnings, "model config: "+err.Error())
		} else if ok {
			cfgData, cfgExists = b, true
		}
	}
	ledger, lerr := LoadModelLedger(m.Paths, engine)
	if lerr != nil {
		warnings = append(warnings, "model ledger: "+lerr.Error())
		ledger = nil
	}
	hasCatalog := cv != nil && len(cv.ModelAssets) > 0
	if !hasCatalog && (ledger == nil || len(ledger.Models) == 0) {
		return nil, "", warnings
	}
	modelsPath, _, merr := resolveEffectiveModelsPath(cfgData, cfgExists, manifest, cv, m.Getenv)
	if merr != nil {
		warnings = append(warnings, "models path: "+merr.Error())
	}
	var out []InfoModel
	type infoModelKey struct {
		id   string
		path string
	}
	seen := map[infoModelKey]bool{}
	if hasCatalog {
		for i := range cv.ModelAssets {
			model := &cv.ModelAssets[i]
			im := InfoModel{
				ID: model.ID, DisplayName: model.DisplayName, Language: model.Language,
				Voice: model.Voice, License: model.License, LicenseURL: model.LicenseURL,
				Recommended: model.Recommended, InstallPath: model.EffectiveInstallPath(),
				Available: len(model.Assets) > 0,
			}
			if art, _, aerr := SelectModelAsset(model, runtime.GOOS, runtime.GOARCH, m.Variant); aerr == nil && art != nil {
				im.Size, im.SHA256, im.Format, im.Variant = art.Size, art.SHA256, art.Format, art.Variant
			} else if aerr != nil {
				im.Available = false
			}
			if modelsPath != "" {
				if target, terr := ModelInstallTarget(modelsPath, model); terr == nil {
					im.Destination, im.Path = target, target
					if st, serr := inspectModelDirState(target, ledger, im.InstallPath); serr != nil {
						warnings = append(warnings, "model "+model.ID+": "+serr.Error())
					} else {
						im.Installed, im.Managed, im.Modified = st.Exists, st.Managed, st.Modified
						im.Status = modelDirStateStatus(st)
						seen[infoModelKey{id: model.ID, path: filepath.Clean(target)}] = true
						if st.Entry != nil {
							im.CatalogKeyID = st.Entry.CatalogKeyID
							if st.Entry.Plugin != "" {
								im.InstalledBy = st.Entry.Plugin
							}
							if st.Entry.PluginVersion != "" {
								im.InstalledVersion = st.Entry.PluginVersion
							}
						}
					}
				} else {
					warnings = append(warnings, "model "+model.ID+": "+terr.Error())
				}
			}
			if im.Status == "" {
				im.Status = modelDirStateStatus(modelDirState{Exists: im.Installed, Managed: im.Managed, Modified: im.Modified, Valid: im.Installed && im.Managed && !im.Modified})
			}
			out = append(out, im)
		}
	}
	if ledger != nil {
		for i := range ledger.Models {
			e := ledger.Models[i]
			if seen[infoModelKey{id: e.ModelID, path: filepath.Clean(e.Path)}] {
				continue
			}
			st, serr := inspectModelDirState(e.Path, ledger, e.InstallPath)
			if serr != nil {
				warnings = append(warnings, "model "+e.ModelID+": "+serr.Error())
			}
			im := InfoModel{
				ID: e.ModelID, Size: e.Size, SHA256: e.SHA256, Format: e.Format,
				Variant: e.Variant, InstallPath: e.InstallPath, Destination: e.Path,
				Path: e.Path, Installed: st.Exists, Managed: st.Managed,
				Modified: st.Modified, Status: modelDirStateStatus(st),
				CatalogKeyID: e.CatalogKeyID, PluginVersion: e.PluginVersion,
				InstalledBy: e.Plugin, InstalledVersion: e.PluginVersion,
			}
			if im.Status == "" {
				im.Status = "installed"
			}
			out = append(out, im)
		}
	}
	_ = pluginVersion
	return out, modelsPath, warnings
}
