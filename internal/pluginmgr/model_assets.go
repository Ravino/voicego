package pluginmgr

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"syscall"

	"voicego/internal/configedit"
)

// Model asset formats and limits. Extraction enforces the per-file and total
// caps; MaxModelArchiveSize bounds the compressed download.
const (
	ModelAssetFormatTarGz  = "tar.gz"
	ModelAssetFormatTarBz2 = "tar.bz2"

	MaxModelFileSize      = 512 << 20
	MaxModelExtractedSize = 2 << 30
	MaxModelArchiveSize   = 2 << 30
)

// CatalogModelAsset is one downloadable model entry within a catalog version.
// Model downloads rely on the catalog signature plus the artifact SHA-256 and
// size; there is no separate publisher signature for model assets.
type CatalogModelAsset struct {
	ID          string         `json:"id"`
	DisplayName string         `json:"display_name,omitempty"`
	Language    string         `json:"language,omitempty"`
	Voice       string         `json:"voice,omitempty"`
	License     string         `json:"license,omitempty"`
	LicenseURL  string         `json:"license_url,omitempty"`
	Recommended bool           `json:"recommended,omitempty"`
	InstallPath string         `json:"install_path,omitempty"`
	Assets      []CatalogAsset `json:"assets"`
}

// EffectiveInstallPath returns install_path, defaulting to id. Both are
// validated as a single safe path component at catalog parse time.
func (m *CatalogModelAsset) EffectiveInstallPath() string {
	if m == nil {
		return ""
	}
	if strings.TrimSpace(m.InstallPath) != "" {
		return m.InstallPath
	}
	return m.ID
}

var modelAssetComponentRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func validModelAssetComponent(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	if strings.Contains(s, "..") {
		return false
	}
	return modelAssetComponentRE.MatchString(s)
}

func validLowerSHA256(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	for _, c := range []byte(s) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func validModelAssetFormat(format string) bool {
	switch format {
	case ModelAssetFormatTarGz, ModelAssetFormatTarBz2:
		return true
	default:
		return false
	}
}

func validateCatalogModelAssets(pluginKey, version string, models []CatalogModelAsset, allowLocalAssets bool) error {
	if len(models) == 0 {
		return nil
	}
	seenIDs := make(map[string]bool, len(models))
	for i, m := range models {
		label := pluginKey + " version " + version + " model_assets[" + itoaInt(i) + "]"
		if !validModelAssetComponent(m.ID) {
			return validationf("%s has an invalid id %q", label, m.ID)
		}
		if seenIDs[m.ID] {
			return validationf("catalog plugin %q version %q has duplicate model asset id %q", pluginKey, version, m.ID)
		}
		seenIDs[m.ID] = true
		label = pluginKey + " version " + version + " model asset " + m.ID
		if m.InstallPath != "" && !validModelAssetComponent(m.InstallPath) {
			return validationf("%s has an invalid install_path %q (must be one safe path component)", label, m.InstallPath)
		}
		if strings.TrimSpace(m.LicenseURL) != "" {
			if err := validateFetchURL(strings.TrimSpace(m.LicenseURL), true); err != nil {
				return validationf("%s license_url: %v", label, err)
			}
		}
		if len(m.Assets) == 0 {
			return validationf("%s has no assets", label)
		}
		seenAssets := make(map[string]bool, len(m.Assets))
		for _, a := range m.Assets {
			if strings.TrimSpace(a.Variant) == "" || strings.TrimSpace(a.OS) == "" || strings.TrimSpace(a.Arch) == "" {
				return validationf("%s asset variant/os/arch are required", label)
			}
			avKey := a.Variant + "/" + a.OS + "/" + a.Arch
			if seenAssets[avKey] {
				return validationf("%s has duplicate asset %s", label, avKey)
			}
			seenAssets[avKey] = true
			if !validModelAssetFormat(a.Format) {
				return validationf("%s asset %s has unsupported format %q (want %s or %s)", label, avKey, a.Format, ModelAssetFormatTarGz, ModelAssetFormatTarBz2)
			}
			if !strings.HasSuffix(assetURLPath(a.URL), "."+a.Format) {
				return validationf("%s asset %s URL %q does not match format %q", label, avKey, a.URL, a.Format)
			}
			if err := validateCatalogAssetURL(a.URL, allowLocalAssets); err != nil {
				return validationf("%s asset %s: %v", label, avKey, err)
			}
			if !validLowerSHA256(a.SHA256) {
				return validationf("%s asset %s has an invalid sha256 (must be 64 lowercase hex characters)", label, avKey)
			}
			if a.Size <= 0 || a.Size > MaxModelArchiveSize {
				return validationf("%s asset %s has invalid size %d", label, avKey, a.Size)
			}
		}
	}
	return nil
}

func itoaInt(i int) string {
	if i == 0 {
		return "0"
	}
	var buf [20]byte
	pos := len(buf)
	for i > 0 {
		pos--
		buf[pos] = byte('0' + i%10)
		i /= 10
	}
	return string(buf[pos:])
}

// ModelAssetByID returns the model asset with the requested id.
func (v *CatalogVersion) ModelAssetByID(id string) (*CatalogModelAsset, bool) {
	if v == nil {
		return nil, false
	}
	for i := range v.ModelAssets {
		if v.ModelAssets[i].ID == id {
			m := v.ModelAssets[i]
			return &m, true
		}
	}
	return nil, false
}

// RecommendedModelAssets returns copies of the recommended model entries in
// catalog order.
func (v *CatalogVersion) RecommendedModelAssets() []CatalogModelAsset {
	if v == nil {
		return nil
	}
	var out []CatalogModelAsset
	for _, m := range v.ModelAssets {
		if m.Recommended {
			out = append(out, m)
		}
	}
	return out
}

// SelectModelAsset chooses the best model artifact for goos/goarch using the
// same preference order as plugin assets (bundled > distro > native > other).
func SelectModelAsset(m *CatalogModelAsset, goos, goarch, variantOverride string) (*CatalogAsset, []string, error) {
	if m == nil {
		return nil, nil, runtimef("no model asset selected")
	}
	if goos == "" {
		goos = runtime.GOOS
	}
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	var warnings []string
	type cand struct {
		asset   CatalogAsset
		prio    int
		skipMsg string
	}
	var candidates []cand
	for _, a := range m.Assets {
		if a.OS != goos || a.Arch != goarch {
			continue
		}
		if variantOverride != "" && a.Variant != variantOverride {
			continue
		}
		prio := 3
		switch a.Variant {
		case "bundled":
			prio = 0
		case "distro":
			prio = 1
		case "native":
			prio = 2
		}
		c := cand{asset: a, prio: prio}
		if !validModelAssetFormat(a.Format) || !strings.HasSuffix(assetURLPath(a.URL), "."+a.Format) {
			c.skipMsg = "skipping model asset " + a.Variant + "/" + a.OS + "/" + a.Arch +
				" (" + a.URL + "): unsupported archive format " + a.Format
		}
		candidates = append(candidates, c)
	}
	if len(candidates) == 0 {
		if variantOverride != "" {
			return nil, nil, runtimef("model asset %s has no %s artifact for %s/%s", m.ID, variantOverride, goos, goarch)
		}
		return nil, nil, runtimef("model asset %s has no artifact for %s/%s", m.ID, goos, goarch)
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].prio != candidates[j].prio {
			return candidates[i].prio < candidates[j].prio
		}
		if candidates[i].asset.Variant != candidates[j].asset.Variant {
			return candidates[i].asset.Variant < candidates[j].asset.Variant
		}
		return candidates[i].asset.URL < candidates[j].asset.URL
	})
	for _, c := range candidates {
		if c.skipMsg != "" {
			warnings = append(warnings, c.skipMsg)
			continue
		}
		a := c.asset
		return &a, warnings, nil
	}
	return nil, warnings, runtimef("model asset %s has no supported archive artifact for %s/%s", m.ID, goos, goarch)
}

// ModelTrust is an opaque proof that the catalog was signature-verified
// against a trusted key. The zero value is invalid and the proof cannot be
// fabricated outside this package; obtain one from IndexResult.ModelTrust.
type ModelTrust struct {
	verified      bool
	keyID         string
	catalogSHA256 [sha256.Size]byte
}

// ModelTrust returns a model-download trust proof for a signature-verified
// catalog. Unsigned catalogs (--allow-unsigned) are refused with an exit-2
// policy error.
func (r *IndexResult) ModelTrust() (ModelTrust, error) {
	if r == nil || r.Unsigned || !r.verified || strings.TrimSpace(r.SignedKeyID) == "" || r.Catalog == nil {
		return ModelTrust{}, usagef("refusing to download models from an unsigned catalog")
	}
	return ModelTrust{
		verified:      true,
		keyID:         r.SignedKeyID,
		catalogSHA256: sha256.Sum256(r.Bytes),
	}, nil
}

// Valid reports whether the proof is non-zero.
func (t ModelTrust) Valid() bool { return t.verified && strings.TrimSpace(t.keyID) != "" }

// KeyID returns the verified catalog signing key id.
func (t ModelTrust) KeyID() string { return t.keyID }

// CatalogSHA256 returns the verified catalog document digest.
func (t ModelTrust) CatalogSHA256() string {
	if !t.Valid() {
		return ""
	}
	return hex.EncodeToString(t.catalogSHA256[:])
}

func modelAssetContainsArtifact(assets []CatalogAsset, artifact CatalogAsset) bool {
	for _, a := range assets {
		if a.Variant == artifact.Variant && a.OS == artifact.OS && a.Arch == artifact.Arch &&
			a.URL == artifact.URL && a.SHA256 == artifact.SHA256 && a.Size == artifact.Size &&
			a.Format == artifact.Format {
			return true
		}
	}
	return false
}

// ModelDownloadOptions configures model artifact resolution and caching.
type ModelDownloadOptions struct {
	HTTPClient *http.Client
	// Dir overrides the download cache directory (normally
	// $XDG_CACHE_HOME/voicego/downloads).
	Dir     string
	Offline bool
	Getenv  func(string) string
}

// ModelArtifactCache describes a verified archive in the download cache.
type ModelArtifactCache struct {
	Path      string `json:"path"`
	SHA256    string `json:"sha256"`
	Size      int64  `json:"size"`
	FromCache bool   `json:"from_cache"`
}

// DownloadModelAsset fetches a catalog model artifact into the download cache
// at <cache>/<sha256>, verifying the exact size while streaming and the
// SHA-256 before publishing it atomically. It requires a valid ModelTrust from
// a signature-verified catalog; unsigned catalogs are refused with exit 2.
// Cached files are fully re-verified before reuse (including --offline).
// Downloads are never resumed.
func DownloadModelAsset(ctx context.Context, model CatalogModelAsset, artifact CatalogAsset, trust ModelTrust, opts ModelDownloadOptions) (*ModelArtifactCache, error) {
	if !trust.Valid() {
		return nil, usagef("refusing to download models from an unsigned catalog")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if !modelAssetContainsArtifact(model.Assets, artifact) {
		return nil, validationf("model asset %q artifact %s/%s/%s is not present in the catalog entry", model.ID, artifact.Variant, artifact.OS, artifact.Arch)
	}
	if !validModelAssetFormat(artifact.Format) {
		return nil, validationf("model asset %q has unsupported format %q", model.ID, artifact.Format)
	}
	if !validLowerSHA256(artifact.SHA256) {
		return nil, validationf("model asset %q has invalid sha256 %q", model.ID, artifact.SHA256)
	}
	if artifact.Size <= 0 || artifact.Size > MaxModelArchiveSize {
		return nil, validationf("model asset %q has invalid size %d", model.ID, artifact.Size)
	}
	if err := validateCatalogAssetURL(artifact.URL, true); err != nil {
		return nil, validationf("model asset %q URL: %v", model.ID, err)
	}
	dir := strings.TrimSpace(opts.Dir)
	if dir == "" {
		getenv := opts.Getenv
		if getenv == nil {
			getenv = os.Getenv
		}
		paths, err := configedit.ResolvePathsFromEnv(getenv)
		if err != nil {
			return nil, wrapErr(configedit.ExitOperational, "download", err, "resolve download cache directory")
		}
		dir = paths.DownloadsDir()
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, wrapErr(configedit.ExitOperational, "download", err, "create download cache directory")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, wrapErr(configedit.ExitOperational, "download", err, "chmod download cache directory")
	}
	dest := filepath.Join(dir, artifact.SHA256)
	cached, hit, err := verifyModelCacheEntry(dest, artifact.SHA256, artifact.Size)
	if err != nil {
		return nil, err
	}
	if hit {
		return &ModelArtifactCache{Path: cached, SHA256: artifact.SHA256, Size: artifact.Size, FromCache: true}, nil
	}
	if opts.Offline {
		return nil, operationalf("model asset %s is not present in the download cache (%s) and --offline is set", artifact.SHA256, dest)
	}
	if fi, lerr := os.Lstat(dest); lerr == nil {
		if fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			return nil, validationf("download cache path %s is not a regular file", dest)
		}
	} else if !errors.Is(lerr, os.ErrNotExist) {
		return nil, wrapErr(configedit.ExitOperational, "download", lerr, "stat download cache path %s", dest)
	}
	localPath, isLocal, lerr := CatalogAssetURL(artifact)
	if lerr != nil {
		return nil, validationf("model asset %q URL: %v", model.ID, lerr)
	}
	out, oerr := os.CreateTemp(dir, "."+artifact.SHA256+".*.part")
	if oerr != nil {
		return nil, wrapErr(configedit.ExitOperational, "download", oerr, "create partial download in %s", dir)
	}
	part := out.Name()
	cleanup := func() {
		_ = out.Close()
		_ = os.Remove(part)
	}
	var src io.ReadCloser
	if isLocal {
		fi, serr := os.Lstat(localPath)
		if serr != nil {
			cleanup()
			return nil, wrapErr(configedit.ExitOperational, "download", serr, "stat model asset %s", localPath)
		}
		if !fi.Mode().IsRegular() {
			cleanup()
			return nil, validationf("model asset %s is not a regular file", localPath)
		}
		f, ferr := os.OpenFile(localPath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		if ferr != nil {
			cleanup()
			return nil, wrapErr(configedit.ExitOperational, "download", ferr, "open model asset %s", localPath)
		}
		src = f
	} else {
		if err := validateFetchURL(artifact.URL, true); err != nil {
			cleanup()
			return nil, validationf("model asset URL: %v", err)
		}
		client := opts.HTTPClient
		if client == nil {
			client = DefaultHTTPClient()
		}
		req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, artifact.URL, nil)
		if rerr != nil {
			cleanup()
			return nil, validationf("model asset URL %q: %v", artifact.URL, rerr)
		}
		req.Header.Set("User-Agent", "voicego")
		resp, derr := client.Do(req)
		if derr != nil {
			cleanup()
			return nil, wrapErr(configedit.ExitOperational, "download", derr, "download %s", artifact.URL)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			_ = resp.Body.Close()
			cleanup()
			return nil, operationalf("download %s: HTTP %d", artifact.URL, resp.StatusCode)
		}
		if resp.ContentLength > artifact.Size {
			_ = resp.Body.Close()
			cleanup()
			return nil, validationf("download %s: response length %d exceeds pinned size %d", artifact.URL, resp.ContentLength, artifact.Size)
		}
		src = resp.Body
	}
	h := sha256.New()
	written, cerr := io.Copy(io.MultiWriter(out, h), io.LimitReader(src, artifact.Size+1))
	closeErr := src.Close()
	if cerr != nil {
		cleanup()
		return nil, wrapErr(configedit.ExitOperational, "download", cerr, "read model asset %s", artifact.URL)
	}
	if closeErr != nil {
		cleanup()
		return nil, wrapErr(configedit.ExitOperational, "download", closeErr, "close model asset %s", artifact.URL)
	}
	if written != artifact.Size {
		cleanup()
		return nil, validationf("model asset size mismatch: got %d bytes, expected %d", written, artifact.Size)
	}
	gotHash := hex.EncodeToString(h.Sum(nil))
	if gotHash != artifact.SHA256 {
		cleanup()
		return nil, validationf("model asset SHA-256 mismatch: got %s, expected %s", gotHash, artifact.SHA256)
	}
	if err := out.Sync(); err != nil {
		cleanup()
		return nil, wrapErr(configedit.ExitOperational, "download", err, "fsync downloaded model asset")
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(part)
		return nil, wrapErr(configedit.ExitOperational, "download", err, "close downloaded model asset")
	}
	if err := os.Rename(part, dest); err != nil {
		_ = os.Remove(part)
		return nil, wrapErr(configedit.ExitOperational, "download", err, "activate downloaded model asset")
	}
	if err := syncDir(dir); err != nil {
		return nil, wrapErr(configedit.ExitOperational, "download", err, "fsync download cache directory")
	}
	return &ModelArtifactCache{Path: dest, SHA256: artifact.SHA256, Size: artifact.Size}, nil
}

// verifyModelCacheEntry re-verifies a cached archive completely (size and
// SHA-256). A missing entry returns (_, false, nil); a present but invalid
// entry returns a validation error so offline reuse of poisoned bytes is
// refused with exit 3.
func verifyModelCacheEntry(path, wantHash string, wantSize int64) (string, bool, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, wrapErr(configedit.ExitOperational, "download", err, "stat cached model asset %s", path)
	}
	if !fi.Mode().IsRegular() {
		return "", false, validationf("cached model asset %s is not a regular file", path)
	}
	if fi.Size() != wantSize {
		return "", false, validationf("cached model asset %s size mismatch (got %d, expected %d)", path, fi.Size(), wantSize)
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, wrapErr(configedit.ExitOperational, "download", err, "open cached model asset %s", path)
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, wantSize+1))
	if err != nil {
		return "", false, wrapErr(configedit.ExitOperational, "download", err, "hash cached model asset %s", path)
	}
	if n != wantSize {
		return "", false, validationf("cached model asset %s size changed while reading (got %d, expected %d)", path, n, wantSize)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != wantHash {
		return "", false, validationf("cached model asset %s SHA-256 mismatch (got %s, expected %s)", path, got, wantHash)
	}
	return path, true, nil
}
